/*
 * JuiceFS, Copyright 2026 Juicedata, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package meta

// Server-mode chunk read and deferred slice deletion
// (fix-meta-proxy-fragmented-chunk-read).
//
// The meta proxy process registers no OnMsg handlers for the object-store
// messages DeleteSlice (1000) and CompactChunk (1001) — only mount/gateway
// (registerMetaMsg) and gc do. In that wiring a chunk read that triggers the
// background compaction dispatched "message 1001 is not supported" on every
// attempt (prod: pod drive-meta-proxy-vector, base.go compactChunk/deleteSlice_),
// and slice deletion degraded into the same per-attempt noise. The tests below
// pin the server-mode contract on an in-memory engine (newTestMemKV) with no
// handlers registered — exactly the proxy wiring; they need no Redis.

import (
	"errors"
	"fmt"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
)

// captureMetaLog pins the meta logger to InfoLevel and captures its output;
// the level and hooks are restored on cleanup (errno_throttle_test pattern).
func captureMetaLog(t *testing.T) *logtest.Hook {
	t.Helper()
	prevLevel := logger.GetLevel()
	logger.SetLevel(logrus.InfoLevel)
	t.Cleanup(func() { logger.SetLevel(prevLevel) })
	hooks := logger.ReplaceHooks(make(logrus.LevelHooks))
	t.Cleanup(func() { logger.ReplaceHooks(hooks) })
	return logtest.NewLocal(&logger.Logger)
}

func entriesContaining(hook *logtest.Hook, substr string) []*logrus.Entry {
	var found []*logrus.Entry
	for _, e := range hook.AllEntries() {
		if strings.Contains(e.Message, substr) {
			found = append(found, e)
		}
	}
	return found
}

// newProxyLikeMeta builds an in-memory engine with a session and — critically —
// no 1000/1001 handlers, i.e. exactly the handler wiring of the meta proxy
// server process.
func newProxyLikeMeta(t *testing.T, name string) *kvMeta {
	t.Helper()
	m := newTestMemKV(t, name, testFormat())
	rm, ok := m.(*kvMeta)
	if !ok {
		t.Fatalf("expected *kvMeta, got %T", m)
	}
	if err := rm.NewSession(false); err != nil {
		t.Fatalf("new session: %v", err)
	}
	t.Cleanup(func() { _ = rm.CloseSession() })
	return rm
}

// newFile creates a plain file under the root and returns its inode.
func newFile(t *testing.T, m *kvMeta, name string) Ino {
	t.Helper()
	ctx := Background()
	var inode Ino
	var attr Attr
	require.Equal(t, syscall.Errno(0), m.Mknod(ctx, RootInode, name, TypeFile, 0644, 022, 0, "", &inode, &attr))
	return inode
}

// writeChunkSlices writes n disjoint slices of the given size into chunk indx
// at consecutive offsets and returns their ids in write order.
func writeChunkSlices(t *testing.T, m *kvMeta, inode Ino, indx uint32, n int, size uint32) []uint64 {
	t.Helper()
	ctx := Background()
	ids := make([]uint64, 0, n)
	for i := 0; i < n; i++ {
		var id uint64
		require.Equal(t, syscall.Errno(0), m.NewSlice(ctx, &id))
		require.Equal(t, syscall.Errno(0), m.Write(ctx, inode, indx, uint32(i)*size, Slice{Id: id, Size: size, Len: size}, time.Now()))
		ids = append(ids, id)
	}
	return ids
}

func nextChunkCounter(m *kvMeta) int64 {
	v, err := m.getCounter("nextChunk")
	if err != nil {
		return -1
	}
	return v
}

// freeSlicesNext (review minor 2): the sensitive slice-id oracle. The
// nextChunk counter moves in sliceIdBatch (4096) steps and is insensitive to
// a single burned id; freeSlices.next advances by exactly one per allocation.
func freeSlicesNext(m *kvMeta) uint64 {
	m.freeMu.Lock()
	defer m.freeMu.Unlock()
	return m.freeSlices.next
}

// TestServerModeReadFragmentedChunk (T005, T015a): a chunk of 14 slices read
// through the full handler path (baseMeta.Read — the handler behind
// MetaProxyServer.Read) in server mode succeeds and returns all 14 slices in
// stored order; no 1001 dispatch happens (the background compaction the read
// triggers runs the same compactChunk the test also invokes synchronously to
// make the assertion deterministic), and the write-side work (slice-id
// allocation behind NewSlice) equals the single-slice chunk baseline.
// Pre-fix this test is red: the compaction dispatch fails with
// "message 1001 is not supported" (the prod symptom) and burns slice ids.
func TestServerModeReadFragmentedChunk(t *testing.T) {
	m := newProxyLikeMeta(t, "proxy-fragmented-read")
	hook := captureMetaLog(t)
	ctx := Background()

	// baseline: a single-slice chunk is read with zero compaction work
	ino1 := newFile(t, m, "one")
	writeChunkSlices(t, m, ino1, 0, 1, 1<<20)
	baseBefore := freeSlicesNext(m)
	var cs1 []Slice
	require.Equal(t, syscall.Errno(0), m.Read(ctx, ino1, 0, &cs1))
	require.Len(t, cs1, 1)
	require.Equal(t, baseBefore, freeSlicesNext(m), "single-slice read must not allocate slice ids")

	// the fragmented chunk: 14 slices in one chunk index
	ino2 := newFile(t, m, "many")
	ids := writeChunkSlices(t, m, ino2, 0, 14, 1<<20)
	before := freeSlicesNext(m)
	var cs []Slice
	require.Equal(t, syscall.Errno(0), m.Read(ctx, ino2, 0, &cs))
	require.Len(t, cs, 14)
	for i, s := range cs {
		require.Equal(t, ids[i], s.Id, "slice %d must keep its stored position", i)
	}

	// the read spawned compactChunk in background; the very same function
	// invoked synchronously must be a no-op in server mode
	m.compactChunk(ino2, 0, false, true, 0)

	unsupported := entriesContaining(hook, "is not supported")
	require.Empty(t, unsupported,
		"server-mode read must not dispatch 1000/1001; got: %+v", unsupported)
	require.Equal(t, before, freeSlicesNext(m),
		"server-mode compaction must not allocate slice ids")
	// the background goroutine triggered by the read cannot produce the
	// dispatch either — poll for a quiet window
	require.Never(t, func() bool {
		return len(entriesContaining(hook, "is not supported")) > 0
	}, 300*time.Millisecond, 20*time.Millisecond,
		"background compaction after read must stay silent in server mode")
}

// TestServerModeReadSingleSliceChunk (T015b): a chunk with one slice is read
// as before — the response carries the slice and the compaction code path
// performs nothing.
func TestServerModeReadSingleSliceChunk(t *testing.T) {
	m := newProxyLikeMeta(t, "proxy-single-read")
	hook := captureMetaLog(t)
	ctx := Background()

	ino := newFile(t, m, "single")
	ids := writeChunkSlices(t, m, ino, 0, 1, 1<<20)
	before := nextChunkCounter(m)

	var cs []Slice
	require.Equal(t, syscall.Errno(0), m.Read(ctx, ino, 0, &cs))
	require.Len(t, cs, 1)
	require.Equal(t, ids[0], cs[0].Id)

	m.compactChunk(ino, 0, false, true, 0)

	require.Empty(t, entriesContaining(hook, "is not supported"))
	require.Equal(t, before, nextChunkCounter(m))
}

// TestServerModeReadTwoAndThreeSliceChunks (review minor 3): the spec pins
// "a chunk of 2 or 3 slices" — both counts are read through the full handler
// path and return all slices in stored order.
func TestServerModeReadTwoAndThreeSliceChunks(t *testing.T) {
	m := newProxyLikeMeta(t, "proxy-two-three-read")
	ctx := Background()

	for _, n := range []int{2, 3} {
		ino := newFile(t, m, fmt.Sprintf("n%d", n))
		ids := writeChunkSlices(t, m, ino, 0, n, 1<<20)
		var cs []Slice
		require.Equal(t, syscall.Errno(0), m.Read(ctx, ino, 0, &cs))
		require.Len(t, cs, n)
		for i, s := range cs {
			require.Equal(t, ids[i], s.Id, "slice %d must keep its stored position", i)
		}
	}
}

// TestServerModeReadOverlappingSlices (T015c): a chunk of two overlapping
// slices returns both slices, in stored order, none dropped.
func TestServerModeReadOverlappingSlices(t *testing.T) {
	m := newProxyLikeMeta(t, "proxy-overlap-read")
	hook := captureMetaLog(t)
	ctx := Background()

	ino := newFile(t, m, "overlap")
	// A covers [0, 1MB), B covers [512KB, 1MB) — an overlap over A's tail.
	var idA, idB uint64
	require.Equal(t, syscall.Errno(0), m.NewSlice(ctx, &idA))
	require.Equal(t, syscall.Errno(0), m.Write(ctx, ino, 0, 0, Slice{Id: idA, Size: 1 << 20, Len: 1 << 20}, time.Now()))
	require.Equal(t, syscall.Errno(0), m.NewSlice(ctx, &idB))
	require.Equal(t, syscall.Errno(0), m.Write(ctx, ino, 0, 512<<10, Slice{Id: idB, Size: 512 << 10, Len: 512 << 10}, time.Now()))

	var cs []Slice
	require.Equal(t, syscall.Errno(0), m.Read(ctx, ino, 0, &cs))
	got := make([]uint64, 0, len(cs))
	for _, s := range cs {
		got = append(got, s.Id)
	}
	require.Contains(t, got, idA, "first slice must not be dropped")
	require.Contains(t, got, idB, "overlapping slice must not be dropped")
	require.Less(t, indexOfID(got, idA), indexOfID(got, idB), "stored order must be preserved")
	require.Empty(t, entriesContaining(hook, "is not supported"))
}

func indexOfID(ids []uint64, id uint64) int {
	for i, v := range ids {
		if v == id {
			return i
		}
	}
	return -1
}

// TestServerModeDeleteSliceDeferred (T015d): with no DeleteSlice handler the
// deletion request does not delete anything — the slice, its meta entry and
// its chunk-list membership stay in place; the caller-side operation is not
// affected; the warning is logged at most once per slice id for the process
// lifetime. A non-unsupported error keeps the pre-change per-call warning.
func TestServerModeDeleteSliceDeferred(t *testing.T) {
	m := newProxyLikeMeta(t, "proxy-deferred-delete")
	hook := captureMetaLog(t)
	ctx := Background()

	ino := newFile(t, m, "victim")
	const (
		victimID  = uint64(7001)
		otherID   = uint64(7002)
		boomID    = uint64(7003)
		sliceSize = uint32(1 << 20)
	)
	require.Equal(t, syscall.Errno(0), m.Write(ctx, ino, 0, 0, Slice{Id: victimID, Size: sliceSize, Len: sliceSize}, time.Now()))
	// the slice ref-count entry a backend deletion (doDeleteSlice) would
	// remove; seed it the way compaction does in production
	require.NoError(t, m.txn(Background(), func(tx *kvTxn) error {
		tx.set(m.sliceKey(victimID, sliceSize), make([]byte, 8))
		return nil
	}))
	val, err := m.get(m.sliceKey(victimID, sliceSize))
	require.NoError(t, err)
	require.NotNil(t, val, "slice meta entry must exist before the delete request")

	// two server-mode delete requests for the same slice
	m.deleteSlice_(victimID, sliceSize)
	m.deleteSlice_(victimID, sliceSize)

	val, err = m.get(m.sliceKey(victimID, sliceSize))
	require.NoError(t, err)
	require.NotNil(t, val, "deferred deletion must not remove the slice meta entry")
	var cs []Slice
	require.Equal(t, syscall.Errno(0), m.Read(ctx, ino, 0, &cs))
	require.Len(t, cs, 1)
	require.Equal(t, victimID, cs[0].Id, "deferred deletion must not touch the chunk list")

	deferred := entriesContaining(hook, fmt.Sprintf("Deletion of slice %d (", victimID))
	require.Len(t, deferred, 1, "the deferred-deletion warning must fire once per slice id, got: %+v", deferred)

	// another slice — one warning of its own
	m.deleteSlice_(otherID, sliceSize)
	require.Len(t, entriesContaining(hook, fmt.Sprintf("Deletion of slice %d (", otherID)), 1)
	require.Empty(t, entriesContaining(hook, "is not supported"),
		"the unsupported dispatch must be replaced by the deferred warning")

	// a handler-backed non-unsupported error keeps the pre-change behavior:
	// logged on every attempt, carrying the original error text
	m.OnMsg(DeleteSlice, func(args ...interface{}) error {
		return errors.New("boom object store")
	})
	m.deleteSlice_(boomID, sliceSize)
	m.deleteSlice_(boomID, sliceSize)
	booms := entriesContaining(hook, "boom object store")
	require.Len(t, booms, 2, "non-unsupported errors must keep the per-call warning")
}

// TestNativeModeCompactChunkOnce (T015e): outside server mode — a process with
// a CompactChunk handler (mount/gateway wiring) — compactChunk performs the
// backend compaction exactly once and the chunk collapses.
func TestNativeModeCompactChunkOnce(t *testing.T) {
	m := newProxyLikeMeta(t, "native-compact-once")
	hook := captureMetaLog(t)
	ctx := Background()

	compactions := 0
	m.OnMsg(CompactChunk, func(args ...interface{}) error {
		compactions++
		return nil
	})

	ino := newFile(t, m, "native")
	// the classic fragmentation shape: a large slice plus small rewrites with
	// read-holes in between (5 stored slices after buildSlice)
	var id uint64
	require.Equal(t, syscall.Errno(0), m.NewSlice(ctx, &id))
	require.Equal(t, syscall.Errno(0), m.Write(ctx, ino, 0, 0, Slice{Id: id, Size: 64 << 20, Len: 64 << 20}, time.Now()))
	require.Equal(t, syscall.Errno(0), m.NewSlice(ctx, &id))
	require.Equal(t, syscall.Errno(0), m.Write(ctx, ino, 0, 30<<20, Slice{Id: id, Size: 8, Len: 8}, time.Now()))
	require.Equal(t, syscall.Errno(0), m.NewSlice(ctx, &id))
	require.Equal(t, syscall.Errno(0), m.Write(ctx, ino, 0, 40<<20, Slice{Id: id, Size: 8, Len: 8}, time.Now()))

	var cs []Slice
	require.Equal(t, syscall.Errno(0), m.Read(ctx, ino, 0, &cs))
	require.Len(t, cs, 5)

	m.compactChunk(ino, 0, false, true, 0)

	require.Equal(t, 1, compactions, "backend compaction must run exactly once")
	require.Empty(t, entriesContaining(hook, "is not supported"))
	require.Equal(t, syscall.Errno(0), m.Read(ctx, ino, 0, &cs))
	require.Len(t, cs, 1, "the chunk must collapse into one slice in native mode")
}

// TestServerModeReadLogClean100Reads (T015f): one hundred reads of the
// 14-slice chunk leave no "is not supported" line in the log. Each iteration
// invalidates the open-file chunk cache so every read re-triggers the
// background compaction attempt, as the prod read pattern does.
func TestServerModeReadLogClean100Reads(t *testing.T) {
	m := newProxyLikeMeta(t, "proxy-100-reads")
	hook := captureMetaLog(t)

	ino := newFile(t, m, "hundred")
	writeChunkSlices(t, m, ino, 0, 14, 1<<20)

	var cs []Slice
	for i := 0; i < 100; i++ {
		require.Equal(t, syscall.Errno(0), m.Read(Background(), ino, 0, &cs))
		require.Len(t, cs, 14)
		m.of.InvalidateChunk(ino, 0)
	}

	require.Never(t, func() bool {
		return len(entriesContaining(hook, "is not supported")) > 0
	}, 500*time.Millisecond, 25*time.Millisecond,
		"no read may dispatch an unsupported message in server mode")
}

// TestNewMsgUnsupportedMessageTyped (T010): the dispatcher failure for a
// handler-less message id is checkable via errors.As / isUnsupportedMessage
// and keeps the pre-change text byte-for-byte; handler results pass through.
func TestNewMsgUnsupportedMessageTyped(t *testing.T) {
	m := newProxyLikeMeta(t, "proxy-typed-error")

	err := m.newMsg(CompactChunk)
	require.Error(t, err)
	require.Equal(t, "message 1001 is not supported", err.Error())
	require.True(t, isUnsupportedMessage(err))
	var u *unsupportedMessageError
	require.True(t, errors.As(err, &u))
	require.Equal(t, uint32(CompactChunk), u.mid)

	sentinel := errors.New("handler says no")
	m.OnMsg(Rmr, func(args ...interface{}) error {
		return sentinel
	})
	require.True(t, errors.Is(m.newMsg(Rmr), sentinel))
	require.False(t, isUnsupportedMessage(sentinel))
}
