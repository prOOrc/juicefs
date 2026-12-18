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
	"reflect"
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
// и тик опроса в тестах — миллисекунды).
func applyCfg() EventsConfig {
	cfg := DefaultEventsConfig()
	cfg.DeferTick = 20 * time.Millisecond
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

// releaseDeferredPauses — снять паузу повтора у всех отложенных (fix-
// cfapi-events-v02-semantics 7.1: повтор отложенного ждёт retryAt — базовый
// тик 1с; тесты вызывают retryDeferred сразу после освобождения пути, в проде
// паузу отсчитывает тикер применителя). Механика теста, ожидания не меняет.
func releaseDeferredPauses(e *Events) {
	e.defq.mu.Lock()
	for k, d := range e.defq.items {
		d.retryAt = time.Time{}
		e.defq.items[k] = d
	}
	e.defq.mu.Unlock()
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

// newEchoEvents — тот же стенд, что newApplyEvents, плюс fakeIngestStore:
// факты ACK подавленных уведомлений (fix-cfapi-events-echo-identity,
// задачи 1.3–1.6: ровно один успешный ответ на уведомление без backend).
func newEchoEvents(t *testing.T, tune func(cfg *EventsConfig)) (*Provider, *Events, *fakeIngestBackend, *fakeIngestStore, *fakeStore, *Index, *Journal) {
	t.Helper()
	p, backend, istore, fstore, idx, _ := newIngestTestProvider(t)
	j, err := NewJournal(t.TempDir())
	if err != nil {
		t.Fatalf("NewJournal: %v", err)
	}
	t.Cleanup(func() { _ = j.Close() })
	p.journal = j
	p.backend = &fakeBackend{dirs: map[string][]BackendEntry{}}
	cfg := applyCfg()
	if tune != nil {
		tune(&cfg)
	}
	p.WithEvents(&fakeEventsMeta{}, cfg, EventsHooks{})
	return p, p.Events(), backend, istore, fstore, idx, j
}

// echoRemover — localRemover с инъекцией ПОСЛЕ успешного удаления (до
// записи индекса применителем): эхо watcher'а приходит в середине мутации
// (задачи 1.3/1.4), либо другое действие в окне мутации (задача 2.2 —
// инъекция часов).
type echoRemover struct {
	inner localRemover
	after func()
}

func (r echoRemover) Remove(path string) error {
	if err := r.inner.Remove(path); err != nil {
		return err
	}
	if r.after != nil {
		r.after()
	}
	return nil
}

// modelRemovingRemover — localRemover, синхронизирующий модель фильтра
// (fakeStore) с реальным удалением: запись снята с диска — STANDARD-ответ
// по ней больше не отдаётся (os.Remove реального osStore модель fakeStore
// не уведомляет; без синхронизации проверка D6 «осталась запись без
// индекса» видела бы устаревшую модель).
type modelRemovingRemover struct {
	inner localRemover
	store *fakeStore
}

func (r modelRemovingRemover) Remove(path string) error {
	if err := r.inner.Remove(path); err != nil {
		return err
	}
	r.store.mu.Lock()
	delete(r.store.local, path)
	delete(r.store.localReal, path)
	delete(r.store.localClean, path)
	delete(r.store.standard, path)
	delete(r.store.identities, path)
	delete(r.store.stats, path)
	r.store.mu.Unlock()
	return nil
}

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

// TestEventsApplyFileWrittenPinnedUpdatesAndHydrates — спека «Pinned»
// (fix-cfapi-events-v02-semantics 2.1, решение владельца № 2): pinned
// in-sync обновляется до версии события и остаётся pinned. Заменяет
// TestEventsApplyFileWrittenPinnedSkip (ожидание skip — v0.1; см. tasks.md
// 8.1). Резерв спайка 5.2 (tasks.md §5): Update с DEHYDRATE на pinned
// платформа отклоняет (0x80070188), поэтому последовательность —
// unpin → Update(VerifyInSync|Dehydrate) → re-pin → гидрация чтением.
func TestEventsApplyFileWrittenPinnedUpdatesAndHydrates(t *testing.T) {
	p, e, _, fstore, _, _ := newApplyEvents(t, nil)
	base := baseTime()
	local := seedPlaceholder(t, p, fstore, "/pin.txt", 402, 7, base, true, true)
	inv := &fakeInvalidator{}
	e.inv = inv

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN, "/pin.txt", 402, 99, base.Add(time.Hour).UnixNano())
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied (pinned обновляется)", v)
	}
	// Последовательность резерва спайка 5.2: unpin → Update → re-pin →
	// гидрация (упорядоченный журнал Cf-мутаций подменного store).
	want := []string{
		fmt.Sprintf("pin:%d", cfapi.PinStateUnpinned),
		"update",
		fmt.Sprintf("pin:%d", cfapi.PinStatePinned),
		"hydrate",
	}
	if got := fstore.opLog(); !reflect.DeepEqual(got, want) {
		t.Fatalf("последовательность мутаций = %v, ожидается %v", got, want)
	}
	updates := fstore.updateCalls()
	if len(updates) != 1 || updates[0].path != local || updates[0].size != 99 {
		t.Fatalf("Update = %+v, ожидается (%s, size 99)", updates, local)
	}
	const wantFlags = cfapi.UpdateFlagVerifyInSync | cfapi.UpdateFlagDehydrate
	if updates[0].flags != wantFlags {
		t.Errorf("flags = %#x, ожидается %#x (VerifyInSync|Dehydrate)", updates[0].flags, uint32(wantFlags))
	}
	// Pin сохранён (модель фильтра обновлена re-pin'ом).
	fstore.mu.Lock()
	pinState := fstore.standard[local].PinState
	fstore.mu.Unlock()
	if pinState != cfapi.PinStatePinned {
		t.Errorf("PinState записи = %d, ожидается %d (pinned)", pinState, cfapi.PinStatePinned)
	}
	if hydrates := fstore.hydrateCalls(); len(hydrates) != 1 || hydrates[0] != local {
		t.Errorf("Hydrate = %v, ожидается [%s]", hydrates, local)
	}
	if e.counter(cntPinned) != 1 {
		t.Errorf("счётчик pinned = %d, ожидается 1 (обновлённые pinned)", e.counter(cntPinned))
	}
	if !inv.hasAttr(402) {
		t.Error("InvalidateAttr(inode) после Update не вызван")
	}
	assertSuppressed(t, p, "/pin.txt")
}

// TestEventsApplyFileWrittenDirtyConflictCopy — спека «Правки без pinned»
// (fix-cfapi-events-v02-semantics, решение № 5): правленная запись (вне
// in-sync) → конфликтная копия обычным файлом «… (conflict …).ext» с
// содержимым правленной записи, на месте — плейсхолдер версии события.
// Пара (исходный, копия) в реестре переносов; журнал выгрузки не тронут.
func TestEventsApplyFileWrittenDirtyConflictCopy(t *testing.T) {
	p, e, _, fstore, idx, j := newApplyEvents(t, nil)
	base := baseTime()
	local := seedPlaceholder(t, p, fstore, "/doc.txt", 400, 5, base, false, false)

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN, "/doc.txt", 400, 99, base.Add(time.Hour).UnixNano())
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied", v)
	}
	// Конфликтная копия — обычный файл с содержимым правленной записи
	// (mtime копии — локальное время модификации записи).
	cn := conflictName("doc.txt", base, func(string) bool { return false })
	conflictLocal := localJoin(p.root, "/"+cn)
	b, err := os.ReadFile(conflictLocal)
	if err != nil || string(b) != strings.Repeat("v", 5) {
		t.Fatalf("конфликтная копия %s: %q err=%v, ожидается содержимое правленной записи", conflictLocal, b, err)
	}
	fstore.mu.Lock()
	_, stillPlaceholder := fstore.local[conflictLocal]
	_, isPlain := fstore.localReal[conflictLocal]
	fstore.mu.Unlock()
	if stillPlaceholder || !isPlain {
		t.Errorf("копия в модели фильтра: placeholder=%v plain=%v, ожидается plain (Revert)", stillPlaceholder, isPlain)
	}
	// На исходном пути — плейсхолдер версии события (createEntry):
	// identity inode 400, MARK_IN_SYNC|DEHYDRATE.
	converts := fstore.convertCalls()
	if len(converts) != 1 || converts[0].ino != 400 || converts[0].path != local {
		t.Fatalf("конверсии = %+v, ожидается одна по исходному пути с identity 400", converts)
	}
	const wantFlags = cfapi.ConvertFlagMarkInSync | cfapi.ConvertFlagDehydrate
	if converts[0].flags != uint32(wantFlags) {
		t.Errorf("convert flags = %#x, ожидается %#x", converts[0].flags, uint32(wantFlags))
	}
	if fi, err := os.Stat(local); err != nil || fi.Size() != 99 {
		t.Errorf("файл версии события: stat=%v size=%v, ожидается 99", err, fi)
	}
	if ino, ok := idx.LookupPath("/doc.txt"); !ok || ino != 400 {
		t.Errorf("индекс /doc.txt = (%d, %v), ожидается (400, true)", ino, ok)
	}
	// Супрессии: исходный путь (эхо замены) и пара переноса.
	assertSuppressed(t, p, "/doc.txt")
	if !p.selfRenameSuppressed("/doc.txt", "/"+cn) {
		t.Error("пары (исходный, копия) нет в реестре переносов (markSelfRename)")
	}
	// Применитель не писал операций журнала выгрузки.
	if n := len(j.Ops()); n != 0 {
		t.Errorf("операций журнала = %d, ожидается 0", n)
	}
	if e.counter(cntApplied) != 1 || e.counter(cntConflict) != 0 {
		t.Errorf("счётчики applied=%d conflict=%d, ожидается 1 и 0", e.counter(cntApplied), e.counter(cntConflict))
	}
}

// TestEventsApplyFileWrittenSuspectQueuesUpload — S7 (спека «Событие записи
// файла», change cfapi-offline-edit-startup-reconcile): own in-sync с
// признаком нетрекнутой правки (ModifiedDataSize > 0) при удалённом
// обновлении — Update с дегидратацией НЕ выполняется (залипший in-sync
// прошёл бы VerifyInSync и затёр локальную правку), задача выгрузки
// поставлена (арбитраж — гейт воркера). Устаревшая запись без признака —
// прежняя ревалидация (S7-база — TestEventsApplyFileWrittenUpdatesPlaceholder).
func TestEventsApplyFileWrittenSuspectQueuesUpload(t *testing.T) {
	p, e, _, fstore, _, j := newApplyEvents(t, nil)
	base := baseTime()
	local := seedPlaceholder(t, p, fstore, "/doc.txt", 400, 10, base, true, false)
	fstore.setModified(t, local, 11)
	inv := &fakeInvalidator{}
	e.inv = inv

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN, "/doc.txt", 400, 50, base.Add(time.Hour).UnixNano())
	if v := applyOne(e, ev); v != verdictSkipped {
		t.Fatalf("verdict = %v, ожидается skipped (задача выгрузки вместо Update)", v)
	}
	if n := len(fstore.updateCalls()); n != 0 {
		t.Errorf("Update вызван %d раз, ожидается 0", n)
	}
	if n := len(fstore.opLog()); n != 0 {
		t.Errorf("мутаций (oplog) = %v, ожидается 0", fstore.opLog())
	}
	if inv.hasAttr(400) {
		t.Error("InvalidateAttr вызван — мутаций быть не должно")
	}
	if !j.HasPending(OpUpload, "/doc.txt") {
		t.Error("задача выгрузки не поставлена в журнал")
	}
	if c := e.counter(cntSuspectDetected); c != 1 {
		t.Errorf("счётчик suspect-detected = %d, ожидается 1", c)
	}
	// Локальная правка не тронута: содержимое на месте.
	b, err := os.ReadFile(local)
	if err != nil || len(b) != 10 {
		t.Errorf("локальная запись: %d байт err=%v, ожидается 10 (правка сохранена)", len(b), err)
	}
}

