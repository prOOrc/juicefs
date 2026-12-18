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

// Тесты журнала операций (задача 6.3, design.md D9): формат JSONL,
// дедупликация по ключу, порядок FIFO, compaction при Ack, загрузка при
// перезапуске, замена выгрузки удалением (задача 6.5), повторы replayer'а
// с нарастающей паузой на injectable-часах (спеки «Создание офлайн»,
// «Удаление офлайн»), запрет удаления sync root (задача 6.2).
// cldapi.dll не вызывается — backend/store подменные.
package cfprovider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"golang.org/x/sys/windows"

	"github.com/juicedata/juicefs/pkg/cfapi"
	"github.com/juicedata/juicefs/pkg/meta"
)

// TestJournalAddAckReload — базовый контракт журнала: Add с дедупликацией
// по ключу (повтор выгрузки того же пути заменяет запись), FIFO-порядок
// исполнения, формат строки JSONL, Ack снимает операцию и переуплотняет
// файл, перезагрузка при повторном открытии (перезапуск serve).
func TestJournalAddAckReload(t *testing.T) {
	dir := t.TempDir()
	j, err := NewJournal(dir)
	if err != nil {
		t.Fatalf("NewJournal: %v", err)
	}
	if err := j.Add(JournalOp{Type: OpDelete, Path: "/a.txt", Ino: 42}); err != nil {
		t.Fatalf("Add delete: %v", err)
	}
	if err := j.Add(JournalOp{Type: OpUpload, Path: "/b.txt"}); err != nil {
		t.Fatalf("Add upload: %v", err)
	}
	// Повтор того же ключа — замена (дедупликация), не вторая запись.
	if err := j.Add(JournalOp{Type: OpUpload, Path: "/b.txt"}); err != nil {
		t.Fatalf("Add upload again: %v", err)
	}
	if err := j.Add(JournalOp{Type: OpMkdir, Path: "/d"}); err != nil {
		t.Fatalf("Add mkdir: %v", err)
	}
	if err := j.Add(JournalOp{Type: OpRename, Path: "/c", NewPath: "/c2", Ino: 7, IsDir: true}); err != nil {
		t.Fatalf("Add rename: %v", err)
	}
	if got := j.Len(); got != 4 {
		t.Fatalf("Len = %d, ожидается 4 (дедупликация)", got)
	}
	ops := j.Ops()
	wantOrder := []string{"delete:/a.txt", "upload:/b.txt", "mkdir:/d", "rename:/c"}
	for i, w := range wantOrder {
		if ops[i].Key() != w {
			t.Errorf("Ops[%d].Key = %q, ожидается %q (FIFO)", i, ops[i].Key(), w)
		}
	}
	// Формат строки: JSONL с полями type/path (+ts). Идемпотентный append
	// (change fix-cfapi-replay-idempotency, задача 1.1): повтор Add того же
	// ключа с тем же содержимым строку НЕ добавляет — на диске 4 строки.
	b, err := os.ReadFile(filepath.Join(dir, opsJournalName))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("строк в файле = %d, ожидается 4 (идемпотентный append: дубль /b.txt не пишется)", len(lines))
	}
	if !strings.Contains(lines[0], `"type":"delete"`) || !strings.Contains(lines[0], `"path":"/a.txt"`) || !strings.Contains(lines[0], `"ino":42`) {
		t.Errorf("первая строка без type/path/ino: %q", lines[0])
	}
	if !strings.Contains(lines[3], `"new_path":"/c2"`) || !strings.Contains(lines[3], `"is_dir":true`) {
		t.Errorf("строка rename без new_path/is_dir: %q", lines[3])
	}

	// Ack: операция снята, файл переуплотнён (3 строк вместо 4).
	opsSnapshot := j.Ops()
	if err := j.Ack(opsSnapshot[0]); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	if got := j.Len(); got != 3 {
		t.Fatalf("Len после Ack = %d, ожидается 3", got)
	}
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	b, err = os.ReadFile(filepath.Join(dir, opsJournalName))
	if err != nil {
		t.Fatalf("ReadFile после Ack: %v", err)
	}
	if n := strings.Count(strings.TrimRight(string(b), "\n"), "\n") + 1; n != 3 {
		t.Errorf("строк после compaction = %d, ожидается 3: %q", n, string(b))
	}

	// Перезагрузка: порядок и содержимое сохранены.
	j2, err := NewJournal(dir)
	if err != nil {
		t.Fatalf("повторный NewJournal: %v", err)
	}
	defer j2.Close()
	if got := j2.Len(); got != 3 {
		t.Fatalf("Len после перезагрузки = %d, ожидается 3", got)
	}
	ops = j2.Ops()
	for i, w := range wantOrder[1:] {
		if ops[i].Key() != w {
			t.Errorf("после перезагрузки Ops[%d].Key = %q, ожидается %q", i, ops[i].Key(), w)
		}
	}
	if !j2.HasPending(OpUpload, "/b.txt") || j2.HasPending(OpDelete, "/a.txt") {
		t.Error("HasPending после перезагрузки неверен")
	}
}

