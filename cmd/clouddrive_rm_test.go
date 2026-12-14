//go:build windows
// +build windows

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

// Тесты верба clouddrive rm (change add-clouddrive-rm). Fixture — копия
// паттерна createTestFS (pkg/fs/fs_test.go:691): мета-only in-memory стек
// memkv:// + fs.NewFileSystem, без маунта — то же семейство, что ls/hash.
// Хелпер неэкспортирован в pkg/fs (design D9), поэтому переносится сюда.
// Имена тестов = Verified-by якоря дельты спеки domain-cfapi-provider.
package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/chunk"
	"github.com/juicedata/juicefs/pkg/fs"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/vfs"
	"github.com/urfave/cli/v2"
)

// clouddriveRmMetaRecorder — recording-обёртка meta-клиента fixture
// (спека «Удаление идёт только через fs.Delete»: ровно один Unlink/Rmdir на
// путь и никакой другой мутирующий вызов; «lookup не предпринимается» для
// отвергнутых путей). Все записи делегируются встраиваемому meta.Meta без
// изменений поведения.
type clouddriveRmMetaRecorder struct {
	meta.Meta

	mu       sync.Mutex
	lookups  []string
	unlinks  []string
	rmdirs   []string
	renames  []string
	removes  []string // meta.Remove — рекурсивный rmr-путь
	creates  []string
	mkdirs   []string
	mknods   []string
	truncs   []string
	symlinks []string
	links    []string
}

func (r *clouddriveRmMetaRecorder) record(dst *[]string, name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	*dst = append(*dst, name)
}

func (r *clouddriveRmMetaRecorder) snapshotCalls() map[string][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return map[string][]string{
		"lookups":  append([]string{}, r.lookups...),
		"unlinks":  append([]string{}, r.unlinks...),
		"rmdirs":   append([]string{}, r.rmdirs...),
		"renames":  append([]string{}, r.renames...),
		"removes":  append([]string{}, r.removes...),
		"creates":  append([]string{}, r.creates...),
		"mkdirs":   append([]string{}, r.mkdirs...),
		"mknods":   append([]string{}, r.mknods...),
		"truncs":   append([]string{}, r.truncs...),
		"symlinks": append([]string{}, r.symlinks...),
		"links":    append([]string{}, r.links...),
	}
}

func (r *clouddriveRmMetaRecorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lookups, r.unlinks, r.rmdirs, r.renames, r.removes =
		nil, nil, nil, nil, nil
	r.creates, r.mkdirs, r.mknods, r.truncs, r.symlinks, r.links =
		nil, nil, nil, nil, nil, nil
}

func (r *clouddriveRmMetaRecorder) Lookup(ctx meta.Context, parent meta.Ino, name string, inode *meta.Ino, attr *meta.Attr, checkPerm bool) syscall.Errno {
	r.record(&r.lookups, name)
	return r.Meta.Lookup(ctx, parent, name, inode, attr, checkPerm)
}

func (r *clouddriveRmMetaRecorder) Unlink(ctx meta.Context, parent meta.Ino, name string, skipCheckTrash ...bool) syscall.Errno {
	r.record(&r.unlinks, name)
	return r.Meta.Unlink(ctx, parent, name, skipCheckTrash...)
}

func (r *clouddriveRmMetaRecorder) Rmdir(ctx meta.Context, parent meta.Ino, name string, skipCheckTrash ...bool) syscall.Errno {
	r.record(&r.rmdirs, name)
	return r.Meta.Rmdir(ctx, parent, name, skipCheckTrash...)
}

func (r *clouddriveRmMetaRecorder) Rename(ctx meta.Context, parentSrc meta.Ino, nameSrc string, parentDst meta.Ino, nameDst string, flags uint32, inode *meta.Ino, attr *meta.Attr) syscall.Errno {
	r.record(&r.renames, nameSrc)
	return r.Meta.Rename(ctx, parentSrc, nameSrc, parentDst, nameDst, flags, inode, attr)
}

func (r *clouddriveRmMetaRecorder) Remove(ctx meta.Context, parent meta.Ino, name string, skipTrash bool, numThreads int, count *uint64) syscall.Errno {
	r.record(&r.removes, name)
	return r.Meta.Remove(ctx, parent, name, skipTrash, numThreads, count)
}

func (r *clouddriveRmMetaRecorder) Create(ctx meta.Context, parent meta.Ino, name string, mode uint16, cumask uint16, flags uint32, inode *meta.Ino, attr *meta.Attr) syscall.Errno {
	r.record(&r.creates, name)
	return r.Meta.Create(ctx, parent, name, mode, cumask, flags, inode, attr)
}

func (r *clouddriveRmMetaRecorder) Mkdir(ctx meta.Context, parent meta.Ino, name string, mode uint16, cumask uint16, copysgid uint8, inode *meta.Ino, attr *meta.Attr) syscall.Errno {
	r.record(&r.mkdirs, name)
	return r.Meta.Mkdir(ctx, parent, name, mode, cumask, copysgid, inode, attr)
}