// TestEventsApplyFileWrittenOwnUploadEchoNoConflict — спека «Своё эхо
// выгрузки» (design.md D1: сравнение версий ДО ветки правок): правленная
// запись, size и mtime события совпадают в пределах допуска → без действий,
// конфликтной копии нет.
func TestEventsApplyFileWrittenOwnUploadEchoNoConflict(t *testing.T) {
	p, e, _, fstore, _, _ := newApplyEvents(t, nil)
	base := baseTime()
	local := seedPlaceholder(t, p, fstore, "/echo.txt", 407, 7, base.Add(time.Second), false, false)

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN, "/echo.txt", 407, 7, base.Add(2*time.Second).UnixNano())
	if v := applyOne(e, ev); v != verdictNoop {
		t.Fatalf("verdict = %v, ожидается noop (версии равны)", v)
	}
	if n := len(fstore.updateCalls()); n != 0 {
		t.Errorf("Update вызван %d раз, ожидается 0", n)
	}
	if n := len(fstore.convertCalls()); n != 0 {
		t.Errorf("конверсий %d, ожидается 0", n)
	}
	// Конфликтной копии нет: в каталоге одна запись.
	names, err := os.ReadDir(p.root)
	if err != nil {
		t.Fatalf("readdir root: %v", err)
	}
	if len(names) != 1 || names[0].Name() != "echo.txt" {
		t.Errorf("записи каталога = %v, ожидается только echo.txt", names)
	}
	// Правленная запись не тронута: содержимое на месте, verdict noop.
	if b, err := os.ReadFile(local); err != nil || string(b) != strings.Repeat("v", 7) {
		t.Errorf("правленная запись затронута: %q err=%v", b, err)
	}
	if e.counter(cntConflict) != 0 || e.counter(cntOutOfSync) != 0 {
		t.Errorf("счётчики conflict=%d out-of-sync=%d, ожидается 0 и 0", e.counter(cntConflict), e.counter(cntOutOfSync))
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
	releaseDeferredPauses(e)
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

// TestEventsApplyFileCreatedDirtyOldConflictCopy — спека «Другой inode,
// старый с правками» (fix-cfapi-events-v02-semantics 3.1, решение № 5;
// заменяет TestEventsApplyFileCreatedDirtyOldConflict с ожиданием skip):
// конфликтная копия старой записи обычным файлом, затем identity-first
// замена — на диске одна запись с identity inode события.
func TestEventsApplyFileCreatedDirtyOldConflictCopy(t *testing.T) {
	p, e, _, fstore, idx, j := newApplyEvents(t, nil)
	base := baseTime()
	local := seedPlaceholder(t, p, fstore, "/dirty.txt", 416, 5, base, false, false)

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, "/dirty.txt", 417, 8, base.UnixNano())
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied", v)
	}
	// Конфликтная копия старой записи — обычный файл с её содержимым.
	cn := conflictName("dirty.txt", base, func(string) bool { return false })
	conflictLocal := localJoin(p.root, "/"+cn)
	b, err := os.ReadFile(conflictLocal)
	if err != nil || string(b) != strings.Repeat("v", 5) {
		t.Fatalf("конфликтная копия %s: %q err=%v, ожидается содержимое старой записи", conflictLocal, b, err)
	}
	fstore.mu.Lock()
	_, copyIsPlain := fstore.localReal[conflictLocal]
	fstore.mu.Unlock()
	if !copyIsPlain {
		t.Error("копия в модели фильтра не обычный файл (Revert не выполнен)")
	}
	// Замена: на диске одна запись с identity inode события.
	fi, err := os.Stat(local)
	if err != nil || fi.Size() != 8 {
		t.Fatalf("новая запись: stat=%v err=%v, ожидается size 8", fi, err)
	}
	fstore.mu.Lock()
	gotIno := fstore.identities[local]
	fstore.mu.Unlock()
	if gotIno != 417 {
		t.Errorf("identity новой записи = %d, ожидается 417", gotIno)
	}
	if _, ok := idx.Path(416); ok {
		t.Error("запись индекса старого inode осталась")
	}
	if ino, ok := idx.LookupPath("/dirty.txt"); !ok || ino != 417 {
		t.Errorf("индекс = (%d, %v), ожидается (417, true)", ino, ok)
	}
	// Правленная запись не в очереди применителя: журнал пуст.
	if n := len(j.Ops()); n != 0 {
		t.Errorf("операций журнала = %d, ожидается 0", n)
	}
	if e.counter(cntApplied) != 1 {
		t.Errorf("счётчик applied = %d, ожидается 1", e.counter(cntApplied))
	}
}

// TestEventsApplyConflictCopyFailureKeepsLocal — спека «Не удалось создать
// копию» / «Отказ создания копии» (fix-cfapi-events-v02-semantics 1.3):
// ОБЕ попытки копии подменены на отказ — revert инъекцией ошибки, резерв
// copyAsPlainFile занятостью исходной записи (remover busy); событие skip,
// правленная запись не тронута.
func TestEventsApplyConflictCopyFailureKeepsLocal(t *testing.T) {
	p, e, _, fstore, idx, j := newApplyEvents(t, nil)
	base := baseTime()
	local := seedPlaceholder(t, p, fstore, "/keep.txt", 430, 5, base, false, false)
	// Попытка 1 (rename → Revert): Revert копии подменён на отказ —
	// включается резерв.
	cn := conflictName("keep.txt", base, func(string) bool { return false })
	conflictLocal := localJoin(p.root, "/"+cn)
	fstore.mu.Lock()
	fstore.revertErrs = map[string]error{conflictLocal: errFake("fake: revert rejected 0x8007018B")}
	fstore.mu.Unlock()
	// Попытка 2 (copyAsPlainFile): удаление исходной записи занято —
	// резерв откатывает копию, правленная запись остаётся.
	p.remover = &busyRemover{inner: osRemover{}, busy: map[string]bool{strings.ToLower(local): true}}

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, "/keep.txt", 431, 8, base.UnixNano())
	if v := applyOne(e, ev); v != verdictSkipped {
		t.Fatalf("verdict = %v, ожидается skipped", v)
	}
	// Правленная запись не тронута: содержимое, модель фильтра и индекс.
	if b, err := os.ReadFile(local); err != nil || string(b) != strings.Repeat("v", 5) {
		t.Errorf("правленная запись затронута: %q err=%v", b, err)
	}
	if _, err := os.Stat(conflictLocal); !os.IsNotExist(err) {
		t.Errorf("след копии остался: err=%v", err)
	}
	fstore.mu.Lock()
	_, stillPlaceholder := fstore.local[local]
	fstore.mu.Unlock()
	if !stillPlaceholder {
		t.Error("модель фильтра потеряла правленную запись")
	}
	if ino, ok := idx.LookupPath("/keep.txt"); !ok || ino != 430 {
		t.Errorf("индекс = (%d, %v), ожидается прежний (430, true)", ino, ok)
	}
	if n := len(fstore.convertCalls()); n != 0 {
		t.Errorf("конверсий %d, ожидается 0 (мутаций нет)", n)
	}
	if n := len(j.Ops()); n != 0 {
		t.Errorf("операций журнала = %d, ожидается 0", n)
	}
	if e.counter(cntConflict) != 1 {
		t.Errorf("счётчик конфликтов = %d, ожидается 1", e.counter(cntConflict))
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
	releaseDeferredPauses(e)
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

// TestEventsApplyFileDeletedDirtySurvivesUpload — спека «Серверное удаление
// dirty-файла» (change cfapi-surviving-edit, «правка побеждает удаление» —
// решение владельца 11.12): FILE_DELETED на правленной записи — skip-ветки
// нет: файл остаётся на диске, OpUpload поставлена в журнал (идемпотентно:
// повтор события дубли не плодит), конфликтной копии нет, запись индекса на
// месте, счётчик survived-delete и маркер [surviving_edit_delete] в логе.
// Заменяет TestEventsApplyFileDeletedDirtySkip (ожидание skip — до change).
func TestEventsApplyFileDeletedDirtySurvivesUpload(t *testing.T) {
	p, e, _, fstore, idx, j := newApplyEvents(t, nil)
	base := baseTime()
	local := seedPlaceholder(t, p, fstore, "/edit.txt", 431, 3, base, false, false)
	buf := captureProviderLog(t)

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, "/edit.txt", 431, 0, 0)
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied (выгрузка переживания поставлена)", v)
	}
	if _, err := os.Stat(local); err != nil {
		t.Errorf("файл с правками удалён: %v", err)
	}
	if _, ok := idx.Path(431); !ok {
		t.Error("запись индекса удалена при переживании правки")
	}
	ops := j.Ops()
	if len(ops) != 1 || ops[0].Type != OpUpload || ops[0].Path != "/edit.txt" {
		t.Fatalf("операции журнала = %+v, ожидается одна OpUpload /edit.txt", ops)
	}
	if e.counter(cntSurvivedDelete) != 1 {
		t.Errorf("счётчик survived-delete = %d, ожидается 1", e.counter(cntSurvivedDelete))
	}
	if !strings.Contains(buf.String(), "[surviving_edit_delete]") {
		t.Error("маркер [surviving_edit_delete] в логе отсутствует")
	}
	// Идемпотентность: повтор события дубли в журнале не плодит (HasPending).
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("повторный verdict = %v, ожидается applied", v)
	}
	if n := j.Len(); n != 1 {
		t.Errorf("операций журнала после повтора = %d, ожидается 1 (дедуп)", n)
	}
	// Конфликтной копии нет: в каталоге одна запись с прежним именем.
	names, err := os.ReadDir(p.root)
	if err != nil {
		t.Fatalf("readdir root: %v", err)
	}
	if len(names) != 1 || names[0].Name() != "edit.txt" {
		t.Errorf("записи каталога = %v, ожидается только edit.txt (конфликтная копия запрещена)", names)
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
	releaseDeferredPauses(e)
	e.retryDeferred(context.Background())
	if _, err := os.Stat(local); !os.IsNotExist(err) {
		t.Fatalf("после освобождения файл не удалён: %v", err)
	}
	if _, ok := idx.Path(433); ok {
		t.Error("запись индекса не удалена после повтора")
	}
}

