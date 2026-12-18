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

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/chunk"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/stretchr/testify/require"
)

const readerRefreshSize = 64 << 10

type readerRefreshMeta struct {
	meta.Meta
	updated atomic.Bool
}

func (m *readerRefreshMeta) Read(ctx meta.Context, ino meta.Ino, index uint32, slices *[]meta.Slice) syscall.Errno {
	id := uint64(1)
	if ino == 10 && m.updated.Load() {
		id = 2
	}
	*slices = []meta.Slice{{Id: id, Size: readerRefreshSize, Len: readerRefreshSize}}
	return 0
}

type readerRefreshStorage struct {
	object.ObjectStorage
	entered chan struct{}
	resume  chan struct{}
	oldGets atomic.Int32
}

func (s *readerRefreshStorage) Get(ctx context.Context, key string, off, limit int64, getters ...object.AttrGetter) (io.ReadCloser, error) {
	if key == "chunks/0/0/1_0_65536" && s.oldGets.Add(1) == 1 {
		close(s.entered)
		select {
		case <-s.resume:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.ObjectStorage.Get(ctx, key, off, limit, getters...)
}

// Inodes 10 and 11 initially share slice 1, as after clone/copy_file_range.
// Updating inode 10's metadata while its old GET is in flight forces VFS to
// refresh the in-flight reader. Inode 11 must retain 'a'.
func TestReaderRefreshKeepsSharedSliceUnchanged(t *testing.T) {
	blob, err := object.CreateStorage("mem", "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	oldData := bytes.Repeat([]byte{'a'}, readerRefreshSize)
	newData := bytes.Repeat([]byte{'b'}, readerRefreshSize)
	ctx := context.Background()
	for key, data := range map[string][]byte{
		"chunks/0/0/1_0_65536": oldData,
		"chunks/0/0/2_0_65536": newData,
	} {
		if err := blob.Put(ctx, key, bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
	}
	gate := &readerRefreshStorage{ObjectStorage: blob, entered: make(chan struct{}), resume: make(chan struct{})}
	m := &readerRefreshMeta{}
	conf := &Config{Meta: meta.DefaultConf(), Chunk: &chunk.Config{
		BlockSize: 4 << 20, Compress: "none", MaxUpload: 2, MaxDownload: 16,
		BufferSize: 30 << 20, CacheSize: 1 << 20, CacheDir: "memory", CacheFullBlock: true,
	}}
	store := chunk.NewCachedStore(gate, *conf.Chunk, nil)
	r := &dataReader{m: m, store: store, files: make(map[Ino]*fileReader),
		blockSize: uint64(conf.Chunk.BlockSize), bufferSize: int64(conf.Chunk.BufferSize),
		maxRequests: 1, maxRetries: 3}
	a := r.Open(10, readerRefreshSize, nil)
	b := r.Open(11, readerRefreshSize, nil)
	type result struct {
		n   int
		err syscall.Errno
	}
	gotA := make([]byte, readerRefreshSize)
	done := make(chan result, 1)
	readDone := make(chan struct{})
	t.Cleanup(func() {
		defer store.EvictCache(1, readerRefreshSize, nil)
		defer store.EvictCache(2, readerRefreshSize, nil)
		select {
		case <-gate.resume:
		default:
			close(gate.resume)
		}
		a.Close(meta.Background())
		b.Close(meta.Background())
		awaitReaderTest(t, readDone)
	})
	go func() {
		defer close(readDone)
		n, err := a.Read(meta.Background(), 0, gotA)
		done <- result{n, err}
	}()
	select {
	case <-gate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("old slice GET did not start")
	}
	m.updated.Store(true)
	r.Invalidate(10, 0, readerRefreshSize)
	close(gate.resume)
	select {
	case result := <-done:
		if result.err != 0 || result.n != readerRefreshSize || !bytes.Equal(gotA, newData) {
			t.Fatalf("refreshed source: n=%d err=%s matches new data=%v", result.n, result.err, bytes.Equal(gotA, newData))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("refreshed source read did not complete")
	}
	gotB := make([]byte, readerRefreshSize)
	n, eno := b.Read(meta.Background(), 0, gotB)
	if eno != 0 || n != readerRefreshSize {
		t.Fatalf("shared file read: n=%d err=%s", n, eno)
	}
	if !bytes.Equal(gotB, oldData) {
		t.Fatalf("shared file expected old 'a', got first byte %q; old object GETs=%d", gotB[0], gate.oldGets.Load())
	}
	if gate.oldGets.Load() != 1 {
		t.Fatalf("expected shared file to use cached old slice, GETs=%d", gate.oldGets.Load())
	}
}

type readerTestMeta struct {
	meta.Meta
	read func() ([]meta.Slice, syscall.Errno)
}

func (m *readerTestMeta) Read(_ meta.Context, _ meta.Ino, _ uint32, slices *[]meta.Slice) syscall.Errno {
	var err syscall.Errno
	*slices, err = m.read()
	return err
}

func (m *readerTestMeta) InvalidateChunkCache(meta.Context, meta.Ino, uint32) syscall.Errno {
	return 0
}

type readerTestStore struct {
	chunk.ChunkStore
	read func(*chunk.Page, int) (int, error)
}

func (s *readerTestStore) NewReader(uint64, int) chunk.Reader { return s }

func (s *readerTestStore) NewReaderWithKey(uint64, int, []byte) chunk.Reader { return s }

func (s *readerTestStore) ReadAt(_ context.Context, p *chunk.Page, off int) (int, error) {
	return s.read(p, off)
}

type readerTestGate struct {
	entered chan struct{}
	resume  chan struct{}
	once    sync.Once
}

func newReaderTestGate(t *testing.T) *readerTestGate {
	g := &readerTestGate{entered: make(chan struct{}), resume: make(chan struct{})}
	t.Cleanup(g.open)
	return g
}

func (g *readerTestGate) block() {
	close(g.entered)
	<-g.resume
}

func (g *readerTestGate) open() { g.once.Do(func() { close(g.resume) }) }

func awaitReaderTest(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for reader")
	}
}

const readerTestSize = 4096

func readerTestSlices() []meta.Slice {
	return []meta.Slice{{Id: 1, Size: readerTestSize, Len: readerTestSize}}
}

func newReaderTestFile(t *testing.T, m *readerTestMeta, store chunk.ChunkStore, length uint64) (*fileReader, func()) {
	t.Helper()
	r := &dataReader{m: m, store: store, files: make(map[Ino]*fileReader),
		blockSize: readerTestSize, bufferSize: 64 << 20, maxRequests: 1, maxRetries: 3}
	f := r.Open(10, length, nil).(*fileReader)
	var once sync.Once
	closeFile := func() { once.Do(func() { f.Close(meta.Background()) }) }
	t.Cleanup(closeFile)
	return f, closeFile
}

func startReaderTestSlice(f *fileReader, off uint64) *sliceReader {
	f.Lock()
	defer f.Unlock()
	return f.newSlice(&frange{off, readerTestSize})
}

func awaitReaderTestSlice(t *testing.T, f *fileReader, s *sliceReader) {
	t.Helper()
	f.Lock()
	defer f.Unlock()
	for s.state != READY {
		require.Zero(t, f.err)
		if s.cond.WaitWithTimeout(5*time.Second) && s.state != READY {
			t.Fatalf("reader did not become ready: %s", s.state)
		}
	}
}

func TestReaderRetryIgnoresTimedOutWrite(t *testing.T) {
	late := newReaderTestGate(t)
	lateDone := make(chan struct{})
	var calls atomic.Int32
	m := &readerTestMeta{read: func() ([]meta.Slice, syscall.Errno) { return readerTestSlices(), 0 }}
	store := &readerTestStore{read: func(p *chunk.Page, _ int) (int, error) {
		if calls.Add(1) == 1 {
			p.Acquire() // the timed-out GET keeps writing after load returns
			go func() {
				defer close(lateDone)
				late.block()
				copy(p.Data, bytes.Repeat([]byte{'c'}, len(p.Data)))
				p.Release()
			}()
			return 0, utils.ErrFuncTimeout
		}
		copy(p.Data, bytes.Repeat([]byte{'b'}, len(p.Data)))
		return len(p.Data), nil
	}}
	before := readBufferUsed.Load()
	f, closeFile := newReaderTestFile(t, m, store, readerTestSize)
	s := startReaderTestSlice(f, 0)
	awaitReaderTestSlice(t, f, s)
	late.open()
	awaitReaderTest(t, lateDone)
	f.Lock()
	data := bytes.Clone(s.page.Data)
	f.Unlock()
	require.Equal(t, bytes.Repeat([]byte{'b'}, readerTestSize), data)
	require.Equal(t, before+readerTestSize, readBufferUsed.Load())
	closeFile()
	require.Equal(t, before, readBufferUsed.Load())
}

// Readers arriving while a READY slice refreshes its metadata must not see the old data.
func TestReaderReadyInvalidationWaitsForRefresh(t *testing.T) {
	refresh := newReaderTestGate(t)
	var metaCalls, dataCalls atomic.Int32
	m := &readerTestMeta{read: func() ([]meta.Slice, syscall.Errno) {
		if metaCalls.Add(1) == 2 {
			refresh.block()
		}
		return readerTestSlices(), 0
	}}
	store := &readerTestStore{read: func(p *chunk.Page, _ int) (int, error) {
		value := byte('a')
		if dataCalls.Add(1) > 1 {
			value = 'b'
		}
		copy(p.Data, bytes.Repeat([]byte{value}, len(p.Data)))
		return len(p.Data), nil
	}}
	f, _ := newReaderTestFile(t, m, store, readerTestSize)
	s := startReaderTestSlice(f, 0)
	awaitReaderTestSlice(t, f, s)
	f.Lock()
	s.refs++
	s.invalidate()
	f.Unlock()
	t.Cleanup(func() { f.Lock(); s.refs--; f.Unlock() })
	awaitReaderTest(t, refresh.entered)
	buf := make([]byte, readerTestSize)
	done := make(chan struct{})
	var n int
	var err syscall.Errno
	go func() {
		f.Lock()
		n, err = f.waitForIO(meta.Background(), []*req{{frange{0, readerTestSize}, s}}, buf)
		f.Unlock()
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("waitForIO returned before the refresh completed")
	case <-time.After(100 * time.Millisecond):
	}
	refresh.open()
	awaitReaderTest(t, done)
	require.Zero(t, err)
	require.Equal(t, readerTestSize, n)
	require.Equal(t, bytes.Repeat([]byte{'b'}, readerTestSize), buf)
}

// A ready slice refreshed while waitForIO waits for a later slice must be waited for again.
func TestReaderWaitForIORechecksRefreshedSlice(t *testing.T) {
	refresh, second := newReaderTestGate(t), newReaderTestGate(t)
	var firstCalls atomic.Int32
	m := &readerTestMeta{read: func() ([]meta.Slice, syscall.Errno) {
		return []meta.Slice{{Id: 1, Size: 2 * readerTestSize, Len: 2 * readerTestSize}}, 0
	}}
	store := &readerTestStore{read: func(p *chunk.Page, off int) (int, error) {
		value := byte('c')
		if off < readerTestSize {
			value = 'a'
			if firstCalls.Add(1) > 1 {
				refresh.block()
				value = 'b'
			}
		} else {
			second.block()
		}
		copy(p.Data, bytes.Repeat([]byte{value}, len(p.Data)))
		return len(p.Data), nil
	}}
	f, _ := newReaderTestFile(t, m, store, 2*readerTestSize)
	s1 := startReaderTestSlice(f, 0)
	awaitReaderTestSlice(t, f, s1)
	s2 := startReaderTestSlice(f, readerTestSize)
	awaitReaderTest(t, second.entered)
	f.Lock()
	s1.refs++
	s2.refs++
	f.Unlock()
	t.Cleanup(func() { f.Lock(); s1.refs--; s2.refs--; f.Unlock() })

	buf := make([]byte, 2*readerTestSize)
	started, done := make(chan struct{}), make(chan struct{})
	var n int
	var err syscall.Errno
	go func() {
		f.Lock()
		close(started)
		n, err = f.waitForIO(meta.Background(), []*req{{frange{0, readerTestSize}, s1}, {frange{0, readerTestSize}, s2}}, buf)
		f.Unlock()
		close(done)
	}()
	awaitReaderTest(t, started)
	f.Lock() // acquired only after waitForIO passes s1 and waits for s2
	s1.invalidate()
	f.Unlock()
	awaitReaderTest(t, refresh.entered)
	second.open()
	select {
	case <-done:
		t.Fatal("waitForIO returned before the refreshed slice was ready")
	case <-time.After(100 * time.Millisecond):
	}
	refresh.open()
	awaitReaderTest(t, done)
	require.Zero(t, err)
	require.Equal(t, 2*readerTestSize, n)
	require.Equal(t, append(bytes.Repeat([]byte{'b'}, readerTestSize), bytes.Repeat([]byte{'c'}, readerTestSize)...), buf)
}

// A proven missing object must finish the read after exactly one store call,
// keeping the typed cause for ReadCause().
func TestReaderMissingObjectFailsWithoutRetries(t *testing.T) {
	var calls atomic.Int32
	m := &readerTestMeta{read: func() ([]meta.Slice, syscall.Errno) { return readerTestSlices(), 0 }}
	store := &readerTestStore{read: func(p *chunk.Page, _ int) (int, error) {
		calls.Add(1)
		return 0, &object.NotFoundError{Key: "chunks/0/0/1_0_4096", Status: 404, Err: errors.New("NoSuchKey")}
	}}
	f, _ := newReaderTestFile(t, m, store, readerTestSize)
	buf := make([]byte, readerTestSize)
	done := make(chan struct{})
	var n int
	var err syscall.Errno
	go func() {
		n, err = f.Read(meta.Background(), 0, buf)
		close(done)
	}()
	awaitReaderTest(t, done)
	require.Equal(t, syscall.EIO, err)
	require.Zero(t, n)
	cause := f.ReadCause()
	require.True(t, errors.Is(cause, utils.ErrObjectNotFound), "ReadCause() = %v, want a typed not-found cause", cause)
	require.Equal(t, int32(1), calls.Load(), "typed not-found must do exactly one ReadAt")
}

// Errors without the not-found type still go through the full retry ladder.
func TestReaderTransientErrorStillRetries(t *testing.T) {
	var calls atomic.Int32
	m := &readerTestMeta{read: func() ([]meta.Slice, syscall.Errno) { return readerTestSlices(), 0 }}
	store := &readerTestStore{read: func(p *chunk.Page, _ int) (int, error) {
		calls.Add(1)
		return 0, errors.New("storage unavailable")
	}}
	f, _ := newReaderTestFile(t, m, store, readerTestSize)
	buf := make([]byte, readerTestSize)
	done := make(chan struct{})
	var n int
	var err syscall.Errno
	go func() {
		n, err = f.Read(meta.Background(), 0, buf)
		close(done)
	}()
	awaitReaderTest(t, done)
	require.Equal(t, syscall.EIO, err)
	require.Zero(t, n)
	require.Equal(t, int32(4), calls.Load(), "maxRetries+1 attempts expected")
	require.Nil(t, f.ReadCause(), "untyped error must not set a cause")
}

// readerSiblingStore: the first ReadAt call answers with a proven missing
// object, the second blocks until its context is cancelled.
type readerSiblingStore struct {
	chunk.ChunkStore
	calls    atomic.Int32
	sibling  chan struct{} // closed when the blocking ReadAt started
	mu       sync.Mutex
	ctxErr   error
	returned chan struct{}
}

func (s *readerSiblingStore) NewReader(uint64, int) chunk.Reader { return s }

func (s *readerSiblingStore) NewReaderWithKey(uint64, int, []byte) chunk.Reader { return s }

func (s *readerSiblingStore) ReadAt(ctx context.Context, _ *chunk.Page, _ int) (int, error) {
	if s.calls.Add(1) == 1 {
		return 0, &object.NotFoundError{Key: "chunks/0/0/1_0_4096", Status: 404, Err: errors.New("NoSuchKey")}
	}
	close(s.sibling)
	select {
	case <-ctx.Done():
		s.mu.Lock()
		s.ctxErr = ctx.Err()
		s.mu.Unlock()
		close(s.returned)
		return 0, ctx.Err()
	case <-time.After(5 * time.Second):
		return 0, errors.New("sibling was not aborted")
	}
}

// A typed not-found error from one slice must abort the sibling slice waiting
// for data of the same block: the read finishes with EIO and the typed cause
// while the sibling is released by cancellation, not by data.
func TestReaderMissingObjectAbortsSiblingSlices(t *testing.T) {
	m := &readerTestMeta{read: func() ([]meta.Slice, syscall.Errno) {
		return []meta.Slice{
			{Id: 1, Size: readerTestSize / 2, Len: readerTestSize / 2},
			{Id: 2, Size: readerTestSize / 2, Len: readerTestSize / 2},
		}, 0
	}}
	store := &readerSiblingStore{
		sibling:  make(chan struct{}),
		returned: make(chan struct{}),
	}
	f, _ := newReaderTestFile(t, m, store, readerTestSize)
	buf := make([]byte, readerTestSize)
	done := make(chan struct{})
	var n int
	var err syscall.Errno
	go func() {
		n, err = f.Read(meta.Background(), 0, buf)
		close(done)
	}()
	select {
	case <-store.sibling:
	case <-time.After(5 * time.Second):
		t.Fatal("sibling ReadAt did not start")
	}
	awaitReaderTest(t, done)
	require.Equal(t, syscall.EIO, err)
	require.Zero(t, n)
	cause := f.ReadCause()
	require.True(t, errors.Is(cause, utils.ErrObjectNotFound), "ReadCause() = %v, want a typed not-found cause", cause)
	// the sibling was released by the abort of the proven missing object
	select {
	case <-store.returned:
	case <-time.After(time.Second):
		t.Fatal("sibling ReadAt did not return after the read finished")
	}
	store.mu.Lock()
	serr := store.ctxErr
	store.mu.Unlock()
	if !errors.Is(serr, context.Canceled) {
		t.Fatalf("sibling context error = %v, want context.Canceled", serr)
	}
}