func (r *clouddriveRmMetaRecorder) Mknod(ctx meta.Context, parent meta.Ino, name string, _type uint8, mode uint16, cumask uint16, rdev uint32, path string, inode *meta.Ino, attr *meta.Attr) syscall.Errno {
	r.record(&r.mknods, name)
	return r.Meta.Mknod(ctx, parent, name, _type, mode, cumask, rdev, path, inode, attr)
}

func (r *clouddriveRmMetaRecorder) Truncate(ctx meta.Context, inode meta.Ino, flags uint8, attrlength uint64, attr *meta.Attr, skipPermCheck bool) syscall.Errno {
	r.record(&r.truncs, fmt.Sprintf("%d", inode))
	return r.Meta.Truncate(ctx, inode, flags, attrlength, attr, skipPermCheck)
}

func (r *clouddriveRmMetaRecorder) Symlink(ctx meta.Context, parent meta.Ino, name string, path string, inode *meta.Ino, attr *meta.Attr) syscall.Errno {
	r.record(&r.symlinks, name)
	return r.Meta.Symlink(ctx, parent, name, path, inode, attr)
}

func (r *clouddriveRmMetaRecorder) Link(ctx meta.Context, inodeSrc, parent meta.Ino, name string, attr *meta.Attr) syscall.Errno {
	r.record(&r.links, name)
	return r.Meta.Link(ctx, inodeSrc, parent, name, attr)
}

// clouddriveRmFixture — fs-ручка + сырой мета-клиент (Lookup-ассерты в обход
// кэшей fs) + recorder.
type clouddriveRmFixture struct {
	fsys *fs.FileSystem
	meta meta.Meta
	rec  *clouddriveRmMetaRecorder
}

// newClouddriveRmTestFSWithFormat — createTestFS (pkg/fs/fs_test.go:691) с
// крюком под формат (TestClouddriveRmTrashPlacement: Format{TrashDays:1},
// как в trash-тестах pkg/meta).
func newClouddriveRmTestFSWithFormat(t testing.TB, mutate func(*meta.Format)) *clouddriveRmFixture {
	m := meta.NewClient("memkv://", nil)
	format := &meta.Format{
		Name:      "test",
		BlockSize: 4096,
		Capacity:  1 << 30,
		DirStats:  true,
	}
	if mutate != nil {
		mutate(format)
	}
	if err := m.Init(format, true); err != nil {
		t.Fatalf("init meta: %v", err)
	}
	rec := &clouddriveRmMetaRecorder{Meta: m}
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
	objStore, err := object.CreateStorage("mem", "", "", "", "")
	if err != nil {
		t.Fatalf("create object storage: %v", err)
	}
	store := chunk.NewCachedStore(objStore, *conf.Chunk, nil)
	jfs, err := fs.NewFileSystem(&conf, rec, store, nil)
	if err != nil {
		t.Fatalf("initialize fs failed: %v", err)
	}
	t.Cleanup(func() { _ = jfs.Close() })
	return &clouddriveRmFixture{fsys: jfs, meta: m, rec: rec}
}

// newClouddriveRmTestFS — базовый fixture (trash выключен: TrashDays=0).
func newClouddriveRmTestFS(t testing.TB) *clouddriveRmFixture {
	return newClouddriveRmTestFSWithFormat(t, nil)
}

// findClouddriveRmCommand — определение верба rm в дереве команды clouddrive
// (cmdCloudDrive() достижима из package main — выделение конструктора не нужно).
func findClouddriveRmCommand(parent *cli.Command) *cli.Command {
	for _, sub := range parent.Subcommands {
		if sub.Name == "rm" {
			return sub
		}
	}
	return nil
}

// newClouddriveRmTestCtx — root-контекст для fs/meta вызовов fixture (та же
// обёртка meta.WrapWithCancel, что у верба через meta.NewContext).
func newClouddriveRmTestCtx() meta.Context {
	return meta.NewContext(uint32(os.Getpid()), 0, []uint32{0})
}

// createClouddriveRmFile — файл с содержимым (или пустой) через fs-ручку.
func createClouddriveRmFile(t testing.TB, fsys *fs.FileSystem, p string, content []byte) {
	ctx := newClouddriveRmTestCtx()
	f, errno := fsys.Create(ctx, p, 0644, 022)
	if errno != 0 {
		t.Fatalf("create %s: %v", p, errno)
	}
	if len(content) > 0 {
		n, errno := f.Write(ctx, content)
		if errno != 0 || n != len(content) {
			t.Fatalf("write %s: n=%d err=%v", p, n, errno)
		}
	}
	if errno := f.Close(ctx); errno != 0 {
		t.Fatalf("close %s: %v", p, errno)
	}
}

// createClouddriveRmDir — директория через fs-ручку.
func createClouddriveRmDir(t testing.TB, fsys *fs.FileSystem, p string) {
	if errno := fsys.Mkdir(newClouddriveRmTestCtx(), p, 0777, 022); errno != 0 {
		t.Fatalf("mkdir %s: %v", p, errno)
	}
}

// lookupClouddriveRmEntry — точный Lookup сырым мета-клиентом (мимо кэшей fs).
func lookupClouddriveRmEntry(t testing.TB, m meta.Meta, parent meta.Ino, name string) (meta.Ino, syscall.Errno) {
	var inode meta.Ino
	var attr meta.Attr
	st := m.Lookup(newClouddriveRmTestCtx(), parent, name, &inode, &attr, false)
	return inode, st
}

