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

// Тесты watcher'а (design.md U6): разбор NextEntryOffset-цепочки
// FILE_NOTIFY_INFORMATION на синтетическом буфере (действия к выгрузке vs
// отфильтрованные, битые хвосты) и сквозной прогон на РЕАЛЬНОМ
// ReadDirectoryChangesW в t.TempDir (создание/запись/переименование файла →
// события → классификация → коалисер; kernel32, без cldapi.dll — инвариант
// «Движок проверяется без CfAPI»).
package cfprovider

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/sirupsen/logrus"
	"golang.org/x/sys/windows"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// align4 — выравнивание размера записи FILE_NOTIFY_INFORMATION на 4 байта
// (NextEntryOffset в реальном фильтре выровнен).
func align4(n int) uint32 { return uint32((n + 3) &^ 3) }

// appendNotifyEntry добавляет запись FILE_NOTIFY_INFORMATION в буфер: запись
// выровнена на 4 (нулевой паддинг), nextOffset — NextEntryOffset записи
// (0 — конец цепочки), name — UTF-16 без терминатора (FileNameLength — в
// байтах, как у реального фильтра).
func appendNotifyEntry(buf []byte, action uint32, name string, nextOffset uint32) []byte {
	name16, err := windows.UTF16FromString(name)
	if err != nil {
		panic(err)
	}
	name16 = name16[:len(name16)-1] // FileNameLength — без терминатора
	size := align4(fileNotifyInfoHeaderSize + len(name16)*2)
	entry := make([]byte, size)
	*(*fileNotifyInformation)(unsafe.Pointer(&entry[0])) = fileNotifyInformation{
		NextEntryOffset: nextOffset,
		Action:          action,
		FileNameLength:  uint32(len(name16) * 2),
	}
	copy(entry[fileNotifyInfoHeaderSize:], (*(*[1 << 20]byte)(unsafe.Pointer(&name16[0])))[:len(name16)*2])
	return append(buf, entry...)
}

// TestParseNotifyEventsChain — цепочка из пяти записей: фильтр действий
// пропускает ADDED/MODIFIED/RENAMED_NEW_NAME, отсекает REMOVED и
// RENAMED_OLD_NAME; прошивка NextEntryOffset между записями, ноль — конец.
func TestParseNotifyEventsChain(t *testing.T) {
	var buf []byte
	buf = appendNotifyEntry(buf, windows.FILE_ACTION_ADDED, "new.txt", 0)
	buf = appendNotifyEntry(buf, windows.FILE_ACTION_REMOVED, "deleted.txt", 0)
	buf = appendNotifyEntry(buf, windows.FILE_ACTION_MODIFIED, "changed.txt", 0)
	buf = appendNotifyEntry(buf, windows.FILE_ACTION_RENAMED_OLD_NAME, "old.txt", 0)
	buf = appendNotifyEntry(buf, windows.FILE_ACTION_RENAMED_NEW_NAME, "renamed.txt", 0)
	// Прошить NextEntryOffset: каждая запись указывает на следующую
	// (выровненный собственный размер), последняя — 0 (уже 0).
	off := 0
	for i := 0; i < 4; i++ {
		info := (*fileNotifyInformation)(unsafe.Pointer(&buf[off]))
		info.NextEntryOffset = align4(fileNotifyInfoHeaderSize + int(info.FileNameLength))
		off += int(info.NextEntryOffset)
	}

	names := parseNotifyEvents(buf)
	if len(names) != 3 || names[0] != "new.txt" || names[1] != "changed.txt" || names[2] != "renamed.txt" {
		t.Fatalf("разобрано %v, ожидается [new.txt changed.txt renamed.txt] (REMOVED и RENAMED_OLD_NAME отфильтрованы)", names)
	}
}