// TestEventsApplyFileDeletedPinnedRemoves — дельта «Pinned файл» (3.2,
// решение владельца № 1: pinned не защищает чистую запись): чистый pinned
// own-плейсхолдер удаляется событием FILE_DELETED — файл и запись индекса
// сняты. Правленная запись остаётся
// (TestEventsApplyFileDeletedDirtySurvivesUpload).
func TestEventsApplyFileDeletedPinnedRemoves(t *testing.T) {
	p, e, _, fstore, idx, _ := newApplyEvents(t, nil)
	local := seedPlaceholder(t, p, fstore, "/pin-gone.txt", 530, 3, baseTime(), true, true)

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, "/pin-gone.txt", 530, 0, 0)
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied", v)
	}
	if _, err := os.Stat(local); !os.IsNotExist(err) {
		t.Errorf("pinned файл не удалён: %v", err)
	}
	if _, ok := idx.Path(530); ok {
		t.Error("запись индекса pinned не удалена")
	}
	assertSuppressed(t, p, "/pin-gone.txt")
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
// занято»: цель — foreign-запись (identity не совпадает с inode индекса) —
// мутаций нет, Warn, запись остаётся на пути O; вариант журнала: операция
// на N — перенос не исполняется. С fix-cfapi-events-v02-semantics 4.1
// (решение № 5) ПРАВЛЕНАЯ own-цель больше не skip — конфликтная копия цели,
// затем перенос (TestEventsApplyFileRenamedDirtyTargetConflictCopy);
// сценарий «Новое имя занято» дельты (plain/foreign) проверяется
// foreign-целью (фикстура заменена с правленой — см. tasks.md 8.1).
func TestEventsApplyFileRenamedTargetBusyOrJournaledSkip(t *testing.T) {
	p, e, _, fstore, idx, j := newApplyEvents(t, nil)
	base := baseTime()
	seedPlaceholder(t, p, fstore, "/src.txt", 442, 6, base, true, false)
	seedPlaceholder(t, p, fstore, "/dst.txt", 443, 2, base, true, false)
	// STANDARD-ответ цели с ЧУЖОЙ identity (в хвосте 999 ≠ 443): класс foreign.
	dstLocal := localJoin(p.root, "/dst.txt")
	fstore.mu.Lock()
	fstore.standard[dstLocal] = fakeStdInfoWithIdentity(999)
	fstore.mu.Unlock()

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "/dst.txt", 442, 6, base.UnixNano())
	ev.OldPath = "/src.txt"
	if v := applyOne(e, ev); v != verdictSkipped {
		t.Fatalf("verdict = %v, ожидается skipped (цель foreign)", v)
	}
	if ino, ok := idx.LookupPath("/src.txt"); !ok || ino != 442 {
		t.Errorf("запись сместилась с O: (%d, %v)", ino, ok)
	}
	if _, err := os.Stat(localJoin(p.root, "/src.txt")); err != nil {
		t.Errorf("файл на O удалён: %v", err)
	}
	if b, err := os.ReadFile(dstLocal); err != nil || len(b) != 2 {
		t.Errorf("foreign-цель затронута: %q err=%v", b, err)
	}
	if got, ok := idx.LookupPath("/dst.txt"); !ok || got != 443 {
		t.Errorf("индекс N = (%d, %v), ожидается (443, true)", got, ok)
	}
	if e.counter(cntConflict) == 0 {
		t.Error("счётчик конфликтов не увеличен")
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

// TestEventsApplyFileRenamedPinnedSourceMoves — дельта «Pinned источник»
// (4.1, решение владельца № 1): чистый pinned источник переносится на N,
// оставаясь pinned (os.Rename переносит атрибуты записи), запись индекса —
// на N, на O записи нет.
func TestEventsApplyFileRenamedPinnedSourceMoves(t *testing.T) {
	p, e, _, fstore, idx, _ := newApplyEvents(t, nil)
	base := baseTime()
	oldLocal := seedPlaceholder(t, p, fstore, "/pin-src.txt", 532, 6, base, true, true)
	newLocal := localJoin(p.root, "/pin-dst.txt")
	// Модель фильтра синхронно с os.Rename: плейсхолдер переносится (модель
	// fakeStore хранит STANDARD-ответы по путям — переключаем на новый).
	inner := e.renameFn
	e.renameFn = func(o, n string) error {
		if err := inner(o, n); err != nil {
			return err
		}
		fstore.mu.Lock()
		if info, ok := fstore.standard[o]; ok {
			fstore.standard[n] = info
			delete(fstore.standard, o)
		}
		if ino, ok := fstore.identities[o]; ok {
			fstore.identities[n] = ino
			delete(fstore.identities, o)
		}
		delete(fstore.local, o)
		fstore.local[n] = true
		fstore.mu.Unlock()
		return nil
	}

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "/pin-dst.txt", 532, 6, base.UnixNano())
	ev.OldPath = "/pin-src.txt"
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied", v)
	}
	if _, err := os.Stat(oldLocal); !os.IsNotExist(err) {
		t.Errorf("старый путь жив: %v", err)
	}
	if b, err := os.ReadFile(newLocal); err != nil || len(b) != 6 {
		t.Errorf("файл не на N: %q err=%v", b, err)
	}
	if got, ok := idx.LookupPath("/pin-dst.txt"); !ok || got != 532 {
		t.Errorf("индекс N = (%d, %v), ожидается (532, true)", got, ok)
	}
	if _, ok := idx.LookupPath("/pin-src.txt"); ok {
		t.Error("индекс O остался")
	}
	// Pin сохранён после переноса (STANDARD-ответ по новому пути).
	fstore.mu.Lock()
	info := fstore.standard[newLocal]
	fstore.mu.Unlock()
	if info == nil || info.PinState != cfapi.PinStatePinned {
		t.Error("pin потерян при переносе")
	}
}

// TestEventsApplyFileRenamedDirtySourceSplit — спека «Серверное
// переименование dirty-источника» (change cfapi-surviving-edit, сплит по
// именам — решение владельца 11.12): FILE_RENAMED на правленом источнике —
// skip-ветки нет: файл остаётся на СТАРОМ пути, OpUpload ставится по
// старому пути (идемпотентно: повтор события дубли не плодит), новое имя
// локально не появляется и запись индекса на N нет, счётчик survived-rename
// и маркер [surviving_edit_rename] в логе. Заменяет
// TestEventsApplyFileRenamedDirtySourceStays (ожидание skip — до change).
func TestEventsApplyFileRenamedDirtySourceSplit(t *testing.T) {
	p, e, _, fstore, idx, j := newApplyEvents(t, nil)
	base := baseTime()
	oldLocal := seedPlaceholder(t, p, fstore, "/d-src.txt", 533, 6, base, false, false)
	newLocal := localJoin(p.root, "/d-dst.txt")
	buf := captureProviderLog(t)

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "/d-dst.txt", 533, 6, base.UnixNano())
	ev.OldPath = "/d-src.txt"
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied (выгрузка переживания поставлена)", v)
	}
	if _, err := os.Stat(oldLocal); err != nil {
		t.Errorf("файл на O удалён: %v", err)
	}
	if _, err := os.Stat(newLocal); !os.IsNotExist(err) {
		t.Errorf("новое имя локально занято (не перезаписывается): %v", err)
	}
	if got, ok := idx.LookupPath("/d-src.txt"); !ok || got != 533 {
		t.Errorf("индекс O = (%d, %v), ожидается (533, true)", got, ok)
	}
	if _, ok := idx.LookupPath("/d-dst.txt"); ok {
		t.Error("перенос исполнен вопреки правкам источника")
	}
	ops := j.Ops()
	if len(ops) != 1 || ops[0].Type != OpUpload || ops[0].Path != "/d-src.txt" {
		t.Fatalf("операции журнала = %+v, ожидается одна OpUpload /d-src.txt (старый путь)", ops)
	}
	if e.counter(cntSurvivedRename) != 1 {
		t.Errorf("счётчик survived-rename = %d, ожидается 1", e.counter(cntSurvivedRename))
	}
	if !strings.Contains(buf.String(), "[surviving_edit_rename]") {
		t.Error("маркер [surviving_edit_rename] в логе отсутствует")
	}
	// Повтор события при ожидающей выгрузке снимается гейтом журнала
	// (journalHolds старого пути — до ветки переживания) и дубли в журнале
	// не плодит.
	if v := applyOne(e, ev); v != verdictSkipped {
		t.Fatalf("повторный verdict = %v, ожидается skipped (гейт журнала)", v)
	}
	if n := j.Len(); n != 1 {
		t.Errorf("операций журнала после повтора = %d, ожидается 1 (дедуп)", n)
	}
}

// TestReconcileSurvivingEditUploadQueued — спека «Страховка сверкой»
// (change cfapi-surviving-edit): absent-from-hub + dirty-плейсхолдер —
// идемпотентная постановка OpUpload (повторная сверка дубли не плодит —
// гард HasPending), файл и запись индекса не тронуты (removeGhost для
// dirty по-прежнему не трогает); in-sync запись без записи hub — прежнее
// поведение: удаляется как призрак.
func TestReconcileSurvivingEditUploadQueued(t *testing.T) {
	p, _, _, istore, fstore, _, j := newEchoEvents(t, nil)
	base := baseTime()
	dirty := seedPlaceholder(t, p, fstore, "/surv.txt", 621, 5, base, false, false)
	// STANDARD-ответ сверке (standardOnce читает ingestStore, а не модель
	// применителя): dirty-плейсхолдер.
	istore.mu.Lock()
	dirtyInfo := fakeStdInfoWithIdentity(621)
	dirtyInfo.InSyncState = cfapi.InSyncStateNotInSync
	istore.standard[dirty] = dirtyInfo
	istore.mu.Unlock()

	present := map[string]string{"surv.txt": "surv.txt"}
	reconcileDir(context.Background(), p, "/", nil, present)
	if !j.HasPending(OpUpload, "/surv.txt") {
		t.Fatal("страховка: OpUpload для dirty-записи без записи hub не поставлена")
	}
	if _, err := os.Stat(dirty); err != nil {
		t.Errorf("dirty-файл тронут сверкой: %v", err)
	}
	if _, ok := p.idx.Path(621); !ok {
		t.Error("запись индекса dirty-записи удалена сверкой (removeGhost dirty не трогает)")
	}
	// Идемпотентность: повторная сверка — по-прежнему одна запись.
	reconcileDir(context.Background(), p, "/", nil, present)
	if n := j.Len(); n != 1 {
		t.Errorf("операций журнала после повторной сверки = %d, ожидается 1 (гард HasPending)", n)
	}

	// In-sync плейсхолдер без записи hub — прежнее поведение: призрак
	// удаляется (защита removeGhost для не-dirty не менялась).
	ghost := seedPlaceholder(t, p, fstore, "/ghost.txt", 622, 5, base, true, false)
	istore.mu.Lock()
	ghostInfo := fakeStdInfoWithIdentity(622)
	ghostInfo.InSyncState = cfapi.InSyncStateInSync
	istore.standard[ghost] = ghostInfo
	istore.mu.Unlock()
	reconcileDir(context.Background(), p, "/", nil, map[string]string{"ghost.txt": "ghost.txt"})
	if _, err := os.Stat(ghost); !os.IsNotExist(err) {
		t.Errorf("призрак (in-sync) не удалён — прежнее поведение изменено: %v", err)
	}
	if _, ok := p.idx.Path(622); ok {
		t.Error("запись индекса призрака не удалена")
	}
}