// clouddriveRmTrashEntries — плоское содержимое trash: имя записи -> inode.
// Имя записи — trashEntry метаслоя: "<parent>-<inode>-<name>" (pkg/meta/base.go:3289).
func clouddriveRmTrashEntries(t testing.TB, m meta.Meta) map[string]meta.Ino {
	entries := make(map[string]meta.Ino)
	ctx := newClouddriveRmTestCtx()
	var trashIno meta.Ino
	var trashAttr meta.Attr
	if st := m.Lookup(ctx, meta.RootInode, meta.TrashName, &trashIno, &trashAttr, false); st != 0 {
		t.Fatalf("lookup .trash: %v", st)
	}
	var subs []*meta.Entry
	if st := m.Readdir(ctx, trashIno, 0, &subs); st != 0 {
		t.Fatalf("readdir .trash: %v", st)
	}
	for _, sub := range subs {
		name := string(sub.Name)
		if name == "." || name == ".." {
			continue
		}
		var subEntries []*meta.Entry
		if st := m.Readdir(ctx, sub.Inode, 0, &subEntries); st != 0 {
			t.Fatalf("readdir .trash/%s: %v", name, st)
		}
		for _, e := range subEntries {
			entries[string(e.Name)] = e.Inode
		}
	}
	return entries
}

// TestClouddriveRmDelete0Contract — characterization (tasks 2.2): errno
// fs.Delete (-> Delete0) для существующего файла, пустой директории,
// отсутствующего пути и непустой директории + trash-исход на fixture
// (design D1/D2).
func TestClouddriveRmDelete0Contract(t *testing.T) {
	ctx := newClouddriveRmTestCtx()

	t.Run("no-trash fixture", func(t *testing.T) {
		fx := newClouddriveRmTestFS(t)
		createClouddriveRmFile(t, fx.fsys, "/char-f.txt", []byte("hello"))
		createClouddriveRmDir(t, fx.fsys, "/char-d")
		createClouddriveRmDir(t, fx.fsys, "/char-nd")
		createClouddriveRmFile(t, fx.fsys, "/char-nd/child.txt", []byte("x"))

		if err := fx.fsys.Delete(ctx, "/char-f.txt"); err != 0 {
			t.Fatalf("Delete(file): got %v, want 0", err)
		}
		if err := fx.fsys.Delete(ctx, "/char-d"); err != 0 {
			t.Fatalf("Delete(empty dir): got %v, want 0", err)
		}
		if err := fx.fsys.Delete(ctx, "/char-missing"); err != syscall.ENOENT {
			t.Fatalf("Delete(missing): got %v, want ENOENT", err)
		}
		if err := fx.fsys.Delete(ctx, "/char-nd"); err != syscall.ENOTEMPTY {
			t.Fatalf("Delete(non-empty dir): got %v, want ENOTEMPTY", err)
		}
		// Повторный Delete удалённого файла — ENOENT НЕ глотается
		// (прецедент pkg/fs/fs_test.go:234).
		if err := fx.fsys.Delete(ctx, "/char-f.txt"); err != syscall.ENOENT {
			t.Fatalf("Delete(deleted file, repeat): got %v, want ENOENT", err)
		}
		// Непустая директория не тронута.
		if _, st := lookupClouddriveRmEntry(t, fx.meta, meta.RootInode, "char-nd"); st != 0 {
			t.Fatalf("char-nd should remain: %v", st)
		}
		// Trash выключен (TrashDays=0): под /.trash нет ни одного подкаталога
		// и записи — удалённое в trash не попадает.
		if entries := clouddriveRmTrashEntries(t, fx.meta); len(entries) != 0 {
			t.Fatalf("trash should be empty on TrashDays=0 fixture, got %v", entries)
		}
	})

	t.Run("trash fixture TrashDays=1", func(t *testing.T) {
		fx := newClouddriveRmTestFSWithFormat(t, func(f *meta.Format) {
			f.TrashDays = 1
		})
		createClouddriveRmFile(t, fx.fsys, "/char-f.txt", []byte("hello"))
		createClouddriveRmDir(t, fx.fsys, "/char-d")
		fileIno, st := lookupClouddriveRmEntry(t, fx.meta, meta.RootInode, "char-f.txt")
		if st != 0 {
			t.Fatalf("lookup char-f.txt: %v", st)
		}
		dirIno, st := lookupClouddriveRmEntry(t, fx.meta, meta.RootInode, "char-d")
		if st != 0 {
			t.Fatalf("lookup char-d: %v", st)
		}

		if err := fx.fsys.Delete(ctx, "/char-f.txt"); err != 0 {
			t.Fatalf("Delete(file): got %v, want 0", err)
		}
		if err := fx.fsys.Delete(ctx, "/char-d"); err != 0 {
			t.Fatalf("Delete(empty dir): got %v, want 0", err)
		}

		// И удалённый файл, И удалённая ПУСТАЯ директория лежат в trash под
		// trash-именем "<parent>-<inode>-<name>" — решение принимает
		// метаслой по политике тома (design D2).
		entries := clouddriveRmTrashEntries(t, fx.meta)
		fileTrashName := fmt.Sprintf("%d-%d-%s", meta.RootInode, fileIno, "char-f.txt")
		if ino, ok := entries[fileTrashName]; !ok || ino != fileIno {
			t.Fatalf("file not in trash as %q (inode %d): %v", fileTrashName, fileIno, entries)
		}
		dirTrashName := fmt.Sprintf("%d-%d-%s", meta.RootInode, dirIno, "char-d")
		if ino, ok := entries[dirTrashName]; !ok || ino != dirIno {
			t.Fatalf("empty dir not in trash as %q (inode %d): %v", dirTrashName, dirIno, entries)
		}
	})
}

