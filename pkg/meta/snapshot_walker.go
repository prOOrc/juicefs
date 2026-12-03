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

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
)

// walkEntry is one streamed tree node in facility-level form: the path is
// relative to the JuiceFS root without a trailing slash (is_dir carries the
// kind), size in bytes, mtime rounded down to Unix microseconds.
type walkEntry struct {
	path       string
	isDir      bool
	size       int64
	mtimeMicro int64
}

// walkDirJob is one directory pending a Readdir in the traversal queue.
type walkDirJob struct {
	ino  Ino
	path string
}

// snapshotWalker performs the concurrent metadata traversal of one walk
// (task 4F.3): worker goroutines Readdir directories from a shared queue and
// push entries into the caller's channel. The channel is the throttle — a
// slow consumer bounds the meta load; the directory queue is unbounded so a
// worker can always enqueue children and never blocks the pool (a bounded
// queue risks the classic concurrent-BFS deadlock where every worker blocks
// on a full queue nobody drains). Modelled after redisMeta.dumpDir without
// its cond-var batching.
type snapshotWalker struct {
	m           snapshotMeta
	concurrency int
}

// dirQueue is an unbounded FIFO of directories to readdir; pop blocks until
// an item is available or the queue is closed.
type dirQueue struct {
	mu       sync.Mutex
	notEmpty *sync.Cond
	items    []walkDirJob
	closed   bool
}

func newDirQueue() *dirQueue {
	q := &dirQueue{}
	q.notEmpty = sync.NewCond(&q.mu)
	return q
}

func (q *dirQueue) push(j walkDirJob) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	q.items = append(q.items, j)
	q.notEmpty.Signal()
}

// pop returns the next directory; ok is false only after close with the
// backlog drained.
func (q *dirQueue) pop() (walkDirJob, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.items) == 0 && !q.closed {
		q.notEmpty.Wait()
	}
	if len(q.items) == 0 {
		return walkDirJob{}, false
	}
	j := q.items[0]
	q.items[0] = walkDirJob{}
	q.items = q.items[1:]
	return j, true
}

// close wakes every waiting pop; pushes after close are dropped, so close is
// safe to call from both the drain watcher and the completion path.
func (q *dirQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	q.notEmpty.Broadcast()
}

// walk runs the traversal of the resolved roots and pushes every visited
// entry into entries; it returns when the tree is done or ctx is cancelled,
// closing entries. The returned error is the first meta failure (nil when
// the walk ended because of the context alone — the caller classifies
// client cancellation and shutdown itself).
func (w *snapshotWalker) walk(ctx context.Context, roots []snapshotWalkRoot, entries chan<- walkEntry) error {
	mctx := WrapWithCancelSkipPermCheck(ctx, 0, 0, []uint32{0})
	queue := newDirQueue()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var errMu sync.Mutex
	var firstErr error
	fail := func(err error) {
		errMu.Lock()
		if firstErr == nil && ctx.Err() == nil {
			firstErr = err
		}
		errMu.Unlock()
		cancel()
	}

	// pending counts directories queued but not finished; when it hits zero
	// the whole tree was visited and the queue can retire its waiters.
	var pending int64
	finishOne := func() {
		if atomic.AddInt64(&pending, -1) == 0 {
			queue.close()
		}
	}

	var wg sync.WaitGroup
	for i := 0; i < w.concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				job, ok := queue.pop()
				if !ok {
					return
				}
				if ctx.Err() != nil {
					finishOne()
					continue
				}
				if !w.walkDir(ctx, mctx, job, queue, &pending, entries, fail) {
					finishOne()
					continue
				}
				finishOne()
			}
		}()
	}

	// Cancellation retires the queue even when pending never reaches zero
	// (workers bailed out mid-directory): blocked pops must not leak. The
	// watcher lives until the caller cancels the context (the deferred
	// cancel in the caller, or the caller's own cancellation).
	go func() {
		<-ctx.Done()
		queue.close()
	}()

	for _, r := range roots {
		atomic.AddInt64(&pending, 1)
		queue.push(walkDirJob{ino: r.ino, path: r.path})
	}

	wg.Wait()
	queue.close()
	errMu.Lock()
	defer errMu.Unlock()
	return firstErr
}

// walkDir readdirs one directory, enqueues its subdirectories and streams
// its entries; it reports whether the job completed (false on cancellation).
func (w *snapshotWalker) walkDir(ctx context.Context, mctx Context, job walkDirJob, queue *dirQueue, pending *int64, entries chan<- walkEntry, fail func(error)) bool {
	var children []*Entry
	if errno := w.m.Readdir(mctx, job.ino, 1, &children); errno != 0 {
		if ctx.Err() == nil {
			fail(fmt.Errorf("readdir %q: %s", job.path, errno))
		}
		return false
	}
	for _, e := range children {
		name := string(e.Name)
		if name == "." || name == ".." {
			continue
		}
		if e.Attr == nil {
			fail(fmt.Errorf("readdir %q: entry %q has no attributes", job.path, name))
			return false
		}
		childPath := name
		if job.path != "" {
			childPath = job.path + "/" + name
		}
		isDir := e.Attr.Typ == TypeDirectory
		if isDir {
			atomic.AddInt64(pending, 1)
			queue.push(walkDirJob{ino: e.Inode, path: childPath})
		}
		select {
		case entries <- walkEntry{
			path:       childPath,
			isDir:      isDir,
			size:       int64(e.Attr.Length),
			mtimeMicro: mtimeUnixMicro(e.Attr),
		}:
		case <-ctx.Done():
			return false
		}
	}
	return true
}

// mtimeUnixMicro converts the metadata mtime to Unix microseconds rounded
// down; the contract of the wire field says 0 means unknown.
func mtimeUnixMicro(a *Attr) int64 {
	if a == nil {
		return 0
	}
	return a.Mtime*1_000_000 + int64(a.Mtimensec)/1_000
}
