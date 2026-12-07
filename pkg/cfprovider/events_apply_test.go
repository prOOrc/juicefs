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

// Тесты применителя событий (add-cfapi-events-consumer, задача 5.1):
// семь типов по таблице design.md D4 (имена — по строкам Verified-by
// спеки), синтетика границы (D6), отложенные (D12), инварианты применителя
// (журнал выгрузки не пишется, супрессия самособытий, инвалидация кэша,
// валидация путей, unknown-типы, порядок получения). cldapi.dll не
// вызывается — newIngestTestProvider с подменными backend/store.
package cfprovider

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/juicedata/juicefs/pkg/cfapi"
	"github.com/juicedata/juicefs/pkg/meta/pb"
)

// ---------------------------------------------------------------------------
// Фикстуры.
// ---------------------------------------------------------------------------

// applyCfg — сокращённые тайминги отложенных (спеки D12: busy/journal TTL
// и опрос в тестах — миллисекунды).
func applyCfg() EventsConfig {
	cfg := DefaultEventsConfig()
	cfg.DeferredPoll = 20 * time.Millisecond
	return cfg
}

// newApplyEvents — применитель с подменными backend/store и журналом в
// временном каталоге состояния; Run не запускается — методы применителя
// вызываются тестом напрямую (последовательность и детерминизм).
func newApplyEvents(t *testing.T, tune func(cfg *EventsConfig)) (*Provider, *Events, *fakeIngestBackend, *fakeStore, *Index, *Journal) {
	t.Helper()
	p, backend, _, fstore, idx, _ := newIngestTestProvider(t)
	j, err := NewJournal(t.TempDir())
	if err != nil {
		t.Fatalf("NewJournal: %v", err)
	}
	t.Cleanup(func() { _ = j.Close() })
	p.journal = j
	// Листинг backend (Lookup меты для родительской цепочки и повтора
	// отложенных) — подменный, каталоги пусты по умолчанию.
	p.backend = &fakeBackend{dirs: map[string][]BackendEntry{}}
	cfg := applyCfg()
	if tune != nil {
		tune(&cfg)
	}
	p.WithEvents(&fakeEventsMeta{}, cfg, EventsHooks{})
	return p, p.Events(), backend, fstore, idx, j
}

// seedPlaceholder — локальная own-запись: реальный файл диска + модель
// фильтра (fakeStore: плейсхолдер с identity = inode) + запись индекса +
// stat-версия для сверок.
func seedPlaceholder(t *testing.T, p *Provider, fstore *fakeStore, rel string, ino uint64, size int64, mtime time.Time, inSync, pinned bool) string {
	t.Helper()
	local := localJoin(p.root, rel)
	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		t.Fatalf("mkdir parent of %s: %v", rel, err)
	}
	if err := os.WriteFile(local, []byte(strings.Repeat("v", int(size))), 0o644); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
	if err := p.idx.Put(ino, rel); err != nil {
		t.Fatalf("idx.Put %s: %v", rel, err)
	}
	info := fakeStdInfoWithIdentity(ino)
	if inSync {
		info.InSyncState = cfapi.InSyncStateInSync
	} else {
		info.InSyncState = cfapi.InSyncStateNotInSync
	}
	if pinned {
		info.PinState = cfapi.PinStatePinned
	}
	fstore.mu.Lock()
	// Карты могут быть не заданы фикстурой — ленивая инициализация (как
	// в fakeStore.Convert).
	if fstore.stats == nil {
		fstore.stats = map[string]fakeStat{}
	}
	fstore.local[local] = true
	fstore.standard[local] = info
	fstore.stats[local] = fakeStat{size: size, mtime: mtime}
	fstore.mu.Unlock()
	return local
}

// seedDir — локальный own-каталог: реальный Mkdir + модель фильтра + индекс.
func seedDir(t *testing.T, p *Provider, fstore *fakeStore, rel string, ino uint64) string {
	t.Helper()
	local := localJoin(p.root, rel)
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", rel, err)
	}
	if err := p.idx.Put(ino, rel); err != nil {
		t.Fatalf("idx.Put %s: %v", rel, err)
	}
	info := fakeStdInfoWithIdentity(ino)
	info.InSyncState = cfapi.InSyncStateInSync
	fstore.mu.Lock()
	if fstore.stats == nil {
		fstore.stats = map[string]fakeStat{}
	}
	fstore.local[local] = true
	fstore.standard[local] = info
	fstore.stats[local] = fakeStat{isDir: true, mtime: time.Unix(1, 0)}
	fstore.mu.Unlock()
	return local
}

// applyOne — применить событие напрямую применителем (без буфера и Run).
func applyOne(e *Events, ev *pb.WatchEvent) applyVerdict {
	return e.applyWatchEvent(context.Background(), ev)
}

// evFile/evDir — события спеки: путь fs-стиля, inode, size, mtime (ns).
func evFile(typ pb.WatchEventType, path string, ino uint64, size int64, mtimeNs int64) *pb.WatchEvent {
	return &pb.WatchEvent{
		Type: typ, Inode: ino, Parent: 1,
		Name:    path[strings.LastIndexByte(path, '/')+1:],
		Path:    path,
		Size:    uint64(size),
		MtimeNs: mtimeNs,
		Mode:    0o644,
		Uuid:    "uuid-" + path + "-" + typ.String(),
	}
}

func evDir(typ pb.WatchEventType, path string, ino uint64, mtimeNs int64) *pb.WatchEvent {
	ev := evFile(typ, path, ino, 0, mtimeNs)
	ev.Mode = 0o755 | 0x4000 // S_IFDIR — каталог
	return ev
}

// baseTime — общая база времён фикстур.
func baseTime() time.Time { return time.Unix(1_000_000, 0) }

// busyRemover — localRemover с инъекцией занятости (sharing violation) на
// выбранные пути: busy-сценарии спеки без реальных открытых дескрипторов.
type busyRemover struct {
	inner localRemover
	busy  map[string]bool // lower(local path)
	calls int
}

func (r *busyRemover) Remove(path string) error {
	r.calls++
	if r.busy[strings.ToLower(path)] {
		return windows.ERROR_SHARING_VIOLATION
	}
	return r.inner.Remove(path)
}

// busyRename — os.Rename с инъекцией занятости (перенос каталога с
// открытыми дескрипторами — design.md D5 риск 2).
type busyRename struct {
	busy bool
}

func (r *busyRename) rename(old, new string) error {
	if r.busy {
		return windows.ERROR_SHARING_VIOLATION
	}
	return os.Rename(old, new)
}

// fakeInvalidator — запись вызовов инвалидации кэша pkg/fs (спека
// «Инвалидация кэшей»; fs.FileSystem в юнит-тестах не строится).
type fakeInvalidator struct {
	mu      sync.Mutex
	entries []string // "ino:name"
	attrs   []uint64
}

func (f *fakeInvalidator) InvalidateEntry(parentIno uint64, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entries = append(f.entries, fmt.Sprintf("%d:%s", parentIno, name))
}

func (f *fakeInvalidator) InvalidateAttr(ino uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attrs = append(f.attrs, ino)
}

func (f *fakeInvalidator) hasEntry(parentIno uint64, name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := fmt.Sprintf("%d:%s", parentIno, name)
	for _, e := range f.entries {
		if e == key {
			return true
		}
	}
	return false
}

func (f *fakeInvalidator) hasAttr(ino uint64) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range f.attrs {
		if a == ino {
			return true
		}
	}
	return false
}

// assertSuppressed — на пути стоит окно супрессии самособытий (спека
// «Супрессия самособытий»: markSelfEvent до мутации).
func assertSuppressed(t *testing.T, p *Provider, rel string) {
	t.Helper()
	if ok, _ := p.selfEventSuppressed(strings.ToLower(rel)); !ok {
		t.Errorf("окна супрессии нет на %s (markSelfEvent не вызван до мутации)", rel)
	}
}

// ---------------------------------------------------------------------------
// FILE_WRITTEN (спека «Применение FILE_WRITTEN»).
// ---------------------------------------------------------------------------