// TestEventsApplyFileRenamedDirtyTargetConflictCopy — дельта «Правленная
// цель» (4.1, решение владельца № 5; design.md D7): правленая own-цель →
// конфликтная копия цели (обычный файл с её содержимым под конфликтным
// именем), источник перенесён на N. Отказ копии (подмена rename) — skip
// без мутаций, счётчик конфликтов.
func TestEventsApplyFileRenamedDirtyTargetConflictCopy(t *testing.T) {
	p, e, _, fstore, idx, j := newApplyEvents(t, nil)
	base := baseTime()
	seedPlaceholder(t, p, fstore, "/r-src.txt", 534, 6, base, true, false)
	seedPlaceholder(t, p, fstore, "/r-dst.txt", 535, 2, base, false, false)
	// Модель фильтра следует за os.Rename (как в реальном фильтре:
	// STANDARD-ответы плейсхолдера переезжают на новый путь).
	inner := e.renameFn
	e.renameFn = func(o, n string) error {
		if err := inner(o, n); err != nil {
			return err
		}
		fstore.mu.Lock()
		if v, ok := fstore.local[o]; ok {
			delete(fstore.local, o)
			fstore.local[n] = v
		}
		if info, ok := fstore.standard[o]; ok {
			delete(fstore.standard, o)
			fstore.standard[n] = info
		}
		if ino, ok := fstore.identities[o]; ok {
			delete(fstore.identities, o)
			fstore.identities[n] = ino
		}
		if st, ok := fstore.stats[o]; ok {
			delete(fstore.stats, o)
			fstore.stats[n] = st
		}
		fstore.mu.Unlock()
		return nil
	}

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "/r-dst.txt", 534, 6, base.UnixNano())
	ev.OldPath = "/r-src.txt"
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied", v)
	}
	// Конфликтная копия цели — обычный файл с её содержимым (mtime цели —
	// база фикстуры).
	cn := conflictName("r-dst.txt", base, func(string) bool { return false })
	conflictLocal := localJoin(p.root, "/"+cn)
	b, err := os.ReadFile(conflictLocal)
	if err != nil || string(b) != strings.Repeat("v", 2) {
		t.Fatalf("конфликтная копия цели %s: %q err=%v, ожидается содержимое цели", conflictLocal, b, err)
	}
	fstore.mu.Lock()
	_, copyIsPlain := fstore.localReal[conflictLocal]
	fstore.mu.Unlock()
	if !copyIsPlain {
		t.Error("копия цели в модели фильтра не обычный файл (Revert не выполнен)")
	}
	// Источник перенесён на N (контент источника — 6 байт), старого пути нет.
	if _, err := os.Stat(localJoin(p.root, "/r-src.txt")); !os.IsNotExist(err) {
		t.Errorf("старый путь источника жив: err=%v", err)
	}
	if b, err := os.ReadFile(localJoin(p.root, "/r-dst.txt")); err != nil || string(b) != strings.Repeat("v", 6) {
		t.Errorf("источник не на N: %q err=%v", b, err)
	}
	if _, ok := idx.Path(535); ok {
		t.Error("запись индекса правленой цели осталась")
	}
	if ino, ok := idx.LookupPath("/r-dst.txt"); !ok || ino != 534 {
		t.Errorf("индекс N = (%d, %v), ожидается (534, true)", ino, ok)
	}
	// Перенос — без createEntry; копия сделана Revert'ом.
	if n := len(fstore.convertCalls()); n != 0 {
		t.Errorf("конверсий %d, ожидается 0 (перенос сохраняет identity)", n)
	}
	if n := len(fstore.revertCalls()); n != 1 {
		t.Errorf("Revert вызван %d раз, ожидается 1", n)
	}
	// Пары переносов: цель→копия и источник→N; журнал выгрузки не тронут.
	if !p.selfRenameSuppressed("/r-dst.txt", "/"+cn) {
		t.Error("пары (цель, копия) нет в реестре переносов")
	}
	if !p.selfRenameSuppressed("/r-src.txt", "/r-dst.txt") {
		t.Error("пары (источник, N) нет в реестре переносов")
	}
	if n := len(j.Ops()); n != 0 {
		t.Errorf("операций журнала = %d, ожидается 0", n)
	}
	if e.counter(cntApplied) != 1 || e.counter(cntConflict) != 0 {
		t.Errorf("счётчики applied=%d conflict=%d, ожидается 1 и 0", e.counter(cntApplied), e.counter(cntConflict))
	}
}

// TestEventsApplyFileRenamedDirtyPinnedTargetConflictCopy — дельта
// «Правленная цель» без исключения для pinned (4.1; решения владельцев
// № 5 и № 6 — «pin уходит с копией»): правленая PINNED own-цель →
// конфликтная копия (rename переносит pin вместе с файлом, Revert делает
// её обычным файлом — STANDARD-ответа по копии больше нет), источник
// перенесён на N.
func TestEventsApplyFileRenamedDirtyPinnedTargetConflictCopy(t *testing.T) {
	p, e, _, fstore, idx, _ := newApplyEvents(t, nil)
	base := baseTime()
	seedPlaceholder(t, p, fstore, "/rp-src.txt", 538, 6, base, true, false)
	seedPlaceholder(t, p, fstore, "/rp-dst.txt", 539, 2, base, false, true) // правлена + pinned
	// Модель фильтра следует за os.Rename (STANDARD-ответы переезжают).
	inner := e.renameFn
	e.renameFn = func(o, n string) error {
		if err := inner(o, n); err != nil {
			return err
		}
		fstore.mu.Lock()
		if v, ok := fstore.local[o]; ok {
			delete(fstore.local, o)
			fstore.local[n] = v
		}
		if info, ok := fstore.standard[o]; ok {
			delete(fstore.standard, o)
			fstore.standard[n] = info
		}
		if ino, ok := fstore.identities[o]; ok {
			delete(fstore.identities, o)
			fstore.identities[n] = ino
		}
		if st, ok := fstore.stats[o]; ok {
			delete(fstore.stats, o)
			fstore.stats[n] = st
		}
		fstore.mu.Unlock()
		return nil
	}

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "/rp-dst.txt", 538, 6, base.UnixNano())
	ev.OldPath = "/rp-src.txt"
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied (правленая pinned-цель ведёт в копию)", v)
	}
	// Конфликтная копия цели — обычный файл с её содержимым; pin ушёл вместе
	// с записью (Revert: STANDARD-ответа по копии нет — обычный файл).
	cn := conflictName("rp-dst.txt", base, func(string) bool { return false })
	conflictLocal := localJoin(p.root, "/"+cn)
	b, err := os.ReadFile(conflictLocal)
	if err != nil || string(b) != strings.Repeat("v", 2) {
		t.Fatalf("конфликтная копия pinned-цели %s: %q err=%v", conflictLocal, b, err)
	}
	fstore.mu.Lock()
	_, copyIsPlain := fstore.localReal[conflictLocal]
	_, copyStillPlaceholder := fstore.local[conflictLocal]
	_, copyStandard := fstore.standard[conflictLocal]
	fstore.mu.Unlock()
	if !copyIsPlain || copyStillPlaceholder || copyStandard {
		t.Errorf("копия pinned-цели: plain=%v placeholder=%v standard=%v, ожидается plain без STANDARD-ответа", copyIsPlain, copyStillPlaceholder, copyStandard)
	}
	// Источник перенесён на N, старого пути нет; записи правленой цели нет.
	if _, err := os.Stat(localJoin(p.root, "/rp-src.txt")); !os.IsNotExist(err) {
		t.Errorf("старый путь источника жив: err=%v", err)
	}
	if b, err := os.ReadFile(localJoin(p.root, "/rp-dst.txt")); err != nil || string(b) != strings.Repeat("v", 6) {
		t.Errorf("источник не на N: %q err=%v", b, err)
	}
	if _, ok := idx.Path(539); ok {
		t.Error("запись индекса правленой pinned-цели осталась")
	}
	if ino, ok := idx.LookupPath("/rp-dst.txt"); !ok || ino != 538 {
		t.Errorf("индекс N = (%d, %v), ожидается (538, true)", ino, ok)
	}
	if n := len(fstore.revertCalls()); n != 1 {
		t.Errorf("Revert вызван %d раз, ожидается 1", n)
	}
	if e.counter(cntApplied) != 1 || e.counter(cntConflict) != 0 {
		t.Errorf("счётчики applied=%d conflict=%d, ожидается 1 и 0", e.counter(cntApplied), e.counter(cntConflict))
	}
}

// TestEventsApplyFileRenamedDirtyTargetCopyFailureSkips — отказ конфликтной
// копии правленой цели (4.1): rename цели подменён на отказ → skip + Warn +
// счётчик конфликтов, цель и источник не тронуты.
func TestEventsApplyFileRenamedDirtyTargetCopyFailureSkips(t *testing.T) {
	p, e, _, fstore, idx, _ := newApplyEvents(t, nil)
	base := baseTime()
	seedPlaceholder(t, p, fstore, "/f-src.txt", 536, 6, base, true, false)
	dstLocal := seedPlaceholder(t, p, fstore, "/f-dst.txt", 537, 2, base, false, false)
	// rename цели подменён на отказ — обе попытки копии невозможны.
	e.renameFn = func(o, n string) error {
		if o == dstLocal {
			return errFake("fake: rename target rejected")
		}
		return os.Rename(o, n)
	}

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "/f-dst.txt", 536, 6, base.UnixNano())
	ev.OldPath = "/f-src.txt"
	if v := applyOne(e, ev); v != verdictSkipped {
		t.Fatalf("verdict = %v, ожидается skipped (копия цели не создана)", v)
	}
	// Цель не тронута: содержимое, модель, индекс; источник на месте.
	if b, err := os.ReadFile(dstLocal); err != nil || string(b) != strings.Repeat("v", 2) {
		t.Errorf("правленая цель затронута: %q err=%v", b, err)
	}
	fstore.mu.Lock()
	_, stillPlaceholder := fstore.local[dstLocal]
	fstore.mu.Unlock()
	if !stillPlaceholder {
		t.Error("модель фильтра потеряла правленую цель")
	}
	if got, ok := idx.LookupPath("/f-dst.txt"); !ok || got != 537 {
		t.Errorf("индекс N = (%d, %v), ожидается (537, true)", got, ok)
	}
	if _, err := os.Stat(localJoin(p.root, "/f-src.txt")); err != nil {
		t.Errorf("файл на O удалён: %v", err)
	}
	if got, ok := idx.LookupPath("/f-src.txt"); !ok || got != 536 {
		t.Errorf("индекс O = (%d, %v), ожидается (536, true)", got, ok)
	}
	if e.counter(cntConflict) != 1 {
		t.Errorf("счётчик конфликтов = %d, ожидается 1", e.counter(cntConflict))
	}
	if n := len(fstore.revertCalls()); n != 0 {
		t.Errorf("Revert вызван %d раз, ожидается 0", n)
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
	// Ребёнок ждёт закрытия дескриптора: busy-удаление уже в очереди
	// (пауза повтора снимается тестом перед retryDeferred — releaseDeferredPauses).
	if !e.defq.put(deferredEvent{
		typ: "FILE_DELETED", path: "/homedir/kid.txt",
		low: "/homedir/kid.txt", ino: 463, reason: deferReasonBusy,
		ev: evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, "/homedir/kid.txt", 463, 0, 0),
	}, time.Now(), 5*time.Second, time.Millisecond, 32*time.Millisecond) {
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
	releaseDeferredPauses(e)
	e.retryDeferred(context.Background())
	releaseDeferredPauses(e)
	e.retryDeferred(context.Background())
	if _, err := os.Stat(localJoin(p.root, "/homedir")); !os.IsNotExist(err) {
		t.Fatalf("каталог не удалён после освобождения ребёнка: %v", err)
	}
	if _, ok := idx.Path(462); ok {
		t.Error("запись индекса каталога не удалена")
	}
}