// TestParseNotifyEventsBadTail — битые хвосты: обрезанная запись (имя за
// границей буфера) и некорректный NextEntryOffset останавливают разбор без
// зацикливания и без выхода за буфер.
func TestParseNotifyEventsBadTail(t *testing.T) {
	var buf []byte
	buf = appendNotifyEntry(buf, windows.FILE_ACTION_ADDED, "ok.txt", 0)
	(*fileNotifyInformation)(unsafe.Pointer(&buf[0])).NextEntryOffset = align4(fileNotifyInfoHeaderSize + 2*len("ok.txt"))

	// Обрезанная вторая запись: заголовок есть, имени нет (FileNameLength
	// указывает за границу буфера).
	truncated := append(append([]byte{}, buf...), make([]byte, fileNotifyInfoHeaderSize)...)
	*(*fileNotifyInformation)(unsafe.Pointer(&truncated[len(buf)])) = fileNotifyInformation{
		NextEntryOffset: 0,
		Action:          windows.FILE_ACTION_MODIFIED,
		FileNameLength:  8, // имени в буфере нет
	}
	names := parseNotifyEvents(truncated)
	if len(names) != 1 || names[0] != "ok.txt" {
		t.Fatalf("разобрано %v, ожидается [ok.txt] (обрезанный хвост остановил разбор)", names)
	}

	// Некорректный NextEntryOffset (< размера заголовка) — разбор
	// останавливается, зацикливания нет.
	bad := appendNotifyEntry(nil, windows.FILE_ACTION_ADDED, "a.txt", 4)
	names = parseNotifyEvents(bad)
	if len(names) != 1 || names[0] != "a.txt" {
		t.Fatalf("разобрано %v, ожидается [a.txt]", names)
	}
}