// TestEventsApplyFileWrittenUpdatesPlaceholder — спека «Версия новее»:
// own-плейсхолдер in-sync inode I, событие с другим size и более свежим
// mtime → markSelfEvent, store.Update с метаданными события и флагами
// UpdateFlagVerifyInSync|UpdateFlagDehydrate, InvalidateAttr(I).
func TestEventsApplyFileWrittenUpdatesPlaceholder(t *testing.T) {
	p, e, _, fstore, _, _ := newApplyEvents(t, nil)
	base := baseTime()
	local := seedPlaceholder(t, p, fstore, "/doc.txt", 400, 10, base, true, false)
	inv := &fakeInvalidator{}
	e.inv = inv

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN, "/doc.txt", 400, 50, base.Add(time.Hour).UnixNano())
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied", v)
	}
	updates := fstore.updateCalls()
	if len(updates) != 1 {
		t.Fatalf("Update вызван %d раз, ожидается 1: %+v", len(updates), updates)
	}
	if updates[0].path != local || updates[0].size != 50 {
		t.Errorf("Update(%s, size=%d), ожидается (%s, 50)", updates[0].path, updates[0].size, local)
	}
	const wantFlags = cfapi.UpdateFlagVerifyInSync | cfapi.UpdateFlagDehydrate
	if updates[0].flags != wantFlags {
		t.Errorf("flags = %#x, ожидается %#x (VerifyInSync|Dehydrate)", updates[0].flags, uint32(wantFlags))
	}
	if !inv.hasAttr(400) {
		t.Error("InvalidateAttr(inode) после Update не вызван")
	}
	assertSuppressed(t, p, "/doc.txt")
}

// TestEventsApplyFileWrittenNotChangedNoop — спека «Без изменений»: size
// совпадает и расхождение mtime не превышает 2с → мутаций нет.
func TestEventsApplyFileWrittenNotChangedNoop(t *testing.T) {
	p, e, _, fstore, _, _ := newApplyEvents(t, nil)
	base := baseTime()
	seedPlaceholder(t, p, fstore, "/same.txt", 401, 7, base.Add(time.Second), true, false)

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN, "/same.txt", 401, 7, base.Add(3*time.Second).UnixNano())
	if v := applyOne(e, ev); v != verdictNoop {
		t.Fatalf("verdict = %v, ожидается noop", v)
	}
	if n := len(fstore.updateCalls()); n != 0 {
		t.Errorf("Update вызван %d раз, ожидается 0", n)
	}
}

// TestEventsApplyFileWrittenPinnedSkip — спека «Pinned»: запись pinned →
// мутаций нет, Warn, счётчик pinned увеличен.
func TestEventsApplyFileWrittenPinnedSkip(t *testing.T) {
	p, e, _, fstore, _, _ := newApplyEvents(t, nil)
	base := baseTime()
	seedPlaceholder(t, p, fstore, "/pin.txt", 402, 7, base, true, true)

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN, "/pin.txt", 402, 99, base.Add(time.Hour).UnixNano())
	if v := applyOne(e, ev); v != verdictSkipped {
		t.Fatalf("verdict = %v, ожидается skipped", v)
	}
	if n := len(fstore.updateCalls()); n != 0 {
		t.Errorf("Update вызван %d раз, ожидается 0 (pinned не мутируется)", n)
	}
	if e.counter(cntPinned) != 1 {
		t.Errorf("счётчик pinned = %d, ожидается 1", e.counter(cntPinned))
	}
}

// TestEventsApplyFileWrittenJournalDefers — спека «Локальная правка в
// полёте»: операция журнала на P → событие отложено (reason journal); после
// Ack перечитано и применено её текущее состояние.
func TestEventsApplyFileWrittenJournalDefers(t *testing.T) {
	p, e, _, fstore, _, j := newApplyEvents(t, nil)
	listing := p.backend.(*fakeBackend)
	base := baseTime()
	seedPlaceholder(t, p, fstore, "/flight.txt", 403, 7, base, true, false)
	// Мета: запись с size 42 — перечитанное состояние отличается от
	// локального, повтор применяет Update с атрибутами меты.
	listing.mu.Lock()
	listing.dirs["/"] = []BackendEntry{{Name: "flight.txt", Inode: 403, Size: 42, MtimeSec: base.Add(time.Hour).Unix()}}
	listing.mu.Unlock()
	if err := j.Add(JournalOp{Type: OpUpload, Path: "/flight.txt"}); err != nil {
		t.Fatalf("journal Add: %v", err)
	}

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN, "/flight.txt", 403, 42, base.Add(time.Hour).UnixNano())
	if v := applyOne(e, ev); v != verdictDeferred {
		t.Fatalf("verdict = %v, ожидается deferred", v)
	}
	if e.defq.len() != 1 || len(fstore.updateCalls()) != 0 {
		t.Fatalf("очередь = %d, Update = %d; ожидается 1 и 0", e.defq.len(), len(fstore.updateCalls()))
	}
	// Операция завершилась: отложенное снимается и применяется.
	for _, op := range j.Ops() {
		if err := j.Ack(op); err != nil {
			t.Fatalf("Ack: %v", err)
		}
	}
	e.retryDeferred(context.Background())
	updates := fstore.updateCalls()
	if len(updates) != 1 {
		t.Fatalf("Update после освобождения журнала = %d, ожидается 1", len(updates))
	}
	if updates[0].size != 42 {
		t.Errorf("Update size = %d, ожидается 42 (атрибуты из Lookup меты)", updates[0].size)
	}
	if n := e.defq.len(); n != 0 {
		t.Errorf("очередь отложенных = %d, ожидается 0", n)
	}
}

// TestEventsApplyFileWrittenMissingAsCreated — спека «Записи нет»: создан
// плейсхолдер с identity inode I (createEntry, MARK_IN_SYNC|DEHYDRATE — как
// walk).
func TestEventsApplyFileWrittenMissingAsCreated(t *testing.T) {
	p, e, _, fstore, idx, _ := newApplyEvents(t, nil)
	base := baseTime()

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN, "/new.txt", 404, 3, base.UnixNano())
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied", v)
	}
	converts := fstore.convertCalls()
	if len(converts) != 1 || converts[0].ino != 404 {
		t.Fatalf("конверсии = %+v, ожидается одна с identity 404", converts)
	}
	const wantFlags = cfapi.ConvertFlagMarkInSync | cfapi.ConvertFlagDehydrate
	if converts[0].flags != uint32(wantFlags) {
		t.Errorf("convert flags = %#x, ожидается %#x", converts[0].flags, uint32(wantFlags))
	}
	if ino, ok := idx.LookupPath("/new.txt"); !ok || ino != 404 {
		t.Errorf("индекс /new.txt = (%d, %v), ожидается (404, true)", ino, ok)
	}
	local := localJoin(p.root, "/new.txt")
	if fi, err := os.Stat(local); err != nil || fi.Size() != 3 {
		t.Errorf("локальный файл %s: stat=%v size=%v, ожидается 3 байта", local, err, fi)
	}
}

// TestEventsApplyFileWrittenOlderMtimeApplied — спека «Загрузка со старым
// mtime»: mtime события старше локального более чем на 2с, size различается,
// запись in-sync и без операций журнала → store.Update применён (уточнение
// design.md D4: любое расхождение применяется).
func TestEventsApplyFileWrittenOlderMtimeApplied(t *testing.T) {
	p, e, _, fstore, _, _ := newApplyEvents(t, nil)
	base := baseTime()
	seedPlaceholder(t, p, fstore, "/older.txt", 405, 9, base.Add(time.Hour), true, false)

	// Событие: mtime за 2с ДО локального, size другой.
	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN, "/older.txt", 405, 4, base.UnixNano())
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied (расхождение применяется)", v)
	}
	updates := fstore.updateCalls()
	if len(updates) != 1 || updates[0].size != 4 {
		t.Fatalf("Update = %+v, ожидается один с size 4", updates)
	}
}

// ---------------------------------------------------------------------------
// FILE_CREATED (спека «Применение FILE_CREATED»).
// ---------------------------------------------------------------------------

// TestEventsApplyFileCreatedCreatesPlaceholder — спека «Имя свободно»:
// создан плейсхолдер с identity inode I, мутации предшествует markSelfEvent.
func TestEventsApplyFileCreatedCreatesPlaceholder(t *testing.T) {
	p, e, _, fstore, idx, _ := newApplyEvents(t, nil)
	inv := &fakeInvalidator{}
	e.inv = inv

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, "/fresh.txt", 410, 5, baseTime().UnixNano())
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied", v)
	}
	converts := fstore.convertCalls()
	if len(converts) != 1 || converts[0].ino != 410 {
		t.Fatalf("конверсии = %+v, ожидается одна с identity 410", converts)
	}
	if ino, ok := idx.LookupPath("/fresh.txt"); !ok || ino != 410 {
		t.Errorf("индекс = (%d, %v), ожидается (410, true)", ino, ok)
	}
	if !inv.hasEntry(eventsRootInode, "fresh.txt") {
		t.Errorf("InvalidateEntry(%d, fresh.txt) не вызван: %v", eventsRootInode, inv.entries)
	}
	assertSuppressed(t, p, "/fresh.txt")
}

