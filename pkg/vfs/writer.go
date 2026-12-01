/*
 * JuiceFS, Copyright 2020 Juicedata, Inc.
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
	crand "crypto/rand"
	"math/rand"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/juicedata/juicefs/pkg/chunk"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/utils"
)

const (
	flushDuration = time.Second * 5

	// maxFekRetries bounds the re-resolve-and-retry loop of commitThread after
	// the engine fenced a commit wrapped under a stale FEK version (design
	// Addendum A1).
	maxFekRetries = 2
)

var (
	flushStackMu       sync.Mutex
	lastFlushStackDump time.Time
)

func dumpFlushTimeoutStacks() {
	// Diagnostics must not queue more writers behind an in-flight dump.
	if !flushStackMu.TryLock() {
		return
	}
	defer flushStackMu.Unlock()
	if time.Since(lastFlushStackDump) < time.Minute {
		return
	}
	lastFlushStackDump = time.Now()
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	logger.Warnf("All goroutines (%d):\n%s", runtime.NumGoroutine(), buf[:n])
}

type FileWriter interface {
	Write(ctx meta.Context, offset uint64, data []byte) syscall.Errno
	Flush(ctx meta.Context) syscall.Errno
	Close(ctx meta.Context) syscall.Errno
	GetLength() uint64
	Truncate(length uint64)
}

type DataWriter interface {
	// Open returns a FileWriter for the file; attr carries the transient FEK
	// for encrypted files (nil or non-encrypted → plaintext).
	Open(inode Ino, fleng uint64, tierID uint8, attr *meta.Attr) FileWriter
	Flush(ctx meta.Context, inode Ino) syscall.Errno
	GetLength(inode Ino) uint64
	Truncate(inode Ino, length uint64)
	UpdateMtime(inode Ino, mtime time.Time)
	FlushAll() error
}

type sliceWriter struct {
	id      uint64
	chunk   *chunkWriter
	off     uint32
	length  uint32
	soff    uint32
	slen    uint32
	writer  chunk.Writer
	cek     []byte // per-slice CEK for encrypted files; nil → legacy plaintext
	freezed bool
	done    bool
	err     syscall.Errno
	notify  *utils.Cond
	started time.Time
	lastMod time.Time

	growing   bool
	committed bool
	dep       *sliceWriter
}

const (
	// sliceRetryBaseDelay is the initial sleep between NewSlice retries in
	// prepareID; it doubles after every failed attempt.
	sliceRetryBaseDelay = 100 * time.Millisecond
	// sliceRetryMaxDelay caps the exponential backoff of NewSlice retries.
	sliceRetryMaxDelay = 2 * time.Second
	// sliceRetryJitter is the ±fraction of randomness applied to each retry
	// delay so concurrent writers do not retry in lockstep.
	sliceRetryJitter = 0.2
)

// slicePrepareIDBudget bounds how long prepareID keeps retrying NewSlice after
// EIO (design fix-redis-pool-clinch D2): a meta unavailable for longer than
// this must surface EIO to flush instead of pinning the goroutine forever.
// A package var so tests can shrink it; not part of the public API.
var slicePrepareIDBudget = 120 * time.Second

// retryDelay returns d with ±sliceRetryJitter of jitter.
func retryDelay(d time.Duration) time.Duration {
	factor := 1 - sliceRetryJitter + 2*sliceRetryJitter*rand.Float64() // [1-j, 1+j)
	return time.Duration(float64(d) * factor)
}

func (s *sliceWriter) prepareID(ctx meta.Context, retry bool) {
	f := s.chunk.file
	f.Lock()
	deadline := time.Now().Add(slicePrepareIDBudget)
	delay := sliceRetryBaseDelay
	for s.id == 0 {
		var id uint64
		f.Unlock()
		st := f.w.m.NewSlice(ctx, &id)
		f.Lock()
		if st != 0 && st != syscall.EIO {
			s.err = st
			break
		}
		if !retry || st == 0 {
			if s.id == 0 {
				s.id = id
			}
			break
		}
		if time.Now().After(deadline) {
			// Budget exhausted (design fix-redis-pool-clinch D2): a meta
			// unavailable this long must fail the flush with EIO instead of
			// spinning this goroutine forever.
			s.err = syscall.EIO
			break
		}
		f.Unlock()
		logger.Debugf("meta is not available: %s", st)
		time.Sleep(retryDelay(delay))
		delay *= 2
		if delay > sliceRetryMaxDelay {
			delay = sliceRetryMaxDelay
		}
		f.Lock()
	}
	if s.writer != nil && s.writer.ID() == 0 {
		s.writer.SetID(s.id)
	}
	f.Unlock()
}

func (s *sliceWriter) markDone() {
	f := s.chunk.file
	f.Lock()
	s.done = true
	s.notify.Signal()
	f.Unlock()
}

// freezed, no more data
func (s *sliceWriter) flushData() {
	defer s.markDone()
	if s.slen == 0 {
		return
	}
	s.prepareID(meta.Background(), true)
	if s.err != 0 {
		logger.Infof("flush inode: %v chunk: %d err: %s", s.chunk.file.inode, s.id, s.err)
		s.writer.Abort()
		return
	}
	s.length = s.slen
	if err := s.writer.Finish(int(s.length)); err != nil {
		logger.Errorf("upload inode: %v chunk: %v (length: %v) fail: %s", s.chunk.file.inode, s.id, s.length, err)

		s.writer.Abort()
		s.err = syscall.EIO
	}
}

// protected by s.chunk.file
func (s *sliceWriter) write(ctx meta.Context, off uint32, data []uint8) syscall.Errno {
	f := s.chunk.file
	_, err := s.writer.WriteAt(data, int64(off))
	if err != nil {
		logger.Warnf("write inode: %v chunk: %d off: %d %s", s.chunk.file.inode, s.id, off, err)
		return syscall.EIO
	}
	if off+uint32(len(data)) > s.slen {
		s.slen = off + uint32(len(data))
	}
	s.lastMod = time.Now()
	if s.slen == meta.ChunkSize {
		s.freezed = true
		go s.flushData()
	} else if int(s.slen) >= f.w.blockSize {
		if s.id > 0 {
			err := s.writer.FlushTo(int(s.slen))
			if err != nil {
				logger.Warnf("write inode: %v chunk: %d off: %d %s", s.chunk.file.inode, s.id, off, err)
				return syscall.EIO
			}
		}
	}
	return 0
}

type chunkWriter struct {
	indx   uint32
	file   *fileWriter
	slices []*sliceWriter
}

// protected by file
func (c *chunkWriter) findWritableSlice(pos uint32, size uint32) *sliceWriter {
	blockSize := uint32(c.file.w.blockSize)
	for i := range c.slices {
		s := c.slices[len(c.slices)-1-i]
		if !s.freezed {
			flushoff := s.slen / blockSize * blockSize
			if pos >= s.off+flushoff && pos <= s.off+s.slen {
				return s
			} else if i > 3 {
				s.freezed = true
				go s.flushData()
			}
		}
		if pos < s.off+s.slen && s.off < pos+size {
			// overlaped
			// TODO: write into multiple slices
			return nil
		}
	}
	return nil
}

func (c *chunkWriter) commitThread() {
	f := c.file
	defer f.w.free(f)
	f.Lock()

	// the slices should be committed in the order that are created
	for len(c.slices) > 0 {
		s := c.slices[0]
		for !s.done {
			if s.notify.WaitWithTimeout(time.Millisecond*100) && !s.freezed && time.Since(s.started) > flushDuration*2 {
				s.freezed = true
				go s.flushData()
			}
		}
		for s.dep != nil && !s.dep.committed {
			f.commitcond.WaitWithTimeout(time.Millisecond * 100)
		}
		err := s.err
		// Snapshot the FEK under lock: wipeKeys may zero it concurrently, and
		// wrapping a CEK under a wiped key would commit undecryptable metadata.
		var fekCopy []byte
		if len(f.fek) > 0 {
			fekCopy = append([]byte(nil), f.fek...)
		}
		stale := f.stale
		f.Unlock()

		if err == 0 {
			var ss = meta.Slice{Id: s.id, Size: s.length, Off: s.soff, Len: s.slen}
			if len(s.cek) > 0 {
				if stale {
					err = syscall.EIO // keys wiped (NFR-SEC-3): fail closed
				} else if wrapped, werr := chunk.WrapCEK(fekCopy, s.cek, f.driveFileID, s.id, f.fekVer); werr != nil {
					logger.Errorf("wrap CEK for inode:%d slice:%d: %s", f.inode, s.id, werr)
					err = syscall.EIO
				} else {
					ss.WrappedCEK = wrapped
					ss.FekVersion = f.fekVer
				}
			} else if f.encrypted {
				// Fail closed (decision B4): an encrypted-flagged file must never
				// commit a plaintext (unwrapped) slice — the legacy silent
				// passthrough becomes an explicit error.
				logger.Errorf("commit inode:%d chunk:%d rejected: encrypted file without a wrapped CEK", f.inode, c.indx)
				err = syscall.EIO
			}
			utils.MemClear(fekCopy)
			if err == 0 {
				err = f.w.m.Write(meta.Background(), f.inode, c.indx, s.off, ss, s.lastMod)
				f.w.reader.Invalidate(f.inode, uint64(c.indx)*meta.ChunkSize+uint64(s.off), uint64(ss.Len))
			}
			// FEK rotation fencing (design Addendum A1): the engine rejected the
			// commit because the record was wrapped under a stale FEK version.
			// Re-resolve the FEK and re-wrap, bounded; after exhausting retries
			// fall through to the error handling below (EAGAIN becomes EIO unless
			// the hub is offline, where the existing deferral keeps the journal).
			for retry := 0; err == syscall.EAGAIN && len(s.cek) > 0 && retry < maxFekRetries; retry++ {
				if st := f.refreshFEK(); st != 0 {
					err = st
					break
				}
				f.Lock()
				// Snapshot the FEK under lock: wipeKeys may zero it concurrently.
				fekCopy = nil
				if len(f.fek) > 0 {
					fekCopy = append([]byte(nil), f.fek...)
				}
				stale = f.stale
				fekVer := f.fekVer
				driveFileID := f.driveFileID
				f.Unlock()
				if stale {
					// Keys wiped (NFR-SEC-3): fail closed; clear the key copy
					// so no plaintext material outlives the check.
					utils.MemClear(fekCopy)
					err = syscall.EIO
					break
				}
				var wrapped []byte
				var werr error
				wrapped, werr = chunk.WrapCEK(fekCopy, s.cek, driveFileID, s.id, fekVer)
				utils.MemClear(fekCopy)
				if werr != nil {
					logger.Errorf("wrap CEK for inode:%d slice:%d: %s", f.inode, s.id, werr)
					err = syscall.EIO
					break
				}
				ss.WrappedCEK = wrapped
				ss.FekVersion = fekVer
				err = f.w.m.Write(meta.Background(), f.inode, c.indx, s.off, ss, s.lastMod)
				f.w.reader.Invalidate(f.inode, uint64(c.indx)*meta.ChunkSize+uint64(s.off), uint64(ss.Len))
			}
		}

		f.Lock()
		if err != 0 {
			if err == syscall.ENOENT || err == syscall.ENOSPC || err == syscall.EDQUOT {
				go func(id uint64, length int) {
					_ = f.w.store.Remove(id, length)
				}(s.id, int(s.length))
			} else if f.w.hubOffline() {
				// Hub unreachable: the data is durable in RAM and in the write
				// journal; do not fail the user's write (NFR-OFF-1). It will be
				// committed when the hub recovers or re-applied on reconnect.
				logger.Warnf("write inode:%d indx:%d deferred (hub offline): %s", f.inode, c.indx, err)
				err = 0
			} else {
				logger.Warnf("write inode:%d error: %s", f.inode, err)
				err = syscall.EIO
			}
			if err != 0 {
				f.err = err
				logger.Errorf("write inode:%d indx:%d %s", f.inode, c.indx, err)
			}
		}
		s.committed = true
		if s.growing {
			f.commitcond.Broadcast()
		}
		c.slices = c.slices[1:]
	}
	f.freeChunk(c)
	f.Unlock()
}

type fileWriter struct {
	sync.Mutex
	w *dataWriter

	inode        Ino
	length       uint64
	tierID       uint8
	err          syscall.Errno
	flushwaiting uint16
	writewaiting uint16
	refs         uint16
	chunks       map[uint32]*chunkWriter

	// encryption: transient FEK from attr at open time
	fek         []byte
	fekVer      uint32
	driveFileID string
	// encrypted is the attr.Encrypted flag at open time (immutable): writes
	// without a usable FEK fail closed instead of storing plaintext (decision B4).
	encrypted bool
	stale     bool // keys wiped (NFR-SEC-3): in-flight commits fail closed with EIO

	flushcond  *utils.Cond // wait for chunks==nil (flush)
	writecond  *utils.Cond // wait for flushwaiting==0 (write)
	commitcond *utils.Cond // wait for committed==true of dependency slice (commit)
}

// wipeKeys zeroes the FEK and marks the writer stale so in-flight commits fail
// closed instead of wrapping CEKs under a wiped key (NFR-SEC-3).
func (f *fileWriter) wipeKeys() {
	f.Lock()
	defer f.Unlock()
	if f.fek != nil {
		utils.MemClear(f.fek)
		f.fek = nil
	}
	f.stale = true
}

// refreshFEK re-resolves the file's FEK from the metadata engine (design
// Addendum A1): called after the engine fenced a commit wrapped under a stale
// FEK version. On success it replaces f.fek with a fresh copy and updates
// f.fekVer (and f.driveFileID when the engine reports one) under the lock; the
// old key is wiped so no in-flight wrap keeps using it.
func (f *fileWriter) refreshFEK() syscall.Errno {
	resolver, ok := f.w.m.(interface {
		ResolveFileKey(meta.Context, meta.Ino) ([]byte, string, uint32, error)
	})
	if !ok {
		return syscall.EOPNOTSUPP
	}
	fek, driveFileID, ver, err := resolver.ResolveFileKey(meta.Background(), f.inode)
	if err != nil {
		logger.Warnf("re-resolve FEK for inode:%d: %s", f.inode, err)
		if eno, ok := err.(syscall.Errno); ok {
			return eno
		}
		return syscall.EIO
	}
	f.Lock()
	defer f.Unlock()
	if f.stale {
		// Keys were wiped (revocation/logout) while the resolve was in flight:
		// do not resurrect key material in memory (NFR-SEC-3) — fail closed.
		utils.MemClear(fek)
		return syscall.EIO
	}
	if f.fek != nil {
		utils.MemClear(f.fek)
	}
	f.fek = append([]byte(nil), fek...) // fresh copy: the resolver's buffer must not be aliased
	if driveFileID != "" {
		f.driveFileID = driveFileID
	}
	f.fekVer = ver
	return 0
}

// protected by file
func (f *fileWriter) findChunk(i uint32) *chunkWriter {
	c := f.chunks[i]
	if c == nil {
		c = &chunkWriter{indx: i, file: f}
		f.chunks[i] = c
	}
	return c
}

// protected by file
func (f *fileWriter) freeChunk(c *chunkWriter) {
	delete(f.chunks, c.indx)
	if len(f.chunks) == 0 && f.flushwaiting > 0 {
		f.flushcond.Broadcast()
	}
}

// protected by file
func (f *fileWriter) writeChunk(ctx meta.Context, indx uint32, off uint32, data []byte) syscall.Errno {
	if f.encrypted && len(f.fek) == 0 {
		// Fail closed (decision B4): an encrypted-flagged file without a
		// usable FEK must not silently produce plaintext blocks. Legacy
		// files (Encrypted=false) are unaffected. Checked before any writer
		// state is created, so a refused write leaves nothing behind.
		logger.Errorf("write inode:%d chunk:%d refused: encrypted file without a FEK", f.inode, indx)
		return syscall.EIO
	}
	c := f.findChunk(indx)
	s := c.findWritableSlice(off, uint32(len(data)))
	if s == nil {
		var key []byte
		if len(f.fek) > 0 {
			key = make([]byte, 32)
			if _, err := crand.Read(key); err != nil {
				logger.Errorf("generate CEK for inode %d: %s", f.inode, err)
				return syscall.EIO
			}
		}
		s = &sliceWriter{
			chunk:   c,
			off:     off,
			writer:  f.w.store.NewWriterWithKey(0, f.tierID, key),
			cek:     key,
			notify:  utils.NewCond(&f.Mutex),
			started: time.Now(),
		}
		go s.prepareID(meta.Background(), false)
		c.slices = append(c.slices, s)
		if len(c.slices) == 1 {
			f.w.Lock()
			f.refs++
			f.w.Unlock()
			go c.commitThread()
			if uint64(indx)*meta.ChunkSize >= f.length {
				// first slice of a new chunk, try to find the last slice of the last chunk as dependency
				var lastChunk *chunkWriter
				for i, c := range f.chunks {
					if i < indx && (lastChunk == nil || i > lastChunk.indx) {
						lastChunk = c
					}
				}
				if lastChunk != nil {
					var lastSlice *sliceWriter
					for _, s := range lastChunk.slices {
						if s.growing {
							lastSlice = s
						}
					}
					s.dep = lastSlice
				}
			}
		}
	}
	if !s.growing && uint64(indx)*meta.ChunkSize+uint64(off)+uint64(len(data)) > f.length {
		s.growing = true
	}
	return s.write(ctx, off-s.off, data)
}

func (f *fileWriter) totalSlices() int {
	var cnt int
	f.Lock()
	for _, c := range f.chunks {
		cnt += len(c.slices)
	}
	f.Unlock()
	return cnt
}

func (w *dataWriter) usedBufferSize() int64 {
	return utils.AllocMemory() - w.store.UsedMemory()
}

func (f *fileWriter) Write(ctx meta.Context, off uint64, data []byte) syscall.Errno {
	for f.totalSlices() >= 1000 {
		time.Sleep(time.Millisecond)
	}
	if f.w.usedBufferSize() > f.w.bufferSize {
		// slow down
		time.Sleep(time.Millisecond * 10)
		for f.w.usedBufferSize() > f.w.bufferSize*2 {
			time.Sleep(time.Millisecond * 100)
		}
	}

	s := time.Now()
	f.Lock()
	defer f.Unlock()
	size := uint64(len(data))
	f.writewaiting++
	for f.flushwaiting > 0 {
		if f.writecond.WaitWithTimeout(time.Second) && ctx.Canceled() {
			f.writewaiting--
			logger.Warnf("write %d interrupted after %d", f.inode, time.Since(s))
			return syscall.EINTR
		}
	}
	f.writewaiting--

	buf := data // user-level write for the journal (the loop reslices data)
	indx := uint32(off / meta.ChunkSize)
	pos := uint32(off % meta.ChunkSize)
	for len(data) > 0 {
		n := uint32(len(data))
		if pos+n > meta.ChunkSize {
			n = meta.ChunkSize - pos
		}
		if st := f.writeChunk(ctx, indx, pos, data[:n]); st != 0 {
			return st
		}
		data = data[n:]
		indx++
		pos = (pos + n) % meta.ChunkSize
	}
	if off+size > f.length {
		f.length = off + size
	}
	if f.err == 0 && f.w.journal != nil && f.w.hubOffline() {
		// Offline durability (NFR-OFF-1): the commit may not reach the hub,
		// so record the user-level write for replay on reconnect.
		if err := f.w.journal.Append(f.inode, int64(off), buf); err != nil {
			logger.Errorf("append inode:%d off:%d to write journal: %s", f.inode, off, err)
			return syscall.EIO
		}
	}
	return f.err
}

func (f *fileWriter) updateMtime(t time.Time) {
	f.Lock()
	defer f.Unlock()
	for _, c := range f.chunks {
		for _, s := range c.slices {
			s.lastMod = t
		}
	}
}

func (f *fileWriter) flush(ctx meta.Context, writeback bool) syscall.Errno {
	s := time.Now()
	f.Lock()
	defer f.Unlock()
	f.flushwaiting++

	var err syscall.Errno
	var wait = time.Second * time.Duration((f.w.maxRetries+2)*(f.w.maxRetries+2)/2)
	if wait < time.Minute*5 {
		wait = time.Minute * 5
	}
	var deadline = time.Now().Add(wait)
	for len(f.chunks) > 0 && err == 0 {
		for _, c := range f.chunks {
			for _, s := range c.slices {
				if !s.freezed {
					s.freezed = true
					go s.flushData()
				}
			}
		}
		if f.flushcond.WaitWithTimeout(time.Second*3) && ctx.Canceled() && time.Since(s) > f.w.conf.Chunk.PutTimeout*2 {
			logger.Warnf("flush %d interrupted after %d", f.inode, time.Since(s))
			err = syscall.EINTR
			break
		}
		if time.Now().After(deadline) {
			logger.Errorf("flush %d timeout after waited %s", f.inode, wait)
			for _, c := range f.chunks {
				for _, s := range c.slices {
					logger.Errorf("pending slice %d-%d: %+v", f.inode, c.indx, *s)
				}
			}
			dumpFlushTimeoutStacks()
			err = syscall.EIO
			break
		}
	}
	f.flushwaiting--
	if f.flushwaiting == 0 && f.writewaiting > 0 {
		f.writecond.Broadcast()
	}
	if err == 0 {
		err = f.err
	}
	return err
}

func (f *fileWriter) Flush(ctx meta.Context) syscall.Errno {
	return f.flush(ctx, false)
}

func (f *fileWriter) Close(ctx meta.Context) syscall.Errno {
	defer f.w.free(f)
	return f.Flush(ctx)
}

func (f *fileWriter) GetLength() uint64 {
	f.Lock()
	defer f.Unlock()
	return f.length
}

func (f *fileWriter) Truncate(length uint64) {
	f.Lock()
	defer f.Unlock()
	// TODO: truncate write buffer if length < f.length
	f.length = length
}

type dataWriter struct {
	sync.Mutex
	m          meta.Meta
	store      chunk.ChunkStore
	conf       *Config
	reader     DataReader
	blockSize  int
	bufferSize int64
	files      map[Ino]*fileWriter
	maxRetries uint32

	// offline write journaling (NFR-OFF-1/3); set once at construction via
	// SetWriteJournal, read lock-free afterwards
	journal  *WriteJournal
	hubState func() meta.HubState // nil → hub always online (no journaling)
}

// SetWriteJournal enables offline write journaling: user-level writes made
// while the hub is not online are appended to the journal and replayed
// through the normal write path on reconnect.
func (w *dataWriter) SetWriteJournal(j *WriteJournal, state func() meta.HubState) {
	w.Lock()
	defer w.Unlock()
	w.journal = j
	w.hubState = state
}

// hubOffline reports whether the hub is unreachable; a nil state provider
// means "always online" (non-grpc mounts).
func (w *dataWriter) hubOffline() bool {
	if w.hubState == nil {
		return false
	}
	return w.hubState() != meta.HubOnline
}

func NewDataWriter(conf *Config, m meta.Meta, store chunk.ChunkStore, reader DataReader) DataWriter {
	w := &dataWriter{
		m:          m,
		store:      store,
		reader:     reader,
		conf:       conf,
		blockSize:  conf.Chunk.BlockSize,
		bufferSize: int64(conf.Chunk.BufferSize),
		files:      make(map[Ino]*fileWriter),
		maxRetries: uint32(conf.Meta.Retries),
	}
	go w.flushAll()
	return w
}

func (w *dataWriter) flushAll() {
	for {
		w.Lock()
		now := time.Now()
		for _, f := range w.files {
			f.refs++
			w.Unlock()
			tooMany := f.totalSlices() > 800
			f.Lock()

			lastBit := uint32(rand.Int() % 2) // choose half of chunks randomly
			for i, c := range f.chunks {
				hs := len(c.slices) / 2
				for j, s := range c.slices {
					if !s.freezed && (now.Sub(s.started) > flushDuration || now.Sub(s.lastMod) > time.Second && now.Sub(s.started) > time.Second ||
						tooMany && i%2 == lastBit && j <= hs) {
						s.freezed = true
						go s.flushData()
					}
				}
			}
			f.Unlock()
			w.free(f)
			w.Lock()
		}
		w.Unlock()
		time.Sleep(time.Millisecond * 100)
	}
}

func (w *dataWriter) Open(inode Ino, len uint64, tierID uint8, attr *meta.Attr) FileWriter {
	w.Lock()
	defer w.Unlock()
	f, ok := w.files[inode]
	if !ok {
		f = &fileWriter{
			w:      w,
			inode:  inode,
			length: len,
			tierID: tierID,
			chunks: make(map[uint32]*chunkWriter),
		}
		if attr != nil && attr.Encrypted {
			f.fek = attr.Fek
			f.fekVer = attr.FekVersion
			f.driveFileID = attr.DriveFileID
			f.encrypted = true
		}
		f.flushcond = utils.NewCond(f)
		f.writecond = utils.NewCond(f)
		f.commitcond = utils.NewCond(f)
		w.files[inode] = f
	}
	f.refs++
	return f
}

func (w *dataWriter) find(inode Ino) *fileWriter {
	w.Lock()
	defer w.Unlock()
	return w.files[inode]
}

func (w *dataWriter) free(f *fileWriter) {
	w.Lock()
	defer w.Unlock()
	f.refs--
	if f.refs == 0 {
		delete(w.files, f.inode)
	}
}

func (w *dataWriter) Flush(ctx meta.Context, inode Ino) syscall.Errno {
	f := w.find(inode)
	if f != nil {
		return f.Flush(ctx)
	}
	return 0
}

func (w *dataWriter) GetLength(inode Ino) uint64 {
	f := w.find(inode)
	if f != nil {
		return f.GetLength()
	}
	return 0
}

func (w *dataWriter) Truncate(inode Ino, len uint64) {
	f := w.find(inode)
	if f != nil {
		f.Truncate(len)
	}
}

func (w *dataWriter) UpdateMtime(inode Ino, mtime time.Time) {
	f := w.find(inode)
	if f != nil {
		f.updateMtime(mtime)
	}
}

func (w *dataWriter) FlushAll() error {
	var err error
	w.Lock()
	for inode, ind := range w.files {
		ind.refs++
		w.Unlock()
		eno := ind.Flush(meta.Background())
		w.free(ind)
		if eno != 0 {
			logger.Errorf("flush %s: %s", inode, eno)
			return eno
		}
		logger.Debugf("Flush %d", inode)
		w.Lock()
	}
	w.Unlock()
	return err
}