// TestEventsApplyDirDeletedPinnedRemoves — дельта «Pinned каталог» (3.3,
// решение владельца № 1): пустой pinned own-каталог без операций журнала
// удаляется событием DIR_DELETED — каталог и запись индекса сняты.
func TestEventsApplyDirDeletedPinnedRemoves(t *testing.T) {
	p, e, _, fstore, idx, _ := newApplyEvents(t, nil)
	local := seedDir(t, p, fstore, "/pin-dir", 531)
	// pinned каталог: STANDARD-ответ с PinState=Pinned (seedDir ставит
	// in-sync, PinState по умолчанию распиннут).
	fstore.mu.Lock()
	fstore.standard[local].PinState = cfapi.PinStatePinned
	fstore.mu.Unlock()

	ev := evDir(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_DELETED, "/pin-dir", 531, 0)
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied", v)
	}
	if _, err := os.Stat(local); !os.IsNotExist(err) {
		t.Errorf("pinned каталог не удалён: %v", err)
	}
	if _, ok := idx.Path(531); ok {
		t.Error("запись индекса pinned каталога не удалена")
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
	releaseDeferredPauses(e)
	e.retryDeferred(context.Background())
	if _, err := os.Stat(localJoin(p.root, "/lockdir")); !os.IsNotExist(err) {
		t.Fatalf("перенос после освобождения не выполнен: %v", err)
	}
	if ino, ok := idx.LookupPath("/lockdir-new"); !ok || ino != 475 {
		t.Errorf("индекс N = (%d, %v), ожидается (475, true)", ino, ok)
	}
}

// TestEventsApplyDirMovedPinnedOldSubtreeRemoved — дельта «Pinned в старом
// поддереве» (4.2, решение владельца № 1/№ 5): «новое поддерево уже
// построено» — pinned записи под старым путём не препятствуют его удалению;
// поддерево O удалено, N не изменён.
func TestEventsApplyDirMovedPinnedOldSubtreeRemoved(t *testing.T) {
	p, e, _, fstore, idx, _ := newApplyEvents(t, nil)
	base := baseTime()
	seedDir(t, p, fstore, "/stale", 476)
	pinnedChild := seedPlaceholder(t, p, fstore, "/stale/old.txt", 477, 3, base, true, true)
	seedDir(t, p, fstore, "/fresh", 476)
	seedPlaceholder(t, p, fstore, "/fresh/old.txt", 477, 3, base, true, false)
	if err := os.WriteFile(localJoin(p.root, "/fresh/marker.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatalf("write marker: %v", err)
	}

	ev := evDir(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_MOVED, "/fresh", 476, base.UnixNano())
	ev.OldPath = "/stale"
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied", v)
	}
	if _, err := os.Stat(pinnedChild); !os.IsNotExist(err) {
		t.Errorf("старое поддерево с pinned записью не удалено: %v", err)
	}
	if _, err := os.Stat(localJoin(p.root, "/stale")); !os.IsNotExist(err) {
		t.Errorf("старый каталог жив: %v", err)
	}
	if b, err := os.ReadFile(localJoin(p.root, "/fresh/marker.txt")); err != nil || string(b) != "keep" {
		t.Errorf("N изменён: %q err=%v", b, err)
	}
	if _, ok := idx.Path(477); ok && !idxHasPath(idx, "/fresh/old.txt", 477) {
		t.Errorf("индекс под старым префиксом остался")
	}
	if ino, ok := idx.LookupPath("/fresh"); !ok || ino != 476 {
		t.Errorf("индекс N = (%d, %v), ожидается (476, true)", ino, ok)
	}
}

// idxHasPath — запись inode в индексе указывает на путь path.
func idxHasPath(idx *Index, path string, ino uint64) bool {
	got, ok := idx.LookupPath(path)
	return ok && got == ino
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
	releaseDeferredPauses(e)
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

// TestEventsDeferredBackoffAndDeadline — дельта «Нарастающая пауза», сроки
// «Busy-таймаут»/«Таймаут ожидания журнала» (7.1, решение владельца № 4):
// пауза повтора 1→2→4… с потолком DeferRetryMax, повтор ТОЙ ЖЕ записи дедлайн
// не перезапускает, новое событие с тем же ключом сбрасывает паузу и дедлайн;
// срок 60с для busy и journal (в тесте укорочен) снимает отложенное с Warn и
// счётчиком. Часы инъектируются — паузы проверяются без реального сна.
func TestEventsDeferredBackoffAndDeadline(t *testing.T) {
	p, e, _, fstore, _, _ := newApplyEvents(t, func(cfg *EventsConfig) {
		cfg.DeferTick = 10 * time.Millisecond
		cfg.DeferRetryMax = 40 * time.Millisecond
		cfg.BusyDeferTTL = 120 * time.Millisecond
	})
	base := baseTime()
	local := seedPlaceholder(t, p, fstore, "/back.txt", 540, 2, base, true, false)
	br := &busyRemover{inner: osRemover{}, busy: map[string]bool{strings.ToLower(local): true}}
	p.remover = br
	p.backend.(*fakeBackend).mu.Lock()
	p.backend.(*fakeBackend).dirs["/"] = []BackendEntry{} // мета: записи нет (повтор удаления исполняется)
	p.backend.(*fakeBackend).mu.Unlock()
	cur := time.Now()
	e.now = func() time.Time { return cur }

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, "/back.txt", 540, 0, 0)
	if v := applyOne(e, ev); v != verdictDeferred {
		t.Fatalf("verdict = %v, ожидается deferred", v)
	}
	pauseOf := func() time.Duration {
		t.Helper()
		snap := e.defq.snapshot()
		if len(snap) != 1 {
			t.Fatalf("записей в очереди = %d, ожидается 1", len(snap))
		}
		return snap[0].nextRetry
	}
	if got := pauseOf(); got != 10*time.Millisecond {
		t.Fatalf("первая пауза = %v, ожидается 10мс (DeferTick)", got)
	}
	// Неудачные повторы: пауза 10 → 20 → 40 → 40 (потолок, не 80); дедлайн
	// повтором той же записи не перезапускается.
	for i, w := range []time.Duration{20, 40, 40, 40} {
		cur = cur.Add(pauseOf() + time.Millisecond)
		e.retryDeferred(context.Background())
		if got := pauseOf(); got != w*time.Millisecond {
			t.Fatalf("пауза после неудачного повтора %d = %v, ожидается %vмс", i+1, got, w)
		}
		if e.counter(cntDeferExpired) != 0 {
			t.Fatalf("дедлайн истёк на повторе %d вопреки сроку BusyDeferTTL", i+1)
		}
	}
	// Новое событие с тем же ключом (другой uuid): пауза сброшена на базовую.
	cre := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, "/back.txt", 541, 5, base.UnixNano())
	if v := applyOne(e, cre); v != verdictDeferred {
		t.Fatalf("verdict (замена) = %v, ожидается deferred", v)
	}
	if got := pauseOf(); got != 10*time.Millisecond {
		t.Fatalf("пауза после нового события = %v, ожидается 10мс (сброс)", got)
	}
	// Дедлайн (60с для busy; здесь 120мс): событие снято с Warn и счётчиком.
	cur = cur.Add(2 * e.cfg.BusyDeferTTL)
	e.retryDeferred(context.Background())
	if e.counter(cntDeferExpired) != 1 {
		t.Errorf("счётчик истёкших отложений = %d, ожидается 1", e.counter(cntDeferExpired))
	}
	if n := e.defq.len(); n != 0 {
		t.Errorf("очередь = %d, ожидается 0", n)
	}
	if _, err := os.Stat(local); err != nil {
		t.Errorf("файл удалён вопреки занятости: %v", err)
	}

	// Срок journal — тоже 60с (укорочен): отложенное по журналу снимается
	// по истечении срока, даже пока операция журнала держится.
	p2, e2, _, fstore2, _, j2 := newApplyEvents(t, func(cfg *EventsConfig) {
		cfg.JournalDeferTTL = 50 * time.Millisecond
	})
	base2 := baseTime()
	seedPlaceholder(t, p2, fstore2, "/jrnl.txt", 542, 7, base2, true, false)
	if err := j2.Add(JournalOp{Type: OpUpload, Path: "/jrnl.txt"}); err != nil {
		t.Fatalf("journal Add: %v", err)
	}
	cur2 := time.Now()
	e2.now = func() time.Time { return cur2 }
	ev2 := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN, "/jrnl.txt", 542, 9, base2.Add(time.Hour).UnixNano())
	if v := applyOne(e2, ev2); v != verdictDeferred {
		t.Fatalf("verdict (journal) = %v, ожидается deferred", v)
	}
	// До retryAt событие не повторяется и не снимается.
	e2.retryDeferred(context.Background())
	if n := e2.defq.len(); n != 1 {
		t.Fatalf("пауза не удержала событие: очередь = %d, ожидается 1", n)
	}
	cur2 = cur2.Add(2 * e2.cfg.JournalDeferTTL)
	e2.retryDeferred(context.Background())
	if e2.counter(cntDeferExpired) != 1 {
		t.Errorf("счётчик истёкших по журналу = %d, ожидается 1", e2.counter(cntDeferExpired))
	}
	if n := e2.defq.len(); n != 0 {
		t.Errorf("очередь после срока журнала = %d, ожидается 0", n)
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

// ---------------------------------------------------------------------------
// Эхо мутаций применителя в ingest и перевставка окна
// (fix-cfapi-events-echo-identity, задачи 1.3–1.6, 2.2).
// ---------------------------------------------------------------------------

// TestEventsFileDeletedEchoSuppressedInIngest — обязательный R-A (задача
// 1.3): применитель применяет FILE_DELETED; эхо notifyDeletePath подаётся
// инъекцией внутри remover (между удалением файла и записью индекса) и
// повторно после мутации — backend.deletes == 0, журнал пуст, записи
// индекса нет, оба уведомления завершены успешным ACK_DELETE.
func TestEventsFileDeletedEchoSuppressedInIngest(t *testing.T) {
	p, e, backend, istore, fstore, idx, j := newEchoEvents(t, nil)
	base := baseTime()
	local := seedPlaceholder(t, p, fstore, "/echo-del.txt", 560, 3, base, true, false)

	// Эхо watcher'а в середине мутации (гвард D1 стоит до knownPlaceholder:
	// известный плейсхолдер не уходит в backend вторично).
	echoed := 0
	p.remover = echoRemover{inner: osRemover{}, after: func() {
		echoed++
		p.notifyDeletePath(local, 560, false, testConn, testTransfer, testRequest)
	}}

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, "/echo-del.txt", 560, 0, 0)
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied", v)
	}
	// Повторное эхо после завершённой мутации (последовательная доставка).
	p.notifyDeletePath(local, 560, false, testConn, testTransfer, testRequest)

	if n := backend.deletes; n != 0 {
		t.Fatalf("deletes = %d, ожидается 0: эхо удаления ушло в backend", n)
	}
	if ops := j.Ops(); len(ops) != 0 {
		t.Fatalf("журнал = %+v, ожидается пустой", ops)
	}
	if _, ok := idx.Path(560); ok {
		t.Error("запись индекса не удалена применителем")
	}
	if _, err := os.Stat(local); !os.IsNotExist(err) {
		t.Errorf("файл не удалён применителем: %v", err)
	}
	if echoed != 1 {
		t.Errorf("инъекций эха = %d, ожидается 1", echoed)
	}
	if n := istore.deleteAckCount(); n != 2 {
		t.Fatalf("ack'ов = %d, ожидается 2 (эхо в мутации + после неё)", n)
	}
	if ack := istore.lastDeleteAck(); ack.status != cfapi.StatusSuccess {
		t.Errorf("ack status = 0x%x, ожидается StatusSuccess", ack.status)
	}
}