// TestEventsApplyFileCreatedPlainConflictSkip — спека «Plain-файл с
// именем»: файл не изменён и не удалён, Warn, счётчик конфликтов.
func TestEventsApplyFileCreatedPlainConflictSkip(t *testing.T) {
	p, e, _, fstore, _, _ := newApplyEvents(t, nil)
	base := baseTime()
	local := localJoin(p.root, "/plain.txt")
	if err := os.WriteFile(local, []byte("user data"), 0o644); err != nil {
		t.Fatalf("write plain: %v", err)
	}
	// Индекс знает запись — но STANDARD-ответ говорит plain (модель
	// перезаписанного пользователем плейсхолдера).
	if err := p.idx.Put(411, "/plain.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	fstore.mu.Lock()
	fstore.localReal[local] = true
	fstore.mu.Unlock()

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, "/plain.txt", 412, 5, base.UnixNano())
	if v := applyOne(e, ev); v != verdictSkipped {
		t.Fatalf("verdict = %v, ожидается skipped", v)
	}
	b, err := os.ReadFile(local)
	if err != nil || string(b) != "user data" {
		t.Fatalf("plain-файл затронут: content=%q err=%v", b, err)
	}
	if n := len(fstore.convertCalls()); n != 0 {
		t.Errorf("конверсий %d, ожидается 0 (plain не перезаписывается)", n)
	}
	if e.counter(cntConflict) == 0 {
		t.Error("счётчик конфликтов не увеличен")
	}
}

// TestEventsApplyFileCreatedSameInodeNoop — спека «Тот же inode»: own-
// плейсхолдер с inode I → мутаций нет.
func TestEventsApplyFileCreatedSameInodeNoop(t *testing.T) {
	p, e, _, fstore, _, _ := newApplyEvents(t, nil)
	base := baseTime()
	seedPlaceholder(t, p, fstore, "/known.txt", 413, 5, base, true, false)

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, "/known.txt", 413, 5, base.UnixNano())
	if v := applyOne(e, ev); v != verdictNoop {
		t.Fatalf("verdict = %v, ожидается noop", v)
	}
	if n := len(fstore.convertCalls()); n != 0 {
		t.Errorf("конверсий %d, ожидается 0", n)
	}
}

// TestEventsApplyFileCreatedIdentityFirstReplace — спека «Другой inode,
// старый чистый»: на диске одна запись с identity inode I, запись индекса
// содержит inode I.
func TestEventsApplyFileCreatedIdentityFirstReplace(t *testing.T) {
	p, e, _, fstore, idx, _ := newApplyEvents(t, nil)
	base := baseTime()
	local := seedPlaceholder(t, p, fstore, "/swap.txt", 414, 5, base, true, false)
	inv := &fakeInvalidator{}
	e.inv = inv

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, "/swap.txt", 415, 8, base.UnixNano())
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied", v)
	}
	// Старый файл удалён и на его месте создан новый (identity-first
	// замена): путь один, но размер/identity — от нового события.
	if fi, err := os.Stat(local); err != nil || fi.Size() != 8 {
		t.Fatalf("новый файл на месте старого: stat=%v size=%v, ожидается 8", err, fi)
	}
	if _, ok := idx.Path(414); ok {
		t.Error("запись индекса старого inode осталась")
	}
	if ino, ok := idx.LookupPath("/swap.txt"); !ok || ino != 415 {
		t.Errorf("индекс = (%d, %v), ожидается (415, true)", ino, ok)
	}
	newLocal := localJoin(p.root, "/swap.txt")
	if fi, err := os.Stat(newLocal); err != nil || fi.Size() != 8 {
		t.Errorf("новый файл: stat=%v size=%v, ожидается 8", err, fi)
	}
	// identity новой записи — новый inode (модель фильтра: identities[path]).
	fstore.mu.Lock()
	got := fstore.identities[newLocal]
	fstore.mu.Unlock()
	if got != 415 {
		t.Errorf("identity новой записи = %d, ожидается 415", got)
	}
}

// TestEventsApplyFileCreatedDirtyOldConflict — спека «Другой inode, старый
// с правками»: вне in-sync → мутаций нет, Warn.
func TestEventsApplyFileCreatedDirtyOldConflict(t *testing.T) {
	p, e, _, fstore, idx, _ := newApplyEvents(t, nil)
	base := baseTime()
	local := seedPlaceholder(t, p, fstore, "/dirty.txt", 416, 5, base, false, false)

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, "/dirty.txt", 417, 8, base.UnixNano())
	if v := applyOne(e, ev); v != verdictSkipped {
		t.Fatalf("verdict = %v, ожидается skipped", v)
	}
	if fi, err := os.Stat(local); err != nil || fi.Size() != 5 {
		t.Errorf("dirty-файл затронут: stat=%v size=%v", err, fi)
	}
	if ino, ok := idx.LookupPath("/dirty.txt"); !ok || ino != 416 {
		t.Errorf("индекс = (%d, %v), ожидается прежний (416, true)", ino, ok)
	}
	if e.counter(cntConflict) == 0 {
		t.Error("счётчик конфликтов не увеличен")
	}
}

// TestEventsApplyFileCreatedDeferredByJournal — спека «Операция журнала на
// имя»: событие отложено; после завершения операции применено состояние
// записи ИЗ МЕТЫ (size 5 из Lookup), а не поля события (99).
func TestEventsApplyFileCreatedDeferredByJournal(t *testing.T) {
	p, e, _, _, _, j := newApplyEvents(t, nil)
	listing := p.backend.(*fakeBackend)
	base := baseTime()
	// Мета: запись j.txt с size 5 и своим mtime (Lookup вернёт её).
	listing.mu.Lock()
	listing.dirs["/"] = []BackendEntry{{Name: "j.txt", Inode: 420, Size: 5, MtimeSec: int64(1_000_500)}}
	listing.mu.Unlock()
	if err := j.Add(JournalOp{Type: OpUpload, Path: "/j.txt"}); err != nil {
		t.Fatalf("journal Add: %v", err)
	}

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, "/j.txt", 420, 99, base.Add(3*time.Hour).UnixNano())
	if v := applyOne(e, ev); v != verdictDeferred {
		t.Fatalf("verdict = %v, ожидается deferred", v)
	}
	if n := e.defq.len(); n != 1 {
		t.Fatalf("очередь отложенных = %d, ожидается 1", n)
	}
	for _, op := range j.Ops() {
		if err := j.Ack(op); err != nil {
			t.Fatalf("Ack: %v", err)
		}
	}
	e.retryDeferred(context.Background())
	if n := e.defq.len(); n != 0 {
		t.Fatalf("очередь после повтора = %d, ожидается 0", n)
	}
	local := localJoin(p.root, "/j.txt")
	fi, err := os.Stat(local)
	if err != nil {
		t.Fatalf("запись не создана: %v", err)
	}
	if fi.Size() != 5 {
		t.Errorf("size = %d, ожидается 5 (атрибуты из Lookup меты, не из события 99)", fi.Size())
	}
	if mt := fi.ModTime().Unix(); mt != 1_000_500 {
		t.Errorf("mtime = %d, ожидается %d (из меты)", mt, int64(1_000_500))
	}
}

// ---------------------------------------------------------------------------
// FILE_DELETED (спека «Применение FILE_DELETED»).
// ---------------------------------------------------------------------------

// TestEventsApplyFileDeletedRemovesPlaceholder — спека «Чистый
// плейсхолдер»: файл удалён, запись индекса удалена, мутации предшествует
// markSelfEvent.
func TestEventsApplyFileDeletedRemovesPlaceholder(t *testing.T) {
	p, e, _, fstore, idx, _ := newApplyEvents(t, nil)
	inv := &fakeInvalidator{}
	e.inv = inv
	local := seedPlaceholder(t, p, fstore, "/gone.txt", 430, 3, baseTime(), true, false)

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, "/gone.txt", 430, 0, 0)
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied", v)
	}
	if _, err := os.Stat(local); !os.IsNotExist(err) {
		t.Errorf("файл не удалён: %v", err)
	}
	if _, ok := idx.Path(430); ok {
		t.Error("запись индекса не удалена")
	}
	if !inv.hasEntry(eventsRootInode, "gone.txt") {
		t.Errorf("InvalidateEntry не вызван: %v", inv.entries)
	}
	assertSuppressed(t, p, "/gone.txt")
}

// TestEventsApplyFileDeletedDirtySkip — спека «Локальная правка»: вне
// in-sync → файл не удалён, Warn.
func TestEventsApplyFileDeletedDirtySkip(t *testing.T) {
	p, e, _, fstore, idx, _ := newApplyEvents(t, nil)
	local := seedPlaceholder(t, p, fstore, "/edit.txt", 431, 3, baseTime(), false, false)

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, "/edit.txt", 431, 0, 0)
	if v := applyOne(e, ev); v != verdictSkipped {
		t.Fatalf("verdict = %v, ожидается skipped", v)
	}
	if _, err := os.Stat(local); err != nil {
		t.Errorf("файл с правками удалён: %v", err)
	}
	if _, ok := idx.Path(431); !ok {
		t.Error("запись индекса удалена при skip")
	}
}