// TestJournalReplaceUploadWithDelete — задача 6.5: ожидающая выгрузка
// заменяется удалением; замена без ожидающей выгрузки — no-op.
func TestJournalReplaceUploadWithDelete(t *testing.T) {
	j, err := NewJournal(t.TempDir())
	if err != nil {
		t.Fatalf("NewJournal: %v", err)
	}
	defer j.Close()
	if err := j.Add(JournalOp{Type: OpUpload, Path: "/X.txt"}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if err := j.ReplaceUploadWithDelete("/x.txt", 0); err != nil {
		t.Fatalf("ReplaceUploadWithDelete: %v", err)
	}
	if got := j.Len(); got != 1 {
		t.Fatalf("Len = %d, ожидается 1 (замена, не добавление)", got)
	}
	ops := j.Ops()
	if ops[0].Type != OpDelete || ops[0].Path != "/X.txt" {
		t.Fatalf("op = %+v, ожидается delete /X.txt", ops[0])
	}
	// Повторной выгрузки нет — замена no-op.
	if err := j.ReplaceUploadWithDelete("/x.txt", 0); err != nil {
		t.Fatalf("повторная ReplaceUploadWithDelete: %v", err)
	}
	if got := j.Len(); got != 1 {
		t.Fatalf("Len после повторной замены = %d, ожидается 1", got)
	}
}

// newJournalTestProvider — провайдер выгрузки + журнал + injectable часы
// (повторы replayer'а двигает тест).
func newJournalTestProvider(t *testing.T) (*Provider, *fakeIngestBackend, *fakeIngestStore, *fakeStore, *Index, *Journal, *opLog, *fakeClock) {
	t.Helper()
	p, backend, store, fstore, idx, log := newIngestTestProvider(t)
	j, err := NewJournal(t.TempDir())
	if err != nil {
		t.Fatalf("NewJournal: %v", err)
	}
	t.Cleanup(func() { _ = j.Close() })
	p.journal = j
	clock := newFakeClock(time.Unix(0, 0))
	p.clock = clock
	p.journalRetryBase = time.Second
	p.journalRetryMax = 30 * time.Second
	return p, backend, store, fstore, idx, j, log, clock
}

// startReplay поднимает replayer (без DLL и диспетчера — как в Start, но
// только журнальная горутина).
func startReplay(t *testing.T, p *Provider) context.CancelFunc {
	t.Helper()
	p.stopMu.Lock()
	p.stop = make(chan struct{})
	p.stopMu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	p.startJournalReplay(ctx, p.stopChan())
	return cancel
}

// TestJournalNotifyDeleteOfflineAcksError — U19 (blocked-style) + спека
// «Удаление офлайн»: rm известного плейсхолдера при недоступном hub —
// ровно один ACK_DELETE с кодом отказа (rm пользователя завершается
// ошибкой, локальная запись остаётся), backend/индекс не тронуты, журнал
// пуст (повтор — rm пользователя после восстановления; journal-delete
// остаётся для reconcile-(б) и ReplaceUploadWithDelete — краш-окно).
func TestJournalNotifyDeleteOfflineAcksError(t *testing.T) {
	p, backend, store, _, idx, j, _, _ := newJournalTestProvider(t)
	cancel := startReplay(t, p)
	defer cancel()

	if err := idx.Put(42, "/a.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	backend.mu.Lock()
	backend.files["/a.txt"] = []byte("data")
	backend.inodes["/a.txt"] = 42
	backend.deleteErr = syscall.EIO // hub недоступен
	backend.mu.Unlock()

	p.notifyDeletePath(filepath.Join(p.root, "a.txt"), 42, false, testConn, testTransfer, testRequest)

	if n := store.deleteAckCount(); n != 1 {
		t.Fatalf("ack'ов = %d, ожидается ровно 1", n)
	}
	if ack := store.lastDeleteAck(); ack.status != cfapi.StatusFromErrno(syscall.EIO) {
		t.Errorf("ack status = 0x%x, ожидается StatusFromErrno(EIO)", ack.status)
	}
	if len(backend.content("/a.txt")) == 0 {
		t.Fatal("backend-запись удалена при недоступном hub")
	}
	if _, ok := idx.Path(42); !ok {
		t.Fatal("индекс потерял запись")
	}
	if got := j.Len(); got != 0 {
		t.Fatalf("Len журнала = %d, ожидается 0 (локальный rm не удался — распространять нечего)", got)
	}
}

// TestJournalReplayUploadOffline — спека «Создание офлайн»: выгрузка при
// недоступном hub (отказ Flush — версия не подтверждена) уходит в журнал;
// после восстановления replayer выгружает, финализирует (replace-after-
// upload) и снимает операцию.
func TestJournalReplayUploadOffline(t *testing.T) {
	p, backend, _, fstore, idx, j, _, clock := newJournalTestProvider(t)
	cancel := startReplay(t, p)
	defer cancel()

	local := filepath.Join(p.root, "new.txt")
	data := patternBytes(100)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	backend.mu.Lock()
	backend.flushErr = syscall.EIO // hub недоступен: Flush отказывает
	backend.mu.Unlock()

	p.runIngest(context.Background(), ingestTask{fsPath: "/new.txt", local: local, key: "/new.txt"})

	// Операция в журнале, финализации не было (write-back выключен).
	if got := j.Len(); got != 1 {
		t.Fatalf("Len журнала = %d, ожидается 1", got)
	}
	if op := j.Ops()[0]; op.Type != OpUpload || op.Path != "/new.txt" {
		t.Fatalf("op = %+v, ожидается upload /new.txt", op)
	}
	if n := len(fstore.convertCalls()); n != 0 {
		t.Fatalf("финализация при отказавшем Flush: %d конверсий", n)
	}

	// Восстановление: повтор — выгрузка, replace-after-upload, Ack.
	backend.mu.Lock()
	backend.flushErr = 0
	backend.mu.Unlock()
	clock.advance(time.Second)
	waitFor(t, func() bool { return j.Len() == 0 })
	waitFor(t, func() bool {
		return backend.content("/new.txt") != nil && len(backend.content("/new.txt")) == len(data)
	})
	ino := backend.inodeOf("/new.txt")
	waitFor(t, func() bool {
		got, ok := idx.Path(ino)
		return ok && got == "/new.txt"
	})
	if n := len(fstore.convertCalls()); n != 1 {
		t.Errorf("конверсий после восстановления = %d, ожидается 1 (replace-after-upload)", n)
	}
}

// TestJournalSyncRootNeverExecuted — инвариант (задача 6.2): удаление sync
// root никогда не исполняется из журнала (гард против испорченного журнала;
// основной — гард notifyDeletePath).
func TestJournalSyncRootNeverExecuted(t *testing.T) {
	p, backend, _, _, _, _, _, _ := newJournalTestProvider(t)
	err := p.executeDeleteOp(context.Background(), &JournalOp{Type: OpDelete, Path: "/", Ino: 1})
	if !isPermanentOpError(err) {
		t.Fatalf("executeDeleteOp(/) = %v, ожидается перманентный отказ", err)
	}
	if backend.deletes != 0 || backend.rmdirs != 0 {
		t.Errorf("backend затронут: deletes=%d rmdirs=%d, ожидается 0/0", backend.deletes, backend.rmdirs)
	}
	// Подстраховка диспетчера: неизвестный тип — перманентное снятие.
	err = p.executeJournalOp(context.Background(), &JournalOp{Type: "bogus", Path: "/x"})
	if !isPermanentOpError(err) {
		t.Fatalf("executeJournalOp(bogus) = %v, ожидается перманентный отказ", err)
	}
}

// TestJournalDeleteENOENTAsSuccess — повтор удаления отсутствующей записи
// (ENOENT) считается исполненным: индекс чистится, ошибка nil.
func TestJournalDeleteENOENTAsSuccess(t *testing.T) {
	p, backend, _, _, idx, _, _, _ := newJournalTestProvider(t)
	if err := idx.Put(15, "/ghost.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	err := p.executeDeleteOp(context.Background(), &JournalOp{Type: OpDelete, Path: "/ghost.txt", Ino: 15})
	if err != nil {
		t.Fatalf("executeDeleteOp(ENOENT) = %v, ожидается nil", err)
	}
	if backend.deletes != 1 {
		t.Errorf("deletes = %d, ожидается 1 (попытка удаления была)", backend.deletes)
	}
	if _, ok := idx.Path(15); ok {
		t.Error("индекс не почищен после ENOENT-удаления")
	}
}

// TestJournalDeleteVerifiesInode — спека «Идентичность при повторе
// удаления» (fix-cfapi-events-echo-identity D8, задача 6.2): операция с
// ненулевым inode сверяет запись backend по пути. По пути в backend inode
// 42, операция несёт 41 — Delete не вызван, операция снята как исполненная,
// записи 41 в индексе нет; совпадающий inode и Ino == 0 — прежнее
// поведение (удаление по пути).
func TestJournalDeleteVerifiesInode(t *testing.T) {
	p, backend, _, _, idx, _, _, _ := newJournalTestProvider(t)
	backend.mu.Lock()
	backend.files["/x.txt"] = []byte("data")
	backend.inodes["/x.txt"] = 42
	backend.mu.Unlock()
	if err := idx.Put(41, "/x.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}

	// Чужой inode: удаления в backend нет, операция снята, запись 41 снята.
	err := p.executeDeleteOp(context.Background(), &JournalOp{Type: OpDelete, Path: "/x.txt", Ino: 41})
	if !isPermanentOpError(err) {
		t.Fatalf("executeDeleteOp = %v, ожидается перманентное снятие", err)
	}
	if n := backend.deletes; n != 0 {
		t.Errorf("deletes = %d, ожидается 0 (чужая запись backend не удаляется)", n)
	}
	if _, ok := idx.Path(41); ok {
		t.Error("устаревшая запись индекса 41 не удалена")
	}

	// Совпадающий inode — прежнее поведение: запись удалена в backend.
	if err := idx.Put(42, "/x.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	if err := p.executeDeleteOp(context.Background(), &JournalOp{Type: OpDelete, Path: "/x.txt", Ino: 42}); err != nil {
		t.Fatalf("executeDeleteOp(совпадающий inode) = %v, ожидается nil", err)
	}
	if n := backend.deletes; n != 1 {
		t.Errorf("deletes = %d, ожидается 1", n)
	}
	if _, ok := idx.Path(42); ok {
		t.Error("индекс не почищен после удаления")
	}
	if got := backend.content("/x.txt"); len(got) != 0 {
		t.Error("backend-запись не удалена")
	}

	// Нулевой inode операции — прежнее поведение по пути.
	backend.mu.Lock()
	backend.files["/y.txt"] = []byte("dd")
	backend.inodes["/y.txt"] = 43
	backend.mu.Unlock()
	if err := p.executeDeleteOp(context.Background(), &JournalOp{Type: OpDelete, Path: "/y.txt", Ino: 0}); err != nil {
		t.Fatalf("executeDeleteOp(Ino=0) = %v, ожидается nil", err)
	}
	if n := backend.deletes; n != 2 {
		t.Errorf("deletes = %d, ожидается 2", n)
	}
	if got := backend.content("/y.txt"); len(got) != 0 {
		t.Error("backend-запись не удалена при Ino=0")
	}
}

// TestJournalReplayRenameAndMkdir — повторы переименования и создания
// каталога: rename переносит записи индекса (каталог — с потомками),
// mkdir доводит локальный каталог до плейсхолдера.
func TestJournalReplayRenameAndMkdir(t *testing.T) {
	p, backend, _, fstore, idx, _, _, _ := newJournalTestProvider(t)
	ctx := context.Background()

	// rename каталога: индекс — сам каталог и потомки.
	backend.mu.Lock()
	backend.dirs["/odir"] = true
	backend.inodes["/odir"] = 5
	backend.dirs["/ndir"] = true
	backend.inodes["/ndir"] = 5 // rename в meta сохраняет inode
	backend.mu.Unlock()
	if err := idx.Put(5, "/odir"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	if err := idx.Put(6, "/odir/kid.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	err := p.executeRenameOp(ctx, &JournalOp{Type: OpRename, Path: "/odir", NewPath: "/ndir", Ino: 5, IsDir: true})
	if err != nil {
		t.Fatalf("executeRenameOp: %v", err)
	}
	if got, ok := idx.Path(5); !ok || got != "/ndir" {
		t.Errorf("idx.Path(5) = (%q, %v), ожидается /ndir", got, ok)
	}
	if got, ok := idx.Path(6); !ok || got != "/ndir/kid.txt" {
		t.Errorf("idx.Path(6) = (%q, %v), ожидается /ndir/kid.txt (RenamePrefix)", got, ok)
	}

	// rename файла: пере-резолв inode через backend Stat нового пути
	// (rename в meta сохраняет inode — как в подмене; индекс переносится).
	backend.mu.Lock()
	backend.files["/r2"] = []byte("x")
	backend.inodes["/r2"] = 11
	backend.mu.Unlock()
	if err := idx.Put(11, "/r2"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	if err := p.executeRenameOp(ctx, &JournalOp{Type: OpRename, Path: "/r2", NewPath: "/r3", Ino: 11}); err != nil {
		t.Fatalf("executeRenameOp file: %v", err)
	}
	if got, ok := idx.Path(11); !ok || got != "/r3" {
		t.Errorf("idx.Path(11) = (%q, %v), ожидается /r3", got, ok)
	}
	if _, ok := idx.LookupPath("/r2"); ok {
		t.Error("byPath старого пути файла не перенесён")
	}

	// mkdir: backend-каталог создан, локальный каталог сконвертирован.
	localDir := filepath.Join(p.root, "fresh")
	if err := os.Mkdir(localDir, 0o755); err != nil {
		t.Fatalf("mkdir local: %v", err)
	}
	if err := p.executeMkdirOp(ctx, &JournalOp{Type: OpMkdir, Path: "/fresh"}); err != nil {
		t.Fatalf("executeMkdirOp: %v", err)
	}
	if !backend.hasDir("/fresh") {
		t.Error("backend-каталог не создан")
	}
	converts := fstore.convertCalls()
	if len(converts) != 1 || !converts[0].isDir {
		t.Fatalf("конверсии = %+v, ожидается одна конверсия каталога", converts)
	}
	if converts[0].flags != cfapi.ConvertFlagMarkInSync {
		t.Errorf("флаги конверсии = 0x%x, ожидается MARK_IN_SYNC", converts[0].flags)
	}
	ino, _, _ := backend.Stat(noopCtx(), "/fresh")
	if _, ok := idx.Path(ino); !ok {
		t.Error("mkdir не попал в индекс")
	}
}

// --- Фикс-итерация 1 (ревью этапа 6) ---

// journalOpPaths — пути операций для сообщений об ошибках (Ops() возвращает
// указатели — %+v печатает адреса).
func journalOpPaths(ops []*JournalOp) []string {
	out := make([]string, 0, len(ops))
	for _, op := range ops {
		out = append(out, op.Type+":"+op.Path)
	}
	return out
}

// TestJournalDecomposeDirDelete — fix-1.2: удаление непустого каталога
// (ENOTEMPTY) декомпозируется — прямые потомки (по индексу) становятся
// ГОЛОВОЙ очереди, родитель переносится в хвост; после исполнения детей
// родитель удаляется. Живелока «голова блокирует очередь» нет.
func TestJournalDecomposeDirDelete(t *testing.T) {
	p, backend, _, _, idx, j, _ := notifyJournalTestProvider(t)
	ctx := context.Background()
	// backend: каталог с двумя файлами; индекс знает родителя и детей.
	backend.mu.Lock()
	backend.dirs["/big"] = true
	backend.inodes["/big"] = 30
	backend.files["/big/a.txt"] = []byte("1")
	backend.inodes["/big/a.txt"] = 31
	backend.files["/big/b.txt"] = []byte("2")
	backend.inodes["/big/b.txt"] = 32
	backend.mu.Unlock()
	for _, tc := range []struct {
		ino  uint64
		path string
	}{{30, "/big"}, {31, "/big/a.txt"}, {32, "/big/b.txt"}} {
		if err := idx.Put(tc.ino, tc.path); err != nil {
			t.Fatalf("idx.Put(%d): %v", tc.ino, err)
		}
	}
	if err := j.Add(JournalOp{Type: OpDelete, Path: "/big", Ino: 30, IsDir: true}); err != nil {
		t.Fatalf("Add: %v", err)
	}

	err := p.executeJournalOp(ctx, j.Ops()[0])
	if !errors.Is(err, errNeedsDecompose) {
		t.Fatalf("executeJournalOp = %v, ожидается errNeedsDecompose", err)
	}
	// Дети в голове (детерминированный порядок по пути), родитель в хвосту;
	// backend не тронут.
	ops := j.Ops()
	if len(ops) != 3 || ops[0].Path != "/big/a.txt" || ops[1].Path != "/big/b.txt" || ops[2].Path != "/big" {
		t.Fatalf("очередь = %v, ожидается [/big/a.txt /big/b.txt /big]", journalOpPaths(ops))
	}
	if !backend.hasDir("/big") {
		t.Error("родитель удалён до детей")
	}
	// Дети исполняются, затем родитель.
	for _, op := range ops {
		if err := p.executeJournalOp(ctx, op); err != nil {
			t.Fatalf("executeJournalOp(%s %s): %v", op.Type, op.Path, err)
		}
		if err := j.Ack(op); err != nil {
			t.Fatalf("Ack(%s): %v", op.Key(), err)
		}
	}
	if backend.hasDir("/big") {
		t.Error("каталог backend не удалён после декомпозиции")
	}
	if len(backend.content("/big/a.txt")) != 0 || len(backend.content("/big/b.txt")) != 0 {
		t.Error("потомки не удалены")
	}
	if _, ok := idx.Path(30); ok {
		t.Error("индекс родителя не почищен")
	}
	if j.Len() != 0 {
		t.Errorf("журнал = %+v, ожидается пуст", j.Ops())
	}
}

// TestJournalRotationNonBlocking — fix-1.2 (анти-livelock): отказавший оп
// переносится в хвост, остальные исполняются в том же проходе; восстановление
// доводит отказавший до исполнения (лимит ротаций на цикл не даёт ему
// блокировать остальных).
func TestJournalRotationNonBlocking(t *testing.T) {
	p, backend, _, _, idx, j, _ := notifyJournalTestProvider(t)
	clock := newFakeClock(time.Unix(0, 0))
	p.clock = clock
	p.journalRetryBase = time.Second
	cancel := startReplay(t, p)
	defer cancel()

	backend.mu.Lock()
	backend.files["/rot1.txt"] = []byte("a")
	backend.inodes["/rot1.txt"] = 50
	backend.files["/rot2.txt"] = []byte("b")
	backend.inodes["/rot2.txt"] = 51
	// Отказ удаления только rot1 (глобальный hub поднят — rot2 исполняется).
	backend.deleteErrPaths = map[string]syscall.Errno{"/rot1.txt": syscall.EIO}
	backend.mu.Unlock()
	if err := idx.Put(50, "/rot1.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	if err := idx.Put(51, "/rot2.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	if err := j.Add(JournalOp{Type: OpDelete, Path: "/rot1.txt", Ino: 50}); err != nil {
		t.Fatalf("Add rot1: %v", err)
	}
	if err := j.Add(JournalOp{Type: OpDelete, Path: "/rot2.txt", Ino: 51}); err != nil {
		t.Fatalf("Add rot2: %v", err)
	}
	// Первый проход: rot1 отказал и ушёл в хвост — rot2 исполнилась сразу
	// (не заблокирована головой).
	clock.advance(time.Second)
	waitFor(t, func() bool { return len(backend.content("/rot2.txt")) == 0 })
	if len(backend.content("/rot1.txt")) == 0 {
		t.Fatal("rot1 исполнена при недоступном hub")
	}
	if got := j.Len(); got != 1 {
		t.Fatalf("Len журнала = %d, ожидается 1 (rot2 ack, rot1 ждёт)", got)
	}
	// Восстановление: rot1 доводится (пара тактов — пауза повтора injectable).
	backend.mu.Lock()
	delete(backend.deleteErrPaths, "/rot1.txt")
	backend.mu.Unlock()
	for i := 0; i < 5; i++ {
		clock.advance(time.Second)
	}
	waitFor(t, func() bool { return j.Len() == 0 })
	waitFor(t, func() bool { return len(backend.content("/rot1.txt")) == 0 })
}

// TestJournalAckTsGuard — гвард Ack по ts: заменённая за время исполнения
// операция (повторный отказ обновил ts) не снимается; исполняется снимается
// только своя версия снапшота.
func TestJournalAckTsGuard(t *testing.T) {
	j, err := NewJournal(t.TempDir())
	if err != nil {
		t.Fatalf("NewJournal: %v", err)
	}
	defer j.Close()
	if err := j.Add(JournalOp{Type: OpUpload, Path: "/same.txt"}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	snapshot := j.Ops()[0]
	// Замена за время исполнения (тот же ключ, новый ts).
	if err := j.Add(JournalOp{Type: OpUpload, Path: "/same.txt"}); err != nil {
		t.Fatalf("Add replace: %v", err)
	}
	if err := j.Ack(snapshot); err != nil {
		t.Fatalf("Ack snapshot: %v", err)
	}
	if got := j.Len(); got != 1 {
		t.Fatalf("Len = %d, ожидается 1 (заменённая запись не снята гвардом ts)", got)
	}
	if j.Ops()[0].Ts == snapshot.Ts {
		t.Error("Ops[0] — старая версия (замена не сохранилась)")
	}
	// Свежая версия снимается своей записью.
	fresh := j.Ops()[0]
	if err := j.Ack(fresh); err != nil {
		t.Fatalf("Ack fresh: %v", err)
	}
	if got := j.Len(); got != 0 {
		t.Fatalf("Len = %d, ожидается 0", got)
	}
}

// eisdirBackend — стаб: Unlink отказывает EISDIR (тип записи по ошибке
// Unlink — IndexPathEntry не несёт IsDir), Rmdir работает (fix-1.6).
type eisdirBackend struct {
	*fakeIngestBackend
}

func (b *eisdirBackend) Delete(ctx meta.Context, path string) syscall.Errno {
	return syscall.EISDIR
}

// TestJournalDeleteEISDIRFallback — fix-1.6: op без IsDir, а запись —
// каталог: Unlink отказывает EISDIR → fallback Rmdir доводит удаление,
// индекс чистится.
func TestJournalDeleteEISDIRFallback(t *testing.T) {
	p, backend, _, _, idx, _, _ := notifyJournalTestProvider(t)
	p.ibackend = &eisdirBackend{fakeIngestBackend: backend}
	backend.mu.Lock()
	backend.dirs["/stubdir"] = true
	backend.inodes["/stubdir"] = 60
	backend.mu.Unlock()
	if err := idx.Put(60, "/stubdir"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}

	op := &JournalOp{Type: OpDelete, Path: "/stubdir", Ino: 60} // IsDir не известен
	if err := p.executeDeleteOp(context.Background(), op); err != nil {
		t.Fatalf("executeDeleteOp = %v, ожидается nil (fallback Rmdir)", err)
	}
	if backend.hasDir("/stubdir") {
		t.Error("каталог не удалён fallback'ом")
	}
	if _, ok := idx.Path(60); ok {
		t.Error("индекс не почищен")
	}
}

// TestJournalDecomposeForeignChildrenDropped — ре-чек (hot-loop): каталог
// непуст, но известных индексу потомков нет (чужой клиент создал запись
// внутри, U17) — декомпозировать нечего: перманентное снятие (Warn, запись
// сохраняется), НЕ errNeedsDecompose — иначе replayer крутился бы без
// бэкофа и без счётчиков ротаций (счётчики сбрасывались «чистыми» циклами).
func TestJournalDecomposeForeignChildrenDropped(t *testing.T) {
	p, backend, _, _, idx, j, _ := notifyJournalTestProvider(t)
	backend.mu.Lock()
	backend.dirs["/foreign"] = true
	backend.inodes["/foreign"] = 40
	backend.files["/foreign/other.txt"] = []byte("x") // чужая запись — в индексе НЕ известна
	backend.mu.Unlock()
	if err := idx.Put(40, "/foreign"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	op := &JournalOp{Type: OpDelete, Path: "/foreign", Ino: 40, IsDir: true}

	err := p.executeDeleteOp(context.Background(), op)
	if !isPermanentOpError(err) {
		t.Fatalf("executeDeleteOp = %v, ожидается перманентное снятие (no known children)", err)
	}
	if !backend.hasDir("/foreign") {
		t.Error("каталог backend удалён (запись должна сохраняться, fix-1.5)")
	}
	if _, ok := idx.Path(40); !ok {
		t.Error("индекс снят при перманентном отказе (воскрешение)")
	}
	if len(j.Ops()) != 0 {
		t.Errorf("декомпозиция поставила потомков: %+v, ожидается пусто", journalOpPaths(j.Ops()))
	}
}

// --- change cfapi-delete-dir-defer: отложенное удаление каталога ---

// TestJournalDeferredDirDecomposesKnownChildren — тест 2.4 (спека «В backend
// остались записи» → исполнение через журнал): каталог, отложенный live-веткой
// (ENOTEMPTY от Rmdir), декомпозируется replayer-механикой — известные дети
// исполняются из головы очереди (дети удаляются из backend), затем родитель;
// индекс и журнал дочищены.
func TestJournalDeferredDirDecomposesKnownChildren(t *testing.T) {
	p, backend, _, _, idx, j, _ := notifyJournalTestProvider(t)
	ctx := context.Background()
	// backend: непустой каталог; индекс знает родителя и обоих детей.
	backend.mu.Lock()
	backend.dirs["/deep"] = true
	backend.inodes["/deep"] = 100
	backend.files["/deep/a.txt"] = []byte("1")
	backend.inodes["/deep/a.txt"] = 101
	backend.files["/deep/b.txt"] = []byte("2")
	backend.inodes["/deep/b.txt"] = 102
	backend.mu.Unlock()
	for _, tc := range []struct {
		ino  uint64
		path string
	}{{100, "/deep"}, {101, "/deep/a.txt"}, {102, "/deep/b.txt"}} {
		if err := idx.Put(tc.ino, tc.path); err != nil {
			t.Fatalf("idx.Put(%d): %v", tc.ino, err)
		}
	}

	// Live-ветка: rm каталога — ENOTEMPTY → отложенная запись «по inode».
	p.notifyDeletePath(filepath.Join(p.root, "deep"), 100, true, testConn, testTransfer, testRequest)
	ops := j.Ops()
	if len(ops) != 1 || ops[0].Type != OpDelete || ops[0].Path != "/deep" || ops[0].Ino != 100 || !ops[0].IsDir {
		t.Fatalf("журнал после live-ветки = %+v, ожидается delete /deep ino=100 isDir=true", journalOpPaths(ops))
	}

	// Исполнение отложенной операции — декомпозиция: дети в голову (по пути),
	// родитель в хвост; backend не тронут.
	if err := p.executeJournalOp(ctx, ops[0]); !errors.Is(err, errNeedsDecompose) {
		t.Fatalf("executeJournalOp = %v, ожидается errNeedsDecompose", err)
	}
	ops = j.Ops()
	if len(ops) != 3 || ops[0].Path != "/deep/a.txt" || ops[1].Path != "/deep/b.txt" || ops[2].Path != "/deep" {
		t.Fatalf("очередь = %v, ожидается [/deep/a.txt /deep/b.txt /deep]", journalOpPaths(ops))
	}
	if !backend.hasDir("/deep") {
		t.Error("родитель удалён до детей")
	}
	// Дети удаляются из backend, затем родитель; индекс и журнал дочищены.
	for _, op := range ops {
		if err := p.executeJournalOp(ctx, op); err != nil {
			t.Fatalf("executeJournalOp(%s %s): %v", op.Type, op.Path, err)
		}
		if err := j.Ack(op); err != nil {
			t.Fatalf("Ack(%s): %v", op.Key(), err)
		}
	}
	if backend.hasDir("/deep") || len(backend.content("/deep/a.txt")) != 0 || len(backend.content("/deep/b.txt")) != 0 {
		t.Error("backend не дочищен после декомпозиции")
	}
	for _, ino := range []uint64{100, 101, 102} {
		if _, ok := idx.Path(ino); ok {
			t.Errorf("индекс не почищен: ino=%d", ino)
		}
	}
	if j.Len() != 0 {
		t.Errorf("журнал = %+v, ожидается пуст", journalOpPaths(j.Ops()))
	}
}

// TestJournalDeferredDirForeignTerminalWithinAttempts — тест 2.5 (спека
// «Только чужие записи»): отложенный каталог, в backend которого записи,
// неизвестные индексу, — терминально не позднее ingestRemoveAttempts (5)
// попыток (replayer + фейковые часы), чужая запись и каталог целы, Warn
// delete_dir_foreign_left.
func TestJournalDeferredDirForeignTerminalWithinAttempts(t *testing.T) {
	p, backend, store, _, idx, j, _ := notifyJournalTestProvider(t)
	hook := &logCapture{}
	logger.AddHook(hook)
	clock := newFakeClock(time.Unix(0, 0))
	p.clock = clock
	p.journalRetryBase = time.Second
	cancel := startReplay(t, p)
	defer cancel()

	backend.mu.Lock()
	backend.dirs["/foreign"] = true
	backend.inodes["/foreign"] = 110
	backend.files["/foreign/stranger.txt"] = []byte("foreign data") // чужая запись — индекс её не знает
	backend.inodes["/foreign/stranger.txt"] = 111
	backend.mu.Unlock()
	if err := idx.Put(110, "/foreign"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}

	// Live-ветка: rm каталога — ACK StatusSuccess + отложенная запись.
	p.notifyDeletePath(filepath.Join(p.root, "foreign"), 110, true, testConn, testTransfer, testRequest)
	if n := store.deleteAckCount(); n != 1 || store.lastDeleteAck().status != cfapi.StatusSuccess {
		t.Fatalf("live-ветка: ack'ов = %d, ожидается 1 со StatusSuccess", store.deleteAckCount())
	}
	if j.Len() != 1 {
		t.Fatalf("журнал после live-ветки = %+v, ожидается одна запись", journalOpPaths(j.Ops()))
	}

	// Replayer: первый проход — ENOTEMPTY → декомпозировать нечего →
	// перманентное снятие (1 попытка ≤ 5), журнал пуст.
	clock.advance(time.Second)
	waitFor(t, func() bool { return j.Len() == 0 })
	if n := hook.count("delete_dir_foreign_left"); n < 1 {
		t.Errorf("маркеров delete_dir_foreign_left = %d, ожидается >= 1", n)
	}
	// Чужая запись и каталог целы (data-safety: неведомое не удаляется);
	// запись индекса сохранена (консистентно с fix-1.5 — воскрешение при
	// сверке принято владельцем).
	if !backend.hasDir("/foreign") || len(backend.content("/foreign/stranger.txt")) == 0 {
		t.Error("чужие записи backend повреждены")
	}
	if _, ok := idx.Path(110); !ok {
		t.Error("запись индекса снята (должна сохраняться при перманентном отказе)")
	}
	// Попыток удаления (live Rmdir + журнальные Delete/Rmdir) — не больше пяти.
	if attempts := backend.deletes + backend.rmdirs; attempts > ingestRemoveAttempts {
		t.Errorf("попыток удаления = %d, ожидается <= %d (терминальность)", attempts, ingestRemoveAttempts)
	}
}

// TestJournalDeleteVerifiesInodeDir — тест 2.6 (спека «Путь переиспользован»):
// identity-гарт executeDeleteOp общий и для каталогов — отложенная операция
// IsDir:true против backend-записи с другой инодой снимается перманентно,
// записи backend (переиспользованный каталог пользователя с его содержимым)
// не удаляются, устаревшая запись индекса снимается.
func TestJournalDeleteVerifiesInodeDir(t *testing.T) {
	p, backend, _, _, idx, j, _ := notifyJournalTestProvider(t)
	// Путь занят НОВЫМ каталогом пользователя (другая инода) с содержимым.
	backend.mu.Lock()
	backend.dirs["/reused"] = true
	backend.inodes["/reused"] = 99
	backend.files["/reused/user-file.txt"] = []byte("new owner data")
	backend.inodes["/reused/user-file.txt"] = 112
	backend.mu.Unlock()
	if err := idx.Put(98, "/reused"); err != nil { // устаревшая запись — инода отложенного каталога
		t.Fatalf("idx.Put: %v", err)
	}

	op := &JournalOp{Type: OpDelete, Path: "/reused", Ino: 98, IsDir: true}
	err := p.executeDeleteOp(context.Background(), op)
	if !isPermanentOpError(err) {
		t.Fatalf("executeDeleteOp = %v, ожидается перманентное снятие (identity)", err)
	}
	if backend.deletes != 0 || backend.rmdirs != 0 {
		t.Errorf("backend затронут: deletes=%d rmdirs=%d, ожидается 0/0 (чужой каталог не удаляется)", backend.deletes, backend.rmdirs)
	}
	if !backend.hasDir("/reused") || len(backend.content("/reused/user-file.txt")) == 0 {
		t.Error("переиспользованный каталог пользователя повреждён")
	}
	if _, ok := idx.Path(98); ok {
		t.Error("устаревшая запись индекса 98 не снята")
	}
	if len(j.Ops()) != 0 {
		t.Errorf("журнал = %+v, ожидается пуст (декомпозиция не должна была запуститься)", journalOpPaths(j.Ops()))
	}
}

// TestPermanentJournalErrnoExdev — EXDEV (cross-company отказ платформы,
// «different disk drive») перманентен: повтор невозможен (живой кейс 27.11,
// AgioDrive9/facility: watcher-событие walk-каталога чужой компании →
// mkdir → EXDEV → вечный retry журнала до фикса).
func TestPermanentJournalErrnoExdev(t *testing.T) {
	if !permanentJournalErrno(syscall.EXDEV) {
		t.Fatal("EXDEV классифицирован транзиентным — cross-company отказ будет ретраиться вечно")
	}
	for _, eno := range []syscall.Errno{syscall.EACCES, syscall.EPERM, syscall.ENOTEMPTY} {
		if got := permanentJournalErrno(eno); got != (eno != syscall.ENOTEMPTY) {
			t.Fatalf("permanentJournalErrno(%v) = %v", eno, got)
		}
	}
	if permanentJournalErrno(syscall.EIO) {
		t.Fatal("EIO классифицирован перманентным — недоступный hub должен ретраиться")
	}
}

// --- change fix-cfapi-replay-idempotency: идемпотентность журнала на диске,
// --- намерение выгрузки, финализирующий повтор, гвард регресса ---

// countJournalLines — число строк в файле журнала (помощник тестов
// идемпотентности на диске, change fix-cfapi-replay-idempotency, группа 1).
func countJournalLines(t *testing.T, j *Journal) int {
	t.Helper()
	b, err := os.ReadFile(j.path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatalf("ReadFile %s: %v", j.path, err)
	}
	s := strings.TrimRight(string(b), "\n")
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}

// TestJournalAddDuplicateKeySingleLine — задача 1.1: N (N ≥ 2) вызовов Add
// с тем же ключом и содержимым дают в файле ОДНУ строку (идемпотентный
// append, D4) при Len() == 1; изменение содержимого (квитанция) строку
// дописывает.
func TestJournalAddDuplicateKeySingleLine(t *testing.T) {
	j, err := NewJournal(t.TempDir())
	if err != nil {
		t.Fatalf("NewJournal: %v", err)
	}
	defer j.Close()
	op := JournalOp{Type: OpUpload, Path: "/dup.txt"}
	for i := 0; i < 5; i++ {
		if err := j.Add(op); err != nil {
			t.Fatalf("Add #%d: %v", i, err)
		}
	}
	if got := j.Len(); got != 1 {
		t.Fatalf("Len = %d, ожидается 1", got)
	}
	if n := countJournalLines(t, j); n != 1 {
		t.Errorf("строк в файле = %d, ожидается 1 (повторы того же содержимого не пишутся)", n)
	}
	// Изменение содержимого (поля кроме Ts) — строка дописывается.
	if err := j.Add(JournalOp{Type: OpUpload, Path: "/dup.txt", NewPath: "/dup2.txt"}); err != nil {
		t.Fatalf("Add changed: %v", err)
	}
	if n := countJournalLines(t, j); n != 2 {
		t.Errorf("строк после изменения содержимого = %d, ожидается 2", n)
	}
	// Повтор прежнего содержимого: последняя строка ключа на диске — версия
	// с NewPath, содержимое отличается — строка дописывается (дедупликация
	// сверяется с ПОСЛЕДНЕЙ строкой ключа, design.md D4).
	if err := j.Add(op); err != nil {
		t.Fatalf("Add back: %v", err)
	}
	if n := countJournalLines(t, j); n != 3 {
		t.Errorf("строк после возврата прежнего содержимого = %d, ожидается 3", n)
	}
	// И повтор текущего содержимого — снова не пишется.
	if err := j.Add(op); err != nil {
		t.Fatalf("Add repeat: %v", err)
	}
	if n := countJournalLines(t, j); n != 3 {
		t.Errorf("строк после повтора текущего содержимого = %d, ожидается 3", n)
	}
}

// TestJournalLoadCompactsDuplicates — задача 1.2 (сценарий «Загрузка файла с
// дублями»): файл с 214 606 строками upload на 290 ключах и битой строкой
// загружается в 290 операций, после NewJournal в файле 290 строк, в логе
// маркер journal_load_compact.
func TestJournalLoadCompactsDuplicates(t *testing.T) {
	dir := t.TempDir()
	const keys = 290
	const lines = 214606
	keyPaths := make([]string, keys)
	lineStrs := make([]string, keys)
	for i := 0; i < keys; i++ {
		keyPaths[i] = fmt.Sprintf("/k%03d.txt", i)
		lineStrs[i] = fmt.Sprintf(`{"type":"upload","path":%q,"ts":%d}`, keyPaths[i], i+1)
	}
	var sb strings.Builder
	sb.Grow((lines + 1) * 48)
	for i := 0; i < lines; i++ {
		sb.WriteString(lineStrs[i%keys])
		sb.WriteByte('\n')
	}
	sb.WriteString("not-json-at-all\n") // битая строка (обрыв/повреждение)
	if err := os.WriteFile(filepath.Join(dir, opsJournalName), []byte(sb.String()), 0o644); err != nil {
		t.Fatalf("write journal: %v", err)
	}
	hook := &logCapture{}
	logger.AddHook(hook)

	j, err := NewJournal(dir)
	if err != nil {
		t.Fatalf("NewJournal: %v", err)
	}
	defer j.Close()

	if got := j.Len(); got != keys {
		t.Fatalf("Len = %d, ожидается %d операций", got, keys)
	}
	if n := countJournalLines(t, j); n != keys {
		t.Errorf("строк в файле после загрузки = %d, ожидается %d (компакция при загрузке)", n, keys)
	}
	if c := hook.count("journal_load_compact"); c < 1 {
		t.Errorf("маркеров journal_load_compact = %d, ожидается >= 1", c)
	}
	ops := j.Ops()
	if ops[0].Key() != OpUpload+":"+keyPaths[0] || ops[keys-1].Key() != OpUpload+":"+keyPaths[keys-1] {
		t.Errorf("порядок операций нарушен: первый %q, последний %q", ops[0].Key(), ops[keys-1].Key())
	}
}

// TestJournalCompactThresholdBoundsLines — задача 1.3 (сценарий «Порог
// строк»): после принудительного превышения порога файл содержит по одной
// строке на ожидающую операцию (компакция в цикле replayer'а).
func TestJournalCompactThresholdBoundsLines(t *testing.T) {
	p, backend, _, _, _, j, _, clock := newJournalTestProvider(t)
	local1 := filepath.Join(p.root, "thr1.txt")
	local2 := filepath.Join(p.root, "thr2.txt")
	for _, lp := range []string{local1, local2} {
		if err := os.WriteFile(lp, []byte("data"), 0o644); err != nil {
			t.Fatalf("write local: %v", err)
		}
	}
	backend.mu.Lock()
	backend.flushErr = syscall.EIO // операции отказывают — остаются ожидающими
	backend.mu.Unlock()
	if err := j.Add(JournalOp{Type: OpUpload, Path: "/thr1.txt"}); err != nil {
		t.Fatalf("Add thr1: %v", err)
	}
	if err := j.Add(JournalOp{Type: OpUpload, Path: "/thr2.txt"}); err != nil {
		t.Fatalf("Add thr2: %v", err)
	}
	// Принудительное превышение порога (строки дописаны «прежде»).
	j.mu.Lock()
	j.linesSinceCompact = journalCompactThreshold + 1
	j.mu.Unlock()

	cancel := startReplay(t, p)
	defer cancel()
	clock.advance(time.Second)
	waitFor(t, func() bool { return j.LinesSinceCompact() == 0 })

	if got := j.Len(); got != 2 {
		t.Fatalf("Len = %d, ожидается 2 (операции остались ожидающими)", got)
	}
	if n := countJournalLines(t, j); n != 2 {
		t.Errorf("строк в файле = %d, ожидается 2 (по одной на ожидающую операцию)", n)
	}
}

// TestJournalReplayFailuresDoNotGrowFile — задача 1.3 (сценарий «N отказов —
// одна строка»): отказующая операция при N повторах replayer'а даёт одну
// строку на ключ (идемпотентный append вместо «строка на попытку»);
// восстановление доводит операции и уплотняет файл до пустого.
func TestJournalReplayFailuresDoNotGrowFile(t *testing.T) {
	p, backend, _, _, _, j, _, clock := newJournalTestProvider(t)
	for _, name := range []string{"/fail1.txt", "/fail2.txt"} {
		if err := os.WriteFile(filepath.Join(p.root, strings.TrimPrefix(name, "/")), []byte("data"), 0o644); err != nil {
			t.Fatalf("write local: %v", err)
		}
		if err := j.Add(JournalOp{Type: OpUpload, Path: name}); err != nil {
			t.Fatalf("Add %s: %v", name, err)
		}
	}
	backend.mu.Lock()
	backend.flushErr = syscall.EIO // hub недоступен: Flush отказывает
	backend.mu.Unlock()

	cancel := startReplay(t, p)
	defer cancel()
	for i := 0; i < 12; i++ {
		clock.advance(time.Second) // серия проходов replayer'а с отказами
	}
	if n := countJournalLines(t, j); n != 2 {
		t.Errorf("строк в файле после N отказов = %d, ожидается 2 (по одной на ключ)", n)
	}
	if got := j.Len(); got != 2 {
		t.Errorf("Len = %d, ожидается 2", got)
	}

	// Восстановление: операции исполняются, журнал уплотняется до пустого.
	backend.mu.Lock()
	backend.flushErr = 0
	backend.mu.Unlock()
	for i := 0; i < 5; i++ {
		clock.advance(time.Second)
	}
	waitFor(t, func() bool { return j.Len() == 0 })
	if n := countJournalLines(t, j); n != 0 {
		t.Errorf("строк в файле после восстановления = %d, ожидается 0", n)
	}
}

// TestJournalReplaySkipsInFlightUpload — задача 2.3 (сценарий «Replayer и
// идущая выгрузка»): replayer выбирает OpUpload пути с идущей выгрузкой —
// вторая задача не запускается (errUploadInFlight — пауза цикла), Warn
// «moved to tail» и счётчик ротаций не используются, операция остаётся;
// после завершения выгрузки снимается её же задачей.
func TestJournalReplaySkipsInFlightUpload(t *testing.T) {
	p, backend, _, _, _, j, log, clock := newJournalTestProvider(t)
	hook := &logCapture{}
	logger.AddHook(hook)
	local := filepath.Join(p.root, "inflight.txt")
	data := patternBytes(64)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	wg := make(chan struct{})
	backend.mu.Lock()
	backend.writeGate = wg // первая запись блокируется — выгрузка «в полёте»
	backend.mu.Unlock()

	done := make(chan error, 1)
	go func() {
		done <- p.runIngest(context.Background(), ingestTask{fsPath: "/inflight.txt", local: local, key: "/inflight.txt"})
	}()
	waitFor(t, func() bool { return containsKind(log, "create") })

	cancel := startReplay(t, p)
	defer cancel()
	// Пауза цикла replayer'а логируется Debug'ом (design.md Execution Flow 2)
	// — тест поднимает уровень логгера для наблюдаемости.
	prevLevel := logger.Level
	logger.SetLevel(logrus.DebugLevel)
	defer logger.SetLevel(prevLevel)
	clock.advance(time.Second)
	waitFor(t, func() bool { return hook.count("upload in flight") >= 1 })

	if n := backend.creates; n != 1 {
		t.Errorf("creates = %d, ожидается 1 (вторая задача выгрузки не запускается)", n)
	}
	if got := j.Len(); got != 1 {
		t.Errorf("Len журнала = %d, ожидается 1 (операция остаётся)", got)
	}
	if c := hook.count("moved to tail"); c != 0 {
		t.Errorf("Warn «moved to tail» = %d, ожидается 0 (errUploadInFlight — пауза без ротаций)", c)
	}

	// Выгрузка завершается — операция снимается её же задачей.
	close(wg)
	if err := <-done; err != nil {
		t.Fatalf("runIngest = %v, ожидается nil", err)
	}
	waitFor(t, func() bool { return j.Len() == 0 })
	if n := backend.creates; n != 1 {
		t.Errorf("creates после завершения = %d, ожидается 1 (повторной выгрузки не было)", n)
	}
}

// TestJournalReplayShorterStaleSourceRefused — задача 4.1 (сценарий «Replay с
// коротким устаревшим источником»): повтор журнала с источником короче записи
// backend и не новее её по mtime снимается без записи в backend; в логе Warn
// с путём и маркером upload-guard-refused reason=version-regression.
func TestJournalReplayShorterStaleSourceRefused(t *testing.T) {
	p, backend, _, _, _, j, _, _ := newJournalTestProvider(t)
	hook := &logCapture{}
	logger.AddHook(hook)
	p.backend = &fakeBackend{dirs: map[string][]BackendEntry{
		"/": {{Name: "stale.bin", Inode: 21, Size: 1 << 30, MtimeSec: 100, MtimeNsec: 0}},
	}}
	local := filepath.Join(p.root, "stale.bin")
	if err := os.WriteFile(local, patternBytes(1<<26), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	mt := time.Unix(99, 0)
	if err := os.Chtimes(local, mt, mt); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	backend.mu.Lock()
	backend.files["/stale.bin"] = patternBytes(1 << 20)
	backend.inodes["/stale.bin"] = 21
	backend.mu.Unlock()
	if err := j.Add(JournalOp{Type: OpUpload, Path: "/stale.bin"}); err != nil {
		t.Fatalf("Add: %v", err)
	}

	if err := p.executeUploadOp(context.Background(), j.Ops()[0]); err != nil {
		t.Fatalf("executeUploadOp = %v, ожидается nil (гвард снимает без отказа)", err)
	}
	if got := j.Len(); got != 0 {
		t.Errorf("Len журнала = %d, ожидается 0 (операция снята с учёта)", got)
	}
	if n := backend.creates + backend.opens; n != 0 {
		t.Errorf("Create/OpenWrite вызваны: %d, ожидается 0 (без записи в backend)", n)
	}
	if got := len(backend.content("/stale.bin")); got != 1<<20 {
		t.Errorf("размер записи backend = %d, ожидается %d (не тронута)", got, 1<<20)
	}
	if c := hook.count("upload-guard-refused reason=version-regression"); c != 1 {
		t.Errorf("маркеров version-regression = %d, ожидается 1", c)
	}
	if c := hook.count("/stale.bin"); c < 1 {
		t.Errorf("путь отсутствует в строке отказа")
	}
}

// TestJournalReplayLongerSourceUploads — задача 4.1 (сценарий «Replay
// достраивает частичную регистрацию»): источник длиннее записи backend —
// выгрузка выполняется, запись получает размер источника.
func TestJournalReplayLongerSourceUploads(t *testing.T) {
	p, backend, _, fstore, _, j, _, _ := newJournalTestProvider(t)
	hook := &logCapture{}
	logger.AddHook(hook)
	p.backend = &fakeBackend{dirs: map[string][]BackendEntry{
		"/": {{Name: "longer.bin", Inode: 22, Size: 1 << 20, MtimeSec: 100, MtimeNsec: 0}},
	}}
	local := filepath.Join(p.root, "longer.bin")
	data := patternBytes(1 << 22)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	backend.mu.Lock()
	backend.files["/longer.bin"] = patternBytes(1 << 20) // частичная регистрация
	backend.inodes["/longer.bin"] = 22
	backend.mu.Unlock()
	if err := j.Add(JournalOp{Type: OpUpload, Path: "/longer.bin"}); err != nil {
		t.Fatalf("Add: %v", err)
	}

	if err := p.executeUploadOp(context.Background(), j.Ops()[0]); err != nil {
		t.Fatalf("executeUploadOp = %v, ожидается nil", err)
	}
	waitFor(t, func() bool { return j.Len() == 0 })
	if got := backend.content("/longer.bin"); !bytes.Equal(got, data) {
		t.Errorf("запись backend = %d байт, ожидается %d (достроена)", len(got), len(data))
	}
	if n := len(fstore.convertCalls()); n != 1 {
		t.Errorf("конверсий = %d, ожидается 1 (финализация выполнена)", n)
	}
	if c := hook.count("version-regression"); c != 0 {
		t.Errorf("маркер version-regression при длинном источнике: %d, ожидается 0", c)
	}
}

// flushedOpFixture — стенд «оборванная финализация»: запись backend с
// подтверждённым содержимым, локальный файл с метаданными квитанции,
// операция журнала с квитанцией (Flushed). Возвращает операцию для повтора.
func flushedOpFixture(t *testing.T, p *Provider, backend *fakeIngestBackend, lister *fakeBackend, name string, data []byte, mt time.Time) *JournalOp {
	t.Helper()
	backend.mu.Lock()
	backend.files[name] = append([]byte(nil), data...)
	backend.inodes[name] = 30
	backend.mu.Unlock()
	base := path.Base(name)
	dir := path.Dir(name)
	lister.dirs[dir] = append(lister.dirs[dir], BackendEntry{Name: base, Inode: 30, Size: int64(len(data)), MtimeSec: 1700000100, MtimeNsec: 0})
	local := localJoin(p.root, name)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	if err := os.Chtimes(local, mt, mt); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	op := flushedUploadOp(name, int64(len(data)), mt)
	if err := p.journal.Add(op); err != nil {
		t.Fatalf("Add flushed op: %v", err)
	}
	// Снимок с присвоенным Add'ом Ts (гвард Ack сличает ts снапшота).
	added, ok := p.journal.Pending(OpUpload, name)
	if !ok {
		t.Fatal("flushed-операция не в журнале")
	}
	return added
}

// TestJournalReplayFlushedOpFinalizesWithoutUpload — задача 4.3 (сценарий
// «Финализация не завершена до остановки», «Обрыв выгрузки»): replay
// операции с квитанцией при совпадении источника и записи backend не
// вызывает Create/OpenWrite/Pwrite/Truncate/Flush — только финализацию;
// операция снимается с учёта.
func TestJournalReplayFlushedOpFinalizesWithoutUpload(t *testing.T) {
	p, backend, _, fstore, _, j, log, _ := newJournalTestProvider(t)
	hook := &logCapture{}
	logger.AddHook(hook)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{"/": {}}}
	p.backend = lister
	mt := time.Unix(1700000100, 500)
	data := patternBytes(256)
	op := flushedOpFixture(t, p, backend, lister, "/fl.txt", data, mt)

	opsBefore := log.snapshot()
	convertsBefore := len(fstore.convertCalls())
	if err := p.executeUploadOp(context.Background(), op); err != nil {
		t.Fatalf("executeUploadOp = %v, ожидается nil", err)
	}
	delta := log.snapshot()[len(opsBefore):]
	for _, k := range delta {
		if kind := strings.SplitN(k, ":", 2)[0]; kind == "create" || kind == "open" || kind == "write" || kind == "truncate" || kind == "flush" {
			t.Errorf("обращение записи к backend при финализирующем повторе: %q", k)
		}
	}
	if n := len(fstore.convertCalls()) - convertsBefore; n != 1 {
		t.Errorf("конверсий = %d, ожидается 1 (финализация выполнена)", n)
	}
	if c := hook.count("journal_upload_noop"); c < 1 {
		t.Errorf("маркеров journal_upload_noop = %d, ожидается >= 1", c)
	}
	// Повтор исполнен — операция снимается с учёта.
	if err := j.Ack(op); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	if got := j.Len(); got != 0 {
		t.Errorf("Len журнала = %d, ожидается 0", got)
	}
}

// TestJournalReplaySecondPassNoop — задача 4.3 (сценарий «Второй проход»):
// повтор операции с квитанцией после завершённой финализации — обращений
// записи к backend нет, новых строк в журнале нет, маркер
// journal_upload_noop.
func TestJournalReplaySecondPassNoop(t *testing.T) {
	p, backend, store, fstore, _, j, log, _ := newJournalTestProvider(t)
	hook := &logCapture{}
	logger.AddHook(hook)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{"/": {}}}
	p.backend = lister
	mt := time.Unix(1700000100, 500)
	data := patternBytes(256)
	name := "/noop.bin"
	_ = flushedOpFixture(t, p, backend, lister, name, data, mt)
	local := localJoin(p.root, name)
	// Модель фильтра: после завершённой финализации путь — плейсхолдер
	// in-sync с приведённым объявленным размером.
	store.setStandard(local, cfapi.InSyncStateInSync)
	store.setFacts(local, placeholderFacts{Declared: int64(len(data)), InSync: true})
	fstore.local[local] = true

	// Проход 1: финализирующий повтор завершает финализацию.
	op, ok := j.Pending(OpUpload, name)
	if !ok {
		t.Fatal("операция с квитанцией не в журнале")
	}
	if err := p.executeUploadOp(context.Background(), op); err != nil {
		t.Fatalf("проход 1: executeUploadOp = %v", err)
	}
	if err := j.Ack(op); err != nil {
		t.Fatalf("проход 1: Ack: %v", err)
	}
	if n := len(fstore.convertCalls()); n != 0 {
		t.Errorf("проход 1: конверсий = %d, ожидается 0 (путь уже плейсхолдер — SetInSync)", n)
	}

	// Проход 2: операция осталась в журнале (оборван между финализацией и
	// Ack) — ни одного обращения записи к backend, новых строк нет.
	if err := j.Add(flushedUploadOp(name, int64(len(data)), mt)); err != nil {
		t.Fatalf("проход 2: Add: %v", err)
	}
	op2, ok := j.Pending(OpUpload, name)
	if !ok {
		t.Fatal("проход 2: операция не в журнале")
	}
	deltaStart := len(log.snapshot())
	if err := p.executeUploadOp(context.Background(), op2); err != nil {
		t.Fatalf("проход 2: executeUploadOp = %v", err)
	}
	if err := j.Ack(op2); err != nil {
		t.Fatalf("проход 2: Ack: %v", err)
	}
	for _, k := range log.snapshot()[deltaStart:] {
		if kind := strings.SplitN(k, ":", 2)[0]; kind == "create" || kind == "open" || kind == "write" || kind == "truncate" || kind == "flush" {
			t.Errorf("проход 2: обращение записи к backend: %q", k)
		}
	}
	if got := countJournalLines(t, j); got != 0 {
		t.Errorf("строк в файле после второго прохода = %d, ожидается 0", got)
	}
	if c := hook.count("journal_upload_noop"); c < 2 {
		t.Errorf("маркеров journal_upload_noop = %d, ожидается >= 2 (по одному на проход)", c)
	}
}

// TestJournalReplayFlushedOpChangedSourceUploads — задача 4.3 (сценарии
// «Файл изменён после подтверждения»/«Запись backend изменилась»): квитанция
// не совпала с источником — обычный путь выгрузки под гвардами (данные
// пишутся заново).
func TestJournalReplayFlushedOpChangedSourceUploads(t *testing.T) {
	p, backend, _, fstore, _, j, _, _ := newJournalTestProvider(t)
	hook := &logCapture{}
	logger.AddHook(hook)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{"/": {}}}
	p.backend = lister
	mt := time.Unix(1700000100, 500)
	data := patternBytes(256)
	name := "/changed.bin"
	_ = flushedOpFixture(t, p, backend, lister, name, data, mt)
	// Источник изменён после подтверждения: размер отличен от квитанции.
	newData := patternBytes(512)
	local := localJoin(p.root, name)
	if err := os.WriteFile(local, newData, 0o644); err != nil {
		t.Fatalf("write changed local: %v", err)
	}

	op, ok := j.Pending(OpUpload, name)
	if !ok {
		t.Fatal("операция с квитанцией не в журнале")
	}
	if err := p.executeUploadOp(context.Background(), op); err != nil {
		t.Fatalf("executeUploadOp = %v, ожидается nil", err)
	}
	waitFor(t, func() bool { return j.Len() == 0 })
	if got := backend.content(name); !bytes.Equal(got, newData) {
		t.Errorf("запись backend = %d байт, ожидается %d (обычный путь выгрузки)", len(got), len(newData))
	}
	if n := len(fstore.convertCalls()); n != 1 {
		t.Errorf("конверсий = %d, ожидается 1", n)
	}
	if c := hook.count("journal_upload_noop"); c != 0 {
		t.Errorf("маркер journal_upload_noop при обычном пути: %d, ожидается 0", c)
	}
}

// TestJournalHasOpsForAndUnder — гарды применителя событий
// (add-cfapi-events-consumer, задача 4.1, design.md D3/D4): HasOpsFor —
// ЛЮБАЯ операция журнала по пути (регистр не учитывается — ключи журнала в
// нижнем регистре), HasOpsUnder — операция на каталог, сам этот путь или
// потомков (семантика префикса RenamePrefix/DeletePrefix: каталог включён).
func TestJournalHasOpsForAndUnder(t *testing.T) {
	dir := t.TempDir()
	j, err := NewJournal(dir)
	if err != nil {
		t.Fatalf("NewJournal: %v", err)
	}
	defer j.Close()
	for _, op := range []JournalOp{
		{Type: OpUpload, Path: "/a/b.txt"},
		{Type: OpDelete, Path: "/dir/child"},
		{Type: OpMkdir, Path: "/other"},
	} {
		if err := j.Add(op); err != nil {
			t.Fatalf("Add %s %s: %v", op.Type, op.Path, err)
		}
	}

	// HasOpsFor: любой тип по пути, регистронезависимо.
	if !j.HasOpsFor("/a/b.txt") {
		t.Error("HasOpsFor не нашёл выгрузку /a/b.txt")
	}
	if !j.HasOpsFor("/A/B.TXT") {
		t.Error("HasOpsFor чувствителен к регистру пути")
	}
	if !j.HasOpsFor("/dir/child") {
		t.Error("HasOpsFor не нашёл удаление /dir/child")
	}
	if j.HasOpsFor("/a") {
		t.Error("HasOpsFor нашёл путь-префикс /a (нужно точное совпадение)")
	}
	if j.HasOpsFor("/a/b.txt.lock") {
		t.Error("HasOpsFor нашёл чужой путь с тем же префиксом")
	}

	// HasOpsUnder: каталог, сам путь и потомки.
	if !j.HasOpsUnder("/dir") {
		t.Error("HasOpsUnder не нашёл операцию под /dir")
	}
	if !j.HasOpsUnder("/DIR") {
		t.Error("HasOpsUnder чувствителен к регистру префикса")
	}
	if !j.HasOpsUnder("/dir/child") {
		t.Error("HasOpsUnder не включает сам путь")
	}
	if !j.HasOpsUnder("/") {
		t.Error("HasOpsUnder(/) не нашёл ни одной операции")
	}
	if j.HasOpsUnder("/a/b") {
		t.Error("HasOpsUnder нашёл операцию, не попадающую в префикс")
	}

	// Пустой журнал — оба гарда отрицательны.
	empty, err := NewJournal(t.TempDir())
	if err != nil {
		t.Fatalf("NewJournal empty: %v", err)
	}
	defer empty.Close()
	if empty.HasOpsFor("/a/b.txt") || empty.HasOpsUnder("/") {
		t.Error("пустой журнал дал положительный гард")
	}
}

// goneReasonCount — точное число строк исхода reason=source_gone (строки
// reason=source_gone_no_entry / reason=source_gone_listing_failed содержат
// подстроку reason=source_gone — вычитаются).
func goneReasonCount(hook *logCapture) int {
	return hook.count("reason=source_gone") - hook.count("reason=source_gone_no_entry") - hook.count("reason=source_gone_listing_failed")
}

// permFailLister — листинг с перманентным отказом (для ветки
// source_gone_listing_failed).
type permFailLister struct{}

func (permFailLister) List(ctx context.Context, dir string) ([]BackendEntry, error) {
	return nil, &permanentListError{err: errFake("fake: 404 gone")}
}

// TestJournalReplaySourceGoneQueuesDelete — спека «Очистка записи
// неподтверждённой выгрузки при исчезновении источника» (change
// fix-cfapi-write-meta-create, D5): повтор OpUpload без квитанции при
// отсутствующем источнике — листинг родителя hub; запись-файл → замена на
// удаление по inode (Warn reason=source_gone); записи нет / имя занято
// каталогом → снятие (INFO reason=source_gone_no_entry); транзиентная
// ошибка листинга → операция остаётся; перманентная → снятие с Warn; с
// квитанцией — снятие без удаления; идущая выгрузка пути — errUploadInFlight;
// появившийся снова локальный файл снимает удаление.
func TestJournalReplaySourceGoneQueuesDelete(t *testing.T) {
	newCase := func(t *testing.T) (*Provider, *fakeIngestBackend, *fakeBackend, *Journal) {
		t.Helper()
		p, backend, _, _, _, j, _, _ := newJournalTestProvider(t)
		lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
		p.backend = lister
		return p, backend, lister, j
	}
	seedBackendEntry := func(backend *fakeIngestBackend, lister *fakeBackend) {
		backend.mu.Lock()
		backend.files["/ghost.bin"] = []byte("partial data")
		backend.inodes["/ghost.bin"] = 41
		backend.mu.Unlock()
		lister.mu.Lock()
		lister.dirs["/"] = []BackendEntry{{Name: "ghost.bin", Inode: 41, Size: 12}}
		lister.mu.Unlock()
	}

	t.Run("backend entry present -> replace with delete", func(t *testing.T) {
		p, backend, lister, j := newCase(t)
		seedBackendEntry(backend, lister)
		if err := j.Add(JournalOp{Type: OpUpload, Path: "/ghost.bin"}); err != nil {
			t.Fatalf("journal add: %v", err)
		}
		prev := logger.Level
		logger.SetLevel(logrus.InfoLevel)
		defer logger.SetLevel(prev)
		hook := &logCapture{}
		logger.AddHook(hook)

		op := j.Ops()[0]
		if err := p.executeUploadOp(context.Background(), op); err != nil {
			t.Fatalf("executeUploadOp = %v, ожидается nil", err)
		}
		if j.HasPending(OpUpload, "/ghost.bin") {
			t.Error("OpUpload остался (ожидалась замена на удаление)")
		}
		del, ok := p.journal.Pending(OpDelete, "/ghost.bin")
		if !ok || del.Ino != 0 {
			t.Fatalf("OpDelete = %+v, ожидается ino=0 (путь вне индекса — удаление по имени, ревью M1)", del)
		}
		if n := goneReasonCount(hook); n != 1 {
			t.Errorf("строк reason=source_gone = %d, ожидается 1", n)
		}
		if n := hook.count("reason=source_gone_no_entry"); n != 0 {
			t.Errorf("строк reason=source_gone_no_entry = %d, ожидается 0", n)
		}

		// Следующий проход replayer'а: запись удалена из backend.
		delOp := j.Ops()[0]
		if delOp.Type != OpDelete {
			t.Fatalf("операция = %+v, ожидается delete", delOp)
		}
		if err := p.executeJournalOp(context.Background(), delOp); err != nil {
			t.Fatalf("executeJournalOp(delete) = %v", err)
		}
		if len(backend.content("/ghost.bin")) != 0 {
			t.Error("запись backend не удалена")
		}
		if n := backend.deletes; n != 1 {
			t.Errorf("deletes = %d, ожидается 1", n)
		}
	})

	t.Run("index path, foreign hub inode -> foreign entry kept", func(t *testing.T) {
		// Ревью M1(a): путь известен индексу (inode 41), запись hub несёт
		// другой inode (99, другой клиент) — замена ставит удаление по
		// ИНДЕКСНОМУ inode; гард executeDeleteOp «another identity»
		// сохраняет чужую запись (как живой путь handleLocalRemoved).
		p, backend, lister, j := newCase(t)
		if err := p.idx.Put(41, "/doc.bin"); err != nil {
			t.Fatalf("idx.Put: %v", err)
		}
		backend.mu.Lock()
		backend.files["/doc.bin"] = []byte("foreign entry")
		backend.inodes["/doc.bin"] = 99
		backend.mu.Unlock()
		lister.mu.Lock()
		lister.dirs["/"] = []BackendEntry{{Name: "doc.bin", Inode: 99, Size: 13}}
		lister.mu.Unlock()
		if err := j.Add(JournalOp{Type: OpUpload, Path: "/doc.bin"}); err != nil {
			t.Fatalf("journal add: %v", err)
		}
		prev := logger.Level
		logger.SetLevel(logrus.InfoLevel)
		defer logger.SetLevel(prev)
		hook := &logCapture{}
		logger.AddHook(hook)

		if err := p.executeUploadOp(context.Background(), j.Ops()[0]); err != nil {
			t.Fatalf("executeUploadOp = %v, ожидается nil", err)
		}
		del, ok := p.journal.Pending(OpDelete, "/doc.bin")
		if !ok || del.Ino != 41 {
			t.Fatalf("OpDelete = %+v, ожидается по индексному inode 41", del)
		}
		// Исполнение замены: чужая запись не тронута, операция снята.
		delOp := j.Ops()[0]
		err := p.executeJournalOp(context.Background(), delOp)
		if err == nil || !isPermanentOpError(err) || !strings.Contains(err.Error(), "holds another identity") {
			t.Fatalf("executeJournalOp = %v, ожидается перманентный «holds another identity»", err)
		}
		if aerr := p.journal.Ack(j.Ops()[0]); aerr != nil {
			t.Fatalf("Ack: %v", aerr)
		}
		if n := j.Len(); n != 0 {
			t.Errorf("журнал = %+v, ожидается пусто (OpDelete нет — ревью M1a)", n)
		}
		if n := backend.deletes; n != 0 {
			t.Errorf("deletes = %d, ожидается 0 (чужая запись сохранена)", n)
		}
		if len(backend.content("/doc.bin")) == 0 {
			t.Error("чужая запись backend удалена")
		}
		if n := hook.count("backend entry is inode"); n != 1 {
			t.Errorf("строк Warn гарда идентичности = %d, ожидается 1", n)
		}
	})

	t.Run("index path, matching inode -> delete by index inode", func(t *testing.T) {
		// Ревью M1(b): путь известен индексу, запись hub с тем же inode —
		// удаление по индексному inode исполняется штатно.
		p, backend, lister, j := newCase(t)
		if err := p.idx.Put(41, "/ghost.bin"); err != nil {
			t.Fatalf("idx.Put: %v", err)
		}
		seedBackendEntry(backend, lister)
		if err := j.Add(JournalOp{Type: OpUpload, Path: "/ghost.bin"}); err != nil {
			t.Fatalf("journal add: %v", err)
		}
		if err := p.executeUploadOp(context.Background(), j.Ops()[0]); err != nil {
			t.Fatalf("executeUploadOp = %v, ожидается nil", err)
		}
		del, ok := p.journal.Pending(OpDelete, "/ghost.bin")
		if !ok || del.Ino != 41 {
			t.Fatalf("OpDelete = %+v, ожидается по индексному inode 41", del)
		}
		delOp := j.Ops()[0]
		if err := p.executeJournalOp(context.Background(), delOp); err != nil {
			t.Fatalf("executeJournalOp(delete) = %v", err)
		}
		if n := backend.deletes; n != 1 {
			t.Errorf("deletes = %d, ожидается 1", n)
		}
		if len(backend.content("/ghost.bin")) != 0 {
			t.Error("своя запись backend не удалена")
		}
	})

	t.Run("no backend entry -> dropped with info", func(t *testing.T) {
		p, backend, lister, j := newCase(t)
		lister.mu.Lock()
		lister.dirs["/"] = []BackendEntry{}
		lister.mu.Unlock()
		if err := j.Add(JournalOp{Type: OpUpload, Path: "/ghost.bin"}); err != nil {
			t.Fatalf("journal add: %v", err)
		}
		prev := logger.Level
		logger.SetLevel(logrus.InfoLevel)
		defer logger.SetLevel(prev)
		hook := &logCapture{}
		logger.AddHook(hook)

		err := p.executeUploadOp(context.Background(), j.Ops()[0])
		if !isPermanentOpError(err) {
			t.Fatalf("executeUploadOp = %v, ожидается перманентное снятие", err)
		}
		if n := hook.count("reason=source_gone_no_entry"); n != 1 {
			t.Errorf("строк INFO reason=source_gone_no_entry = %d, ожидается 1", n)
		}
		if j.HasPending(OpDelete, "/ghost.bin") {
			t.Error("OpDelete поставлен при отсутствии записи")
		}
		if n := backend.deletes; n != 0 {
			t.Errorf("deletes = %d, ожидается 0", n)
		}
	})

	t.Run("transient listing failure -> op retained", func(t *testing.T) {
		p, _, lister, j := newCase(t)
		lister.mu.Lock()
		lister.dirs["/"] = []BackendEntry{}
		lister.mu.Unlock()
		lister.failNum = 1 // первый листинг отказывает (транзиентный errFake)
		if err := j.Add(JournalOp{Type: OpUpload, Path: "/ghost.bin"}); err != nil {
			t.Fatalf("journal add: %v", err)
		}

		err := p.executeUploadOp(context.Background(), j.Ops()[0])
		if err == nil || isPermanentOpError(err) {
			t.Fatalf("executeUploadOp = %v, ожидается транзиентная ошибка", err)
		}
		if !j.HasPending(OpUpload, "/ghost.bin") {
			t.Error("операция снята при транзиентном отказе листинга")
		}
		if j.HasPending(OpDelete, "/ghost.bin") {
			t.Error("OpDelete поставлен при транзиентном отказе листинга")
		}
		// Повтор при успешном пустом листинге — перманентный исход; снятие
		// делает replayer (Ack перманентного исхода, runJournalReplay).
		if perr := p.executeUploadOp(context.Background(), j.Ops()[0]); !isPermanentOpError(perr) {
			t.Fatalf("повторный executeUploadOp = %v, ожидается перманентное снятие", perr)
		}
		if aerr := p.journal.Ack(j.Ops()[0]); aerr != nil {
			t.Fatalf("Ack перманентного исхода: %v", aerr)
		}
		if j.Len() != 0 {
			t.Errorf("журнал = %+v, ожидается пусто", j.Ops())
		}
	})

	t.Run("permanent listing failure -> dropped with warn", func(t *testing.T) {
		p, backend, _, j := newCase(t)
		p.backend = &permFailLister{}
		if err := j.Add(JournalOp{Type: OpUpload, Path: "/ghost.bin"}); err != nil {
			t.Fatalf("journal add: %v", err)
		}
		prev := logger.Level
		logger.SetLevel(logrus.InfoLevel)
		defer logger.SetLevel(prev)
		hook := &logCapture{}
		logger.AddHook(hook)

		err := p.executeUploadOp(context.Background(), j.Ops()[0])
		if !isPermanentOpError(err) {
			t.Fatalf("executeUploadOp = %v, ожидается перманентное снятие", err)
		}
		if n := hook.count("reason=source_gone_listing_failed"); n != 1 {
			t.Errorf("строк Warn reason=source_gone_listing_failed = %d, ожидается 1", n)
		}
		if j.HasPending(OpDelete, "/ghost.bin") {
			t.Error("OpDelete поставлен при перманентном отказе листинга")
		}
		if n := backend.deletes; n != 0 {
			t.Errorf("deletes = %d, ожидается 0", n)
		}
	})

	t.Run("name occupied by dir -> dropped with info", func(t *testing.T) {
		p, backend, lister, j := newCase(t)
		lister.mu.Lock()
		lister.dirs["/"] = []BackendEntry{{Name: "ghost.bin", Inode: 77, IsDir: true}}
		lister.mu.Unlock()
		if err := j.Add(JournalOp{Type: OpUpload, Path: "/ghost.bin"}); err != nil {
			t.Fatalf("journal add: %v", err)
		}
		prev := logger.Level
		logger.SetLevel(logrus.InfoLevel)
		defer logger.SetLevel(prev)
		hook := &logCapture{}
		logger.AddHook(hook)

		if perr := p.executeUploadOp(context.Background(), j.Ops()[0]); !isPermanentOpError(perr) {
			t.Fatalf("executeUploadOp = %v, ожидается перманентное снятие", perr)
		}
		if n := hook.count("reason=source_gone_no_entry"); n != 1 {
			t.Errorf("строк INFO = %d, ожидается 1", n)
		}
		if j.HasPending(OpDelete, "/ghost.bin") {
			t.Error("OpDelete поставлен на имя, занятое каталогом")
		}
		if n := backend.deletes; n != 0 {
			t.Errorf("deletes = %d, ожидается 0", n)
		}
	})

	t.Run("flushed receipt -> dropped without delete", func(t *testing.T) {
		p, backend, lister, j := newCase(t)
		seedBackendEntry(backend, lister)
		if err := j.Add(flushedUploadOp("/ghost.bin", 12, baseTime())); err != nil {
			t.Fatalf("journal add: %v", err)
		}
		if err := p.executeUploadOp(context.Background(), j.Ops()[0]); !isPermanentOpError(err) {
			t.Fatalf("executeUploadOp = %v, ожидается перманентное снятие", err)
		}
		if j.HasPending(OpDelete, "/ghost.bin") {
			t.Error("OpDelete поставлен для операции с квитанцией")
		}
		if n := backend.deletes; n != 0 {
			t.Errorf("deletes = %d, ожидается 0 (подтверждённая версия не удаляется)", n)
		}
		// Спека «Квитанция стоит»: AND точечная сверка каталога запрошена —
		// плейсхолдер подтверждённой версии восстанавливается (ревью финал 3a).
		if reason, ok := p.pendingDirReconciles()["/"]; !ok || reason != "recreate-failed" {
			t.Errorf("точечная сверка = (%q, %v), ожидается (recreate-failed, true)", reason, ok)
		}
	})

	t.Run("upload in flight -> retained", func(t *testing.T) {
		p, _, _, j := newCase(t)
		if err := j.Add(JournalOp{Type: OpUpload, Path: "/ghost.bin"}); err != nil {
			t.Fatalf("journal add: %v", err)
		}
		h := &uploadHandle{}
		p.trackUpload("/ghost.bin", h)
		defer p.untrackUpload("/ghost.bin", h) // реальный хендл (ревью NIT 13)

		err := p.executeUploadOp(context.Background(), j.Ops()[0])
		if !errors.Is(err, errUploadInFlight) {
			t.Fatalf("executeUploadOp = %v, ожидается errUploadInFlight", err)
		}
		if !j.HasPending(OpUpload, "/ghost.bin") {
			t.Error("операция снята при идущей выгрузке пути")
		}
		if j.HasPending(OpDelete, "/ghost.bin") {
			t.Error("OpDelete поставлен при идущей выгрузке пути")
		}
	})

	t.Run("local entry exists again -> delete refused", func(t *testing.T) {
		p, backend, lister, j := newCase(t)
		seedBackendEntry(backend, lister)
		if err := j.Add(JournalOp{Type: OpUpload, Path: "/ghost.bin"}); err != nil {
			t.Fatalf("journal add: %v", err)
		}
		if err := p.executeUploadOp(context.Background(), j.Ops()[0]); err != nil {
			t.Fatalf("executeUploadOp = %v, ожидается nil", err)
		}
		delOp := j.Ops()[0]
		if delOp.Type != OpDelete {
			t.Fatalf("операция = %+v, ожидается delete", delOp)
		}
		// Файл по пути создан заново до исполнения удаления.
		if err := os.WriteFile(localJoin(p.root, "/ghost.bin"), []byte("remade"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		err := p.executeJournalOp(context.Background(), delOp)
		if err == nil || !isPermanentOpError(err) || !strings.Contains(err.Error(), "exists again") {
			t.Fatalf("executeJournalOp = %v, ожидается перманентный отказ «exists again»", err)
		}
		if n := backend.deletes; n != 0 {
			t.Errorf("deletes = %d, ожидается 0 (запись backend не тронута)", n)
		}
		if len(backend.content("/ghost.bin")) == 0 {
			t.Error("запись backend удалена")
		}
	})
}

// TestJournalReplaySourceGoneCleansCreatedEntry — сквозной сценарий спеки
// «Запись с именем операции есть в hub» (change fix-cfapi-write-meta-
// create, D5): оборванная выгрузка создала запись; источник удалён;
// replayer заменяет операцию на удаление по inode (Warn reason=source_gone)
// и следующим проходом удаляет запись из backend.
func TestJournalReplaySourceGoneCleansCreatedEntry(t *testing.T) {
	p, backend, _, _, _, j, _, clock := newJournalTestProvider(t)
	lister := newScanHub(backend) // листинг объявляет созданную запись (inodeOf)
	p.backend = lister
	lister.dirs["/"] = false // корень известен листеру

	prev := logger.Level
	logger.SetLevel(logrus.InfoLevel)
	defer logger.SetLevel(prev)
	hook := &logCapture{}
	logger.AddHook(hook)

	// Оборванная выгрузка: Flush отказывает — намерение без квитанции,
	// запись в backend уже создана.
	local := filepath.Join(p.root, "ghost.txt")
	data := patternBytes(64)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	backend.mu.Lock()
	backend.flushErr = syscall.EIO
	backend.mu.Unlock()
	p.runIngest(context.Background(), ingestTask{fsPath: "/ghost.txt", local: local, key: "/ghost.txt"})
	if len(backend.content("/ghost.txt")) == 0 {
		t.Fatal("запись backend не создана (фикстура сломана)")
	}
	if !j.HasPending(OpUpload, "/ghost.txt") {
		t.Fatal("намерение OpUpload не в журнале")
	}

	// Источник удалён при остановленном serve; replayer доводит до конца.
	if err := os.Remove(local); err != nil {
		t.Fatalf("remove local: %v", err)
	}
	cancel := startReplay(t, p)
	defer cancel()
	clock.advance(time.Second)
	waitFor(t, func() bool { return len(backend.content("/ghost.txt")) == 0 && j.Len() == 0 })
	if n := goneReasonCount(hook); n != 1 {
		t.Errorf("строк reason=source_gone = %d, ожидается 1", n)
	}
	if n := backend.deletes; n != 1 {
		t.Errorf("deletes = %d, ожидается 1", n)
	}
}

// TestIngestOpenGoneAckKeepsReplacedRow — семантический merge (правило 2,
// мутант «ackIntent снимает чужую операцию пути без ts-гварда»): между
// Intent'ом задачи и выходом «open local: gone» строка заменена на
// OpDelete (REMOVED → ReplaceUploadWithDelete); ackIntent с ts-гвардом
// НЕ снимает чужую (новую) строку — OpDelete остаётся replayer'у и
// удалит запись по inode индекса.
func TestIngestOpenGoneAckKeepsReplacedRow(t *testing.T) {
	p, backend, _, _, _, j, _, _ := newJournalTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	_ = lister
	if err := j.Add(JournalOp{Type: OpUpload, Path: "/doc.bin"}); err != nil {
		t.Fatalf("journal add: %v", err)
	}
	if err := p.idx.Put(41, "/doc.bin"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	backend.mu.Lock()
	backend.files["/doc.bin"] = []byte("entry content")
	backend.inodes["/doc.bin"] = 41 // inode совпадает: удаление исполнится
	backend.mu.Unlock()

	// Хендл открытия: перед отказом симулируем REMOVED-замену строки на
	// OpDelete (источник удалён в окне задачи); затем — «файл не найден».
	// Предмет теста — только ts-гвард Ack (строка переживает воркер).
	local := localJoin(p.root, "/doc.bin")
	prev := ingestOpenLocal
	ingestOpenLocal = func(name string) (*os.File, error) {
		if err := p.journal.ReplaceUploadWithDelete("/doc.bin", 41); err != nil {
			t.Errorf("ReplaceUploadWithDelete: %v", err)
		}
		return nil, &os.PathError{Op: "open", Path: name, Err: syscall.ENOENT}
	}
	defer func() { ingestOpenLocal = prev }()
	_ = local

	p.runIngest(context.Background(), ingestTask{fsPath: "/doc.bin", local: local, key: "/doc.bin"})

	// OpDelete (чужая/новая строка) пережила выход воркера; ts-гвард Ack
	// не снял её (мутант «ack по пути/типу без ts» уронит это).
	del, ok := p.journal.Pending(OpDelete, "/doc.bin")
	if !ok || del.Ino != 41 {
		t.Fatalf("OpDelete = %+v, ожидается по inode 41 (строка пережила воркер)", del)
	}
	// Исполнение удаления чистит backend по гарту идентичности... здесь
	// inode совпадает — запись удалена штатно.
	if err := p.executeJournalOp(context.Background(), j.Ops()[0]); err != nil {
		t.Fatalf("executeJournalOp(delete) = %v", err)
	}
	if n := backend.deletes; n != 1 {
		t.Errorf("deletes = %d, ожидается 1", n)
	}
}

// TestJournalReplaySourceGoneStaleSnapshotSeesReceipt — ревью M2: снимок
// операции прохода (Flushed=false) устарел, воркер успел подтвердить версию
// (MarkFlushed) — executeUploadOp перечитывает живую запись под j.mu:
// квитанция в силе, удаление не ставится, операция снимается (точечная
// сверка каталога запрошена — ревью M4).
func TestJournalReplaySourceGoneStaleSnapshotSeesReceipt(t *testing.T) {
	p, backend, lister, j := func() (*Provider, *fakeIngestBackend, *fakeBackend, *Journal) {
		p, backend, _, _, _, j, _, _ := newJournalTestProvider(t)
		lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
		p.backend = lister
		return p, backend, lister, j
	}()
	// Запись в hub есть — без перечитывания retire поставил бы удаление.
	backend.mu.Lock()
	backend.files["/doc.bin"] = []byte("confirmed version")
	backend.inodes["/doc.bin"] = 55
	backend.mu.Unlock()
	lister.mu.Lock()
	lister.dirs["/"] = []BackendEntry{{Name: "doc.bin", Inode: 55, Size: 17}}
	lister.mu.Unlock()
	if err := j.Add(JournalOp{Type: OpUpload, Path: "/doc.bin"}); err != nil {
		t.Fatalf("journal add: %v", err)
	}
	// Снимок операции — КОПИЯ полей (сосед переводит Ops() на копии):
	// Flushed=false в момент снятия; MarkFlushed обновляет живую запись,
	// копия устаревает — решать обязан перечитывающий гард executeUploadOp.
	snap := *j.Ops()[0]
	snap.Flushed = false
	// Воркер подтверждает версию (живая запись получает квитанцию).
	if err := j.MarkFlushed("/doc.bin", 17, baseTime().UnixNano()); err != nil {
		t.Fatalf("MarkFlushed: %v", err)
	}
	// Источник исчез; повтор по устаревшему снимку.
	if err := os.Remove(localJoin(p.root, "/doc.bin")); !os.IsNotExist(err) && err != nil {
		t.Fatalf("pre: источника и не было: %v", err)
	}
	err := p.executeUploadOp(context.Background(), &snap)
	if !isPermanentOpError(err) {
		t.Fatalf("executeUploadOp = %v, ожидается перманентное снятие", err)
	}
	if j.HasPending(OpDelete, "/doc.bin") {
		t.Error("OpDelete поставлен по устаревшему снимку (квитанция живой записи проигнорирована)")
	}
	if n := backend.deletes; n != 0 {
		t.Errorf("deletes = %d, ожидается 0 (подтверждённая версия сохранена)", n)
	}
	if reason, ok := p.pendingDirReconciles()["/"]; !ok || reason != "recreate-failed" {
		t.Errorf("точечная сверка = (%q, %v), ожидается (recreate-failed, true)", reason, ok)
	}
}

// TestJournalMarkFlushedAppendFailureRestoresMemory — ревью NIT 16: при
// отказе append квитанция НЕ остаётся в памяти (восстановление прежних
// значений): перезапуск прочитал бы операцию без квитанции, и исчезнувший
// источник снял бы подтверждённую версию удалением по правилу D5.
func TestJournalMarkFlushedAppendFailureRestoresMemory(t *testing.T) {
	j, err := NewJournal(t.TempDir())
	if err != nil {
		t.Fatalf("NewJournal: %v", err)
	}
	defer j.Close()
	if err := j.Add(JournalOp{Type: OpUpload, Path: "/x.bin", Size: 0}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	// Отказ append: переоткрытие файла журнала невозможно (путь в
	// несуществующем каталоге).
	j.mu.Lock()
	if j.file != nil {
		_ = j.file.Close()
		j.file = nil
	}
	j.path = filepath.Join(t.TempDir(), "missing-dir", "ops.journal")
	j.mu.Unlock()

	if err := j.MarkFlushed("/x.bin", 5, 1); err == nil {
		t.Fatal("MarkFlushed = nil, ожидается ошибка append")
	}
	op, ok := j.Pending(OpUpload, "/x.bin")
	if !ok {
		t.Fatal("операция исчезла из памяти")
	}
	if op.Flushed || op.Size != 0 {
		t.Errorf("в памяти квитанция после отказа append: Flushed=%v size=%d, ожидается Flushed=false size=0", op.Flushed, op.Size)
	}
}

// --- Ревью 1 (fix-cfapi-replay-idempotency): MAJOR 1 — занят при повторе,
// --- MAJOR 2/NIT 20 — буквальный «Обрыв выгрузки», NIT 17 — запись
// --- backend изменилась ---

// TestJournalReplayFlushedOpBusyAtReplay — ревью 1 MAJOR 1 (спека
// «Квитанция коммита и финализирующий повтор», инвариант I-3, мотивирующий
// кейс D3): квитанция совпала, но финализация не доведена (файл занят чужим
// хендлом без FILE_SHARE_DELETE) — повтор НЕ перезаливает данные (в opLog
// нет open/write/truncate/flush), возвращает транзиентный сентинел
// (пауза цикла), операция остаётся; после освобождения файла тот же повтор
// доводит финализацию без записи данных.
func TestJournalReplayFlushedOpBusyAtReplay(t *testing.T) {
	p, backend, _, fstore, _, j, log, _ := newJournalTestProvider(t)
	hook := &logCapture{}
	logger.AddHook(hook)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{"/": {}}}
	p.backend = lister
	mt := time.Unix(1700000100, 500)
	data := patternBytes(256)
	name := "/busy-replay.txt"
	op := flushedOpFixture(t, p, backend, lister, name, data, mt)
	local := localJoin(p.root, name)

	// Чужой хендл: чтение разрешено (проба и метаданные проходят),
	// DELETE — нет (os.Remove в финализации занят).
	path16, err := windows.UTF16PtrFromString(local)
	if err != nil {
		t.Fatalf("utf16: %v", err)
	}
	h, herr := windows.CreateFile(path16, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if herr != nil {
		t.Skipf("не удалось взять читающий хендл без DELETE-share (окружение): %v", herr)
	}

	opsBefore := log.snapshot()
	convertsBefore := len(fstore.convertCalls())
	err = p.executeUploadOp(context.Background(), op)
	if !errors.Is(err, errFinalizePending) {
		t.Fatalf("executeUploadOp = %v, ожидается errFinalizePending (пауза цикла)", err)
	}
	if err := windows.CloseHandle(h); err != nil {
		t.Fatalf("close holder handle: %v", err)
	}
	for _, k := range log.snapshot()[len(opsBefore):] {
		if kind := strings.SplitN(k, ":", 2)[0]; kind == "create" || kind == "open" || kind == "write" || kind == "truncate" || kind == "flush" {
			t.Errorf("повтор с совпавшей квитанцией записал данные в backend: %q (I-3)", k)
		}
	}
	if got := j.Len(); got != 1 {
		t.Errorf("Len журнала = %d, ожидается 1 (операция остаётся)", got)
	}
	// Недоведённая финализация — Info-маркера НЕТ (ревью 3 NIT: Info только
	// при доведённой; Debug подавлен уровнем Info).
	if c := hook.count("journal_upload_noop"); c != 0 {
		t.Errorf("маркеров journal_upload_noop на занятом проходе = %d, ожидается 0", c)
	}
	if n := len(fstore.convertCalls()) - convertsBefore; n != 0 {
		t.Errorf("конверсий при занятом файле = %d, ожидается 0", n)
	}

	// Файл освобождён — тот же повтор доводит финализацию БЕЗ записи
	// данных; операция снимается (Ack — в replayer'е, здесь вручную).
	if err := p.executeUploadOp(context.Background(), op); err != nil {
		t.Fatalf("повтор после освобождения = %v, ожидается nil", err)
	}
	for _, k := range log.snapshot()[len(opsBefore):] {
		if kind := strings.SplitN(k, ":", 2)[0]; kind == "create" || kind == "open" || kind == "write" || kind == "truncate" || kind == "flush" {
			t.Errorf("доводка финализации записала данные в backend: %q", k)
		}
	}
	if n := len(fstore.convertCalls()) - convertsBefore; n != 1 {
		t.Errorf("конверсий = %d, ожидается 1 (замена доведена)", n)
	}
	// Доведённая финализация — Info-маркер печатается.
	if c := hook.count("journal_upload_noop"); c < 1 {
		t.Errorf("маркеров journal_upload_noop после доведения = %d, ожидается >= 1", c)
	}
	// Свежий снапшот: busy-ветка journalAdd обновила Ts операции в памяти.
	op, ok := j.Pending(OpUpload, name)
	if !ok {
		t.Fatal("операция потеряна после повтора")
	}
	if err := j.Ack(op); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	if got := j.Len(); got != 0 {
		t.Errorf("Len журнала = %d, ожидается 0", got)
	}
}

// TestJournalReplayInterruptedKeepsOp — ревью 1 MAJOR 2/NIT 20 (спека
// «Выгрузка новых и изменённых файлов», сценарий «Обрыв выгрузка» в
// буквальном виде): остановка (отмена ctx replayer'а) после открытия
// backend-сессии и во время записи — задача возвращает nil, replayer НЕ
// снимает операцию; в файле журнала ровно одна строка OpUpload, после
// «перезапуска» (загрузка журнала) она исполняется.
func TestJournalReplayInterruptedKeepsOp(t *testing.T) {
	p, backend, _, fstore, _, j, log, clock := newJournalTestProvider(t)
	local := filepath.Join(p.root, "big.bin")
	data := patternBytes(12 << 20)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	if err := j.Add(JournalOp{Type: OpUpload, Path: "/big.bin"}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	wg := make(chan struct{})
	backend.mu.Lock()
	backend.writeGate = wg // запись блокируется — выгрузка «в полёте»
	backend.mu.Unlock()

	cancel := startReplay(t, p)
	clock.advance(time.Second)
	waitFor(t, func() bool { return containsKind(log, "create") })
	// Детерминированная точка остановки (ревью 2 MINOR 2): задача ВНУТРИ
	// порции записи — чтение завершено, версия не подтверждена, после
	// снятия gate задача выходит по верхней проверке цикла (nil) БЕЗ
	// классификации stuck. Ждать create недостаточно: отмена, попавшая в
	// первое чтение, давала stuck-исход и тест проходил без фикса.
	waitFor(t, func() bool { return containsOp(log, "write-entered:/big.bin") })

	// Остановка serve в окне выгрузки: ctx replayer'а отменён.
	cancel()
	close(wg) // порция доезжает; цикл чтения видит отмену и снимает задачу
	waitFor(t, func() bool { return containsKind(log, "write") })

	// Операция осталась ровно одной строкой (сценарий «Обрыв выгрузки»);
	// версия не подтверждена, финализации не было.
	if got := j.Len(); got != 1 {
		t.Fatalf("Len журнала = %d, ожидается 1 (остановка не снимает операцию)", got)
	}
	if n := countJournalLines(t, j); n != 1 {
		t.Errorf("строк в файле журнала = %d, ожидается ровно 1", n)
	}
	if containsKind(log, "flush") {
		t.Error("версия подтверждена при отменённом ctx")
	}
	if n := len(fstore.convertCalls()); n != 0 {
		t.Errorf("финализация выполнена при остановке (%d конверсий)", n)
	}
	// «Перезапуск»: тот же файл — операция доисполняется до конца.
	backend.mu.Lock()
	backend.writeGate = nil
	backend.mu.Unlock()
	restartOp, ok := j.Pending(OpUpload, "/big.bin")
	if !ok {
		t.Fatal("операция снята остановкой (ожидалось: остаётся в журнале)")
	}
	err := p.executeUploadOp(context.Background(), restartOp)
	if err != nil {
		t.Fatalf("повтор после перезапуска = %v, ожидается nil", err)
	}
	waitFor(t, func() bool { return len(backend.content("/big.bin")) == len(data) })
	// Доведённая до финализации задача снимает намерение сама (Ack своего
	// снимка) — журнал пуст.
	if got := j.Len(); got != 0 {
		t.Errorf("Len журнала после повтора = %d, ожидается 0", got)
	}
}

// TestJournalReplayFlushedOpBackendChanged — ревью 1 NIT 17 (сценарий
// «Запись backend изменилась»): запись backend отличается от квитанции —
// обычный путь выгрузки под гвардами источника. Запись КОРОЧЕ (другой
// клиент усёк) — источник длиннее записи, выгрузка восстанавливает полную
// версию; запись ДЛИННЕЕ при неизменившемся источнике (mtime = квитанции) —
// гвард регресса отказывает без записи в backend.
func TestJournalReplayFlushedOpBackendChanged(t *testing.T) {
	newLister := func(size int64) *fakeBackend {
		return &fakeBackend{dirs: map[string][]BackendEntry{"/": {}}}
	}
	seedEntry := func(lister *fakeBackend, name string, size int64) {
		lister.dirs["/"] = []BackendEntry{{Name: path.Base(name), Inode: 31, Size: size, MtimeSec: 1700000200, MtimeNsec: 0}}
	}

	// Кейс 1: запись короче квитанции — выгрузка выполняется.
	t.Run("backend-shorter-restores", func(t *testing.T) {
		p, backend, _, fstore, _, j, log, _ := newJournalTestProvider(t)
		lister := newLister(128)
		p.backend = lister
		mt := time.Unix(1700000100, 500)
		data := patternBytes(256)
		name := "/backend-shorter.bin"
		_ = flushedOpFixture(t, p, backend, lister, name, data, mt)
		seedEntry(lister, name, 128) // чужое усечение записи

		op, ok := j.Pending(OpUpload, name)
		if !ok {
			t.Fatal("операция с квитанцией не в журнале")
		}
		opsBefore := len(log.snapshot())
		if err := p.executeUploadOp(context.Background(), op); err != nil {
			t.Fatalf("executeUploadOp = %v, ожидается nil", err)
		}
		if err := j.Ack(op); err != nil {
			t.Fatalf("Ack: %v", err)
		}
		for _, k := range log.snapshot()[opsBefore:] {
			if kind := strings.SplitN(k, ":", 2)[0]; kind == "create" {
				t.Errorf("Create вместо OpenWrite поверх известной записи: %q", k)
			}
		}
		if got := backend.content(name); !bytes.Equal(got, data) {
			t.Errorf("запись backend = %d байт, ожидается %d (версия восстановлена)", len(got), len(data))
		}
		if got := j.Len(); got != 0 {
			t.Errorf("Len журнала = %d, ожидается 0", got)
		}
		_ = fstore
	})

	// Кейс 2: запись длиннее квитанции, источник не менялся — гвард
	// регресса отказывает без записи в backend (D5: непричинная задача не
	// откатывает более длинную чужую версию).
	t.Run("backend-longer-refused", func(t *testing.T) {
		p, backend, _, _, _, j, log, _ := newJournalTestProvider(t)
		hook := &logCapture{}
		logger.AddHook(hook)
		lister := newLister(1024)
		p.backend = lister
		mt := time.Unix(1700000100, 500)
		data := patternBytes(256)
		name := "/backend-longer.bin"
		_ = flushedOpFixture(t, p, backend, lister, name, data, mt)
		seedEntry(lister, name, 1024) // чужая более длинная версия

		op, ok := j.Pending(OpUpload, name)
		if !ok {
			t.Fatal("операция с квитанцией не в журнале")
		}
		opsBefore := len(log.snapshot())
		if err := p.executeUploadOp(context.Background(), op); err != nil {
			t.Fatalf("executeUploadOp = %v, ожидается nil (отказ гварда)", err)
		}
		if err := j.Ack(op); err != nil {
			t.Fatalf("Ack: %v", err)
		}
		for _, k := range log.snapshot()[opsBefore:] {
			if kind := strings.SplitN(k, ":", 2)[0]; kind == "create" || kind == "open" || kind == "write" || kind == "truncate" || kind == "flush" {
				t.Errorf("запись backend тронута при отказе гварда: %q", k)
			}
		}
		if c := hook.count("upload-guard-refused reason=version-regression"); c != 1 {
			t.Errorf("маркеров version-regression = %d, ожидается 1 (якорь — квитанция)", c)
		}
		if got := j.Len(); got != 0 {
			t.Errorf("Len журнала = %d, ожидается 0 (снята гейтом)", got)
		}
	})
}

// --- Ревью 2: MINOR 1 (backoff/Warn-once/одна попытка), MINOR 3 (якорь),
// --- MINOR 4 (сайты errFinalizePending), MINOR 5 (владелец пути),
// --- MINOR 6 (Warn-once unstable), MINOR 8 (needsresize refresh), NIT 11 ---

// stepClock — часы с duration-aware таймерами (ревью 2 MINOR 1): таймер
// срабатывает, когда продвинутое время ДОСТИГАЕТ срока (в отличие от
// fakeClock, чей таймер срабатывает от любого advance) — позволяет измерять
// backoff replayer'а в фейковых секундах.
type stepClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*stepTimer
}

type stepTimer struct {
	c        chan time.Time
	deadline time.Time
	fired    bool
}

func newStepClock(now time.Time) *stepClock { return &stepClock{now: now} }

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *stepClock) NewTimer(d time.Duration) ingestTimer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &stepTimer{c: make(chan time.Time, 1), deadline: c.now.Add(d)}
	c.timers = append(c.timers, t)
	return t
}

func (c *stepClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	var ready []*stepTimer
	for _, t := range c.timers {
		if !t.fired && !now.Before(t.deadline) {
			t.fired = true
			ready = append(ready, t)
		}
	}
	c.mu.Unlock()
	for _, t := range ready {
		select {
		case t.c <- now:
		default:
		}
	}
}

func (t *stepTimer) Fired() <-chan time.Time { return t.c }

func (t *stepTimer) Stop() {}

func (t *stepTimer) Reset(time.Duration) {}

// countingBusyRemover — remover, отвечающий нарушением совместного доступа
// на путь (симуляция файла, занятого чужим хендлом без FILE_SHARE_DELETE);
// счётчик вызовов — для проверки «одна попытка на проход» (ревью 2 MINOR 1c)
// и подсчёта проходов replayer'а (ревью 2 MINOR 1a). Не путать с
// busyRemover из events_apply_test.go — другая форма инъекции.
type countingBusyRemover struct {
	path  string
	calls atomic.Int64
}

func (r *countingBusyRemover) Remove(p string) error {
	if strings.EqualFold(p, r.path) {
		r.calls.Add(1)
		return windows.ERROR_SHARING_VIOLATION
	}
	return os.Remove(p)
}

// TestJournalReplayFinalizePendingBackoff — ревью 2 MINOR 1 (a/b/c): занятый
// файл при финализирующем повторе — задержка replayer'а УДВАИВАЕТСЯ (20
// фейковых секунд → считанное число проходов, сравнимое с удвоением, а не
// проход каждую секунду), Warn исхода ровно ОДИН (повторы Debug), удаление
// занятого файла — одна попытка на проход (без 7,5 с ретраев).
func TestJournalReplayFinalizePendingBackoff(t *testing.T) {
	p, backend, _, _, _, j, log, _ := newJournalTestProvider(t)
	clk := newStepClock(time.Unix(0, 0))
	p.clock = clk
	hook := &logCapture{}
	logger.AddHook(hook)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{"/": {}}}
	p.backend = lister
	mt := time.Unix(1700000100, 500)
	data := patternBytes(256)
	name := "/backoff.bin"
	_ = flushedOpFixture(t, p, backend, lister, name, data, mt)
	local := localJoin(p.root, name)
	br := &countingBusyRemover{path: local}
	p.remover = br

	listCalls0 := int64(lister.listCalls())
	cancel := startReplay(t, p)
	defer cancel()
	// Первый проход — немедленно (очередь непуста, сна до него нет).
	waitFor(t, func() bool { return int64(lister.listCalls()) > listCalls0 })

	// 20 фейковых секунд шагами по 1 с. Задержка replayer'а удваивается
	// (1→2→4→8→16 с): проходы на 0,1,3,7,15-й секунде — 5 проходов.
	// Между шагами — реальная пауза: replayer успевает зарегистрировать
	// следующий таймер до очередного шага времени.
	for i := 0; i < 20; i++ {
		clk.advance(time.Second)
		time.Sleep(2 * time.Millisecond)
	}
	// Последний таймер (16 с) сработал на 16-й секунде; новых проходов до
	// конца окна не будет — даём горутинам доиграть и снимаем показания.
	waitFor(t, func() bool { return br.calls.Load() >= 4 })
	time.Sleep(150 * time.Millisecond)

	lists := int64(lister.listCalls()) - listCalls0
	removes := br.calls.Load()
	if lists < 3 || lists > 7 {
		t.Errorf("проходов (List) за 20 фейковых секунд = %d, ожидается ~5 (удвоение задержки 1→16 с)", lists)
	}
	// Одна попытка удаления на проход (без 5 ретраев 7,5 с внутри replayer).
	if removes < 3 || removes > 7 {
		t.Errorf("попыток Remove = %d, ожидается ~5 (по одной на проход)", removes)
	}
	// Warn исхода — ровно один; повторы — Debug.
	if n := hook.countWarn("[finalize_pending]"); n != 1 {
		t.Errorf("Warn [finalize_pending] = %d, ожидается ровно 1 (Warn-once)", n)
	}
	if got := j.Len(); got != 1 {
		t.Errorf("Len журнала = %d, ожидается 1 (операция остаётся)", got)
	}
	_ = log
}

// TestJournalReplayFinalizePendingBackendStatError — ревью 2 MINOR 4 (сайт
// «транзиентный отказ ibackend.Stat»): квитанция совпала, Stat отказал —
// НЕТ перезалива (обычный путь поднял бы OpenWrite поверх подтверждённой
// версии), операция остаётся.
func TestJournalReplayFinalizePendingBackendStatError(t *testing.T) {
	p, backend, _, _, _, j, log, _ := newJournalTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{"/": {}}}
	p.backend = lister
	mt := time.Unix(1700000100, 500)
	data := patternBytes(256)
	name := "/statfail.bin"
	op := flushedOpFixture(t, p, backend, lister, name, data, mt)
	// Stat отказывает транзиентно (hub недоступен).
	p.ibackend = &statFailBackend{fakeIngestBackend: backend, statErr: syscall.EIO}

	opsBefore := len(log.snapshot())
	err := p.executeUploadOp(context.Background(), op)
	if !errors.Is(err, errFinalizePending) {
		t.Fatalf("executeUploadOp = %v, ожидается errFinalizePending", err)
	}
	for _, k := range log.snapshot()[opsBefore:] {
		if kind := strings.SplitN(k, ":", 2)[0]; kind == "create" || kind == "open" || kind == "write" || kind == "truncate" || kind == "flush" {
			t.Errorf("перезалив при отказе Stat (I-3): %q", k)
		}
	}
	if got := j.Len(); got != 1 {
		t.Errorf("Len журнала = %d, ожидается 1 (операция остаётся)", got)
	}
}

// statFailBackend — fakeIngestBackend с отказом Stat (симуляция
// недоступного hub в момент финализирующего повтора).
type statFailBackend struct {
	*fakeIngestBackend
	statErr syscall.Errno
}

func (b *statFailBackend) Stat(ctx meta.Context, path string) (uint64, bool, syscall.Errno) {
	return 0, false, b.statErr
}

// TestJournalReplayFinalizePendingStateTimeout — ревью 2 MINOR 4 (сайт
// «таймаут запроса состояния»): квитанция совпала, STANDARD-запрос
// таймаутится — НЕТ перезалива и НЕТ снятия операции (обычный путь ушёл бы
// в гейт known-record-timeout, который снял бы операцию с квитанцией).
func TestJournalReplayFinalizePendingStateTimeout(t *testing.T) {
	p, backend, store, _, idx, j, log, _ := newJournalTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{"/": {}}}
	p.backend = lister
	mt := time.Unix(1700000100, 500)
	data := patternBytes(256)
	name := "/statetimeout.bin"
	op := flushedOpFixture(t, p, backend, lister, name, data, mt)
	if err := idx.Put(30, name); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	// STANDARD-запрос блокируется до конца теста → boundedSyncState
	// таймаутится (3 c).
	gate := make(chan struct{})
	store.mu.Lock()
	store.standardGate = gate
	store.standardGatePath = localJoin(p.root, name)
	store.mu.Unlock()
	defer close(gate)

	opsBefore := len(log.snapshot())
	err := p.executeUploadOp(context.Background(), op)
	if !errors.Is(err, errFinalizePending) {
		t.Fatalf("executeUploadOp = %v, ожидается errFinalizePending", err)
	}
	for _, k := range log.snapshot()[opsBefore:] {
		if kind := strings.SplitN(k, ":", 2)[0]; kind == "create" || kind == "open" || kind == "write" || kind == "truncate" || kind == "flush" {
			t.Errorf("перезалив при таймауте состояния (I-3): %q", k)
		}
	}
	if got := j.Len(); got != 1 {
		t.Fatalf("Len журнала = %d, ожидается 1 (операция остаётся, не снята гейтом)", got)
	}
}

// TestJournalReplayFlushedOpLocalNewerThanReceipt — ревью 2 MINOR 3 (якорь
// гварда регресса = SrcMtimeNs квитанции): локаль короче записи, mtime
// локали НОВЕЕ квитанции более чем на допуск, mtime записи позже коммитом —
// правка пользователя после подтверждённой версии выгружается. Якорь
// «время коммита записи» отказал бы такую легитимную правку.
func TestJournalReplayFlushedOpLocalNewerThanReceipt(t *testing.T) {
	p, backend, _, _, _, j, _, _ := newJournalTestProvider(t)
	hook := &logCapture{}
	logger.AddHook(hook)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{"/": {}}}
	p.backend = lister
	mt := time.Unix(1700000100, 500)
	data := patternBytes(256)
	name := "/newer-receipt.bin"
	_ = flushedOpFixture(t, p, backend, lister, name, data, mt)
	// Квитанция не совпала (источник изменился) — обычный путь с якорем:
	// локаль усечена до 64 байт, mtime на 10 минут НОВЕЕ квитанции;
	// запись backend — 1024 байта, скоммичена на 30 минут позже квитанции.
	newData := patternBytes(64)
	local := localJoin(p.root, name)
	if err := os.WriteFile(local, newData, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	newMt := mt.Add(10 * time.Minute)
	if err := os.Chtimes(local, newMt, newMt); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	backend.mu.Lock()
	backend.inodes[name] = 31
	backend.mu.Unlock()
	lister.dirs["/"] = []BackendEntry{{Name: path.Base(name), Inode: 31, Size: 1024, MtimeSec: 1700000100 + 1800, MtimeNsec: 0}}

	op, ok := j.Pending(OpUpload, name)
	if !ok {
		t.Fatal("операция с квитанцией не в журнале")
	}
	if err := p.executeUploadOp(context.Background(), op); err != nil {
		t.Fatalf("executeUploadOp = %v, ожидается nil (правка новее квитанции — выгрузка)", err)
	}
	if err := j.Ack(op); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	if got := backend.content(name); !bytes.Equal(got, newData) {
		t.Errorf("запись backend = %d байт, ожидается %d (правка выгружена по якорю-квитанции)", len(got), len(newData))
	}
	if c := hook.count("upload-guard-refused reason=version-regression"); c != 0 {
		t.Errorf("маркер version-regression на правке новее квитанции: %d, ожидается 0", c)
	}
	if got := j.Len(); got != 0 {
		t.Errorf("Len журнала = %d, ожидается 0", got)
	}
}

// TestRunIngestConflictCopyExitAcksIntent — ревью 2 MINOR 7: выход
// conflict-copy (успех) снимает намерение журнала (иначе его снимал бы
// следующий проход replayer'а перманентным Warn).
func TestRunIngestConflictCopyExitAcksIntent(t *testing.T) {
	p, backend, store, fstore, idx, j, _ := notifyJournalTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	const name = "cc-intent.txt"
	remote, local := gateSuspectSetup(t, p, backend, fstore, idx, store, name, 23, 10, -300*time.Second, 99, 600*time.Second, 10)
	gatePrimeLister(lister, "/", remote)
	p.WithEvents(&fakeEventsMeta{}, applyCfg(), EventsHooks{})

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/" + name, local: local, key: "/" + name}); err != nil {
		t.Fatalf("runIngest: %v", err)
	}
	// Выход conflict-copy — «ничего делать не надо» по исходному пути:
	// намерение снято.
	if got := j.Len(); got != 0 {
		t.Fatalf("Len журнала = %d, ожидается 0 (намерение снято на выходе conflict-copy)", got)
	}
	if j.HasPending(OpDelete, "/"+name) {
		t.Error("появилась OpDelete — конфликтная копия не должна ставиться в журнал исходного пути")
	}
}

// TestIngestOwnerTaskTrackedAndCanceled — ревью 2 MINOR 5: задача,
// пишущая в backend, зарегистрирована в activeUploads на ВСЁ время записи —
// REMOVED ставит ей флаг отмены (а не подменяет намерение на OpDelete),
// задача отменяется без truncate/flush.
func TestIngestOwnerTaskTrackedAndCanceled(t *testing.T) {
	p, backend, _, _, _, j, log := notifyJournalTestProvider(t)
	local := filepath.Join(p.root, "owner.txt")
	data := patternBytes(128)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	// Существующая запись backend (Create → EEXIST → OpenWrite) — локаль
	// остаётся plain, задача доходит до записи.
	backend.mu.Lock()
	backend.files["/owner.txt"] = []byte("seed")
	backend.inodes["/owner.txt"] = 21
	backend.mu.Unlock()
	wg := make(chan struct{})
	backend.mu.Lock()
	backend.writeGate = wg
	backend.mu.Unlock()

	done := make(chan error, 1)
	go func() {
		done <- p.runIngest(context.Background(), ingestTask{fsPath: "/owner.txt", local: local, key: "/owner.txt"})
	}()
	waitFor(t, func() bool { return containsOp(log, "write-entered:/owner.txt") })

	// Задача — владелец пути: зарегистрирована.
	p.activeMu.Lock()
	h, tracked := p.activeUploads["/owner.txt"]
	p.activeMu.Unlock()
	if !tracked || h == nil {
		t.Fatal("пишущая задача не зарегистрирована в activeUploads (ревью 2 MINOR 5)")
	}
	// REMOVED — флаг отмены, НЕ подмена намерения на OpDelete.
	p.handleLocalRemoved(local)
	if !h.cancel.Load() {
		t.Error("флаг отмены владельца не поставлен REMOVED'ом")
	}
	if j.HasPending(OpDelete, "/owner.txt") {
		t.Error("намерение подменено на OpDelete при активной выгрузке")
	}
	close(wg)
	if err := <-done; err != nil {
		t.Fatalf("runIngest = %v, ожидается nil (отмена — не ошибка)", err)
	}
	if containsKind(log, "truncate") || containsKind(log, "flush") {
		t.Errorf("версия подтверждена после отмены: %v", log.kinds())
	}
	if got := j.Len(); got != 0 {
		t.Errorf("Len журнала = %d, ожидается 0 (намерение снято: запись существовала до задачи)", got)
	}
	// Первая порция успела записаться ДО отмены (задача стояла внутри
	// Pwrite) — содержимое равно данным задачи; truncate/flush нет.
	if got := backend.content("/owner.txt"); !bytes.Equal(got, data) {
		t.Errorf("запись backend = %d байт, ожидается %d (порция до отмены)", len(got), len(data))
	}
}

// TestIngestDirectorySourceAcksIntent — ревью 2 NIT 10 (выход fi.IsDir):
// намерение снято, replayer не снимает его перманентным Warn.
func TestIngestDirectorySourceAcksIntent(t *testing.T) {
	p, _, _, _, _, j, _ := notifyJournalTestProvider(t)
	localDir := filepath.Join(p.root, "dir.txt")
	if err := os.Mkdir(localDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/dir.txt", local: localDir, key: "/dir.txt"}); err != nil {
		t.Fatalf("runIngest = %v, ожидается nil", err)
	}
	if got := j.Len(); got != 0 {
		t.Fatalf("Len журнала = %d, ожидается 0 (намерение снято на выходе directory-source)", got)
	}
}

// TestIngestCancelExistingEntryAcksIntent — ревью 2 NIT 10 (отмена после
// Create для существовавшей записи): намерение снято (replayer иначе снял
// бы его перманентным Warn «upload dropped»).
func TestIngestCancelExistingEntryAcksIntent(t *testing.T) {
	p, backend, _, _, _, j, log := notifyJournalTestProvider(t)
	local := filepath.Join(p.root, "exist-cancel.txt")
	if err := os.WriteFile(local, patternBytes(64), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	backend.mu.Lock()
	backend.files["/exist-cancel.txt"] = []byte("seed")
	backend.inodes["/exist-cancel.txt"] = 25
	backend.writeGate = make(chan struct{})
	backend.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- p.runIngest(ctx, ingestTask{fsPath: "/exist-cancel.txt", local: local, key: "/exist-cancel.txt"})
	}()
	waitFor(t, func() bool { return containsOp(log, "write-entered:/exist-cancel.txt") })
	p.handleLocalRemoved(local)
	backend.mu.Lock()
	close(backend.writeGate)
	backend.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatalf("runIngest = %v, ожидается nil", err)
	}
	if containsKind(log, "flush") || containsKind(log, "truncate") {
		t.Errorf("версия подтверждена при отмене: %v", log.kinds())
	}
	if got := j.Len(); got != 0 {
		t.Fatalf("Len журнала = %d, ожидается 0 (намерение снято на отмене существовавшей записи)", got)
	}
}

// TestNeedsResizeRecordRefreshesDiskTimestamp — ревью 2 MINOR 8: повторная
// регистрация той же сигнатуры освежает recorded_at НА ДИСКЕ (rewrite
// tmp+rename, одна строка пути) — после рестарта запись не отбрасывается
// как просроченная, гвард «эхо откатанной гидрации» живёт.
func TestNeedsResizeRecordRefreshesDiskTimestamp(t *testing.T) {
	file := filepath.Join(t.TempDir(), needsResizeJournalName)
	r := newNeedsResizeRegistry(needsResizeTTL)
	now := time.Unix(1700000000, 0)
	r.now = func() time.Time { return now }
	if err := r.attachFile(file); err != nil {
		t.Fatalf("attachFile: %v", err)
	}
	r.Record("/r.txt", 4, 18)
	// +59 минут — строка на диске почти просрочена; повтор FETCH той же
	// сигнатуры освежает срок.
	now = now.Add(59 * time.Minute)
	r.Record("/r.txt", 4, 18)
	r.Close()

	// «Рестарт» на минуту позже освежения (+61 мин от записи строки):
	// без refresh строка старше TTL и отбрасывается.
	r2 := newNeedsResizeRegistry(needsResizeTTL)
	now2 := now.Add(2 * time.Minute)
	r2.now = func() time.Time { return now2 }
	if err := r2.attachFile(file); err != nil {
		t.Fatalf("attachFile (restart): %v", err)
	}
	defer r2.Close()
	if _, ok := r2.Pending("/r.txt"); !ok {
		t.Fatal("запись отброшена после рестарта — recorded_at на диске не освежён (ревью 2 MINOR 8)")
	}
}

// TestNeedsResizeCloseStopsPersistence — ревью 2 NIT 11: после Close()
// append НЕ переоткрывает файл (запись живёт в памяти); явный attachFile
// возвращает персистентность.
func TestNeedsResizeCloseStopsPersistence(t *testing.T) {
	file := filepath.Join(t.TempDir(), needsResizeJournalName)
	r := newNeedsResizeRegistry(needsResizeTTL)
	if err := r.attachFile(file); err != nil {
		t.Fatalf("attachFile: %v", err)
	}
	r.Record("/a.txt", 4, 18)
	r.Close()
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	r.Record("/b.txt", 1, 2) // после Close — только память
	if _, ok := r.Pending("/b.txt"); !ok {
		t.Fatal("запись не живёт в памяти после Close")
	}
	after, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("read file after Close: %v", err)
	}
	if string(before) != string(after) {
		t.Errorf("файл изменён после Close: %q", string(after))
	}
	// Явное подключение возвращает персистентность.
	if err := r.attachFile(file); err != nil {
		t.Fatalf("attachFile (reopen): %v", err)
	}
	defer r.Close()
	r.Record("/c.txt", 3, 4)
	after2, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("read file after reopen: %v", err)
	}
	if !strings.Contains(string(after2), `"key":"/c.txt"`) {
		t.Errorf("запись не попала в файл после reopen: %q", string(after2))
	}
}

// TestIngestUnstableWriterWarnsOnce — ревью 2 MINOR 6: сброс кулдауна после
// ВТОРОЙ пробы — каждый повтор занятого файла больше не «первый» исход:
// Warn [ingest_source_unstable] ровно один на серию повторов.
func TestIngestUnstableWriterWarnsOnce(t *testing.T) {
	p, _, _, _, _, _, _ := notifyJournalTestProvider(t)
	clock := newFakeClock(time.Unix(0, 0))
	p.clock = clock
	hook := &logCapture{}
	logger.AddHook(hook)
	local := filepath.Join(p.root, "warn-once.txt")
	if err := os.WriteFile(local, patternBytes(64), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	prev := ingestWriterProbe
	ingestWriterProbe = func(string) error {
		return windows.ERROR_SHARING_VIOLATION
	}
	defer func() { ingestWriterProbe = prev }()

	for pass := 0; pass < 3; pass++ {
		if pass > 0 {
			clock.advance(31 * time.Second) // TTL 30 с истекает — гейт пропускает
		}
		err := p.runIngest(context.Background(), ingestTask{fsPath: "/warn-once.txt", local: local, key: "/warn-once.txt"})
		if !errors.Is(err, errSourceUnstable) {
			t.Fatalf("проход %d: runIngest = %v, ожидается errSourceUnstable", pass, err)
		}
	}
	if n := hook.countWarn("[ingest_source_unstable]"); n != 1 {
		t.Errorf("Warn [ingest_source_unstable] = %d, ожидается ровно 1 (Warn-once, сброс кулдауна после второй пробы)", n)
	}
}

// --- Ревью 3: MINOR 1 (владелец пути перерегистрируется), m15 (очистка
// --- finalizeWarned), m02d/m14 (TryLock), m12a (мультичанк) ---

// TestIngestOwnerReregisteredAfterPathLock — ревью 3 MINOR 1 (интеграция
// пробы TestZZProbeOwnerReregistered): две задачи одного пути; задача A
// стоит в пробе писателя, задача B — в первом запросе состояния
// (standardGate). Ранний trackUpload B был no-op поверх живой регистрации
// A; после захвата мьютекса пути B ПЕРЕРЕГИСТРИРУЕТСЯ владельцем
// (trackUploadOwner, ревью 2 MINOR 5): после выхода A
// activeUploads[key] != hA; REMOVED ставит флаг отмены владельцу и НЕ
// подменяет намерение на OpDelete; по завершении обеих задач
// activeUploads пуст. Мутант m04 (удалён trackUploadOwner) — красный.
func TestIngestOwnerReregisteredAfterPathLock(t *testing.T) {
	p, _, store, _, _, j, _ := notifyJournalTestProvider(t)
	const name = "/owner-reg.txt"
	local := filepath.Join(p.root, "owner-reg.txt")
	if err := os.WriteFile(local, patternBytes(256), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	var calls atomic.Int32
	probeA := make(chan error, 1)
	probeB := make(chan error, 1)
	prev := ingestWriterProbe
	defer func() { ingestWriterProbe = prev }()
	ingestWriterProbe = func(string) error {
		if calls.Add(1) == 1 {
			return <-probeA
		}
		return <-probeB
	}
	doneA := make(chan error, 1)
	go func() { doneA <- p.runIngest(context.Background(), ingestTask{fsPath: name, local: local, key: name}) }()
	waitFor(t, func() bool { return calls.Load() == 1 })
	p.activeMu.Lock()
	hA, okA := p.activeUploads[name]
	p.activeMu.Unlock()
	if !okA || hA == nil {
		t.Fatalf("задача A не зарегистрирована, владея путём")
	}
	doneB := make(chan error, 1)
	go func() { doneB <- p.runIngest(context.Background(), ingestTask{fsPath: name, local: local, key: name}) }()
	gate := make(chan struct{})
	store.mu.Lock()
	store.standardGate = gate
	store.standardGatePath = local
	store.mu.Unlock()
	probeA <- windows.ERROR_SHARING_VIOLATION
	if err := <-doneA; !errors.Is(err, errSourceUnstable) {
		t.Fatalf("задача A = %v, ожидается errSourceUnstable", err)
	}
	// Кулдаун от исхода A (30 с) не должен перекрывать попытку B —
	// в проде replayer повторил бы после TTL; тест сокращает ожидание.
	p.ingestBlockedReset(name)
	registered := false
	var hB *uploadHandle
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		p.activeMu.Lock()
		hB, registered = p.activeUploads[name]
		p.activeMu.Unlock()
		if registered && hB != hA {
			break
		}
		registered = false
		time.Sleep(2 * time.Millisecond)
	}
	if !registered {
		t.Errorf("ожидающая задача B владеет путём, но НЕ зарегистрирована в activeUploads (trackUploadOwner снят?)")
	}
	p.handleLocalRemoved(local)
	replaced := j.HasPending(OpDelete, name)
	cancelSet := registered && hB.cancel.Load()
	if registered && !cancelSet {
		t.Errorf("REMOVED не поставил флаг отмены владельцу пути")
	}
	if replaced {
		t.Errorf("намерение подменено OpDelete при активном владельце пути")
	}
	close(gate)
	// B после снятия gate: в корректном коде видит флаг отмены (поставлен
	// ДО закрытия gate) и выходит по pre-probe проверке с снятым
	// намерением — probeB не вызывается (send с таймаутом: под m04 путь
	// не зарегистрирован, REMOVED подменил намерение на OpDelete и B
	// доходит до пробы — доставляем violation, чтобы B завершилась).
	select {
	case probeB <- windows.ERROR_SHARING_VIOLATION:
	case <-time.After(2 * time.Second):
	}
	errB := <-doneB
	p.activeMu.Lock()
	left := len(p.activeUploads)
	p.activeMu.Unlock()
	if left != 0 {
		t.Errorf("утечка activeUploads: len=%d после завершения обеих задач", left)
	}
	if errB != nil {
		t.Errorf("задача B = %v, ожидается nil (отмена до пробы — намерение снято)", errB)
	}
}

// TestFinalizePendingWarnOnceThenRefreshAfterCompletion — ревью 3 m15:
// очистка finalizeWarned при УСПЕШНОЙ доведённой финализации
// (journal.go: success clear) закреплена — эпизод 1 (занятый файл) Warn 1,
// эпизод 2 после завершения эпизода 1 (файл освобождён) снова Warn:
// без success clear эпизод 2 остался бы подавленным (0 Warn).
func TestFinalizePendingWarnOnceThenRefreshAfterCompletion(t *testing.T) {
	p, backend, _, _, _, j, _, _ := newJournalTestProvider(t)
	hook := &logCapture{}
	logger.AddHook(hook)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{"/": {}}}
	p.backend = lister
	mt := time.Unix(1700000100, 500)
	data := patternBytes(256)
	name := "/warn-refresh.bin"
	op := flushedOpFixture(t, p, backend, lister, name, data, mt)
	local := localJoin(p.root, name)

	// Эпизод 1: файл занят — Warn поднят.
	br := &countingBusyRemover{path: local}
	p.remover = br
	if err := p.executeUploadOp(context.Background(), op); !errors.Is(err, errFinalizePending) {
		t.Fatalf("эпизод 1 = %v, ожидается errFinalizePending", err)
	}
	if n := hook.countWarn("[finalize_pending]"); n != 1 {
		t.Fatalf("Warn эпизода 1 = %d, ожидается 1", n)
	}
	// Повтор того же эпизода — подавлен (Warn-once).
	if err := p.executeUploadOp(context.Background(), op); !errors.Is(err, errFinalizePending) {
		t.Fatalf("повтор эпизода 1 = %v", err)
	}
	if n := hook.countWarn("[finalize_pending]"); n != 1 {
		t.Errorf("Warn после повтора = %d, ожидается 1 (Warn-once)", n)
	}

	// Файл освобождён — эпизод 1 доведён: success clear снимает состояние.
	br.calls.Store(0)
	p.remover = osRemover{}
	if err := p.executeUploadOp(context.Background(), op); err != nil {
		t.Fatalf("доведение эпизода 1 = %v, ожидается nil", err)
	}
	if err := j.Ack(op); err != nil {
		t.Fatalf("Ack: %v", err)
	}

	// Эпизод 2: снова занятый файл — Warn поднят ЗАНОВО (состояние чисто).
	if err := j.Add(flushedUploadOp(name, int64(len(data)), mt)); err != nil {
		t.Fatalf("Add эпизода 2: %v", err)
	}
	op2, ok := j.Pending(OpUpload, name)
	if !ok {
		t.Fatal("операция эпизода 2 не в журнале")
	}
	p.remover = br
	if err := p.executeUploadOp(context.Background(), op2); !errors.Is(err, errFinalizePending) {
		t.Fatalf("эпизод 2 = %v, ожидается errFinalizePending", err)
	}
	if n := hook.countWarn("[finalize_pending]"); n != 2 {
		t.Errorf("Warn эпизода 2 = %d, ожидается 2 (success clear освежил состояние; m15)", n)
	}
}

// TestFinalizePendingWarnStateClearedWhenOpLeaves — ревью 3 (очистки на
// выходах мимо сайтов: локаль исчезла — перманентное снятие в
// executeUploadOp; REMOVED → ReplaceUploadWithDelete): после ухода операции
// пути состояние finalizeWarned пусто — новая операция получает свой Warn.
func TestFinalizePendingWarnStateClearedWhenOpLeaves(t *testing.T) {
	p, backend, _, _, idx, j, _, _ := newJournalTestProvider(t)
	hook := &logCapture{}
	logger.AddHook(hook)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{"/": {}}}
	p.backend = lister
	mt := time.Unix(1700000100, 500)
	data := patternBytes(256)
	name := "/stale-warn.bin"
	op := flushedOpFixture(t, p, backend, lister, name, data, mt)
	local := localJoin(p.root, name)
	if err := idx.Put(30, name); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	br := &countingBusyRemover{path: local}
	p.remover = br

	// Эпизод 1: занятый файл — Warn поднят.
	if err := p.executeUploadOp(context.Background(), op); !errors.Is(err, errFinalizePending) {
		t.Fatalf("эпизод 1 = %v, ожидается errFinalizePending", err)
	}
	if n := hook.countWarn("[finalize_pending]"); n != 1 {
		t.Fatalf("Warn эпизода 1 = %d, ожидается 1", n)
	}

	// Локаль исчезла — перманентное снятие в executeUploadOp: состояние
	// finalizeWarned очищено.
	if err := os.Remove(local); err != nil {
		t.Fatalf("remove local: %v", err)
	}
	op, ok := j.Pending(OpUpload, name)
	if !ok {
		t.Fatal("операция не в журнале")
	}
	if err := p.executeUploadOp(context.Background(), op); !isPermanentOpError(err) {
		t.Fatalf("executeUploadOp без локали = %v, ожидается перманентное снятие", err)
	}
	if err := j.Ack(op); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	p.finalizeWarnMu.Lock()
	mapLen := len(p.finalizeWarned)
	p.finalizeWarnMu.Unlock()
	if mapLen != 0 {
		t.Errorf("finalizeWarned не очищен после перманентного снятия (len=%d)", mapLen)
	}

	// Локаль и операция восстановлены, файл снова занят — эпизод 2
	// получает свой Warn.
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("recreate local: %v", err)
	}
	if err := os.Chtimes(local, mt, mt); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	if err := j.Add(flushedUploadOp(name, int64(len(data)), mt)); err != nil {
		t.Fatalf("Add эпизода 2: %v", err)
	}
	op2, ok := j.Pending(OpUpload, name)
	if !ok {
		t.Fatal("операция эпизода 2 не в журнале")
	}
	if err := p.executeUploadOp(context.Background(), op2); !errors.Is(err, errFinalizePending) {
		t.Fatalf("эпизод 2 = %v, ожидается errFinalizePending", err)
	}
	if n := hook.countWarn("[finalize_pending]"); n != 2 {
		t.Errorf("Warn эпизода 2 = %d, ожидается 2 (состояние очищено при уходе операции)", n)
	}

	// REMOVED → ReplaceUploadWithDelete: эпизод закрыт, состояние снова
	// пусто, намерение заменено на OpDelete.
	p.handleLocalRemoved(local)
	if !j.HasPending(OpDelete, name) {
		t.Fatal("REMOVED не заменил выгрузку на OpDelete")
	}
	p.finalizeWarnMu.Lock()
	mapLen = len(p.finalizeWarned)
	p.finalizeWarnMu.Unlock()
	if mapLen != 0 {
		t.Errorf("finalizeWarned не очищен после ReplaceUploadWithDelete (len=%d)", mapLen)
	}
}

// TestJournalReplayFinalizePendingTryLockHeld — ревью 3 m02d/m14: мьютекс
// пути занят (задача воркера выгружает путь) — финализирующий повтор
// НЕ блокирует единственного replayer: TryLock возвращает занятость,
// executeUploadOp немедленно отвечает errFinalizePending (пауза), операции
// очереди (mkdir) исполняются. Мутант m02d (TryLock → «занято» = обычный
// путь) — журнал уплотняется до 0; мутант m14 (blocking lock) — replayer
// стоит >5 с.
func TestJournalReplayFinalizePendingTryLockHeld(t *testing.T) {
	p, backend, _, _, _, j, _, _ := newJournalTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{"/": {}}}
	p.backend = lister
	mt := time.Unix(1700000100, 500)
	name := "/held-lock.bin"
	op := flushedOpFixture(t, p, backend, lister, name, patternBytes(256), mt)
	unlock := p.uploadPathLock(name)
	defer unlock()
	if err := os.Mkdir(filepath.Join(p.root, "zz-other-dir"), 0o755); err != nil {
		t.Fatalf("mkdir local: %v", err)
	}
	if err := j.Add(JournalOp{Type: OpMkdir, Path: "/zz-other-dir"}); err != nil {
		t.Fatalf("Add mkdir: %v", err)
	}
	cancel := startReplay(t, p)
	defer cancel()
	waitFor(t, func() bool { return backend.hasDir("/zz-other-dir") })
	time.Sleep(100 * time.Millisecond)
	if got := j.Len(); got != 1 {
		t.Errorf("Len журнала = %d, ожидается 1 (осталась только удержанная Flushed-операция)", got)
	}
	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- p.executeUploadOp(context.Background(), op) }()
	select {
	case err := <-done:
		if !errors.Is(err, errFinalizePending) {
			t.Errorf("executeUploadOp на занятом пути = %v, ожидается errFinalizePending", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("executeUploadOp заблокировался >5 с на занятом мьютексе пути")
	}
	_ = start
}

// gateOffsetBackend — fakeIngestBackend, чья запись порции на offset >=
// 4 MiB (второй чанк) блокируется до закрытия gate — детерминированная
// точка «второй чанк в записи» (ревью 3 m12a).
type gateOffsetBackend struct {
	*fakeIngestBackend
	gate        chan struct{}
	entered     chan struct{}
	enteredFlag *atomic.Bool
}

func (b *gateOffsetBackend) wrap(f ingestFile, eno syscall.Errno) (ingestFile, syscall.Errno) {
	if eno != 0 {
		return f, eno
	}
	return &gateOffsetFile{fakeIngestFile: *f.(*fakeIngestFile), bk: b}, 0
}

func (b *gateOffsetBackend) Create(ctx meta.Context, p string) (ingestFile, syscall.Errno) {
	f, eno := b.fakeIngestBackend.Create(ctx, p)
	return b.wrap(f, eno)
}

func (b *gateOffsetBackend) OpenWrite(ctx meta.Context, p string) (ingestFile, syscall.Errno) {
	f, eno := b.fakeIngestBackend.OpenWrite(ctx, p)
	return b.wrap(f, eno)
}

type gateOffsetFile struct {
	fakeIngestFile
	bk *gateOffsetBackend
}

func (f *gateOffsetFile) Pwrite(ctx meta.Context, buf []byte, off int64) (int, syscall.Errno) {
	if off >= 4<<20 {
		f.bk.enteredFlag.Store(true)
		select {
		case f.bk.entered <- struct{}{}:
		default:
		}
		<-f.bk.gate
	}
	return f.fakeIngestFile.Pwrite(ctx, buf, off)
}

// TestIngestCancelExistingEntryMultichunkAcksIntent — ревью 3 m12a:
// REMOVED в окне записи ВТОРОГО чанка существовавшей записи — задание
// снимается и намерение снято (ackIntent в цикле чтения).
func TestIngestCancelExistingEntryMultichunkAcksIntent(t *testing.T) {
	p, backend, _, _, _, j, log := notifyJournalTestProvider(t)
	local := filepath.Join(p.root, "multi.txt")
	data := patternBytes(8 << 20) // два с лишним чанка
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	backend.mu.Lock()
	backend.files["/multi.txt"] = []byte("seed")
	backend.inodes["/multi.txt"] = 25
	backend.mu.Unlock()
	// Детерминированная точка: запись ВТОРОГО чанка (off >= 4 MiB)
	// блокируется на gate — чанк-1 прошёл, версия не подтверждена.
	gate := make(chan struct{})
	entered := make(chan struct{}, 1)
	var enteredFlag atomic.Bool
	bk := &gateOffsetBackend{
		fakeIngestBackend: backend,
		gate:              gate,
		entered:           entered,
		enteredFlag:       &enteredFlag,
	}
	p.ibackend = bk

	done := make(chan error, 1)
	go func() {
		done <- p.runIngest(context.Background(), ingestTask{fsPath: "/multi.txt", local: local, key: "/multi.txt"})
	}()
	waitFor(t, func() bool { return containsOp(log, "open:/multi.txt") })
	// Create для существующей записи отвечает EEXIST и НЕ логируется;
	// вход в OpenWrite фиксирует "open:".
	waitFor(t, enteredFlag.Load)

	// REMOVED в окне записи второго чанка.
	p.handleLocalRemoved(local)
	close(gate)
	if err := <-done; err != nil {
		t.Fatalf("runIngest = %v, ожидается nil", err)
	}
	if containsKind(log, "flush") || containsKind(log, "truncate") {
		t.Errorf("версия подтверждена при отмене: %v", log.kinds())
	}
	if got := j.Len(); got != 0 {
		t.Fatalf("Len журнала = %d, ожидается 0 (намерение снято на отмене во втором чанке)", got)
	}
	// Обе порции успели записаться до отмены — контент донесён полностью
	// (запись порций не отменяется, отменяется только подтверждение).
	if got := backend.content("/multi.txt"); !bytes.Equal(got, data) {
		t.Errorf("запись backend = %d байт, ожидается %d", len(got), len(data))
	}
}

// TestJournalAckCompactionUnderSharedReader — компакция Ack под открытым
// read-хендлом читателя дегидратации (финальное интеграционное ревью M1):
// читатель держит хендл с FILE_SHARE_DELETE (тот же режим, что
// openOpsJournalShared), Ack переуплотняет журнал. Исход — по эмпирической
// пробе сборки: если rename поверх файла с FILE_SHARE_DELETE-хендлом
// допускается — компакция проходит без ошибки и на диске остаётся одна
// строка; если отказывает (наблюдение ревьюера на этой сборке) — фиксируется
// retry-поведение писателя: ошибка наверх после бюджета ретраев, память без
// потери данных, append-хендл переоткрыт, журнал цел (устаревшая строка
// доигрывается идемпотентным replay при перезагрузке).
func TestJournalAckCompactionUnderSharedReader(t *testing.T) {
	dir := t.TempDir()
	jPath := filepath.Join(dir, opsJournalName)
	j, err := NewJournal(dir)
	if err != nil {
		t.Fatalf("NewJournal: %v", err)
	}
	defer func() { _ = j.Close() }()
	for _, p := range []string{"/a.txt", "/b.txt"} {
		if err := j.Add(JournalOp{Type: OpUpload, Path: p}); err != nil {
			t.Fatalf("Add %s: %v", p, err)
		}
	}

	// Проба сборки: rename поверх файла с открытым FILE_SHARE_DELETE-хендлом.
	probeDir := t.TempDir()
	target := filepath.Join(probeDir, "target")
	if err := os.WriteFile(target, []byte("old"), 0o644); err != nil {
		t.Fatalf("probe write: %v", err)
	}
	rh, rerr := windows.CreateFile(windows.StringToUTF16Ptr(target), windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if rerr != nil {
		t.Fatalf("open probe reader: %v", rerr)
	}
	if err := os.WriteFile(filepath.Join(probeDir, "tmp"), []byte("new"), 0o644); err != nil {
		t.Fatalf("probe write tmp: %v", err)
	}
	renamed := os.Rename(filepath.Join(probeDir, "tmp"), target) == nil
	_ = windows.CloseHandle(rh)

	// Читатель дегидратации держит хендл журнала во время компакции Ack.
	f, err := openOpsJournalShared(jPath)
	if err != nil {
		t.Fatalf("open shared reader: %v", err)
	}
	ops := j.Ops()
	if len(ops) != 2 {
		t.Fatalf("ops = %d, ожидается 2", len(ops))
	}
	aerr := j.Ack(ops[0])
	if renamed {
		// Rename под FILE_SHARE_DELETE-хендлом допускается: компакция
		// проходит, на диске — только оставшаяся операция.
		if aerr != nil {
			t.Fatalf("Ack под FILE_SHARE_DELETE-хендлом = %v, ожидается nil", aerr)
		}
		content, rerr := os.ReadFile(jPath)
		if rerr != nil {
			t.Fatalf("read journal: %v", rerr)
		}
		if bytes.Contains(content, []byte("/a.txt")) || !bytes.Contains(content, []byte("/b.txt")) {
			t.Errorf("файл после компакции не соответствует памяти: %s", content)
		}
	} else {
		// Rename под хендлом отказывает: бюджет ретраев исчерпан — прежнее
		// поведение (ошибка наверх, reopen); память без потери данных,
		// append работает.
		if aerr == nil {
			t.Fatal("Ack = nil, ожидается ошибка rename (проба показала отказ rename под FILE_SHARE_DELETE)")
		}
		if got := j.Len(); got != 1 {
			t.Fatalf("Len после неудавшейся компакции = %d, ожидается 1 (данные не потеряны)", got)
		}
		if err := j.Add(JournalOp{Type: OpUpload, Path: "/c.txt"}); err != nil {
			t.Fatalf("append after failed compaction: %v", err)
		}
		content, rerr := os.ReadFile(jPath)
		if rerr != nil {
			t.Fatalf("read journal: %v", rerr)
		}
		if !bytes.Contains(content, []byte("/c.txt")) {
			t.Errorf("append после неудавшейся компакции не попал в файл (хендл не переоткрыт): %s", content)
		}
	}
	_ = f.Close()
	// Журнал цел: переоткрытие загружает оставшиеся операции.
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	j2, err := NewJournal(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = j2.Close() }()
	remaining := map[string]bool{}
	for _, op := range j2.Ops() {
		remaining[op.Path] = true
	}
	if !remaining["/b.txt"] {
		t.Errorf("/b.txt не загружена после переоткрытия: %v", remaining)
	}
}

// TestLoadPendingOpPathsRetriesSharingViolation — читатель журнала повторяет
// открытие при ошибке совместного доступа Windows (32, финальное ревью M1):
// файл кратко держит хендл без совместного чтения (компакция писателя,
// антивирус) — после снятия блокировки открытие проходит (задержка ≥ паузы
// ретрая — ретрай был); при удержании блокировки бюджет исчерпан —
// fail-closed: ошибка, не пустой набор.
func TestLoadPendingOpPathsRetriesSharingViolation(t *testing.T) {
	dir := t.TempDir()
	jPath := filepath.Join(dir, opsJournalName)
	if err := os.WriteFile(jPath, []byte("{\"type\":\"upload\",\"path\":\"/a.txt\",\"ts\":1}\n"), 0o644); err != nil {
		t.Fatalf("write journal: %v", err)
	}
	path16, err := windows.UTF16PtrFromString(jPath)
	if err != nil {
		t.Fatalf("utf16: %v", err)
	}

	// Блокировка снята через 30 мс: первая попытка отказывает (32),
	// вторая проходит.
	h, err := windows.CreateFile(path16, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("open blocker: %v", err)
	}
	go func() {
		time.Sleep(30 * time.Millisecond)
		_ = windows.CloseHandle(h)
	}()
	start := time.Now()
	pending, err := LoadPendingOpPaths(dir)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("LoadPendingOpPaths после снятия блокировки = %v, ожидается nil", err)
	}
	if !pending["/a.txt"] {
		t.Errorf("ключ /a.txt отсутствует: %v", pending)
	}
	if elapsed < 20*time.Millisecond {
		t.Errorf("открытие прошло за %s, ожидается ≥ 20 мс (ретрай после первой ошибки 32)", elapsed.Truncate(time.Millisecond))
	}

	// Блокировка держится: бюджет исчерпан — ошибка наверх (fail-closed).
	h2, err := windows.CreateFile(path16, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("open blocker(2): %v", err)
	}
	defer func() { _ = windows.CloseHandle(h2) }()
	if _, err := LoadPendingOpPaths(dir); err == nil {
		t.Fatal("LoadPendingOpPaths под блокировкой = nil, ожидается ошибка (fail-closed)")
	}
}

// TestJournalDeletePrunesBrokenMark — время жизни метки «битый» (финальное
// интеграционное ревью D13): успешное удаление записи журналом снимает
// запись индекса и метку её inode — метка не переживает файл (иначе
// пересоздание пути под другим inode отказывало бы дегидратации
// placeholder_broken до рестарта serve).
func TestJournalDeletePrunesBrokenMark(t *testing.T) {
	p, backend, _, _, idx, _, _, _ := newJournalTestProvider(t)
	if p.broken == nil {
		t.Fatal("реестр меток не подключён")
	}
	backend.mu.Lock()
	backend.files["/gone.bin"] = []byte("data")
	backend.inodes["/gone.bin"] = 7
	backend.mu.Unlock()
	if err := idx.Put(7, "/gone.bin"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	if added, err := p.broken.Mark(brokenTestMark(7, "/gone.bin")); err != nil || !added {
		t.Fatalf("Mark = %v, %v", added, err)
	}
	if _, ok := p.broken.LookupIno(7); !ok {
		t.Fatal("метка не поставлена (фикстура)")
	}

	if err := p.executeDeleteOp(context.Background(), &JournalOp{Type: OpDelete, Path: "/gone.bin", Ino: 7}); err != nil {
		t.Fatalf("executeDeleteOp = %v, ожидается nil", err)
	}
	if _, ok := idx.Path(7); ok {
		t.Error("индекс не почищен после удаления")
	}
	if _, ok := p.broken.LookupIno(7); ok {
		t.Error("метка inode 7 пережила удаление записи (prune после delete не вызван)")
	}
	if _, ok := p.broken.LookupPath("/gone.bin"); ok {
		t.Error("метка по пути пережила удаление записи")
	}

	// Прочие метки живых записей не задеваются.
	backend.mu.Lock()
	backend.files["/kept.bin"] = []byte("keep")
	backend.inodes["/kept.bin"] = 8
	backend.mu.Unlock()
	if err := idx.Put(8, "/kept.bin"); err != nil {
		t.Fatalf("idx.Put(kept): %v", err)
	}
	if added, err := p.broken.Mark(brokenTestMark(8, "/kept.bin")); err != nil || !added {
		t.Fatalf("Mark(kept) = %v, %v", added, err)
	}
	if err := p.executeDeleteOp(context.Background(), &JournalOp{Type: OpDelete, Path: "/gone2.bin", Ino: 9}); err != nil {
		t.Fatalf("executeDeleteOp(gone2) = %v, ожидается nil", err)
	}
	if _, ok := p.broken.LookupIno(8); !ok {
		t.Error("метка живой записи 8 снята prune'ом неверно")
	}
}

// TestJournalRenameRetryRecoversAfterSharedReader — ретрай rename писателя
// (финальное интеграционное ревью M1): хендл читателя на журнале блокирует
// замену КРАТКО (снят через 60 мс) — Ack с компакцией доводится ретраем
// (бюджет 10×20 мс > 60 мс); без ретрая (прямая os.Rename) Ack возвращал
// бы ошибку немедленно. Компакция доведена: на диске только оставшаяся
// операция.
func TestJournalRenameRetryRecoversAfterSharedReader(t *testing.T) {
	dir := t.TempDir()
	jPath := filepath.Join(dir, opsJournalName)
	j, err := NewJournal(dir)
	if err != nil {
		t.Fatalf("NewJournal: %v", err)
	}
	defer func() { _ = j.Close() }()
	for _, p := range []string{"/a.txt", "/b.txt"} {
		if err := j.Add(JournalOp{Type: OpUpload, Path: p}); err != nil {
			t.Fatalf("Add %s: %v", p, err)
		}
	}

	// Блокирующий хендл на цели rename (тот же режим, что читатель
	// дегидратации: любой открытый хендл на этой сборке отказывает rename).
	h, err := openOpsJournalShared(jPath)
	if err != nil {
		t.Fatalf("open blocker: %v", err)
	}
	go func() {
		time.Sleep(60 * time.Millisecond)
		_ = h.Close()
	}()

	ops := j.Ops()
	start := time.Now()
	if aerr := j.Ack(ops[0]); aerr != nil {
		t.Fatalf("Ack с ретраем = %v, ожидается nil (блокировка снята в бюджете ретрая)", aerr)
	}
	if elapsed := time.Since(start); elapsed < 40*time.Millisecond {
		t.Errorf("Ack прошёл за %s, ожидается ≥ 40 мс (первая попытка отказывает под блокировкой)", elapsed.Truncate(time.Millisecond))
	}
	content, rerr := os.ReadFile(jPath)
	if rerr != nil {
		t.Fatalf("read journal: %v", rerr)
	}
	if bytes.Contains(content, []byte("/a.txt")) || !bytes.Contains(content, []byte("/b.txt")) {
		t.Errorf("файл после компакции не соответствует памяти: %s", content)
	}
}