// TestClouddriveRmFile — спека «Удаление файла»: запись удалена из родителя,
// последующий точный lookup — ENOENT, результат — removed, rc=0.
func TestClouddriveRmFile(t *testing.T) {
	fx := newClouddriveRmTestFS(t)
	createClouddriveRmFile(t, fx.fsys, "/doc.txt", []byte("payload"))

	results := clouddriveRmPaths(newClouddriveRmTestCtx(), fx.fsys, []string{"/doc.txt"})
	if len(results) != 1 {
		t.Fatalf("results: got %d, want 1", len(results))
	}
	if results[0].Path != "/doc.txt" || results[0].Errno != 0 {
		t.Fatalf("result: got %+v, want {/doc.txt 0}", results[0])
	}
	if _, st := lookupClouddriveRmEntry(t, fx.meta, meta.RootInode, "doc.txt"); st != syscall.ENOENT {
		t.Fatalf("lookup after rm: got %v, want ENOENT", st)
	}
	if rc := clouddriveRmExitCode(results); rc != 0 {
		t.Fatalf("exit code: got %d, want 0", rc)
	}
}

// TestClouddriveRmEmptyDir — спека «Удаление пустой директории».
func TestClouddriveRmEmptyDir(t *testing.T) {
	fx := newClouddriveRmTestFS(t)
	createClouddriveRmDir(t, fx.fsys, "/emptyd")
	createClouddriveRmFile(t, fx.fsys, "/sibling.txt", []byte("s"))

	results := clouddriveRmPaths(newClouddriveRmTestCtx(), fx.fsys, []string{"/emptyd"})
	if len(results) != 1 || results[0].Path != "/emptyd" || results[0].Errno != 0 {
		t.Fatalf("result: got %+v, want {/emptyd 0}", results)
	}
	if _, st := lookupClouddriveRmEntry(t, fx.meta, meta.RootInode, "emptyd"); st != syscall.ENOENT {
		t.Fatalf("lookup after rm: got %v, want ENOENT", st)
	}
	// корень и соседняя запись не тронуты
	if _, st := lookupClouddriveRmEntry(t, fx.meta, meta.RootInode, "sibling.txt"); st != 0 {
		t.Fatalf("sibling should remain: %v", st)
	}
	if rc := clouddriveRmExitCode(results); rc != 0 {
		t.Fatalf("exit code: got %d, want 0", rc)
	}
}

// TestClouddriveRmExactCaseTwin — спека «Регистровый сосед не затрагивается»:
// удаляется ровно запись, чьё имя равно PATH байт-в-байт.
func TestClouddriveRmExactCaseTwin(t *testing.T) {
	fx := newClouddriveRmTestFS(t)
	createClouddriveRmFile(t, fx.fsys, "/Vector.txt", []byte("upper"))
	createClouddriveRmFile(t, fx.fsys, "/vector.txt", []byte("lower"))
	upperIno, st := lookupClouddriveRmEntry(t, fx.meta, meta.RootInode, "Vector.txt")
	if st != 0 {
		t.Fatalf("lookup Vector.txt: %v", st)
	}
	lowerIno, st := lookupClouddriveRmEntry(t, fx.meta, meta.RootInode, "vector.txt")
	if st != 0 || upperIno == lowerIno {
		t.Fatalf("lookups: lower st=%v inos upper=%d lower=%d", st, upperIno, lowerIno)
	}

	results := clouddriveRmPaths(newClouddriveRmTestCtx(), fx.fsys, []string{"/vector.txt"})
	if len(results) != 1 || results[0].Errno != 0 {
		t.Fatalf("result: got %+v, want removed", results)
	}
	if _, st := lookupClouddriveRmEntry(t, fx.meta, meta.RootInode, "vector.txt"); st != syscall.ENOENT {
		t.Fatalf("lowercase lookup after rm: got %v, want ENOENT", st)
	}
	gotIno, st := lookupClouddriveRmEntry(t, fx.meta, meta.RootInode, "Vector.txt")
	if st != 0 || gotIno != upperIno {
		t.Fatalf("uppercase twin must stay untouched: st=%v ino=%d want %d", st, gotIno, upperIno)
	}
}