// TestEventsApplyFileDeletedMissingNoop — спека «Записи нет»: мутаций нет.
func TestEventsApplyFileDeletedMissingNoop(t *testing.T) {
	p, e, _, fstore, _, _ := newApplyEvents(t, nil)
	_ = p

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, "/nothing.txt", 432, 0, 0)
	if v := applyOne(e, ev); v != verdictNoop {
		t.Fatalf("verdict = %v, ожидается noop", v)
	}
	if n := len(fstore.convertCalls()); n != 0 {
		t.Errorf("конверсий %d, ожидается 0", n)
	}
}

// TestEventsApplyFileDeletedBusyDefers — спека «Файл занят»: событие
// отложено, при освобождении дескриптора файл удалён.
func TestEventsApplyFileDeletedBusyDefers(t *testing.T) {
	p, e, _, fstore, idx, _ := newApplyEvents(t, func(cfg *EventsConfig) { cfg.BusyDeferTTL = 5 * time.Second })
	local := seedPlaceholder(t, p, fstore, "/busy.txt", 433, 3, baseTime(), true, false)
	br := &busyRemover{inner: osRemover{}, busy: map[string]bool{strings.ToLower(local): true}}
	p.remover = br
	p.backend.(*fakeBackend).mu.Lock()
	p.backend.(*fakeBackend).dirs["/"] = []BackendEntry{} // мета: записи нет
	p.backend.(*fakeBackend).mu.Unlock()

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, "/busy.txt", 433, 0, 0)
	if v := applyOne(e, ev); v != verdictDeferred {
		t.Fatalf("verdict = %v, ожидается deferred", v)
	}
	if _, err := os.Stat(local); err != nil {
		t.Fatalf("файл удалён при busy: %v", err)
	}
	if n := e.defq.len(); n != 1 {
		t.Fatalf("очередь отложенных = %d, ожидается 1", n)
	}
	delete(br.busy, strings.ToLower(local)) // дескриптор освобождён
	e.retryDeferred(context.Background())
	if _, err := os.Stat(local); !os.IsNotExist(err) {
		t.Fatalf("после освобождения файл не удалён: %v", err)
	}
	if _, ok := idx.Path(433); ok {
		t.Error("запись индекса не удалена после повтора")
	}
}

// ---------------------------------------------------------------------------
// FILE_RENAMED (спека «Применение FILE_RENAMED»).
// ---------------------------------------------------------------------------

// TestEventsApplyFileRenamedPreservesIdentity — спека «Перенос с
// сохранением identity»: файл по пути N с прежней identity, запись индекса
// перенесена на N, на O записи нет.
func TestEventsApplyFileRenamedPreservesIdentity(t *testing.T) {
	p, e, _, fstore, idx, _ := newApplyEvents(t, nil)
	base := baseTime()
	oldLocal := seedPlaceholder(t, p, fstore, "/old-name.txt", 440, 6, base, true, false)
	content, err := os.ReadFile(oldLocal)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	inv := &fakeInvalidator{}
	e.inv = inv

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "/new-name.txt", 440, 6, base.UnixNano())
	ev.OldPath = "/old-name.txt"
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied", v)
	}
	newLocal := localJoin(p.root, "/new-name.txt")
	if _, err := os.Stat(oldLocal); !os.IsNotExist(err) {
		t.Errorf("старый путь жив: %v", err)
	}
	if b, err := os.ReadFile(newLocal); err != nil || string(b) != string(content) {
		t.Errorf("контент после переноса: %q err=%v", b, err)
	}
	if ino, ok := idx.LookupPath("/new-name.txt"); !ok || ino != 440 {
		t.Errorf("индекс N = (%d, %v), ожидается (440, true)", ino, ok)
	}
	if _, ok := idx.LookupPath("/old-name.txt"); ok {
		t.Error("индекс O остался")
	}
	assertSuppressed(t, p, "/old-name.txt")
	assertSuppressed(t, p, "/new-name.txt")
}

// TestEventsApplyFileRenamedOldMissingCreatesNew — спека «Старого нет»:
// создан плейсхолдер по пути N с identity inode события.
func TestEventsApplyFileRenamedOldMissingCreatesNew(t *testing.T) {
	_, e, _, fstore, idx, _ := newApplyEvents(t, nil)
	base := baseTime()

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "/appears.txt", 441, 4, base.UnixNano())
	ev.OldPath = "/vanished.txt"
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied", v)
	}
	if ino, ok := idx.LookupPath("/appears.txt"); !ok || ino != 441 {
		t.Errorf("индекс = (%d, %v), ожидается (441, true)", ino, ok)
	}
	if n := len(fstore.convertCalls()); n != 1 {
		t.Errorf("конверсий %d, ожидается 1", n)
	}
}

// TestEventsApplyFileRenamedTargetBusyOrJournaledSkip — спека «Новое имя
// занято»: мутаций нет, Warn, запись остаётся на пути O (занятая цель и
// операция журнала на N — оба skip).
func TestEventsApplyFileRenamedTargetBusyOrJournaledSkip(t *testing.T) {
	p, e, _, fstore, idx, j := newApplyEvents(t, nil)
	base := baseTime()
	seedPlaceholder(t, p, fstore, "/src.txt", 442, 6, base, true, false)
	seedPlaceholder(t, p, fstore, "/dst.txt", 443, 2, base, true, false)

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "/dst.txt", 442, 6, base.UnixNano())
	ev.OldPath = "/src.txt"
	if v := applyOne(e, ev); v != verdictSkipped {
		t.Fatalf("verdict = %v, ожидается skipped (цель занята)", v)
	}
	if ino, ok := idx.LookupPath("/src.txt"); !ok || ino != 442 {
		t.Errorf("запись сместилась с O: (%d, %v)", ino, ok)
	}
	if _, err := os.Stat(localJoin(p.root, "/src.txt")); err != nil {
		t.Errorf("файл на O удалён: %v", err)
	}

	// Вариант журнала: операция на N — перенос не исполняется.
	if err := j.Add(JournalOp{Type: OpUpload, Path: "/free.txt"}); err != nil {
		t.Fatalf("journal Add: %v", err)
	}
	ev2 := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "/free.txt", 442, 6, base.UnixNano())
	ev2.OldPath = "/src.txt"
	if v := applyOne(e, ev2); v != verdictSkipped {
		t.Fatalf("verdict = %v, ожидается skipped (журнал на N)", v)
	}
	if _, err := os.Stat(localJoin(p.root, "/src.txt")); err != nil {
		t.Errorf("файл на O удалён (журнал): %v", err)
	}
}

// ---------------------------------------------------------------------------
// DIR_CREATED (спека «Применение DIR_CREATED»).
// ---------------------------------------------------------------------------

// TestEventsApplyDirCreatedBuildsParentChain — спека «Родителя нет»: ни a,
// ни a/b не существует, событие DIR_CREATED a/b/c → созданы a, a/b, a/b/c
// с identity inode из меты, выполнено три запроса Lookup (листинга).
func TestEventsApplyDirCreatedBuildsParentChain(t *testing.T) {
	p, e, _, _, idx, _ := newApplyEvents(t, nil)
	listing := p.backend.(*fakeBackend)
	base := baseTime()
	listing.mu.Lock()
	listing.dirs["/"] = []BackendEntry{{Name: "a", Inode: 450, IsDir: true, MtimeSec: base.Unix()}}
	listing.dirs["/a"] = []BackendEntry{{Name: "b", Inode: 451, IsDir: true, MtimeSec: base.Unix()}}
	listing.dirs["/a/b"] = []BackendEntry{{Name: "c", Inode: 452, IsDir: true, MtimeSec: base.Unix()}}
	listing.mu.Unlock()

	ev := evDir(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_CREATED, "/a/b/c", 452, base.UnixNano())
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied", v)
	}
	if calls := listing.listCalls(); calls != 3 {
		t.Errorf("запросов Lookup (листинга) = %d, ожидается 3", calls)
	}
	for rel, want := range map[string]uint64{"/a": 450, "/a/b": 451, "/a/b/c": 452} {
		if ino, ok := idx.LookupPath(rel); !ok || ino != want {
			t.Errorf("индекс %s = (%d, %v), ожидается (%d, true)", rel, ino, ok, want)
		}
		if _, err := os.Stat(localJoin(p.root, rel)); err != nil {
			t.Errorf("каталог %s не создан: %v", rel, err)
		}
	}
}

