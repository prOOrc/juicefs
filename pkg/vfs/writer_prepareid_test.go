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

package vfs

// prepareID budget guard (change fix-redis-pool-clinch, tasks 2.1/5.4): a
// meta whose errno() turns a redis connection-pool timeout into EIO used to
// trap sliceWriter.prepareID in an endless retry loop (prod incident of
// 01.12: goroutines 384→651). The retry loop must now give up within the
// budget and surface EIO through the regular "slice failed" flush path.

import (
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/stretchr/testify/require"
)

// eioNewSliceMeta wraps a real meta client and fails NewSlice forever,
// mimicking a meta engine that is permanently unavailable (EIO).
type eioNewSliceMeta struct {
	meta.Meta // real client underneath; only NewSlice is overridden
}

func (m *eioNewSliceMeta) NewSlice(ctx meta.Context, id *uint64) syscall.Errno {
	return syscall.EIO
}

// TestSliceWriterPrepareIDBudget: with NewSlice failing eternally,
// prepareID(ctx, retry=true) must return shortly after the retry budget is
// exhausted (s.err = EIO, as flushData expects) and must not leak goroutines.
func TestSliceWriterPrepareIDBudget(t *testing.T) {
	m := &eioNewSliceMeta{Meta: meta.NewClient("memkv://", meta.DefaultConf())}
	store := &recordingStore{}
	conf := newEncTestConf()
	w := NewDataWriter(conf, m, store, NewDataReader(conf, m, store)).(*dataWriter)
	fw := w.Open(1, 0, 0, nil).(*fileWriter)
	// No defer fw.Close: it flushes, and with a pending slice that would wait
	// out the 5-minute flush deadline (same as the commit-thread test above).

	// Shrink the budget for the duration of the test; restore for the rest of
	// the binary (defer also covers a panic in the assertions).
	origBudget := slicePrepareIDBudget
	slicePrepareIDBudget = 250 * time.Millisecond
	defer func() {
		slicePrepareIDBudget = origBudget
	}()

	fw.Lock()
	c := fw.findChunk(0)
	s := &sliceWriter{
		chunk:   c,
		writer:  store.NewWriter(0, 0),
		notify:  utils.NewCond(&fw.Mutex),
		started: time.Now(),
	}
	c.slices = append(c.slices, s)
	fw.Unlock()

	before := runtime.NumGoroutine()
	start := time.Now()
	s.prepareID(meta.Background(), true)
	elapsed := time.Since(start)

	fw.Lock()
	err := s.err
	fw.Unlock()
	require.Equal(t, syscall.EIO, err, "exhausting the budget must surface EIO like the \"slice failed\" branch")
	require.GreaterOrEqual(t, elapsed, 50*time.Millisecond,
		"prepareID must have slept in the retry loop, not given up on the first attempt")
	require.LessOrEqual(t, elapsed, 2*time.Second,
		"prepareID must return shortly after the (shrunk) budget is exhausted")

	// prepareID runs synchronously in this goroutine; give any transient
	// goroutines a moment to settle, then require none were left behind.
	time.Sleep(200 * time.Millisecond)
	after := runtime.NumGoroutine()
	require.LessOrEqual(t, after, before+5, "prepareID must not leak goroutines while retrying")
}