// TestClouddriveRmWrongCaseENOENT — спека «Имя, отличающееся только регистром,
// не найдено»: ничего не удалено, отказ с ENOENT.
func TestClouddriveRmWrongCaseENOENT(t *testing.T) {
	fx := newClouddriveRmTestFS(t)
	createClouddriveRmFile(t, fx.fsys, "/Alive.txt", []byte("alive"))
	aliveIno, st := lookupClouddriveRmEntry(t, fx.meta, meta.RootInode, "Alive.txt")
	if st != 0 {
		t.Fatalf("lookup Alive.txt: %v", st)
	}

	results := clouddriveRmPaths(newClouddriveRmTestCtx(), fx.fsys, []string{"/alive.txt"})
	if len(results) != 1 || results[0].Errno != syscall.ENOENT {
		t.Fatalf("result: got %+v, want ENOENT", results)
	}
	gotIno, st := lookupClouddriveRmEntry(t, fx.meta, meta.RootInode, "Alive.txt")
	if st != 0 || gotIno != aliveIno {
		t.Fatalf("Alive.txt must stay untouched: st=%v ino=%d want %d", st, gotIno, aliveIno)
	}
	if rc := clouddriveRmExitCode(results); rc != 1 {
		t.Fatalf("exit code: got %d, want 1", rc)
	}
}

// TestClouddriveRmMissingENOENT — спека «Путь не существует», включая
// несуществующего родителя.
func TestClouddriveRmMissingENOENT(t *testing.T) {
	fx := newClouddriveRmTestFS(t)
	createClouddriveRmFile(t, fx.fsys, "/anchor.txt", []byte("a"))

	for _, p := range []string{"/nope.txt", "/missing-parent/f.txt"} {
		results := clouddriveRmPaths(newClouddriveRmTestCtx(), fx.fsys, []string{p})
		if len(results) != 1 || results[0].Errno != syscall.ENOENT {
			t.Fatalf("rm %s: got %+v, want ENOENT", p, results)
		}
	}
	if _, st := lookupClouddriveRmEntry(t, fx.meta, meta.RootInode, "anchor.txt"); st != 0 {
		t.Fatalf("anchor should remain: %v", st)
	}
}

// TestClouddriveRmNonEmptyDir — спека «Непустая директория отказывается»:
// ни директория, ни потомки не удалены, отказ ENOTEMPTY (инвариант I3).
func TestClouddriveRmNonEmptyDir(t *testing.T) {
	fx := newClouddriveRmTestFS(t)
	createClouddriveRmDir(t, fx.fsys, "/full")
	createClouddriveRmFile(t, fx.fsys, "/full/child.txt", []byte("c"))

	results := clouddriveRmPaths(newClouddriveRmTestCtx(), fx.fsys, []string{"/full"})
	if len(results) != 1 || results[0].Errno != syscall.ENOTEMPTY {
		t.Fatalf("result: got %+v, want ENOTEMPTY", results)
	}
	if _, st := lookupClouddriveRmEntry(t, fx.meta, meta.RootInode, "full"); st != 0 {
		t.Fatalf("/full should remain: %v", st)
	}
	fullIno, st := lookupClouddriveRmEntry(t, fx.meta, meta.RootInode, "full")
	if st != 0 {
		t.Fatalf("lookup full: %v", st)
	}
	if _, st := lookupClouddriveRmEntry(t, fx.meta, fullIno, "child.txt"); st != 0 {
		t.Fatalf("/full/child.txt should remain: %v", st)
	}
}

// TestClouddriveRmRejectsParentTraversal — спека «Путь вне адресуемого корня
// отвергается»: сегмент ".." — rejection без lookup и без удаления (design D4).
func TestClouddriveRmRejectsParentTraversal(t *testing.T) {
	fx := newClouddriveRmTestFS(t)
	createClouddriveRmFile(t, fx.fsys, "/real.txt", []byte("keep"))

	for _, p := range []string{"a/../b", "/../x", "x/..", "..", "..\\evil", "/a/../../b"} {
		fx.rec.reset()
		results := clouddriveRmPaths(newClouddriveRmTestCtx(), fx.fsys, []string{p})
		if len(results) != 1 || results[0].Errno != syscall.EINVAL {
			t.Fatalf("rm %q: got %+v, want EINVAL", p, results)
		}
		calls := fx.rec.snapshotCalls()
		if len(calls["lookups"]) != 0 {
			t.Fatalf("rm %q: lookup must not be attempted, got %v", p, calls["lookups"])
		}
	}
	if _, st := lookupClouddriveRmEntry(t, fx.meta, meta.RootInode, "real.txt"); st != 0 {
		t.Fatalf("/real.txt should remain: %v", st)
	}
}

// TestClouddriveRmRejectsRoot — тот же сценарий для путей, обозначающих сам
// корень: "/", "", ".", формы из одних "."-сегментов и пробельный аргумент.
func TestClouddriveRmRejectsRoot(t *testing.T) {
	fx := newClouddriveRmTestFS(t)
	createClouddriveRmFile(t, fx.fsys, "/real.txt", []byte("keep"))

	for _, p := range []string{"/", "", ".", "/.", "/./", "//", "   "} {
		fx.rec.reset()
		results := clouddriveRmPaths(newClouddriveRmTestCtx(), fx.fsys, []string{p})
		if len(results) != 1 || results[0].Errno != syscall.EINVAL {
			t.Fatalf("rm %q: got %+v, want EINVAL", p, results)
		}
		calls := fx.rec.snapshotCalls()
		if len(calls["lookups"]) != 0 || len(calls["unlinks"]) != 0 || len(calls["rmdirs"]) != 0 {
			t.Fatalf("rm %q: no lookup/deletion must be attempted, got %v", p, calls)
		}
	}
	if _, st := lookupClouddriveRmEntry(t, fx.meta, meta.RootInode, "real.txt"); st != 0 {
		t.Fatalf("/real.txt should remain: %v", st)
	}
}