// TestEventsApplyDirCreatedExistsNoop — спека «Уже существует»: мутаций нет.
func TestEventsApplyDirCreatedExistsNoop(t *testing.T) {
	p, e, _, fstore, _, _ := newApplyEvents(t, nil)
	seedDir(t, p, fstore, "/exists", 453)

	ev := evDir(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_CREATED, "/exists", 453, baseTime().UnixNano())
	if v := applyOne(e, ev); v != verdictNoop {
		t.Fatalf("verdict = %v, ожидается noop", v)
	}
	if n := len(fstore.convertCalls()); n != 0 {
		t.Errorf("конверсий %d, ожидается 0", n)
	}
}

// ---------------------------------------------------------------------------
// DIR_DELETED (спека «Применение DIR_DELETED»).
// ---------------------------------------------------------------------------

// TestEventsApplyDirDeletedRemovesEmptyDir — спека «Пустой каталог»:
// каталог удалён, запись индекса удалена.
func TestEventsApplyDirDeletedRemovesEmptyDir(t *testing.T) {
	p, e, _, fstore, idx, _ := newApplyEvents(t, nil)
	seedDir(t, p, fstore, "/empty-dir", 460)
	inv := &fakeInvalidator{}
	e.inv = inv

	ev := evDir(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_DELETED, "/empty-dir", 460, 0)
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied", v)
	}
	if _, err := os.Stat(localJoin(p.root, "/empty-dir")); !os.IsNotExist(err) {
		t.Errorf("каталог не удалён: %v", err)
	}
	if _, ok := idx.Path(460); ok {
		t.Error("запись индекса каталога не удалена")
	}
	if !inv.hasEntry(eventsRootInode, "empty-dir") {
		t.Errorf("InvalidateEntry не вызван: %v", inv.entries)
	}
}

// TestEventsApplyDirDeletedNonEmptySkip — спека «Содержит локальное»:
// в P есть plain-файл → каталог не удалён, Warn.
func TestEventsApplyDirDeletedNonEmptySkip(t *testing.T) {
	p, e, _, fstore, _, _ := newApplyEvents(t, nil)
	seedDir(t, p, fstore, "/nonempty", 461)
	// plain-файл пользователя внутри (не our-плейсхолдер, не отложен).
	if err := os.WriteFile(localJoin(p.root, "/nonempty/keep.txt"), []byte("mine"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	ev := evDir(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_DELETED, "/nonempty", 461, 0)
	if v := applyOne(e, ev); v != verdictSkipped {
		t.Fatalf("verdict = %v, ожидается skipped", v)
	}
	if _, err := os.Stat(localJoin(p.root, "/nonempty")); err != nil {
		t.Errorf("непустой каталог удалён: %v", err)
	}
	if _, err := os.Stat(localJoin(p.root, "/nonempty/keep.txt")); err != nil {
		t.Errorf("локальный файл удалён: %v", err)
	}
}

// TestEventsApplyDirDeletedDefersBehindBusyChildren — спека «Дети ждут
// закрытия»: один own-плейсхолдер с отложенным по busy удалением → событие
// отложено; после удаления ребёнка каталог удалён.
func TestEventsApplyDirDeletedDefersBehindBusyChildren(t *testing.T) {
	p, e, _, fstore, idx, _ := newApplyEvents(t, func(cfg *EventsConfig) { cfg.BusyDeferTTL = 5 * time.Second })
	seedDir(t, p, fstore, "/homedir", 462)
	childLocal := seedPlaceholder(t, p, fstore, "/homedir/kid.txt", 463, 2, baseTime(), true, false)
	// Ребёнок ждёт закрытия дескриптора: busy-удаление уже в очереди.
	if !e.defq.put(deferredEvent{
		typ: "FILE_DELETED", path: "/homedir/kid.txt",
		low: "/homedir/kid.txt", ino: 463, reason: deferReasonBusy,
		until: time.Now().Add(5 * time.Second),
		ev:    evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, "/homedir/kid.txt", 463, 0, 0),
	}) {
		t.Fatal("put deferred")
	}
	br := &busyRemover{inner: osRemover{}, busy: map[string]bool{strings.ToLower(childLocal): true}}
	p.remover = br
	p.backend.(*fakeBackend).mu.Lock()
	p.backend.(*fakeBackend).dirs["/"] = []BackendEntry{}        // мета: корень без детей
	p.backend.(*fakeBackend).dirs["/homedir"] = []BackendEntry{} // мета: ребёнка нет
	p.backend.(*fakeBackend).mu.Unlock()

	ev := evDir(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_DELETED, "/homedir", 462, 0)
	if v := applyOne(e, ev); v != verdictDeferred {
		t.Fatalf("verdict = %v, ожидается deferred", v)
	}
	if _, err := os.Stat(localJoin(p.root, "/homedir")); err != nil {
		t.Fatalf("каталог удалён при занятом ребёнке: %v", err)
	}
	// Дескриптор ребёнка освободился: retryDeferred применяет busy-удаление
	// ребёнка (мета-записи нет — design.md D12), затем удаляет каталог.
	delete(br.busy, strings.ToLower(childLocal))
	e.retryDeferred(context.Background())
	e.retryDeferred(context.Background())
	if _, err := os.Stat(localJoin(p.root, "/homedir")); !os.IsNotExist(err) {
		t.Fatalf("каталог не удалён после освобождения ребёнка: %v", err)
	}
	if _, ok := idx.Path(462); ok {
		t.Error("запись индекса каталога не удалена")
	}
}

// ---------------------------------------------------------------------------
// DIR_MOVED (спека «Применение DIR_MOVED», design.md D5).
// ---------------------------------------------------------------------------

// TestEventsApplyDirMovedRenamesTreeAndMigratesIndex — спека «Перенос
// каталога»: поддерево по пути N с прежними identity детей, записи индекса
// перенесены на префикс N, под O нет записей.
func TestEventsApplyDirMovedRenamesTreeAndMigratesIndex(t *testing.T) {
	p, e, _, fstore, idx, _ := newApplyEvents(t, nil)
	base := baseTime()
	seedDir(t, p, fstore, "/old-dir", 470)
	seedPlaceholder(t, p, fstore, "/old-dir/kid.txt", 471, 4, base, true, false)
	inv := &fakeInvalidator{}
	e.inv = inv

	ev := evDir(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_MOVED, "/new-dir", 470, base.UnixNano())
	ev.OldPath = "/old-dir"
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied", v)
	}
	if _, err := os.Stat(localJoin(p.root, "/old-dir")); !os.IsNotExist(err) {
		t.Errorf("старый каталог жив: %v", err)
	}
	if b, err := os.ReadFile(localJoin(p.root, "/new-dir/kid.txt")); err != nil || len(b) != 4 {
		t.Errorf("ребёнок не перенесён: %q err=%v", b, err)
	}
	if ino, ok := idx.LookupPath("/new-dir"); !ok || ino != 470 {
		t.Errorf("индекс N = (%d, %v), ожидается (470, true)", ino, ok)
	}
	if ino, ok := idx.LookupPath("/new-dir/kid.txt"); !ok || ino != 471 {
		t.Errorf("индекс ребёнка = (%d, %v), ожидается (471, true)", ino, ok)
	}
	if _, ok := idx.LookupPath("/old-dir"); ok {
		t.Error("индекс O остался")
	}
	assertSuppressed(t, p, "/old-dir")
	assertSuppressed(t, p, "/new-dir")
}

// TestEventsApplyDirMovedNewExistsCleansOld — спека «Новое поддерево уже
// построено»: поддерево O удалено, N не изменён.
func TestEventsApplyDirMovedNewExistsCleansOld(t *testing.T) {
	p, e, _, fstore, idx, _ := newApplyEvents(t, nil)
	base := baseTime()
	seedDir(t, p, fstore, "/stale", 472)
	seedPlaceholder(t, p, fstore, "/stale/old.txt", 473, 3, base, true, false)
	seedDir(t, p, fstore, "/fresh", 472)
	seedPlaceholder(t, p, fstore, "/fresh/old.txt", 473, 3, base, true, false)
	if err := os.WriteFile(localJoin(p.root, "/fresh/marker.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatalf("write marker: %v", err)
	}

	ev := evDir(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_MOVED, "/fresh", 472, base.UnixNano())
	ev.OldPath = "/stale"
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied", v)
	}
	if _, err := os.Stat(localJoin(p.root, "/stale")); !os.IsNotExist(err) {
		t.Errorf("старое поддерево не удалено: %v", err)
	}
	if b, err := os.ReadFile(localJoin(p.root, "/fresh/marker.txt")); err != nil || string(b) != "keep" {
		t.Errorf("N изменён: %q err=%v", b, err)
	}
	if _, ok := idx.LookupPath("/stale"); ok {
		t.Error("индекс O остался")
	}
	if ino, ok := idx.LookupPath("/fresh"); !ok || ino != 472 {
		t.Errorf("индекс N = (%d, %v), ожидается (472, true)", ino, ok)
	}
}

