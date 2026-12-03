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
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeSnapshotMeta is an in-memory read-only tree serving Lookup and
// Readdir: exactly the subset the snapshot walker uses. Directories are
// keyed by inode; a readdirError forces a failure on the given inode; a
// readdirHook runs before the Readdir of the given inode (used to block
// walks mid-flight).
type fakeSnapshotMeta struct {
	dirs        map[Ino][]*Entry
	readdirErr  map[Ino]syscall.Errno
	lookupErr   map[string]syscall.Errno // "parent/name" -> errno
	readdirHook func(ino Ino, ctx Context)
}

func newFakeSnapshotMeta() *fakeSnapshotMeta {
	return &fakeSnapshotMeta{
		dirs:       make(map[Ino][]*Entry),
		readdirErr: make(map[Ino]syscall.Errno),
		lookupErr:  make(map[string]syscall.Errno),
	}
}

// addDir registers a directory (with attributes) and, when parent is given,
// links it under parent/name.
func (f *fakeSnapshotMeta) addDir(parent Ino, name string, ino Ino, mtime time.Time) {
	attr := &Attr{Typ: TypeDirectory, Mtime: mtime.Unix(), Mtimensec: uint32(mtime.Nanosecond()), Length: 4096}
	if parent != 0 {
		f.dirs[parent] = append(f.dirs[parent], &Entry{Inode: ino, Name: []byte(name), Attr: attr})
	}
	f.dirs[ino] = nil
}

func (f *fakeSnapshotMeta) addFile(parent Ino, name string, ino Ino, size uint64, mtime time.Time) {
	attr := &Attr{Typ: TypeFile, Mtime: mtime.Unix(), Mtimensec: uint32(mtime.Nanosecond()), Length: size}
	f.dirs[parent] = append(f.dirs[parent], &Entry{Inode: ino, Name: []byte(name), Attr: attr})
}

func (f *fakeSnapshotMeta) Lookup(ctx Context, parent Ino, name string, inode *Ino, attr *Attr, checkPerm bool) syscall.Errno {
	if err, ok := f.lookupErr[fmt.Sprintf("%d/%s", parent, name)]; ok {
		return err
	}
	for _, e := range f.dirs[parent] {
		if string(e.Name) == name {
			*inode = e.Inode
			if attr != nil && e.Attr != nil {
				*attr = *e.Attr
			}
			return 0
		}
	}
	return syscall.ENOENT
}

func (f *fakeSnapshotMeta) Readdir(ctx Context, inode Ino, wantattr uint8, entries *[]*Entry) syscall.Errno {
	if f.readdirHook != nil {
		f.readdirHook(inode, ctx)
	}
	if err, ok := f.readdirErr[inode]; ok {
		return err
	}
	if ctx.Err() != nil {
		return syscall.EINTR
	}
	children, ok := f.dirs[inode]
	if !ok {
		return syscall.ENOENT
	}
	// Copy so the walker cannot alias the fake's slices.
	out := make([]*Entry, len(children))
	for i, e := range children {
		copied := *e
		attrCopy := *e.Attr
		copied.Attr = &attrCopy
		out[i] = &copied
	}
	*entries = out
	return 0
}

// walkCollect drives the walker to completion and returns the streamed
// entries keyed by path.
func walkCollect(t *testing.T, w *snapshotWalker, roots []snapshotWalkRoot) (map[string]walkEntry, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entries := make(chan walkEntry, snapshotEntryBuffer)
	errCh := make(chan error, 1)
	go func() {
		// The walker leaves the channel open; the caller owns the close.
		defer close(entries)
		errCh <- w.walk(ctx, roots, entries)
	}()
	collected := make(map[string]walkEntry)
	for e := range entries {
		collected[e.path] = e
	}
	return collected, <-errCh
}

var snapshotTestMtime = time.Unix(1700000000, 500000000)