// TestForeignFileIdDeleteWithinWindowPropagates — R1 (change
// fix-cfapi-self-event-identity 3.5, спека «Delete signal with foreign
// identity is not suppressed»): применитель удалил запись (запись реестра
// завершена с removedID, окно активно от rearm), затем по пути появилась
// ДРУГАЯ известная запись (пользователь пересоздал и выгрузил) —
// NOTIFY_DELETE с её FileID не совпадает с removedID и доходит до backend,
// хотя окно супрессии активно.
func TestForeignFileIdDeleteWithinWindowPropagates(t *testing.T) {
	p, e, backend, fstore, idx, _ := newApplyEvents(t, nil)
	base := baseTime()
	seedPlaceholder(t, p, fstore, "/f.txt", 7, 3, base, true, false)

	// Мутация применителя (реальный обработчик FILE_DELETED): запись
	// реестра объявляется до os.Remove, завершается rearm'ом при
	// verdictApplied; окно перевставляется от завершения мутации.
	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, "/f.txt", 7, 0, 0)
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied", v)
	}
	rec, ok := p.selfMutationRecordOf("/f.txt")
	if !ok || !rec.settled || rec.placed || rec.removedID != 7 {
		t.Fatalf("запись реестра = (%+v, %v), ожидается завершённая не-placed с removedID=7", rec, ok)
	}
	if suppressed, _ := p.selfEventSuppressed("/f.txt"); !suppressed {
		t.Fatal("окна супрессии нет после мутации (препарируемый сценарий)")
	}

	// Пользователь пересоздал файл по пути, он выгружен и известен
	// провайдеру под ДРУГИМ inode; фильтр доставляет NOTIFY_DELETE этого
	// файла с его FileID.
	const foreignIno = uint64(99)
	if err := idx.Put(foreignIno, "/f.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	backend.mu.Lock()
	backend.files["/f.txt"] = []byte("recreated")
	backend.inodes["/f.txt"] = foreignIno
	backend.mu.Unlock()

	p.notifyDeletePath(localJoin(p.root, "/f.txt"), foreignIno, false, testConn, testTransfer, testRequest)

	if backend.deletes != 1 {
		t.Fatalf("deletes = %d, ожидается 1 (чужой FileID не подавляется окном)", backend.deletes)
	}
	if _, still := idx.Path(foreignIno); still {
		t.Error("индекс не почищен удалением чужой записи")
	}
}

// TestEventsMutationSettlesRegistryRecord — задачи 4.1/4.5 (спека
// «Mutation declares registry record before syscall»): FILE_DELETED
// объявляет запись реестра до os.Remove (эхо в середине мутации подавляется
// гейтом по pending) и завершает её ПОСЛЕ фактическим исходом
// (removed=true, placed=false, removedID=запись); FILE_RENAMED объявляет
// записи ОБЕИХ частей пары до os.Rename и завершает их фактическим исходом
// (старый путь removed, новый placed с inode источника).
func TestEventsMutationSettlesRegistryRecord(t *testing.T) {
	p, e, backend, fstore, _, _ := newApplyEvents(t, nil)
	base := baseTime()
	local := seedPlaceholder(t, p, fstore, "/settle.txt", 590, 3, base, true, false)

	// Эхо NOTIFY_DELETE в середине мутации: запись объявлена (в полёте) —
	// гейт обязан подавить раньше окна (removal-таблица, in-flight → echo).
	echoed := 0
	p.remover = echoRemover{inner: osRemover{}, after: func() {
		echoed++
		verdict, reason := p.selfMutationGate("/settle.txt", selfMutationRemoval, 590, p.selfMutationAlive("/settle.txt"))
		if verdict != gateEcho || reason != "pending" {
			t.Errorf("в середине мутации verdict=%v reason=%q, ожидается echo/pending (запись объявлена до syscall)", verdict, reason)
		}
		p.notifyDeletePath(local, 590, false, testConn, testTransfer, testRequest)
	}}

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, "/settle.txt", 590, 0, 0)
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied", v)
	}
	if echoed != 1 {
		t.Fatalf("инъекций эха = %d, ожидается 1", echoed)
	}
	if backend.deletes != 0 {
		t.Errorf("deletes = %d, ожидается 0 (эхо в полёте подавлено реестром)", backend.deletes)
	}
	rec, ok := p.selfMutationRecordOf("/settle.txt")
	if !ok || !rec.settled {
		t.Fatalf("запись реестра = (%+v, %v), ожидается завершённая после мутации", rec, ok)
	}
	if rec.removedID != 590 || rec.placed || rec.placedID != 0 {
		t.Errorf("исход записи = %+v, ожидается removedID=590, не placed (удаление)", rec)
	}

	// FILE_RENAMED: обе части пары объявлены до os.Rename и завершены
	// фактическим исходом (старый removed, новый placed с inode источника).
	oldLocal := seedPlaceholder(t, p, fstore, "/settle-old.txt", 591, 4, base, true, false)
	_ = oldLocal
	inner := e.renameFn
	e.renameFn = func(o, n string) error {
		if _, declared := p.selfMutationRecordOf("/settle-old.txt"); !declared {
			t.Error("запись старого пути не объявлена до os.Rename")
		}
		if _, declared := p.selfMutationRecordOf("/settle-new.txt"); !declared {
			t.Error("запись нового пути не объявлена до os.Rename")
		}
		return inner(o, n)
	}
	ren := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "/settle-new.txt", 591, 4, base.UnixNano())
	ren.OldPath = "/settle-old.txt"
	if v := applyOne(e, ren); v != verdictApplied {
		t.Fatalf("renamed: verdict = %v, ожидается applied", v)
	}
	oldRec, okOld := p.selfMutationRecordOf("/settle-old.txt")
	if !okOld || !oldRec.settled || oldRec.removedID != 591 || oldRec.placed {
		t.Fatalf("запись старого пути = (%+v, %v), ожидается завершённая removed с removedID=591", oldRec, okOld)
	}
	newRec, okNew := p.selfMutationRecordOf("/settle-new.txt")
	if !okNew || !newRec.settled || !newRec.placed || newRec.placedID != 591 {
		t.Fatalf("запись нового пути = (%+v, %v), ожидается завершённая placed с placedID=591", newRec, okNew)
	}
}

// TestEventsDirDeletedEchoSuppressedInIngest — задача 1.4: то же для
// DIR_DELETED: эхо notifyDeletePath(isDir=true) в remover и после мутации —
// backend (Unlink/Rmdir) не тронут, журнал пуст, индекс и потомки сняты
// применителем, ACK_DELETE успешен.
func TestEventsDirDeletedEchoSuppressedInIngest(t *testing.T) {
	p, e, backend, istore, fstore, idx, j := newEchoEvents(t, nil)
	local := seedDir(t, p, fstore, "/echo-dir", 561)

	echoed := 0
	p.remover = echoRemover{inner: osRemover{}, after: func() {
		echoed++
		p.notifyDeletePath(local, 0, true, testConn, testTransfer, testRequest)
	}}

	ev := evDir(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_DELETED, "/echo-dir", 561, 0)
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied", v)
	}
	p.notifyDeletePath(local, 0, true, testConn, testTransfer, testRequest)

	if n := backend.deletes; n != 0 {
		t.Fatalf("deletes = %d, ожидается 0", n)
	}
	if n := backend.rmdirs; n != 0 {
		t.Fatalf("rmdirs = %d, ожидается 0: эхо удаления каталога ушло в backend", n)
	}
	if ops := j.Ops(); len(ops) != 0 {
		t.Fatalf("журнал = %+v, ожидается пустой", ops)
	}
	if _, ok := idx.Path(561); ok {
		t.Error("запись индекса каталога не удалена применителем")
	}
	if echoed != 1 {
		t.Errorf("инъекций эха = %d, ожидается 1", echoed)
	}
	if n := istore.deleteAckCount(); n != 2 {
		t.Fatalf("ack'ов = %d, ожидается 2", n)
	}
	if ack := istore.lastDeleteAck(); ack.status != cfapi.StatusSuccess {
		t.Errorf("ack status = 0x%x, ожидается StatusSuccess", ack.status)
	}
}

// TestEventsFileRenamedEchoSuppressedInIngest — обязательный R-A (задача
// 1.5): эхо notifyRenamePaths(..., isDir=false) внутри renameFn — до
// os.Rename (пара записана ДО мутации) и после os.Rename до переноса
// индекса (гонка доставки), затем после полной мутации — backend.renames
// == 0, журнал пуст (задание выгрузки не поставлено), индекс на новом
// пути. СОЗНАТЕЛЬНОЕ изменение контракта (change cfapi-self-rename-ack):
// ACK само-переименования больше не отправляется — все три уведомления
// суть эхо переноса применителя и завершаются БЕЗ ACK_RENAME (было 3 ACK
// Success, и каждый эхо-ACK падал 0x80070057 E_INVALIDARG с Warn).
func TestEventsFileRenamedEchoSuppressedInIngest(t *testing.T) {
	p, e, backend, istore, fstore, idx, j := newEchoEvents(t, nil)
	base := baseTime()
	oldLocal := seedPlaceholder(t, p, fstore, "/echo-old.txt", 562, 4, base, true, false)
	newLocal := localJoin(p.root, "/echo-new.txt")

	inner := e.renameFn
	e.renameFn = func(o, n string) error {
		// (а) эхо ДО os.Rename — пара уже в реестре применителя.
		p.notifyRenamePaths(context.Background(), o, n, 0, false, testConn, testTransfer, testRequest)
		if err := inner(o, n); err != nil {
			return err
		}
		// (б) эхо после os.Rename, до переноса индекса (гонка доставки).
		p.notifyRenamePaths(context.Background(), o, n, 0, false, testConn, testTransfer, testRequest)
		return nil
	}

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "/echo-new.txt", 562, 4, base.UnixNano())
	ev.OldPath = "/echo-old.txt"
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied", v)
	}
	// (в) повторное эхо после завершённой мутации.
	p.notifyRenamePaths(context.Background(), oldLocal, newLocal, 0, false, testConn, testTransfer, testRequest)

	if n := backend.renames; n != 0 {
		t.Fatalf("renames = %d, ожидается 0: эхо переноса ушло в backend вторично", n)
	}
	if ops := j.Ops(); len(ops) != 0 {
		t.Fatalf("журнал = %+v, ожидается пустой (задание выгрузки не поставлено)", ops)
	}
	if got, ok := idx.Path(562); !ok || got != "/echo-new.txt" {
		t.Errorf("idx.Path(562) = (%q, %v), ожидается /echo-new.txt", got, ok)
	}
	if _, err := os.Stat(oldLocal); !os.IsNotExist(err) {
		t.Errorf("старый путь жив: %v", err)
	}
	if b, err := os.ReadFile(newLocal); err != nil || len(b) != 4 {
		t.Errorf("контент не перенесён: %q err=%v", b, err)
	}
	// change cfapi-self-rename-ack: ожидание снижено 3 → 0 (СОЗНАТЕЛЬНОЕ
	// изменение контракта) — ACK само-переименования больше не отправляется,
	// все три эхо-уведомления завершаются гейтом без AnswerRename.
	if n := istore.renameAckCount(); n != 0 {
		t.Fatalf("ack'ов = %d, ожидается 0 (эхо переноса завершается без ACK_RENAME, change cfapi-self-rename-ack)", n)
	}
}