// TestEventsApplyDirMovedJournaledSkip — спека «Под старым есть журнал»:
// мутаций нет, Warn.
func TestEventsApplyDirMovedJournaledSkip(t *testing.T) {
	p, e, _, fstore, idx, j := newApplyEvents(t, nil)
	base := baseTime()
	seedDir(t, p, fstore, "/jdir", 474)
	if err := j.Add(JournalOp{Type: OpUpload, Path: "/jdir/inner.txt"}); err != nil {
		t.Fatalf("journal Add: %v", err)
	}

	ev := evDir(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_MOVED, "/jdir-new", 474, base.UnixNano())
	ev.OldPath = "/jdir"
	if v := applyOne(e, ev); v != verdictSkipped {
		t.Fatalf("verdict = %v, ожидается skipped", v)
	}
	if _, err := os.Stat(localJoin(p.root, "/jdir")); err != nil {
		t.Errorf("каталог O удалён: %v", err)
	}
	if _, ok := idx.LookupPath("/jdir-new"); ok {
		t.Error("перенос исполнен вопреки журналу")
	}
}

// TestEventsApplyDirMovedBusyDefers — спека «Дескрипторы заняты»: os.Rename
// вернул busy → событие отложено, при освобождении перенос выполнен.
func TestEventsApplyDirMovedBusyDefers(t *testing.T) {
	p, e, _, fstore, idx, _ := newApplyEvents(t, func(cfg *EventsConfig) { cfg.BusyDeferTTL = 5 * time.Second })
	base := baseTime()
	seedDir(t, p, fstore, "/lockdir", 475)
	rn := &busyRename{busy: true}
	e.renameFn = rn.rename
	p.backend.(*fakeBackend).mu.Lock()
	p.backend.(*fakeBackend).dirs["/"] = []BackendEntry{{Name: "lockdir-new", Inode: 475, IsDir: true}}
	p.backend.(*fakeBackend).mu.Unlock()

	ev := evDir(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_MOVED, "/lockdir-new", 475, base.UnixNano())
	ev.OldPath = "/lockdir"
	if v := applyOne(e, ev); v != verdictDeferred {
		t.Fatalf("verdict = %v, ожидается deferred", v)
	}
	if _, err := os.Stat(localJoin(p.root, "/lockdir")); err != nil {
		t.Fatalf("каталог O удалён при busy: %v", err)
	}
	rn.busy = false // дескрипторы освобождены
	e.retryDeferred(context.Background())
	if _, err := os.Stat(localJoin(p.root, "/lockdir")); !os.IsNotExist(err) {
		t.Fatalf("перенос после освобождения не выполнен: %v", err)
	}
	if ino, ok := idx.LookupPath("/lockdir-new"); !ok || ino != 475 {
		t.Errorf("индекс N = (%d, %v), ожидается (475, true)", ino, ok)
	}
}

// ---------------------------------------------------------------------------
// Синтетика границы (design.md D6) и инварианты.
// ---------------------------------------------------------------------------

// TestEventsSyntheticBoundaryDeleteUsesPath — спека «Удаление за
// границей»: FILE_DELETED с parent=0, name="", path="/a/b.txt" → локальный
// файл удалён по правилу FILE_DELETED; родитель для инвалидации — из
// Lookup-цепочки по path.
func TestEventsSyntheticBoundaryDeleteUsesPath(t *testing.T) {
	p, e, _, fstore, idx, _ := newApplyEvents(t, nil)
	seedDir(t, p, fstore, "/a", 480)
	local := seedPlaceholder(t, p, fstore, "/a/b.txt", 481, 2, baseTime(), true, false)
	inv := &fakeInvalidator{}
	e.inv = inv

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, "/a/b.txt", 481, 0, 0)
	ev.Parent = 0 // синтетика: parent/name пусты, применение по path
	ev.Name = ""
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied", v)
	}
	if _, err := os.Stat(local); !os.IsNotExist(err) {
		t.Errorf("файл по path не удалён: %v", err)
	}
	if _, ok := idx.Path(481); ok {
		t.Error("запись индекса не удалена")
	}
	// Родитель /a резолвится через индекс (Lookup-цепочка до мутации).
	if !inv.hasEntry(480, "b.txt") {
		t.Errorf("InvalidateEntry с родителем из Lookup не вызван: %v", inv.entries)
	}
}

// TestEventsRootMovedIgnored — спека «Перенесён корень»: DIR_DELETED path
// "/" → мутаций нет, sync root существует, счётчик root_moved увеличен.
func TestEventsRootMovedIgnored(t *testing.T) {
	p, e, _, _, _, _ := newApplyEvents(t, nil)
	root := p.root

	ev := evDir(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_DELETED, "/", 1, 0)
	if v := applyOne(e, ev); v != verdictSkipped {
		t.Fatalf("verdict = %v, ожидается skipped", v)
	}
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		t.Errorf("sync root затронут: %v", err)
	}
	if e.counter(cntRootMoved) != 1 {
		t.Errorf("счётчик root_moved = %d, ожидается 1", e.counter(cntRootMoved))
	}
}

// TestEventsPathOutsideRootIgnored — спека «Путь за пределами root»:
// path = "/../x" → мутаций нет, счётчик невалидных путей увеличен.
func TestEventsPathOutsideRootIgnored(t *testing.T) {
	_, e, _, fstore, _, _ := newApplyEvents(t, nil)

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN, "/../x", 490, 5, baseTime().UnixNano())
	if v := applyOne(e, ev); v != verdictIgnored {
		t.Fatalf("verdict = %v, ожидается ignored", v)
	}
	if e.counter(cntInvalid) != 1 {
		t.Errorf("счётчик невалидных путей = %d, ожидается 1", e.counter(cntInvalid))
	}
	if n := len(fstore.convertCalls()) + len(fstore.updateCalls()); n != 0 {
		t.Errorf("мутаций %d, ожидается 0", n)
	}
}

// TestEventsUnknownTypeIgnored — спека «Неизвестный тип»: type = 0 и
// type = 99 → мутаций нет, счётчик неизвестных 2, следующий батч применён.
func TestEventsUnknownTypeIgnored(t *testing.T) {
	p, e, _, _, _, _ := newApplyEvents(t, nil)
	base := baseTime()
	evUnknown := &pb.WatchEvent{Type: pb.WatchEventType_WATCH_EVENT_TYPE_UNKNOWN, Path: "/u.txt", Inode: 491, Uuid: "u0"}
	evOver := &pb.WatchEvent{Type: pb.WatchEventType(99), Path: "/u.txt", Inode: 491, Uuid: "u99"}
	e.applyItem(context.Background(), eventsBufferItem{ev: evUnknown})
	e.applyItem(context.Background(), eventsBufferItem{ev: evOver})
	if e.counter(cntUnknown) != 2 {
		t.Fatalf("счётчик неизвестных = %d, ожидается 2", e.counter(cntUnknown))
	}
	// Следующий батч применён: валидное событие доходит до применителя.
	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, "/after.txt", 492, 1, base.UnixNano())
	e.applyItem(context.Background(), eventsBufferItem{ev: ev, cursor: []byte("cur-after")})
	if ino, ok := p.idx.LookupPath("/after.txt"); !ok || ino != 492 {
		t.Fatalf("следующий батч не применён: (%d, %v)", ino, ok)
	}
	if e.counter(cntDedup) != 0 {
		t.Errorf("валидное событие попало в дедуп: %d", e.counter(cntDedup))
	}
	// Курсор батча сообщён применённой позицией (MarkApplied от события).
	if got := e.cursor.Applied(); string(got) != "cur-after" {
		t.Errorf("Applied() = %q, ожидается %q", got, "cur-after")
	}
}

// TestEventsApplyItemDedupDropsDuplicateUUID — дедуп до применения (спека
// «Повтор пакета»): один и тот же батч доставлен дважды → мутация один раз,
// счётчик дедупа +1.
func TestEventsApplyItemDedupDropsDuplicateUUID(t *testing.T) {
	_, e, _, fstore, _, _ := newApplyEvents(t, nil)
	base := baseTime()
	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, "/dedup.txt", 493, 1, base.UnixNano())
	item := eventsBufferItem{ev: ev, cursor: []byte("c1")}
	e.applyItem(context.Background(), item)
	e.applyItem(context.Background(), item)
	if n := len(fstore.convertCalls()); n != 1 {
		t.Errorf("конверсий %d, ожидается 1 (повтор отброшен)", n)
	}
	if e.counter(cntDedup) != 1 {
		t.Errorf("счётчик дедупа = %d, ожидается 1", e.counter(cntDedup))
	}
}

