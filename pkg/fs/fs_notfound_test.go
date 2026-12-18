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

package fs

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/chunk"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/juicedata/juicefs/pkg/vfs"
)

// mutate_test_job_number: 9
type countingStore struct {
	object.ObjectStorage
	gets int32
}

func (s *countingStore) Get(ctx context.Context, key string, off, limit int64, getters ...object.AttrGetter) (io.ReadCloser, error) {
	atomic.AddInt32(&s.gets, 1)
	return s.ObjectStorage.Get(ctx, key, off, limit, getters...)
}

func createCountingFS(t *testing.T) (*FileSystem, *countingStore) {
	t.Helper()
	m := meta.NewClient("memkv://", nil)
	format := &meta.Format{
		Name:      "test",
		BlockSize: 4096,
		Capacity:  1 << 30,
		DirStats:  true,
	}
	_ = m.Init(format, true)
	var conf = vfs.Config{
		Meta: meta.DefaultConf(),
		Chunk: &chunk.Config{
			BlockSize:   format.BlockSize << 10,
			MaxUpload:   1,
			MaxDownload: 200,
			BufferSize:  100 << 20,
		},
		DirEntryTimeout: time.Millisecond * 100,
		EntryTimeout:    time.Millisecond * 100,
		AttrTimeout:     time.Millisecond * 100,
		AccessLog:       filepath.Join(t.TempDir(), "juicefs.access.log"),
	}
	objStore, _ := object.CreateStorage("mem", "", "", "", "")
	cs := &countingStore{ObjectStorage: objStore}
	store := chunk.NewCachedStore(cs, *conf.Chunk, nil)
	jfs, err := NewFileSystem(&conf, m, store, nil)
	if err != nil {
		t.Fatalf("initialize failed: %s", err)
	}
	jfs.checkAccessFile = time.Millisecond
	jfs.rotateAccessLog = 1 << 30 // avoid rotating access log during TempDir cleanup
	t.Cleanup(func() { _ = jfs.Close() })
	return jfs, cs
}

func listChunkKeys(t *testing.T, store object.ObjectStorage) []string {
	t.Helper()
	objs, _, _, err := store.List(context.Background(), "chunks/", "", "", "", 10000, true)
	if err != nil {
		t.Fatalf("List(chunks/) error = %v", err)
	}
	var keys []string
	for _, o := range objs {
		keys = append(keys, o.Key())
	}
	return keys
}

func TestFilePreadMissingObjectFailsFastWithCause(t *testing.T) {
	jfs, cs := createCountingFS(t)
	root := meta.NewContext(1, 0, []uint32{0})

	f, err := jfs.Create(root, "/lost.bin", 0644, 0)
	if err != 0 {
		t.Fatalf("Create() = %s", err)
	}
	data := make([]byte, 128<<10)
	for i := range data {
		data[i] = byte(i % 251)
	}
	if _, err = f.Write(root, data); err != 0 {
		t.Fatalf("Write() = %s", err)
	}
	if err = f.Fsync(root); err != 0 {
		t.Fatalf("Fsync() = %s", err)
	}
	if err = f.Close(root); err != 0 {
		t.Fatalf("Close() = %s", err)
	}

	// wait until the blocks are uploaded to the object storage
	deadline := time.Now().Add(5 * time.Second)
	keys := listChunkKeys(t, cs.ObjectStorage)
	for len(keys) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		keys = listChunkKeys(t, cs.ObjectStorage)
	}
	if len(keys) == 0 {
		t.Fatalf("no chunks/ objects uploaded to the storage")
	}
	for _, key := range keys {
		if err := cs.ObjectStorage.Delete(context.Background(), key); err != nil {
			t.Fatalf("Delete(%s) error = %v", key, err)
		}
	}

	rf, eno := jfs.Open(root, "/lost.bin", 0)
	if eno != 0 {
		t.Fatalf("Open() = %s", eno)
	}
	defer func() { _ = rf.Close(root) }()

	if cause := rf.ReadCause(); cause != nil {
		t.Fatalf("ReadCause() before any read = %v, want nil", cause)
	}

	buf := make([]byte, 100)
	start := time.Now()
	_, perr := rf.Pread(root, buf, 0)
	elapsed := time.Since(start)
	if !errors.Is(perr, syscall.EIO) {
		t.Fatalf("Pread() err = %v, want EIO", perr)
	}
	if elapsed >= 3*time.Second {
		t.Fatalf("Pread() took %s, want < 3s (retry ladder must be skipped for a proven missing object)", elapsed)
	}

	cause := rf.ReadCause()
	if cause == nil || !errors.Is(cause, utils.ErrObjectNotFound) {
		t.Fatalf("ReadCause() = %v, want a typed not-found cause", cause)
	}
	if gets := atomic.LoadInt32(&cs.gets); gets != 1 {
		t.Fatalf("GET count = %d, want 1", gets)
	}
}