// TestWatcherRealDirectory — сквозной прогон на реальном ReadDirectoryChangesW
// в t.TempDir: создание+запись файла → события ADDED/MODIFIED → классификация
// (state=0 → to-upload) → коалисер → ОДНО задание; mkdir — каталог
// игнорируется; изменение файла → MODIFIED; переименование →
// RENAMED_NEW_NAME нового имени (OLD отфильтрован); остановка по cancel ctx
// завершает горутину watcher'а (CancelIoEx разблокирует чтение).
//
// События, случившиеся до первого ReadDirectoryChangesW, теряются (фильтр не
// буферизует их до запуска чтения) — первая запись повторяется в цикле, пока
// watcher не начнёт доставлять (следующие фазы идут при уже работающем
// чтении и детерминированы).
func TestWatcherRealDirectory(t *testing.T) {
	p, _, _, _, _, _ := newIngestTestProvider(t)
	db := newIngestDebouncer(50*time.Millisecond, wallClock{}) // debounce гасит пачку ADDED+MODIFIED
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := make(chan struct{})
	defer close(stop)
	dbDone := make(chan struct{})
	go func() {
		defer close(dbDone)
		db.run(ctx, stop)
	}()
	p.startFileWatcher(ctx, db, cfapi.NewDispatcher(cfapi.DefaultQueueOptions()), stop)

	// Создание + запись (с повтором до старта чтения watcher'а).
	local := filepath.Join(p.root, "watched.txt")
	var got ingestTask
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := os.WriteFile(local, []byte("watch me"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		select {
		case got = <-db.out:
		case <-time.After(50 * time.Millisecond):
		}
		if got.fsPath != "" || time.Now().After(deadline) {
			break
		}
	}
	if got.fsPath != "/watched.txt" || got.local != local || got.key != "/watched.txt" {
		t.Fatalf("задание = %+v, ожидается /watched.txt", got)
	}

	// Каталог: DIR_NAME-событие → классификатор игнорирует каталоги
	// (WatchSubtree сам рекурсивный — в очередь имён каталог не ставится).
	if err := os.Mkdir(filepath.Join(p.root, "subdir"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	// Изменение существующего файла: MODIFIED → задание (тот же путь).
	if err := os.WriteFile(local, []byte("watch me again"), 0o644); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	got = recvTask(t, db.out)
	if got.fsPath != "/watched.txt" {
		t.Fatalf("задание на изменение = %+v, ожидается /watched.txt", got)
	}

	// Переименование: RENAMED_OLD_NAME фильтруется, NEW_NAME ставится в
	// очередь под новым именем.
	renamed := filepath.Join(p.root, "renamed.txt")
	if err := os.Rename(local, renamed); err != nil {
		t.Fatalf("rename: %v", err)
	}
	got = recvTask(t, db.out)
	if got.fsPath != "/renamed.txt" || got.local != renamed {
		t.Fatalf("задание на переименование = %+v, ожидается /renamed.txt", got)
	}

	// Остановка: cancel ctx → CancelIoEx → горутина watcher'а (в p.wg)
	// завершается.
	cancel()
	watcherDone := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(watcherDone)
	}()
	select {
	case <-watcherDone:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher не завершился за 5 c после отмены")
	}
	<-dbDone
}

// --- Фикс-итерация 1 (ревью этапа 6) ---

// TestRouteWatcherDirEventPairs — fix-1.1: пары OLD→NEW по СМЕЖНОСТИ
// (OLD сохраняется, следующий NEW с тем же родителем — пара): пара даёт
// DirectoryRenamed (не Created); одиночный NEW (старт watcher'а посреди
// переименования) — DirectoryCreated; файловый NEW снимает голову очереди
// (file-OLD пару не собирает) — следующее dir-переименование парится честно.
func TestRouteWatcherDirEventPairs(t *testing.T) {
	p, _, _, _, _, _ := newIngestTestProvider(t)
	d := cfapi.NewDispatcher(cfapi.DefaultQueueOptions())

	// Пара: OLD + NEW с тем же родителем → DirectoryRenamed.
	p.noteDirRenameOld(filepath.Join(p.root, "odir"))
	p.routeWatcherDirEvent(d, windows.FILE_ACTION_RENAMED_NEW_NAME, filepath.Join(p.root, "ndir"))
	select {
	case job := <-d.DirectoryRenamed():
		if filepath.Base(job.SourcePath) != "odir" || filepath.Base(job.TargetPath) != "ndir" {
			t.Fatalf("пара = %q -> %q, ожидается odir -> ndir", job.SourcePath, job.TargetPath)
		}
	default:
		t.Fatal("пара OLD+NEW не дала DirectoryRenamed")
	}
	select {
	case job := <-d.DirectoryCreated():
		t.Fatalf("лишний DirectoryCreated: %q (пара маршрутизируется как rename)", job.Path)
	default:
	}

	// Одиночный NEW (OLD не пойман) → DirectoryCreated.
	p.routeWatcherDirEvent(d, windows.FILE_ACTION_RENAMED_NEW_NAME, filepath.Join(p.root, "freshdir"))
	select {
	case job := <-d.DirectoryCreated():
		if filepath.Base(job.Path) != "freshdir" {
			t.Fatalf("Created = %q, ожидается freshdir", job.Path)
		}
	default:
		t.Fatal("неспаренный NEW не маршрутизирован как создание")
	}

	// Файловый NEW снимает голову очереди (цикл watcher'а вызывает
	// dropDirRenameOld для NEW-файлов): file-OLD пару не собирает, и
	// последующая dir-пара не склеивается с чужим OLD.
	p.noteDirRenameOld(filepath.Join(p.root, "fileA")) // file-OLD
	p.dropDirRenameOld()                               // NEW-файл: голова снята
	p.noteDirRenameOld(filepath.Join(p.root, "d1"))
	p.routeWatcherDirEvent(d, windows.FILE_ACTION_RENAMED_NEW_NAME, filepath.Join(p.root, "d2"))
	select {
	case job := <-d.DirectoryRenamed():
		if filepath.Base(job.SourcePath) != "d1" {
			t.Fatalf("после file-NEW пара склеилась с чужим OLD: %q -> %q", job.SourcePath, job.TargetPath)
		}
	default:
		t.Fatal("dir-пара после file-NEW не собралась")
	}

	// Разные родители (несмежное OLD из сброса очереди) — NEW как создание.
	p.noteDirRenameOld(filepath.Join(p.root, "x1", "olddir"))
	p.routeWatcherDirEvent(d, windows.FILE_ACTION_RENAMED_NEW_NAME, filepath.Join(p.root, "x2", "newdir"))
	select {
	case job := <-d.DirectoryCreated():
		if filepath.Base(job.Path) != "newdir" {
			t.Fatalf("Created = %q, ожидается newdir", job.Path)
		}
	default:
		t.Fatal("NEW с чужим родителем не маршрутизирован как создание")
	}
}

// recordingClock — часы супервизора watcher'а со снимком запрошенных
// таймеров (снапшот пауз теста TestWatcherBackoffCapsAtMax); срабатывания —
// у вложенных fakeClock (advance).
type recordingClock struct {
	fc     *fakeClock
	mu     sync.Mutex
	timers []time.Duration
}

func (c *recordingClock) Now() time.Time { return c.fc.Now() }

func (c *recordingClock) NewTimer(d time.Duration) ingestTimer {
	c.mu.Lock()
	c.timers = append(c.timers, d)
	c.mu.Unlock()
	return c.fc.NewTimer(d)
}

func (c *recordingClock) snapshot() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.timers...)
}