// TestEventsAppliedInArrivalOrder — спека «Удаление и создание с одним
// именем»: FILE_DELETED inode1 и FILE_CREATED inode2 с одним путём → на
// диске одна запись с identity inode2 (порядок получения сохранён).
func TestEventsAppliedInArrivalOrder(t *testing.T) {
	p, e, _, fstore, idx, _ := newApplyEvents(t, nil)
	base := baseTime()
	local := seedPlaceholder(t, p, fstore, "/cycle.txt", 500, 3, base, true, false)

	del := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, "/cycle.txt", 500, 0, 0)
	cre := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, "/cycle.txt", 501, 6, base.UnixNano())
	for _, ev := range []*pb.WatchEvent{del, cre} {
		e.applyItem(context.Background(), eventsBufferItem{ev: ev, cursor: []byte("cycle")})
	}
	if _, err := os.Stat(local); err != nil {
		t.Fatalf("файл отсутствует: %v", err)
	}
	if ino, ok := idx.LookupPath("/cycle.txt"); !ok || ino != 501 {
		t.Fatalf("индекс = (%d, %v), ожидается (501, true)", ino, ok)
	}
	if _, ok := idx.Path(500); ok {
		t.Error("запись старого inode осталась")
	}
	if e.counter(cntApplied) != 2 {
		t.Errorf("счётчик applied = %d, ожидается 2", e.counter(cntApplied))
	}
}

// ---------------------------------------------------------------------------
// Отложенные (спека «Отложенные события») и инварианты применителя.
// ---------------------------------------------------------------------------

// TestEventsDeferredCoalescesByPath — спека «Новое событие заменяет
// отложенное»: на пути с отложенным FILE_DELETED доставлен FILE_CREATED →
// в очереди одна запись для этого пути.
func TestEventsDeferredCoalescesByPath(t *testing.T) {
	p, e, _, fstore, _, _ := newApplyEvents(t, nil)
	base := baseTime()
	local := seedPlaceholder(t, p, fstore, "/co.txt", 510, 2, base, true, false)
	br := &busyRemover{inner: osRemover{}, busy: map[string]bool{strings.ToLower(local): true}}
	p.remover = br

	del := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, "/co.txt", 510, 0, 0)
	if v := applyOne(e, del); v != verdictDeferred {
		t.Fatalf("verdict = %v, ожидается deferred", v)
	}
	cre := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, "/co.txt", 511, 5, base.UnixNano())
	if v := applyOne(e, cre); v != verdictDeferred {
		t.Fatalf("verdict = %v, ожидается deferred (замена)", v)
	}
	if n := e.defq.len(); n != 1 {
		t.Fatalf("записей в очереди = %d, ожидается 1", n)
	}
	snap := e.defq.snapshot()
	if len(snap) != 1 || snap[0].ev.GetType() != pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED {
		t.Fatalf("в очереди %+v, ожидается FILE_CREATED этого пути", snap)
	}
}

// TestEventsBusyDeferralTimesOut — спека «Busy-таймаут»: дескриптор не
// освобождён в срок BusyDeferTTL → событие снято, мутаций нет, Warn,
// счётчик.
func TestEventsBusyDeferralTimesOut(t *testing.T) {
	p, e, _, fstore, _, _ := newApplyEvents(t, func(cfg *EventsConfig) { cfg.BusyDeferTTL = 50 * time.Millisecond })
	base := baseTime()
	local := seedPlaceholder(t, p, fstore, "/stuck.txt", 512, 2, base, true, false)
	br := &busyRemover{inner: osRemover{}, busy: map[string]bool{strings.ToLower(local): true}}
	p.remover = br

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, "/stuck.txt", 512, 0, 0)
	if v := applyOne(e, ev); v != verdictDeferred {
		t.Fatalf("verdict = %v, ожидается deferred", v)
	}
	time.Sleep(70 * time.Millisecond) // дескриптор так и не освобождён
	e.retryDeferred(context.Background())
	if _, err := os.Stat(local); err != nil {
		t.Errorf("файл удалён вопреки занятости: %v", err)
	}
	if e.counter(cntDeferExpired) != 1 {
		t.Errorf("счётчик истёкших отложений = %d, ожидается 1", e.counter(cntDeferExpired))
	}
	if n := e.defq.len(); n != 0 {
		t.Errorf("очередь = %d, ожидается 0 (событие снято)", n)
	}
}

// TestEventsDeferredRereadsFromMeta — спека «Перечитывание из меты»:
// отложенное по журналу FILE_CREATED освобождено → состояние взято из
// Lookup меты, а не из полей события.
func TestEventsDeferredRereadsFromMeta(t *testing.T) {
	p, e, _, _, idx, j := newApplyEvents(t, nil)
	listing := p.backend.(*fakeBackend)
	base := baseTime()
	listing.mu.Lock()
	listing.dirs["/"] = []BackendEntry{{Name: "later.txt", Inode: 513, Size: 7, MtimeSec: int64(1_000_900)}}
	listing.mu.Unlock()
	if err := j.Add(JournalOp{Type: OpUpload, Path: "/later.txt"}); err != nil {
		t.Fatalf("journal Add: %v", err)
	}

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, "/later.txt", 513, 111, base.Add(5*time.Hour).UnixNano())
	if v := applyOne(e, ev); v != verdictDeferred {
		t.Fatalf("verdict = %v, ожидается deferred", v)
	}
	for _, op := range j.Ops() {
		if err := j.Ack(op); err != nil {
			t.Fatalf("Ack: %v", err)
		}
	}
	e.retryDeferred(context.Background())
	fi, err := os.Stat(localJoin(p.root, "/later.txt"))
	if err != nil {
		t.Fatalf("запись не создана: %v", err)
	}
	if fi.Size() != 7 || fi.ModTime().Unix() != 1_000_900 {
		t.Errorf("size=%d mtime=%d, ожидается 7/%d (Lookup меты, не поля события)",
			fi.Size(), fi.ModTime().Unix(), int64(1_000_900))
	}
	if ino, ok := idx.LookupPath("/later.txt"); !ok || ino != 513 {
		t.Errorf("индекс = (%d, %v), ожидается (513, true)", ino, ok)
	}
}

// TestEventsApplierNeverWritesUploadJournal — спека «Журнал выгрузки не
// затронут»: применены события всех семи типов → число операций журнала
// выгрузки не изменилось.
func TestEventsApplierNeverWritesUploadJournal(t *testing.T) {
	p, e, _, fstore, _, j := newApplyEvents(t, nil)
	base := baseTime()
	seedPlaceholder(t, p, fstore, "/w.txt", 520, 2, base, true, false)
	seedPlaceholder(t, p, fstore, "/ren.txt", 521, 2, base, true, false)
	seedDir(t, p, fstore, "/d", 522)
	seedDir(t, p, fstore, "/m", 523)

	before := j.Len()
	baseOps := []struct {
		ev *pb.WatchEvent
	}{
		{evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN, "/w.txt", 520, 9, base.Add(time.Minute).UnixNano())},
		{evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, "/c.txt", 524, 1, base.UnixNano())},
		{evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, "/ren.txt", 521, 0, 0)},
		{evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "/ren2.txt", 520, 9, base.Add(time.Minute).UnixNano())},
		{evDir(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_CREATED, "/dc", 525, base.UnixNano())},
		{evDir(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_DELETED, "/d", 522, 0)},
		{evDir(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_MOVED, "/m2", 523, base.UnixNano())},
	}
	// Порядок с учётом зависимостей: переименование W пишет в /w.txt...
	// DIR_MOVED /m → /m2. Все операции применителя только локальные.
	for _, op := range baseOps {
		applyOne(e, op.ev)
	}
	if after := j.Len(); after != before {
		t.Fatalf("журнал изменился: %d → %d операций", before, after)
	}
	for _, op := range j.Ops() {
		if op.Type == OpUpload || op.Type == OpDelete || op.Type == OpRename || op.Type == OpMkdir {
			t.Errorf("в журнале операция %s %s", op.Type, op.Path)
		}
	}
}