// TestClouddriveRmPathNormalization — спека «Относительные пути и хвостовые
// разделители»: удаляется запись, адресуемая normalizeFsPath (та же, которую
// адресует ls), включая разделитель Windows.
func TestClouddriveRmPathNormalization(t *testing.T) {
	fx := newClouddriveRmTestFS(t)
	createClouddriveRmDir(t, fx.fsys, "/docs")
	createClouddriveRmFile(t, fx.fsys, "/docs/report.pdf", []byte("r"))
	createClouddriveRmFile(t, fx.fsys, "/docs/other.pdf", []byte("o"))
	createClouddriveRmDir(t, fx.fsys, "/docs/tmp")

	results := clouddriveRmPaths(newClouddriveRmTestCtx(), fx.fsys, []string{"docs/report.pdf"})
	if len(results) != 1 || results[0].Path != "/docs/report.pdf" || results[0].Errno != 0 {
		t.Fatalf("relative path: got %+v, want {/docs/report.pdf 0}", results)
	}
	results = clouddriveRmPaths(newClouddriveRmTestCtx(), fx.fsys, []string{"/docs/tmp/"})
	if len(results) != 1 || results[0].Path != "/docs/tmp" || results[0].Errno != 0 {
		t.Fatalf("trailing separator: got %+v, want {/docs/tmp 0}", results)
	}
	results = clouddriveRmPaths(newClouddriveRmTestCtx(), fx.fsys, []string{"docs\\other.pdf"})
	if len(results) != 1 || results[0].Path != "/docs/other.pdf" || results[0].Errno != 0 {
		t.Fatalf("windows separator: got %+v, want {/docs/other.pdf 0}", results)
	}

	docsIno, st := lookupClouddriveRmEntry(t, fx.meta, meta.RootInode, "docs")
	if st != 0 {
		t.Fatalf("lookup docs: %v", st)
	}
	for _, name := range []string{"report.pdf", "other.pdf", "tmp"} {
		if _, st := lookupClouddriveRmEntry(t, fx.meta, docsIno, name); st != syscall.ENOENT {
			t.Fatalf("lookup /docs/%s after rm: got %v, want ENOENT", name, st)
		}
	}
	if rc := clouddriveRmExitCode(results); rc != 0 {
		t.Fatalf("exit code: got %d, want 0", rc)
	}
}

// TestClouddriveRmAllRemoved — спека «Все пути удалены»: каждая запись
// удалена, результаты в порядке аргументов, rc=0.
func TestClouddriveRmAllRemoved(t *testing.T) {
	fx := newClouddriveRmTestFS(t)
	createClouddriveRmFile(t, fx.fsys, "/a.txt", []byte("a"))
	createClouddriveRmDir(t, fx.fsys, "/d")
	createClouddriveRmFile(t, fx.fsys, "/b.txt", []byte("b"))

	results := clouddriveRmPaths(newClouddriveRmTestCtx(), fx.fsys, []string{"/a.txt", "/d", "/b.txt"})
	if len(results) != 3 {
		t.Fatalf("results: got %d, want 3", len(results))
	}
	wantPaths := []string{"/a.txt", "/d", "/b.txt"}
	for i, res := range results {
		if res.Path != wantPaths[i] || res.Errno != 0 {
			t.Fatalf("result %d: got {%s %v}, want {%s 0}", i, res.Path, res.Errno, wantPaths[i])
		}
	}
	for _, name := range []string{"a.txt", "d", "b.txt"} {
		if _, st := lookupClouddriveRmEntry(t, fx.meta, meta.RootInode, name); st != syscall.ENOENT {
			t.Fatalf("lookup /%s after rm: got %v, want ENOENT", name, st)
		}
	}
	if rc := clouddriveRmExitCode(results); rc != 0 {
		t.Fatalf("exit code: got %d, want 0", rc)
	}
}

// TestClouddriveRmPartialSuccess — спеки «Частичный успех» и «Отказ раннего
// пути не останавливает поздние»: каждый удаляемый PATH обработан, отказавшие
// перечислены, порядок аргументов сохранён, rc=1.
func TestClouddriveRmPartialSuccess(t *testing.T) {
	fx := newClouddriveRmTestFS(t)
	createClouddriveRmFile(t, fx.fsys, "/keep.txt", []byte("k"))
	createClouddriveRmDir(t, fx.fsys, "/full")
	createClouddriveRmFile(t, fx.fsys, "/full/child.txt", []byte("c"))
	createClouddriveRmFile(t, fx.fsys, "/del.txt", []byte("d"))

	results := clouddriveRmPaths(newClouddriveRmTestCtx(), fx.fsys,
		[]string{"/gone.txt", "/del.txt", "/full"})
	if len(results) != 3 {
		t.Fatalf("results: got %d, want 3", len(results))
	}
	want := []struct {
		path  string
		errno syscall.Errno
	}{
		{"/gone.txt", syscall.ENOENT},
		{"/del.txt", 0},
		{"/full", syscall.ENOTEMPTY},
	}
	for i, w := range want {
		if results[i].Path != w.path || results[i].Errno != w.errno {
			t.Fatalf("result %d: got {%s %v}, want {%s %v}", i, results[i].Path, results[i].Errno, w.path, w.errno)
		}
	}
	if _, st := lookupClouddriveRmEntry(t, fx.meta, meta.RootInode, "del.txt"); st != syscall.ENOENT {
		t.Fatalf("/del.txt should be removed: %v", st)
	}
	if _, st := lookupClouddriveRmEntry(t, fx.meta, meta.RootInode, "keep.txt"); st != 0 {
		t.Fatalf("/keep.txt should remain: %v", st)
	}
	if _, st := lookupClouddriveRmEntry(t, fx.meta, meta.RootInode, "full"); st != 0 {
		t.Fatalf("/full should remain: %v", st)
	}
	if rc := clouddriveRmExitCode(results); rc != 1 {
		t.Fatalf("exit code: got %d, want 1", rc)
	}
}