// TestEventsSelfRenameEchoWithoutAck — change cfapi-self-rename-ack (спека
// «Само-переименование без подтверждения фильтру», задача 2.1): эхо переноса
// применителя (пара записана markSelfRename до мутации, гейт
// selfRenameSuppressed) — backend не вызывается, ACK_RENAME не отправляется
// (счётчик ack'ов = 0), журнал пуст; Debug-лог ветки сохраняется. До этого
// изменения эхо завершалось заведомо невалидным CfExecute(ACK_RENAME) —
// 0x80070057 (E_INVALIDARG) с Warn на каждый перенос.
func TestEventsSelfRenameEchoWithoutAck(t *testing.T) {
	p, _, backend, istore, fstore, _, j := newEchoEvents(t, nil)
	base := baseTime()
	oldLocal := seedPlaceholder(t, p, fstore, "/self-old.txt", 571, 4, base, true, false)
	newLocal := localJoin(p.root, "/self-new.txt")
	// Пара записана применителем ДО мутации (как applyFileRenamed перед
	// os.Rename); сам перенос исполняем — эхо имитирует уведомление фильтра
	// о РЕАЛЬНОМ переносе известного плейсхолдера.
	p.markSelfRename("/self-old.txt", "/self-new.txt")
	if err := os.Rename(oldLocal, newLocal); err != nil {
		t.Fatalf("os.Rename: %v", err)
	}
	buf := captureProviderLog(t)

	p.notifyRenamePaths(context.Background(), oldLocal, newLocal, 0, false, testConn, testTransfer, testRequest)

	if n := backend.renames; n != 0 {
		t.Fatalf("renames = %d, ожидается 0: эхо переноса ушло в backend вторично", n)
	}
	if n := istore.renameAckCount(); n != 0 {
		t.Fatalf("ack'ов = %d, ожидается 0: ACK_RENAME на эхо переноса не отправляется", n)
	}
	if ops := j.Ops(); len(ops) != 0 {
		t.Fatalf("журнал = %+v, ожидается пустой (задание выгрузки не поставлено)", ops)
	}
	// Ветка гейта отработала именно она (Debug-лог сохранён), defer ушёл по
	// пути «без ACK»: нет строки статуса ACK_RENAME и нет Warn об отказе.
	for _, want := range []string{"self event suppressed (applier rename)", "ACK_RENAME skipped (self rename)"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("в логе нет %q", want)
		}
	}
	for _, gone := range []string{"ack rename", "ACK_RENAME status"} {
		if strings.Contains(buf.String(), gone) {
			t.Errorf("в логе лишняя строка %q", gone)
		}
	}
}

// TestEventsDirMovedEchoWithoutAck — change cfapi-self-rename-ack (задача
// 2.4): эхо серверного переноса каталога — DIR_MOVED применителя
// (applyDirMoved → markSelfRename до os.Rename) + уведомление фильтра
// notifyRenamePaths(..., isDir=true): перенос применяется, backend не
// вызывается, ACK_RENAME не отправляется, Warn об отказе ACK_RENAME в логе
// нет (раньше каждый DIR_MOVED рожал заведомо невалидный CfExecute —
// 0x80070057 E_INVALIDARG).
func TestEventsDirMovedEchoWithoutAck(t *testing.T) {
	p, e, backend, istore, fstore, idx, _ := newEchoEvents(t, nil)
	base := baseTime()
	oldLocal := seedDir(t, p, fstore, "/old-dir", 470)
	seedPlaceholder(t, p, fstore, "/old-dir/kid.txt", 471, 4, base, true, false)
	hook := &logCapture{}
	logger.AddHook(hook)

	ev := evDir(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_MOVED, "/new-dir", 470, base.UnixNano())
	ev.OldPath = "/old-dir"
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied", v)
	}
	// Эхо уведомления фильтра о переносе каталога (isDir=true) — пара
	// (old-dir, new-dir) записана применителем до os.Rename.
	newLocal := localJoin(p.root, "/new-dir")
	p.notifyRenamePaths(context.Background(), oldLocal, newLocal, 0, true, testConn, testTransfer, testRequest)

	// Перенос применён: старого каталога нет, ребёнок на новом пути, индекс
	// перенесён.
	if _, err := os.Stat(oldLocal); !os.IsNotExist(err) {
		t.Errorf("старый каталог жив: %v", err)
	}
	if b, err := os.ReadFile(localJoin(p.root, "/new-dir/kid.txt")); err != nil || len(b) != 4 {
		t.Errorf("ребёнок не перенесён: %q err=%v", b, err)
	}
	if ino, ok := idx.LookupPath("/new-dir"); !ok || ino != 470 {
		t.Errorf("индекс N = (%d, %v), ожидается (470, true)", ino, ok)
	}
	// Эхо прошло гейт без backend и без ACK_RENAME; в логе нет Warn об
	// отказе ACK_RENAME (0x80070057).
	if n := backend.renames; n != 0 {
		t.Fatalf("renames = %d, ожидается 0: эхо переноса ушло в backend вторично", n)
	}
	if n := istore.renameAckCount(); n != 0 {
		t.Fatalf("ack'ов = %d, ожидается 0: ACK_RENAME на эхо переноса каталога не отправляется", n)
	}
	if n := hook.count("ack rename"); n != 0 {
		t.Errorf("Warn об отказе ack rename: %d, ожидается 0", n)
	}
}

// TestEventsUserRenameAfterApplierRenamePropagated — задача 1.6 (регрессия
// «окно по пути глотает mv пользователя»): применитель перенёс O→N;
// перенос пользователя N→M в пределах окна супрессии — пара иная, это НЕ
// эхо: backend.renames == 1, индекс на пути M.
func TestEventsUserRenameAfterApplierRenamePropagated(t *testing.T) {
	p, e, backend, istore, fstore, idx, j := newEchoEvents(t, nil)
	base := baseTime()
	seedPlaceholder(t, p, fstore, "/u-old.txt", 563, 4, base, true, false)
	// Запись backend уже на новом пути: событие отражает перенос,
	// выполненный сервером (producer'ом).
	backend.mu.Lock()
	backend.files["/u-new.txt"] = []byte("vvvv")
	backend.inodes["/u-new.txt"] = 563
	backend.mu.Unlock()

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "/u-new.txt", 563, 4, base.UnixNano())
	ev.OldPath = "/u-old.txt"
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied", v)
	}

	// mv пользователя N→M в пределах окна супрессии: пара (N, M) не
	// совпадает с записанной (O, N) — обрабатывается как обычно.
	newLocal := localJoin(p.root, "/u-new.txt")
	userLocal := localJoin(p.root, "/u-mine.txt")
	p.notifyRenamePaths(context.Background(), newLocal, userLocal, 0, false, testConn, testTransfer, testRequest)

	if n := backend.renames; n != 1 {
		t.Fatalf("renames = %d, ожидается 1: mv пользователя не дошёл до backend", n)
	}
	if ops := j.Ops(); len(ops) != 0 {
		t.Fatalf("журнал = %+v, ожидается пустой (mv исполнен)", ops)
	}
	if got, ok := idx.Path(563); !ok || got != "/u-mine.txt" {
		t.Errorf("idx.Path(563) = (%q, %v), ожидается /u-mine.txt", got, ok)
	}
	if got := backend.content("/u-mine.txt"); len(got) != 4 {
		t.Errorf("backend-запись по M: %q, ожидается 4 байта", got)
	}
	if ack := istore.lastRenameAck(); ack.status != cfapi.StatusSuccess {
		t.Errorf("ack status = 0x%x, ожидается StatusSuccess", ack.status)
	}
}

// TestEventsSuppressionRearmedAfterMutation — задача 2.2: инъекция часов —
// markSelfEvent в t0, мутация завершается на 9-й секунде окна
// (rearmSelfEvents); на 15-й секунде путь всё ещё подавлен (окно
// перевставлено от ЗАВЕРШЕНИЯ мутации, [9c; 19c]), после 19-й — снято.
func TestEventsSuppressionRearmedAfterMutation(t *testing.T) {
	p, e, _, _, fstore, _, _ := newEchoEvents(t, nil)
	base := baseTime()
	seedPlaceholder(t, p, fstore, "/rearm.txt", 565, 3, base, true, false)
	clock := newFakeClock(base)
	p.clock = clock

	// Мутация завершается на 9-й секунде окна (инъекция внутри remover).
	p.remover = echoRemover{inner: osRemover{}, after: func() {
		clock.advance(9 * time.Second)
	}}

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, "/rearm.txt", 565, 0, 0)
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied", v)
	}
	clock.advance(6 * time.Second) // t=9c+6c=15c
	if ok, _ := p.selfEventSuppressed("/rearm.txt"); !ok {
		t.Error("на 15-й секунде окна супрессии нет — перевставка после мутации не сработала")
	}
	clock.advance(5 * time.Second) // t=20c: перевставленное окно [9c;19c] истекло
	if ok, _ := p.selfEventSuppressed("/rearm.txt"); ok {
		t.Error("на 20-й секунде подавление ещё стоит, ожидается истечение в 19c")
	}
}

// ---------------------------------------------------------------------------
// Identity-first в разрушающих и перемещающих событиях (задача 4.3).
// ---------------------------------------------------------------------------

// TestEventsIdentityMismatchSkips — задача 4.3: таблица четырёх типов при
// чужом ненулевом inode (мутаций нет, счётчик конфликтов +1 на каждый) и
// при нулевом inode (применение по пути, как прежде).

// renMismatchEv — FILE_RENAMED с inode события, отличным от inode записи
// по старому пути (событие относилось к другой записи).
func renMismatchEv(t *testing.T, base time.Time, ino uint64) *pb.WatchEvent {
	t.Helper()
	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "/id-n.txt", ino, 3, base.UnixNano())
	ev.OldPath = "/id-o.txt"
	return ev
}

// mvMismatchEv — DIR_MOVED с inode события, совпадающим с inode записи по
// старому пути, но отличным от inode записи нового (сценарий «Другой
// каталог по пути», второй случай).
func mvMismatchEv(t *testing.T, base time.Time, ino uint64) *pb.WatchEvent {
	t.Helper()
	ev := evDir(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_MOVED, "/id-mn", ino, base.UnixNano())
	ev.OldPath = "/id-md"
	return ev
}