// TestEventsMutationsSuppressSelfEvents — спека «Супрессия самособытий»:
// применена мутация по пути P → markSelfEvent вызван для P до мутации
// (окно супрессии стоит после применения).
func TestEventsMutationsSuppressSelfEvents(t *testing.T) {
	p, e, _, fstore, _, _ := newApplyEvents(t, nil)
	base := baseTime()
	seedPlaceholder(t, p, fstore, "/s1.txt", 530, 2, base, true, false)
	seedPlaceholder(t, p, fstore, "/s2.txt", 531, 2, base, true, false)
	seedDir(t, p, fstore, "/s3", 532)

	cases := []struct {
		name string
		ev   *pb.WatchEvent
		rel  string
	}{
		{"written", evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN, "/s1.txt", 530, 8, base.Add(time.Hour).UnixNano()), "/s1.txt"},
		{"created", evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, "/s-new.txt", 533, 1, base.UnixNano()), "/s-new.txt"},
		{"deleted", evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, "/s2.txt", 531, 0, 0), "/s2.txt"},
		{"dir-created", evDir(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_CREATED, "/s4", 534, base.UnixNano()), "/s4"},
		{"dir-deleted", evDir(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_DELETED, "/s3", 532, 0), "/s3"},
	}
	for _, tc := range cases {
		if v := applyOne(e, tc.ev); v != verdictApplied {
			t.Errorf("%s: verdict = %v, ожидается applied", tc.name, v)
		}
		assertSuppressed(t, p, tc.rel)
	}
	// FILE_RENAMED: супрессия на ОБА пути (design.md D4).
	seedPlaceholder(t, p, fstore, "/s5.txt", 535, 2, base, true, false)
	rename := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "/s6.txt", 535, 2, base.UnixNano())
	rename.OldPath = "/s5.txt"
	if v := applyOne(e, rename); v != verdictApplied {
		t.Fatalf("renamed: verdict = %v, ожидается applied", v)
	}
	assertSuppressed(t, p, "/s5.txt")
	assertSuppressed(t, p, "/s6.txt")
	// DIR_MOVED: супрессия на ОБА пути.
	seedDir(t, p, fstore, "/s7", 536)
	move := evDir(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_MOVED, "/s8", 536, base.UnixNano())
	move.OldPath = "/s7"
	if v := applyOne(e, move); v != verdictApplied {
		t.Fatalf("dir-moved: verdict = %v, ожидается applied", v)
	}
	assertSuppressed(t, p, "/s7")
	assertSuppressed(t, p, "/s8")
}

// TestEventsDirMovedEchoSuppressedInIngest — FR-RACE-005 (design.md D5
// риск 1): применитель переименовал каталог (DIR_MOVED-мутация), эхо
// watcher'а о переносе приходит в ingest — операций журнала нет, backend
// не переносится вторично, запись индекса остаётся на новом пути. Эхо
// подменяется внутри renameFn: гонка «watcher-событие раньше переноса
// индекса» — окно супрессии единственная защита, не зависящая от порядка
// доставки (markSelfEvent стоит до os.Rename применителя).
func TestEventsDirMovedEchoSuppressedInIngest(t *testing.T) {
	p, e, backend, fstore, idx, j := newApplyEvents(t, nil)
	seedDir(t, p, fstore, "/s7", 536)
	inner := e.renameFn
	e.renameFn = func(oldLocal, newLocal string) error {
		if err := inner(oldLocal, newLocal); err != nil {
			return err
		}
		// Эхо watcher'а: индекс ещё на старом пути (применитель между
		// os.Rename и indexAfterBackendDirRename) — без консультации окна
		// известный плейсхолдер ушёл бы в backend вторично, ENOENT снял бы
		// запись индекса с нового пути.
		p.notifyRenamePaths(context.Background(), oldLocal, newLocal, 0, true, testConn, testTransfer, testRequest)
		return nil
	}
	move := evDir(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_MOVED, "/s8", 536, baseTime().UnixNano())
	move.OldPath = "/s7"
	if v := applyOne(e, move); v != verdictApplied {
		t.Fatalf("dir-moved: verdict = %v, ожидается applied", v)
	}
	if backend.renames != 0 {
		t.Fatalf("renames = %d, ожидается 0: эхо переноса ушло в backend вторично", backend.renames)
	}
	if ops := j.Ops(); len(ops) != 0 {
		t.Fatalf("журнал = %+v, ожидается пустой", ops)
	}
	if got, ok := idx.Path(536); !ok || got != "/s8" {
		t.Errorf("idx.Path(536) = (%q, %v), ожидается /s8 (гонка без окна сняла бы запись)", got, ok)
	}
	assertSuppressed(t, p, "/s7")
	assertSuppressed(t, p, "/s8")

	// Последовательная доставка (эхо после полной мутации): индекс уже на
	// новом пути — исход тот же (нет backend-переноса, журнал чист).
	p.notifyRenamePaths(context.Background(), localJoin(p.root, "/s7"), localJoin(p.root, "/s8"), 0, true, testConn, testTransfer, testRequest)
	if backend.renames != 0 {
		t.Fatalf("renames = %d после последовательного эха, ожидается 0", backend.renames)
	}
	if ops := j.Ops(); len(ops) != 0 {
		t.Fatalf("журнал = %+v после последовательного эха, ожидается пустой", ops)
	}
}

// TestEventsCacheInvalidationAfterApply — спека «Инвалидация кэшей»:
// применён FILE_CREATED → fs.InvalidateEntry с родителем и именем события;
// FILE_WRITTEN → InvalidateAttr(inode).
func TestEventsCacheInvalidationAfterApply(t *testing.T) {
	p, e, _, fstore, _, _ := newApplyEvents(t, nil)
	inv := &fakeInvalidator{}
	e.inv = inv

	cre := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, "/inv.txt", 540, 1, baseTime().UnixNano())
	if v := applyOne(e, cre); v != verdictApplied {
		t.Fatalf("created: verdict = %v, ожидается applied", v)
	}
	if !inv.hasEntry(eventsRootInode, "inv.txt") {
		t.Fatalf("InvalidateEntry(%d, inv.txt) не вызван: %v", eventsRootInode, inv.entries)
	}
	// FILE_WRITTEN на созданной записи: Update + InvalidateAttr(540).
	// STANDARD-ответ: созданная запись — плейсхолдер с identity (модель
	// фильтра после Convert); stat подставляем для сверки версий.
	local := localJoin(p.root, "/inv.txt")
	info := fakeStdInfoWithIdentity(540)
	info.InSyncState = cfapi.InSyncStateInSync // convert MARK_IN_SYNC фильтра
	fstore.mu.Lock()
	if fstore.stats == nil {
		fstore.stats = map[string]fakeStat{}
	}
	fstore.standard[local] = info
	fstore.stats[local] = fakeStat{size: 1, mtime: baseTime()}
	fstore.mu.Unlock()
	wr := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN, "/inv.txt", 540, 2, baseTime().Add(time.Hour).UnixNano())
	if v := applyOne(e, wr); v != verdictApplied {
		t.Fatalf("written: verdict = %v, ожидается applied", v)
	}
	if !inv.hasAttr(540) {
		t.Errorf("InvalidateAttr(540) не вызван: %v", inv.attrs)
	}
}

// TestEventsBatchCursorAdvancesAfterLastEvent — спека «Позиция батча
// становится применённой только после его последнего события»
// (fix-cfapi-events-cursor-precision D1): раскладка читателя pumpStream —
// три события с позицией, предшествующей батчу, и маркер конца батча с
// курсором батча; применитель с перехватом после каждого элемента. После
// первого и второго события Applied() равна позиции до батча, после
// третьего (маркер конца) — курсору батча.
func TestEventsBatchCursorAdvancesAfterLastEvent(t *testing.T) {
	_, e, _, _, _, _ := newApplyEvents(t, nil)
	defer e.buf.close()

	before := []byte("pos-before-batch")
	batchEnd := []byte("batch-end")
	evs := []*pb.WatchEvent{
		{Type: pb.WatchEventType_WATCH_EVENT_TYPE_UNKNOWN, Uuid: "u-1"},
		{Type: pb.WatchEventType_WATCH_EVENT_TYPE_UNKNOWN, Uuid: "u-2"},
		{Type: pb.WatchEventType_WATCH_EVENT_TYPE_UNKNOWN, Uuid: "u-3"},
	}
	// В буфере — ровно то, что ставит pumpStream (events_stream.go D1).
	for _, ev := range evs {
		if !e.buf.push(ev, before) {
			t.Fatalf("push отклонил событие %q — отбрасывание запрещено", ev.GetUuid())
		}
	}
	if !e.buf.push(nil, batchEnd) {
		t.Fatal("push маркера конца батча отклонён")
	}

	total := len(evs) + 1 // события + маркер конца батча
	for i := 0; i < total; i++ {
		it, ok := e.buf.pop()
		if !ok {
			t.Fatalf("буфер закрыт после %d из %d элементов", i, total)
		}
		e.applyItem(context.Background(), it)
		if it.ev != nil { // перехват после каждого события (до маркера)
			if got := string(e.cursor.Applied()); got != string(before) {
				t.Fatalf("после события %d/%d Applied() = %q, ожидается позиция до батча %q", i+1, total, got, before)
			}
		}
	}
	if got := string(e.cursor.Applied()); got != string(batchEnd) {
		t.Fatalf("после маркера конца батча Applied() = %q, ожидается курсор батча %q", got, batchEnd)
	}
}