// TestClouddriveRmRepeatedPath — спека «Повторный путь»: повторные PATH не
// схлопываются (design D7), второе вхождение — ENOENT, rc=1.
func TestClouddriveRmRepeatedPath(t *testing.T) {
	fx := newClouddriveRmTestFS(t)
	createClouddriveRmFile(t, fx.fsys, "/twice.txt", []byte("t"))

	results := clouddriveRmPaths(newClouddriveRmTestCtx(), fx.fsys, []string{"/twice.txt", "/twice.txt"})
	if len(results) != 2 {
		t.Fatalf("results: got %d, want 2", len(results))
	}
	if results[0].Errno != 0 {
		t.Fatalf("first occurrence: got %v, want removed", results[0])
	}
	if results[1].Errno != syscall.ENOENT {
		t.Fatalf("second occurrence: got %v, want ENOENT", results[1])
	}
	if _, st := lookupClouddriveRmEntry(t, fx.meta, meta.RootInode, "twice.txt"); st != syscall.ENOENT {
		t.Fatalf("lookup after rm: got %v, want ENOENT", st)
	}
	if rc := clouddriveRmExitCode(results); rc != 1 {
		t.Fatalf("exit code: got %d, want 1", rc)
	}
}

// TestClouddriveRmArgumentValidation — спека «Недостающие аргументы»:
// parseClouddriveRmArgs даёт ошибку использования до сборки стека.
func TestClouddriveRmArgumentValidation(t *testing.T) {
	for _, args := range [][]string{nil, {}, {""}, {"memkv://"}} {
		if _, _, err := parseClouddriveRmArgs(args); err == nil {
			t.Fatalf("parseClouddriveRmArgs(%v): got nil error, want usage error", args)
		}
	}
	metaURI, paths, err := parseClouddriveRmArgs([]string{"memkv://", "/a", "/b"})
	if err != nil {
		t.Fatalf("parseClouddriveRmArgs(valid): %v", err)
	}
	if metaURI != "memkv://" {
		t.Fatalf("meta URI: got %q, want memkv://", metaURI)
	}
	if len(paths) != 2 || paths[0] != "/a" || paths[1] != "/b" {
		t.Fatalf("paths: got %v, want [/a /b]", paths)
	}
	// Пустой PATH не отбрасывается парсером: его rejection — per-path (D4).
	_, paths, err = parseClouddriveRmArgs([]string{"memkv://", ""})
	if err != nil || len(paths) != 1 || paths[0] != "" {
		t.Fatalf("empty PATH must be kept for per-path rejection: err=%v paths=%v", err, paths)
	}
}

// TestClouddriveRmFlagSurface — спека «Нет собственных флагов»: rm не
// объявляет флагов; --subdir наследуется от родителя.
func TestClouddriveRmFlagSurface(t *testing.T) {
	parent := cmdCloudDrive()
	rm := findClouddriveRmCommand(parent)
	if rm == nil {
		t.Fatal("rm subcommand not found")
	}
	if len(rm.Flags) != 0 {
		t.Fatalf("rm must declare no flags, got %d", len(rm.Flags))
	}
	if rm.Action == nil {
		t.Fatal("rm must have an action")
	}
	hasSubdir := false
	for _, f := range parent.Flags {
		for _, name := range f.Names() {
			if name == "subdir" {
				hasSubdir = true
			}
		}
	}
	if !hasSubdir {
		t.Fatal("parent clouddrive must carry --subdir for rm")
	}
}

// TestClouddriveRmRegistered — спека «Зарегистрирован среди остальных вербов»:
// rm — subcommand команды clouddrive сразу после hash с usage аргументов
// META-URL PATH [PATH...].
func TestClouddriveRmRegistered(t *testing.T) {
	parent := cmdCloudDrive()
	idxHash, idxRm := -1, -1
	for i, sub := range parent.Subcommands {
		switch sub.Name {
		case "hash":
			idxHash = i
		case "rm":
			idxRm = i
		}
	}
	if idxHash < 0 {
		t.Fatal("hash subcommand not found")
	}
	if idxRm < 0 {
		t.Fatal("rm subcommand not found")
	}
	if idxRm != idxHash+1 {
		t.Fatalf("rm position: got %d, want right after hash (%d)", idxRm, idxHash+1)
	}
	rm := parent.Subcommands[idxRm]
	if rm.ArgsUsage != "META-URL PATH [PATH...]" {
		t.Fatalf("rm ArgsUsage: got %q, want %q", rm.ArgsUsage, "META-URL PATH [PATH...]")
	}
	if rm.Usage == "" {
		t.Fatal("rm must have a usage line")
	}
	if len(rm.Subcommands) != 0 {
		t.Fatalf("rm must have no nested subcommands, got %d", len(rm.Subcommands))
	}
}