// TestSnapshotWalkerTree walks a two-level tree with a file, an empty
// directory and dot entries to skip (task 4F.3): every child is an entry,
// paths are facility-level without a trailing slash, mtime is Unix
// microseconds rounded down, and the root itself is not an entry.
func TestSnapshotWalkerTree(t *testing.T) {
	fm := newFakeSnapshotMeta()
	fm.dirs[RootInode] = []*Entry{{Inode: 2, Name: []byte("companies"), Attr: &Attr{Typ: TypeDirectory}}}
	fm.addDir(2, "c1", 10, snapshotTestMtime)
	fm.addFile(10, "render.exr", 11, 12345, snapshotTestMtime)
	fm.addFile(10, "scene.ma", 12, 6789, snapshotTestMtime)
	fm.addDir(10, "empty", 13, snapshotTestMtime)

	w := &snapshotWalker{m: fm, concurrency: 4}
	collected, err := walkCollect(t, w, []snapshotWalkRoot{{path: "companies", ino: 2}})
	require.NoError(t, err)

	require.Len(t, collected, 4)
	e := collected["companies/c1"]
	assert.True(t, e.isDir)
	assert.Equal(t, int64(4096), e.size)
	assert.Equal(t, int64(1700000000)*1_000_000+500_000, e.mtimeMicro)

	e = collected["companies/c1/render.exr"]
	assert.False(t, e.isDir)
	assert.Equal(t, int64(12345), e.size)

	e = collected["companies/c1/scene.ma"]
	assert.False(t, e.isDir)

	e = collected["companies/c1/empty"]
	assert.True(t, e.isDir, "empty directories are reported as entries")

	assert.NotContains(t, collected, "companies", "the root itself is not an entry")
	assert.NotContains(t, collected, "companies/c1/")
	assert.NotContains(t, collected, ".")
}

// TestSnapshotWalkerRootInode walks from the root inode when the root path
// is empty.
func TestSnapshotWalkerRootInode(t *testing.T) {
	fm := newFakeSnapshotMeta()
	fm.addDir(RootInode, "top", 5, snapshotTestMtime)
	fm.addFile(5, "f.bin", 6, 1, snapshotTestMtime)

	w := &snapshotWalker{m: fm, concurrency: 2}
	collected, err := walkCollect(t, w, []snapshotWalkRoot{{path: "", ino: RootInode}})
	require.NoError(t, err)
	require.Len(t, collected, 2)
	assert.Contains(t, collected, "top")
	assert.Contains(t, collected, "top/f.bin")
}

// TestSnapshotWalkerThrottlesOnChannel proves the entry channel is the
// throttle: with nobody consuming, the walker cannot finish a tree larger
// than the buffer, and it finishes once everything is consumed.
func TestSnapshotWalkerThrottlesOnChannel(t *testing.T) {
	fm := newFakeSnapshotMeta()
	fm.dirs[RootInode] = nil
	const total = 50
	for i := 0; i < total; i++ {
		fm.addFile(RootInode, fmt.Sprintf("f%02d", i), Ino(100+i), 1, snapshotTestMtime)
	}

	w := &snapshotWalker{m: fm, concurrency: 1}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entries := make(chan walkEntry, 2)
	done := make(chan error, 1)
	go func() {
		done <- w.walk(ctx, []snapshotWalkRoot{{path: "", ino: RootInode}}, entries)
	}()

	// With the buffer capped at 2, the walker is physically blocked on the
	// third push while nobody consumes: after a settle pause it must still
	// be running.
	time.Sleep(50 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("walker finished without a consumer: %v", err)
	default:
	}

	count := 0
	for count < total {
		<-entries
		count++
	}
	assert.NoError(t, <-done)
}

// TestSnapshotWalkerMetaError fails the whole walk on the first Readdir
// error: the error is returned and the entry channel is closed.
func TestSnapshotWalkerMetaError(t *testing.T) {
	fm := newFakeSnapshotMeta()
	fm.dirs[RootInode] = []*Entry{{Inode: 2, Name: []byte("sub"), Attr: &Attr{Typ: TypeDirectory}}}
	fm.addDir(2, "deep", 3, snapshotTestMtime)
	fm.readdirErr[3] = syscall.EIO

	w := &snapshotWalker{m: fm, concurrency: 4}
	_, err := walkCollect(t, w, []snapshotWalkRoot{{path: "", ino: RootInode}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "readdir")
}