func TestEventsIdentityMismatchSkips(t *testing.T) {
	p, e, _, _, fstore, idx, _ := newEchoEvents(t, nil)
	base := baseTime()

	// Стенд «чужой inode»: записи с identity, отличной от inode события.
	fDelLocal := seedPlaceholder(t, p, fstore, "/id-f.txt", 610, 3, base, true, false)
	fDir := seedDir(t, p, fstore, "/id-d", 612)
	seedPlaceholder(t, p, fstore, "/id-o.txt", 614, 3, base, true, false)
	// Цель FILE_RENAMED занята чужой записью (identity не совпадает ни с
	// inode индекса 615, ни с inode события): ветка FILE_CREATED (mismatch
	// по старому) завершится конфликтом без мутаций. Ранее здесь стояла
	// правленная запись — fix-cfapi-events-v02-semantics (решение № 5)
	// правленную цель заменил бы с конфликтной копией; сценарий «Сверка
	// идентичности» (конфликты +4, записи не тронуты) сохраняется на
	// foreign-цели.
	seedPlaceholder(t, p, fstore, "/id-n.txt", 615, 2, base, true, false)
	fstore.mu.Lock()
	// STANDARD-ответ с ЧУЖОЙ identity (в хвосте — 999, не 615): класс foreign.
	fstore.standard[localJoin(p.root, "/id-n.txt")] = fakeStdInfoWithIdentity(999)
	fstore.mu.Unlock()
	seedDir(t, p, fstore, "/id-md", 617)
	seedPlaceholder(t, p, fstore, "/id-md/kid.txt", 619, 2, base, true, false)
	seedDir(t, p, fstore, "/id-mn", 618)

	fDelBefore, err := os.Stat(fDelLocal)
	if err != nil {
		t.Fatalf("stat /id-f.txt: %v", err)
	}
	renOldContent, err := os.ReadFile(localJoin(p.root, "/id-o.txt"))
	if err != nil {
		t.Fatalf("read /id-o.txt: %v", err)
	}
	renNewContent, err := os.ReadFile(localJoin(p.root, "/id-n.txt"))
	if err != nil {
		t.Fatalf("read /id-n.txt: %v", err)
	}

	mismatch := []struct {
		name string
		ev   *pb.WatchEvent
	}{
		{"file-deleted", evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, "/id-f.txt", 611, 0, 0)},
		{"dir-deleted", evDir(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_DELETED, "/id-d", 613, 0)},
		{"file-renamed", renMismatchEv(t, base, 616)},
		{"dir-moved", mvMismatchEv(t, base, 617)},
	}
	for _, row := range mismatch {
		before := e.counter(cntConflict)
		if v := applyOne(e, row.ev); v == verdictApplied {
			t.Errorf("%s: verdict = %v, применён вопреки чужому inode", row.name, v)
		}
		if delta := e.counter(cntConflict) - before; delta != 1 {
			t.Errorf("%s: счётчик конфликтов +%d, ожидается +1", row.name, delta)
		}
	}
	// Ни одна локальная запись не удалена и не перенесена.
	if fi, err := os.Stat(fDelLocal); err != nil || fi.Size() != fDelBefore.Size() {
		t.Errorf("файл /id-f.txt затронут: stat=%v err=%v", fi, err)
	}
	if _, ok := idx.Path(610); !ok {
		t.Error("запись /id-f.txt снята")
	}
	if _, err := os.Stat(fDir); err != nil {
		t.Errorf("каталог /id-d затронут: %v", err)
	}
	if _, ok := idx.Path(612); !ok {
		t.Error("запись /id-d снята")
	}
	if b, err := os.ReadFile(localJoin(p.root, "/id-o.txt")); err != nil || string(b) != string(renOldContent) {
		t.Errorf("источник /id-o.txt затронут: %q err=%v", b, err)
	}
	if b, err := os.ReadFile(localJoin(p.root, "/id-n.txt")); err != nil || string(b) != string(renNewContent) {
		t.Errorf("правленная цель /id-n.txt затронута: %q err=%v", b, err)
	}
	if got, ok := idx.LookupPath("/id-o.txt"); !ok || got != 614 {
		t.Errorf("индекс O = (%d, %v), ожидается (614, true)", got, ok)
	}
	if got, ok := idx.LookupPath("/id-n.txt"); !ok || got != 615 {
		t.Errorf("индекс N = (%d, %v), ожидается (615, true)", got, ok)
	}
	if _, err := os.Stat(localJoin(p.root, "/id-md/kid.txt")); err != nil {
		t.Errorf("ребёнок старого поддерева затронут: %v", err)
	}
	if _, err := os.Stat(fDir); err != nil {
		t.Errorf("каталог старого поддерева удалён: %v", err)
	}
	if got, ok := idx.LookupPath("/id-mn"); !ok || got != 618 {
		t.Errorf("индекс N поддерева = (%d, %v), ожидается (618, true)", got, ok)
	}
	if e.counter(cntConflict) != 4 {
		t.Errorf("суммарный счётчик конфликтов = %d, ожидается 4", e.counter(cntConflict))
	}

	// Нулевой inode события — прежнее поведение по пути (4 применения).
	if v := applyOne(e, evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, "/id-f.txt", 0, 0, 0)); v != verdictApplied {
		t.Errorf("file-deleted inode=0: verdict = %v, ожидается applied", v)
	}
	if _, err := os.Stat(fDelLocal); !os.IsNotExist(err) {
		t.Errorf("файл по пути не удалён при нулевом inode: %v", err)
	}
	if v := applyOne(e, evDir(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_DELETED, "/id-d", 0, 0)); v != verdictApplied {
		t.Errorf("dir-deleted inode=0: verdict = %v, ожидается applied", v)
	}
	if _, err := os.Stat(fDir); !os.IsNotExist(err) {
		t.Errorf("каталог по пути не удалён при нулевом inode: %v", err)
	}
	seedPlaceholder(t, p, fstore, "/zi-o.txt", 621, 2, base, true, false)
	ziRen := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "/zi-n.txt", 0, 2, base.UnixNano())
	ziRen.OldPath = "/zi-o.txt"
	if v := applyOne(e, ziRen); v != verdictApplied {
		t.Errorf("file-renamed inode=0: verdict = %v, ожидается applied", v)
	}
	if got, ok := idx.LookupPath("/zi-n.txt"); !ok || got != 621 {
		t.Errorf("индекс после переноса inode=0 = (%d, %v), ожидается (621, true)", got, ok)
	}
	seedDir(t, p, fstore, "/zi-md", 622)
	ziMv := evDir(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_MOVED, "/zi-mn", 0, base.UnixNano())
	ziMv.OldPath = "/zi-md"
	if v := applyOne(e, ziMv); v != verdictApplied {
		t.Errorf("dir-moved inode=0: verdict = %v, ожидается applied", v)
	}
	if got, ok := idx.LookupPath("/zi-mn"); !ok || got != 622 {
		t.Errorf("индекс поддерева после переноса inode=0 = (%d, %v), ожидается (622, true)", got, ok)
	}
	if delta := e.counter(cntConflict) - 4; delta != 0 {
		t.Errorf("нулевые inode добавили конфликтов: +%d, ожидается 0", delta)
	}
}

// ---------------------------------------------------------------------------
// Перенос с занятым именем и in-sync (fix-cfapi-events-echo-identity,
// задачи 5.2, 5.4).
// ---------------------------------------------------------------------------

// TestEventsFileRenamedOverCleanGhost — задача 5.2 (спека «Новое имя занято
// чистым плейсхолдером»): цель — чистый own-плейсхолдер (inode 700,
// in-sync, не pinned, без журнала) — удаляется (файл → индекс), источник
// перенесён: индекс — inode источника на новом пути, записи 700 нет.
func TestEventsFileRenamedOverCleanGhost(t *testing.T) {
	p, e, _, _, fstore, idx, _ := newEchoEvents(t, nil)
	base := baseTime()
	srcLocal := seedPlaceholder(t, p, fstore, "/g-src.txt", 701, 6, base, true, false)
	ghostLocal := seedPlaceholder(t, p, fstore, "/g-dst.txt", 700, 2, base, true, false)
	// Модель фильтра синхронно с удалением: снятая с диска запись больше не
	// отдаёт STANDARD-ответ (см. modelRemovingRemover).
	p.remover = modelRemovingRemover{inner: osRemover{}, store: fstore}

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "/g-dst.txt", 701, 6, base.UnixNano())
	ev.OldPath = "/g-src.txt"
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied (чистая цель удаляется)", v)
	}
	if _, err := os.Stat(srcLocal); !os.IsNotExist(err) {
		t.Errorf("источник остался на старом пути: %v", err)
	}
	if _, err := os.Stat(ghostLocal); err != nil {
		t.Fatalf("запись источника не на пути цели: %v", err)
	}
	if b, err := os.ReadFile(ghostLocal); err != nil || len(b) != 6 {
		t.Errorf("контент источника не перенесён: %q err=%v", b, err)
	}
	if _, ok := idx.Path(700); ok {
		t.Error("запись цели-призрака (700) осталась")
	}
	if got, ok := idx.LookupPath("/g-dst.txt"); !ok || got != 701 {
		t.Errorf("индекс N = (%d, %v), ожидается (701, true)", got, ok)
	}
	if _, ok := idx.LookupPath("/g-src.txt"); ok {
		t.Error("индекс O остался")
	}
	assertSuppressed(t, p, "/g-dst.txt") // markSelfEvent на цель до её удаления
}

// TestEventsFileRenamedKeepsInSync — задача 5.4 (спека «In-sync сохраняется
// после переноса»): подмена хранилища возвращает «не in-sync» после
// renameFn — SetInSync вызван ровно один раз по новому пути.
func TestEventsFileRenamedKeepsInSync(t *testing.T) {
	p, e, _, istore, fstore, _, _ := newEchoEvents(t, nil)
	base := baseTime()
	seedPlaceholder(t, p, fstore, "/k-src.txt", 720, 4, base, true, false)
	newLocal := localJoin(p.root, "/k-dst.txt")

	// После renameFn запись по новому пути — own вне in-sync (модель сброса
	// in-sync платформой при переносе процессом провайдера, живая находка
	// 11.1).
	inner := e.renameFn
	e.renameFn = func(o, n string) error {
		if err := inner(o, n); err != nil {
			return err
		}
		info := fakeStdInfoWithIdentity(720)
		info.InSyncState = cfapi.InSyncStateNotInSync
		fstore.mu.Lock()
		fstore.local[n] = true
		fstore.standard[n] = info
		fstore.mu.Unlock()
		return nil
	}

	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "/k-dst.txt", 720, 4, base.UnixNano())
	ev.OldPath = "/k-src.txt"
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied", v)
	}
	if n := len(istore.setSyncs); n != 1 || istore.setSyncs[0] != newLocal {
		t.Errorf("SetInSync = %v, ожидается ровно один вызов по %s", istore.setSyncs, newLocal)
	}
}

// TestEventsRenameInSyncStuck — тест 14 (change cfapi-ingest-read-deadline,
// спека «SetInSync не возвращается после rename»): rename при блокирующем
// SetInSync — ошибка за бюджет по существующему пути ошибки re-assert
// (вердикт applied не меняется, E3), запись реестра (newLocal, finalize)
// существует; поздний возврат снимает запись.
func TestEventsRenameInSyncStuck(t *testing.T) {
	p, e, _, istore, fstore, _, _ := newEchoEvents(t, nil)
	p.ingestFinalizeBudget = 80 * time.Millisecond
	base := baseTime()
	seedPlaceholder(t, p, fstore, "/s-src.txt", 730, 4, base, true, false)
	newLocal := localJoin(p.root, "/s-dst.txt")
	// После renameFn запись по новому пути — own вне in-sync (модель сброса
	// in-sync платформой при переносе — живая находка 11.1).
	inner := e.renameFn
	e.renameFn = func(o, n string) error {
		if err := inner(o, n); err != nil {
			return err
		}
		info := fakeStdInfoWithIdentity(730)
		info.InSyncState = cfapi.InSyncStateNotInSync
		fstore.mu.Lock()
		fstore.local[n] = true
		fstore.standard[n] = info
		fstore.mu.Unlock()
		return nil
	}
	gate := make(chan struct{})
	istore.mu.Lock()
	istore.setSyncGate = gate
	istore.mu.Unlock()
	ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "/s-dst.txt", 730, 4, base.UnixNano())
	ev.OldPath = "/s-src.txt"
	started := time.Now()
	if v := applyOne(e, ev); v != verdictApplied {
		t.Fatalf("verdict = %v, ожидается applied (ошибка re-assert не меняет вердикт)", v)
	}
	if elapsed := time.Since(started); elapsed < p.ingestFinalizeBudget {
		t.Errorf("re-assert вернулся раньше бюджета: %s < %s", elapsed.Truncate(time.Millisecond), p.ingestFinalizeBudget)
	}
	if n := logCount(istore.log, "insync-entered:"+newLocal); n != 1 {
		t.Errorf("входов в SetInSync = %d, ожидается 1", n)
	}
	newKey := strings.ToLower("/s-dst.txt")
	if !p.ingestStuckGate(newKey) {
		t.Fatal("запись реестра (newLocal, finalize) не создана")
	}
	if live := p.ingestStuckLive(newKey); len(live) != 1 || live[0].phase != ingestPhaseFinalize {
		t.Fatalf("запись реестра = %+v, ожидается ровно одна с фазой finalize", live)
	}
	// Поздний возврат: release → запись снята (путь допускает задачи).
	close(gate)
	waitFor(t, func() bool { return !p.ingestStuckGate(newKey) })
}