// waitWatcherGone — горутины провайдера (watcher в p.wg) завершились:
// подмены глобальных точек (watchOpenRoot/watchGetOverlapped) восстанавливаются
// только после полного выхода, иначе затяжной watcher предыдущей итерации
// (-count=N) потребляет подмену следующей.
func waitWatcherGone(t *testing.T, p *Provider) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Error("горутины watcher'а не завершились за 3 c")
	}
}

// newWatcherSupervisorProvider — провайдер супервизора watcher'а с корнем,
// отсутствующим при старте (отказ открытия первой попытки детерминирован).
func newWatcherSupervisorProvider(t *testing.T) (*Provider, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "late-root")
	idx, err := NewIndex(t.TempDir())
	if err != nil {
		t.Fatalf("NewIndex: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	p := New(root, "watcher-vol", &fakeSyncRootAPI{registered: true}, nil)
	p.idx = idx
	p.store = &fakeStore{local: map[string]bool{}, localReal: map[string]bool{}}
	return p, root
}

// runWatcherDb — коалисер заданий watcher'а (без воркеров: задания читает
// тест через db.out).
func runWatcherDb(ctx context.Context, stop chan struct{}) (*ingestDebouncer, chan struct{}) {
	db := newIngestDebouncer(20*time.Millisecond, wallClock{})
	dbDone := make(chan struct{})
	go func() {
		defer close(dbDone)
		db.run(ctx, stop)
	}()
	return db, dbDone
}

// TestWatcherOverflowRequestsLocalRescan — спека «Переполнение буфера
// watcher'а»: ERROR_NOTIFY_ENUM_DIR — предупреждение с маркером
// [watcher_overflow], запрос локального скана с причиной watcher-overflow,
// цикл продолжается (созданный после переполнения файл доставляется в
// классификатор и даёт задание).
func TestWatcherOverflowRequestsLocalRescan(t *testing.T) {
	p, _, _, _, _, _ := newIngestTestProvider(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := make(chan struct{})
	defer close(stop)
	db, dbDone := runWatcherDb(ctx, stop)

	orig := watchGetOverlapped
	calls := 0
	watchGetOverlapped = func(h windows.Handle, ol *windows.Overlapped, n *uint32, b bool) error {
		calls++
		if calls == 1 {
			return windows.ERROR_NOTIFY_ENUM_DIR
		}
		return orig(h, ol, n, b)
	}
	defer func() { watchGetOverlapped = orig }()

	prev := logger.Level
	logger.SetLevel(logrus.InfoLevel)
	defer logger.SetLevel(prev)
	hook := &logCapture{}
	logger.AddHook(hook)

	p.startFileWatcher(ctx, db, cfapi.NewDispatcher(cfapi.DefaultQueueOptions()), stop)

	// События пачки до переполнения теряются (первое завершение I/O).
	first := filepath.Join(p.root, "lost.txt")
	if err := os.WriteFile(first, []byte("lost batch"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	// Дедлайн шире стандартного waitFor, и событие каталога повторяется:
	// доставку первого завершения I/O watcher'а под нагрузкой (-count=N)
	// неделя ОС может задерживать; перезапись пути гарантирует новые
	// завершения независимо от момента старта чтения.
	overflowSeen := make(chan struct{})
	go func() {
		for hook.count("[watcher_overflow]") == 0 {
			_ = os.WriteFile(first, []byte("lost batch"), 0o644)
			time.Sleep(20 * time.Millisecond)
		}
		close(overflowSeen)
	}()
	select {
	case <-overflowSeen:
	case <-time.After(10 * time.Second):
		t.Fatal("маркер [watcher_overflow] не записан за 10 c")
	}
	if reason, ok := p.pendingRescan(); !ok || reason != "watcher-overflow" {
		t.Fatalf("pendingRescan = (%q, %v), ожидается (watcher-overflow, true)", reason, ok)
	}

	// Цикл продолжился: следующий файл доставляется в классификатор.
	// (Синтетический ENUM_DIR не обязан терять данные завершённой операции —
	// порядок доставки lost/after зависит от недокументированной семантики
	// переиспользования OVERLAPPED; инвариант сценария — доставлен именно
	// after-overflow, порядок гасится.)
	second := filepath.Join(p.root, "after-overflow.txt")
	if err := os.WriteFile(second, []byte("delivered"), 0o644); err != nil {
		t.Fatalf("write second: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	var got ingestTask
	for got.fsPath != "/after-overflow.txt" {
		select {
		case got = <-db.out:
		default:
			if time.Now().After(deadline) {
				t.Fatal("задание /after-overflow.txt не доставлено после переполнения")
			}
			time.Sleep(2 * time.Millisecond)
			continue
		}
		if got.fsPath != "/after-overflow.txt" && got.fsPath != "/lost.txt" {
			t.Fatalf("неожиданное задание = %+v", got)
		}
	}
	if n := hook.count("[watcher_overflow]"); n != 1 {
		t.Errorf("строк [watcher_overflow] = %d, ожидается 1", n)
	}
	// Ревью M8: негативные сценарии маркеров — отказов и восстановления
	// в этом тесте нет (первый запуск без восстановления; потерь нет).
	if n := hook.count("[watcher_recovered]"); n != 0 {
		t.Errorf("строк [watcher_recovered] = %d, ожидается 0 (первый запуск)", n)
	}
	if n := hook.count("[watcher_degraded]"); n != 0 {
		t.Errorf("строк [watcher_degraded] = %d, ожидается 0 (отказов нет)", n)
	}
	cancel()
	<-dbDone
	waitWatcherGone(t, p)
}

// TestWatcherRetriesOpenAndRecovers — спеки «Отказ открытия» и
// «Восстановление»: каталог sync root отсутствует при старте —
// предупреждение [watcher_degraded] и повтор через watcherRetryBase (часы
// fakeClock); после создания каталога — [watcher_recovered], запрос скана
// watcher-recovered, события доставляются.
func TestWatcherRetriesOpenAndRecovers(t *testing.T) {
	p, root := newWatcherSupervisorProvider(t)
	clock := newFakeClock(time.Unix(0, 0))
	p.clock = clock

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := make(chan struct{})
	defer close(stop)
	db, dbDone := runWatcherDb(ctx, stop)

	prev := logger.Level
	logger.SetLevel(logrus.InfoLevel)
	defer logger.SetLevel(prev)
	hook := &logCapture{}
	logger.AddHook(hook)

	p.startFileWatcher(ctx, db, cfapi.NewDispatcher(cfapi.DefaultQueueOptions()), stop)
	waitFor(t, func() bool { return hook.count("[watcher_degraded]") >= 1 })

	// Каталог создан, часы сдвинуты — повтор успешен.
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatalf("mkdir root: %v", err)
	}
	clock.advance(time.Second)
	waitFor(t, func() bool { return hook.count("[watcher_recovered]") >= 1 })
	if reason, ok := p.pendingRescan(); !ok || reason != "watcher-recovered" {
		t.Fatalf("pendingRescan = (%q, %v), ожидается (watcher-recovered, true)", reason, ok)
	}
	local := filepath.Join(root, "back.txt")
	if err := os.WriteFile(local, []byte("back online"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	got := recvTask(t, db.out)
	if got.fsPath != "/back.txt" {
		t.Fatalf("задание после восстановления = %+v, ожидается /back.txt", got)
	}
	if n := hook.count("restart in 1s [watcher_degraded]"); n < 1 {
		t.Errorf("первая пауза перезапуска не равна watcherRetryBase: %d строк", n)
	}
	cancel()
	<-dbDone
	waitWatcherGone(t, p)
}

// TestWatcherStopDuringRetryBackoff — спека «Остановка во время паузы»:
// закрытие stop во время паузы между попытками — новых попыток нет,
// горутина watcher'а завершилась.
func TestWatcherStopDuringRetryBackoff(t *testing.T) {
	p, _ := newWatcherSupervisorProvider(t)

	orig := watchOpenRoot
	var opens atomic.Int64 // воркер инкрементирует из горутины watcher'а (ревью финал M2)
	watchOpenRoot = func(r string) (windows.Handle, error) {
		opens.Add(1)
		return orig(r)
	}
	defer func() { watchOpenRoot = orig }()

	db := newIngestDebouncer(20*time.Millisecond, wallClock{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := make(chan struct{})
	p.startFileWatcher(ctx, db, cfapi.NewDispatcher(cfapi.DefaultQueueOptions()), stop)
	waitFor(t, func() bool { return opens.Load() >= 1 })

	// Остановка в паузе (watcherRetryBase = 1 c): горутина завершается
	// (супервизор ждёт тот же канал остановки, что получил при старте).
	close(stop)
	watcherDone := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(watcherDone)
	}()
	select {
	case <-watcherDone:
	case <-time.After(1 * time.Second):
		t.Fatal("горутина watcher'а не завершилась за 1 c после остановки в паузе")
	}
	if n := opens.Load(); n != 1 {
		t.Errorf("попыток открытия = %d, ожидается 1", n)
	}
}

// TestWatcherBackoffCapsAtMax — спека «Пауза растёт до потолка»: шесть
// отказов подряд — паузы перед повторами 1, 2, 4, 8, 16 и 30 секунд
// (снимок таймеров часов).
func TestWatcherBackoffCapsAtMax(t *testing.T) {
	p, _ := newWatcherSupervisorProvider(t)
	clock := newFakeClock(time.Unix(0, 0))
	rec := &recordingClock{fc: clock}
	p.clock = rec

	orig := watchOpenRoot
	var opens atomic.Int64 // воркер инкрементирует из горутины watcher'а (ревью финал M2)
	watchOpenRoot = func(r string) (windows.Handle, error) {
		opens.Add(1)
		return 0, errFake("fake: root unavailable")
	}
	defer func() { watchOpenRoot = orig }()

	db := newIngestDebouncer(20*time.Millisecond, wallClock{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := make(chan struct{})
	p.startFileWatcher(ctx, db, cfapi.NewDispatcher(cfapi.DefaultQueueOptions()), stop)

	// Шесть отказов: пауза перед каждым повтором удваивается до потолка.
	pauses := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second}
	for i, d := range pauses {
		waitFor(t, func() bool { return opens.Load() >= int64(i+1) })
		clock.advance(d)
	}
	waitFor(t, func() bool { return opens.Load() >= 7 })
	got := rec.snapshot()
	// Седьмая попытка могла успеть запросить следующий таймер (тот же
	// потолок 30 с) — проверяется префикс шести пауз сценария.
	if len(got) < 6 {
		t.Fatalf("таймеров = %d, ожидается ≥ 6: %v", len(got), got)
	}
	for i, d := range pauses {
		if got[i] != d {
			t.Errorf("пауза %d = %s, ожидается %s", i+1, got[i], d)
		}
	}
	// Остановка тем же каналом, что ждёт супервизор (часы fakeClock: паузу
	// никто не двигает — закрытие канала единственный выход из паузы).
	close(stop)
	waitWatcherGone(t, p)
}

// TestWatcherPauseResetsAfterStableEpisode — ревью финал 3c: эпизод
// наблюдения дольше watcherRetryBase сбрасывает паузу к базе (отказ после
// долгой работы — новая серия нарастания, не продолжение серии).
func TestWatcherPauseResetsAfterStableEpisode(t *testing.T) {
	p, _ := newWatcherSupervisorProvider(t)
	// Корень СУЩЕСТВУЕТ: первая попытка «наблюдает» ≥ 1 c (медленный
	// отказ чтения результата), затем отказ открытия мгновенный.
	root := p.root
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("mkdir root: %v", err)
	}
	clock := newFakeClock(time.Unix(0, 0))
	rec := &recordingClock{fc: clock}
	p.clock = rec

	orig := watchOpenRoot
	var opens atomic.Int64
	watchOpenRoot = func(r string) (windows.Handle, error) {
		switch opens.Add(1) {
		case 3: // третья попытка — стабильный эпизод ≥ базы, затем отказ
			time.Sleep(1100 * time.Millisecond)
			return 0, errFake("fake: watch died after a long episode")
		}
		return 0, errFake("fake: root unavailable") // попытки 1, 2, 4+ — быстрые отказы
	}
	defer func() { watchOpenRoot = orig }()

	db := newIngestDebouncer(20*time.Millisecond, wallClock{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := make(chan struct{})
	p.startFileWatcher(ctx, db, cfapi.NewDispatcher(cfapi.DefaultQueueOptions()), stop)

	// Серия: отказы 1 и 2 — паузы 1 и 2 (нарастание). Часы fake: таймер
	// тикает только по advance — ждём регистрации таймера, затем двигаем.
	waitFor(t, func() bool { return len(rec.snapshot()) >= 1 })
	clock.advance(time.Second)
	waitFor(t, func() bool { return opens.Load() >= 2 })
	waitFor(t, func() bool { return len(rec.snapshot()) >= 2 })
	clock.advance(2 * time.Second)
	waitFor(t, func() bool { return opens.Load() >= 3 })
	// Стабильный эпизод ≥ 1 c завершён отказом — пауза СБРОШЕНА к базе
	// (ревью финал 3c; без сброса была бы 4 c).
	waitFor(t, func() bool { return len(rec.snapshot()) >= 3 })
	clock.advance(time.Second)
	waitFor(t, func() bool { return opens.Load() >= 4 })
	got := rec.snapshot()
	if len(got) < 3 {
		t.Fatalf("таймеров = %d, ожидается ≥ 3", len(got))
	}
	if got[0] != time.Second {
		t.Errorf("пауза 1 = %s, ожидается 1s", got[0])
	}
	if got[1] != 2*time.Second {
		t.Errorf("пауза 2 = %s, ожидается 2s (нарастание серии)", got[1])
	}
	if got[2] != time.Second {
		t.Errorf("пауза после стабильного эпизода = %s, ожидается 1s (сброс к базе)", got[2])
	}
	close(stop)
	waitWatcherGone(t, p)
}