// TestClouddriveRmUsesFsDelete — спека «Удаление идёт только через fs.Delete»:
// ровно один Unlink (файл) / Rmdir (директория) на мета-слое и никакой другой
// мутирующий вызов; рекурсивный Remove не вызывается.
func TestClouddriveRmUsesFsDelete(t *testing.T) {
	fx := newClouddriveRmTestFS(t)
	ctx := newClouddriveRmTestCtx()
	// setup через сырую мету — счётчики recorder читаются чисто
	var ino meta.Ino
	var attr meta.Attr
	if st := fx.meta.Mknod(ctx, meta.RootInode, "victim.txt", meta.TypeFile, 0644, 022, 0, "", &ino, &attr); st != 0 {
		t.Fatalf("mknod victim.txt: %v", st)
	}
	var dirIno meta.Ino
	if st := fx.meta.Mkdir(ctx, meta.RootInode, "emptyd", 0777, 022, 0, &dirIno, &attr); st != 0 {
		t.Fatalf("mkdir emptyd: %v", st)
	}
	var fullIno meta.Ino
	if st := fx.meta.Mkdir(ctx, meta.RootInode, "fulld", 0777, 022, 0, &fullIno, &attr); st != 0 {
		t.Fatalf("mkdir fulld: %v", st)
	}
	var childIno meta.Ino
	if st := fx.meta.Mknod(ctx, fullIno, "child.txt", meta.TypeFile, 0644, 022, 0, "", &childIno, &attr); st != 0 {
		t.Fatalf("mknod fulld/child.txt: %v", st)
	}

	assertOnlyMutator := func(t *testing.T, kind, name string, results []clouddriveRmResult) {
		t.Helper()
		calls := fx.rec.snapshotCalls()
		for other, list := range calls {
			if other == "lookups" {
				continue
			}
			want := 0
			if other == kind {
				want = 1
			}
			if len(list) != want {
				t.Fatalf("%s run: %s calls = %v, want %d", name, other, list, want)
			}
		}
		if kind == "unlinks" || kind == "rmdirs" {
			if got := calls[kind]; len(got) != 1 || got[0] != name {
				t.Fatalf("%s run: %s = %v, want [%s]", name, kind, got, name)
			}
		}
	}

	fx.rec.reset()
	results := clouddriveRmPaths(ctx, fx.fsys, []string{"/victim.txt"})
	if len(results) != 1 || results[0].Errno != 0 {
		t.Fatalf("file rm: got %+v, want removed", results)
	}
	assertOnlyMutator(t, "unlinks", "victim.txt", results)

	fx.rec.reset()
	results = clouddriveRmPaths(ctx, fx.fsys, []string{"/emptyd"})
	if len(results) != 1 || results[0].Errno != 0 {
		t.Fatalf("empty dir rm: got %+v, want removed", results)
	}
	assertOnlyMutator(t, "rmdirs", "emptyd", results)

	fx.rec.reset()
	results = clouddriveRmPaths(ctx, fx.fsys, []string{"/fulld"})
	if len(results) != 1 || results[0].Errno != syscall.ENOTEMPTY {
		t.Fatalf("non-empty dir rm: got %+v, want ENOTEMPTY", results)
	}
	assertOnlyMutator(t, "rmdirs", "fulld", results)
}

// TestClouddriveRmTrashPlacement — спека «Trash-размещение следует политике
// тома»: удалённый файл присутствует в trash под trash-именем записи
// "<parent>-<inode>-<name>" (trashEntry, pkg/meta/base.go:3289).
func TestClouddriveRmTrashPlacement(t *testing.T) {
	fx := newClouddriveRmTestFSWithFormat(t, func(f *meta.Format) {
		f.TrashDays = 1
	})
	createClouddriveRmFile(t, fx.fsys, "/victim.txt", []byte("data"))
	victimIno, st := lookupClouddriveRmEntry(t, fx.meta, meta.RootInode, "victim.txt")
	if st != 0 {
		t.Fatalf("lookup victim.txt: %v", st)
	}

	results := clouddriveRmPaths(newClouddriveRmTestCtx(), fx.fsys, []string{"/victim.txt"})
	if len(results) != 1 || results[0].Errno != 0 {
		t.Fatalf("rm: got %+v, want removed", results)
	}

	entries := clouddriveRmTrashEntries(t, fx.meta)
	trashName := fmt.Sprintf("%d-%d-%s", meta.RootInode, victimIno, "victim.txt")
	if ino, ok := entries[trashName]; !ok || ino != victimIno {
		t.Fatalf("victim not in trash as %q (inode %d): %v", trashName, victimIno, entries)
	}
}

