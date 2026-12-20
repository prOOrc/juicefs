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

// Тесты цикла reconciler'а (change fix-cfapi-write-meta-create, группа 3):
// периодический скан, коалесцирование, минимальный интервал, гейт полного
// обхода, повтор по недоказанным записям с потолком, остановка, read-only,
// эксклюзивность RunLocalScan, строка итога, восстановление плейсхолдера
// точечной сверкой. cldapi.dll не вызывается (инвариант «Движок проверяется
// без CfAPI»).
//
// mutate_test_job_number: 25
package cfprovider

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
)

// newRescanTestProvider — провайдер цикла reconciler'а: подменные lister
// (пустой корень hub) и store, короткие интервалы (тикер и анти-шторм —
// тест переопределяет), счётчик сканов через localRescanCnt.
func newRescanTestProvider(t *testing.T) (*Provider, *fakeBackend) {
	t.Helper()
	root := t.TempDir()
	backend := &fakeBackend{dirs: map[string][]BackendEntry{"/": {}}}
	store := newFakeStore()
	p, _ := newTestProvider(t, root, backend, store)
	p.localRescanInterval = 30 * time.Millisecond
	p.localRescanMinInterval = 10 * time.Millisecond
	return p, backend
}

// startReconcileLoop — цикл с каналом остановки провайдера (как в проде:
// startIngestPool ставит p.stop до запуска горутин).
func startReconcileLoop(t *testing.T, p *Provider) (context.CancelFunc, chan struct{}) {
	t.Helper()
	p.stopMu.Lock()
	p.stop = make(chan struct{})
	p.stopMu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.runReconcileLoop(ctx, p.stopChan())
	}()
	return cancel, done
}

// stopProvider — остановка пула провайдера (закрытие p.stop, как Stop).
func stopProvider(t *testing.T, p *Provider) {
	t.Helper()
	p.stopMu.Lock()
	if p.stop != nil {
		close(p.stop)
		p.stop = nil
	}
	p.stopMu.Unlock()
}

// TestReconcileLoopPeriodicRescan — спека «Периодический скан»: без запросов
// цикл выполняет сканы с причиной periodic (≥ 2 за 200 мс при интервале
// 30 мс).
func TestReconcileLoopPeriodicRescan(t *testing.T) {
	p, _ := newRescanTestProvider(t)
	hook := &logCapture{}
	logger.AddHook(hook)

	cancel, done := startReconcileLoop(t, p)
	defer cancel()
	deadline := time.Now().Add(2 * time.Second)
	for p.localRescanCnt.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if p.localRescanCnt.Load() < 2 {
		t.Fatalf("сканов за 2 c = %d, ожидается ≥ 2", p.localRescanCnt.Load())
	}
	stopProvider(t, p)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("цикл не завершился после закрытия stop")
	}
	if n := hook.count("reason=periodic"); n < 2 {
		t.Errorf("строк с reason=periodic = %d, ожидается ≥ 2", n)
	}
}

// TestReconcileLoopCoalescesRescanRequests — спека «Коалесцирование
// запросов»: десять запросов подряд дают ровно один скан (флаг pending
// единственный; сигнал — канал ёмкости 1).
func TestReconcileLoopCoalescesRescanRequests(t *testing.T) {
	p, _ := newRescanTestProvider(t)
	p.localRescanInterval = 10 * time.Second // без периодических сканов в окне теста
	p.localRescanMinInterval = 10 * time.Millisecond

	cancel, done := startReconcileLoop(t, p)
	defer cancel()
	for i := 0; i < 10; i++ {
		p.requestLocalRescan("burst")
	}
	waitFor(t, func() bool { return p.localRescanCnt.Load() >= 1 })
	// Окно ожидания меньше тикера: новые сканы могли прийти только от
	// неудалённых запросов.
	time.Sleep(100 * time.Millisecond)
	if n := p.localRescanCnt.Load(); n != 1 {
		t.Fatalf("сканов после пачки из 10 запросов = %d, ожидается 1", n)
	}
	stopProvider(t, p)
	<-done
}

// TestReconcileLoopMinInterval — спека «Минимальный интервал»: запрос раньше
// localRescanMinInterval после окончания предыдущего скана — второй скан
// начинается не ранее истечения интервала.
func TestReconcileLoopMinInterval(t *testing.T) {
	p, _ := newRescanTestProvider(t)
	p.localRescanInterval = 10 * time.Second
	p.localRescanMinInterval = 200 * time.Millisecond

	cancel, done := startReconcileLoop(t, p)
	defer cancel()
	start := time.Now()
	p.requestLocalRescan("first")
	waitFor(t, func() bool { return p.localRescanCnt.Load() >= 1 })
	firstAt := time.Now()
	p.requestLocalRescan("second")
	waitFor(t, func() bool { return p.localRescanCnt.Load() >= 2 })
	secondAt := time.Now()
	if gap := secondAt.Sub(firstAt); gap < 190*time.Millisecond {
		t.Fatalf("второй скан начался через %s после окончания первого, ожидается ≥ 200 мс (замер от старта %s)", gap.Truncate(time.Millisecond), time.Since(start).Truncate(time.Millisecond))
	}
	stopProvider(t, p)
	<-done
}

// TestReconcileLoopSkipsWhileWalkRunning — спека «Полный обход идёт»: скан
// при идущем обходе пропущен без ошибки (счётчик не растёт); после сброса
// слота новый запрос исполняется.
func TestReconcileLoopSkipsWhileWalkRunning(t *testing.T) {
	p, _ := newRescanTestProvider(t)
	p.localRescanInterval = 10 * time.Second
	p.localRescanMinInterval = 5 * time.Millisecond

	cancel, done := startReconcileLoop(t, p)
	defer cancel()
	p.mu.Lock()
	p.walkRunning = true
	p.mu.Unlock()
	p.requestLocalRescan("during-walk")
	time.Sleep(60 * time.Millisecond)
	if n := p.localRescanCnt.Load(); n != 0 {
		t.Fatalf("скан исполнялся при идущем обходе: %d", n)
	}
	p.mu.Lock()
	p.walkRunning = false
	p.mu.Unlock()
	p.requestLocalRescan("after-walk")
	waitFor(t, func() bool { return p.localRescanCnt.Load() >= 1 })
	stopProvider(t, p)
	<-done
}

// TestReconcileLoopRetriesUnproven — спека «Недоказанные записи»: проход с
// unproven > 0 повторяется с причиной unproven-retry; после трёх подряд
// таких проходов четвёртый по этой причине не запрашивается (потолок
// localRescanUnprovenMax) — до ближайшего периодического скана.
func TestReconcileLoopRetriesUnproven(t *testing.T) {
	p, _ := newRescanTestProvider(t)
	p.localRescanInterval = 10 * time.Second // без периодических: считаем повторы
	p.localRescanMinInterval = 5 * time.Millisecond
	store := p.store.(*fakeStore)
	seedPlainFile(t, p, store, "/unproven.bin", 5, baseTime())
	// Листинг hub всегда отказывает: решение Unproven каждый проход.
	p.backend = &fakeBackend{dirs: map[string][]BackendEntry{}, failNum: 1 << 30}

	prev := logger.Level
	logger.SetLevel(logrus.InfoLevel)
	defer logger.SetLevel(prev)
	hook := &logCapture{}
	logger.AddHook(hook)

	cancel, done := startReconcileLoop(t, p)
	defer cancel()
	p.requestLocalRescan("manual")
	// Три прохода: manual → unproven-retry → unproven-retry (третий не
	// запрашивает четвёртый).
	waitFor(t, func() bool { return p.localRescanCnt.Load() >= 3 })
	time.Sleep(60 * time.Millisecond)
	if n := p.localRescanCnt.Load(); n != 3 {
		t.Fatalf("сканов = %d, ожидается 3 (потолок unproven-retry)", n)
	}
	if n := hook.count("reason=manual"); n != 1 {
		t.Errorf("строк reason=manual = %d, ожидается 1", n)
	}
	if n := hook.count("reason=unproven-retry"); n != 2 {
		t.Errorf("строк reason=unproven-retry = %d, ожидается 2", n)
	}
	// Ревью M7: причина отказа листинга — Warn с текстом ошибки, один
	// на каталог за проход (не только счётчик unproven).
	if n := hook.count("hub listing failed"); n == 0 {
		t.Error("Warn с причиной отказа листинга hub не записан")
	}
	stopProvider(t, p)
	<-done
}

// TestReconcileLoopStopsWithProvider — спека «Остановка во время скана» и
// сценарий «Остановка во время паузы» (компенсирующий rescan): закрытие
// stop завершает цикл за 1 с.
func TestReconcileLoopStopsWithProvider(t *testing.T) {
	p, _ := newRescanTestProvider(t)
	cancel, done := startReconcileLoop(t, p)
	defer cancel()
	p.requestLocalRescan("warmup")
	waitFor(t, func() bool { return p.localRescanCnt.Load() >= 1 })
	stopProvider(t, p)
	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatal("цикл не завершился за 1 c после закрытия stop")
	}
}

// TestReconcileLoopReadOnlyQueuesNothing — спека «Режим без записи»
// (компенсирующий rescan): ни задач в очереди выгрузки, ни операций журнала.
func TestReconcileLoopReadOnlyQueuesNothing(t *testing.T) {
	p, _ := newRescanTestProvider(t)
	p.readOnly = true
	store := p.store.(*fakeStore)
	j := withJournal(t, p)
	seedPlainFile(t, p, store, "/ro.bin", 5, baseTime())
	db := newIngestDebouncer(time.Millisecond, wallClock{})
	p.ingestDb = db

	cancel, done := startReconcileLoop(t, p)
	defer cancel()
	p.requestLocalRescan("ro-check")
	time.Sleep(80 * time.Millisecond)
	if n := len(db.reqs); n != 0 {
		t.Errorf("очередь выгрузки получила %d задач, ожидается 0", n)
	}
	if n := j.Len(); n != 0 {
		t.Errorf("журнал получил %d операций, ожидается 0: %+v", n, j.Ops())
	}
	stopProvider(t, p)
	<-done
}

// TestRunLocalScanExclusive — спека «Параллельный вызов»: второй
// RunLocalScan во время первого завершается без ошибки, не выполняет обход
// и не выводит строку итога (ровно одна строка `local scan:`).
func TestRunLocalScanExclusive(t *testing.T) {
	p, _ := newRescanTestProvider(t)
	p.localRescanInterval = 10 * time.Second
	store := p.store.(*fakeStore)
	seedPlainFile(t, p, store, "/one.bin", 3, baseTime())

	release := make(chan struct{})
	entered := make(chan struct{})
	p.local = hookLocalLister{inner: p.local, hook: func(localDir string) {
		if localDir == p.root {
			close(entered)
			<-release // первый скан удержан в перечислении корня
		}
	}}

	prev := logger.Level
	logger.SetLevel(logrus.InfoLevel)
	defer logger.SetLevel(prev)
	hook := &logCapture{}
	logger.AddHook(hook)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- p.RunLocalScan(ctx)
	}()
	<-entered
	// Второй вызов: эксклюзивность — nil без обхода и без строки итога.
	if err := p.RunLocalScan(ctx); err != nil {
		t.Fatalf("второй RunLocalScan = %v, ожидается nil", err)
	}
	if n := hook.count("local scan: reason="); n != 0 {
		t.Fatalf("второй вызов вывел строку итога (%d), ожидается 0", n)
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatalf("первый RunLocalScan = %v", err)
	}
	// Ровно одна строка итога за один проход.
	waitFor(t, func() bool { return hook.count("local scan: reason=startup") >= 1 })
	if n := hook.count("local scan: reason=startup"); n != 1 {
		t.Errorf("строк итога = %d, ожидается 1", n)
	}
}

// TestLocalScanSummaryLine — спека «Строка итога локального скана», сценарий
// «Формат строки»: два каталога, шесть записей (1 выгружен как новый, 2
// оставлены с именами в hub, 1 удержан журналом, 2 известных in-sync) —
// ровно одна строка с ключами в порядке формата.
func TestLocalScanSummaryLine(t *testing.T) {
	root := t.TempDir()
	base := baseTime()
	backend := &fakeBackend{dirs: map[string][]BackendEntry{
		"/": {
			{Name: "kept-a.bin", Inode: 41, Size: 3, MtimeSec: int64(base.Unix())},
			{Name: "kept-b.bin", Inode: 42, Size: 4, MtimeSec: int64(base.Unix())},
		},
	}}
	store := newFakeStore()
	p, _ := newTestProvider(t, root, backend, store)
	j := withJournal(t, p)
	db := newIngestDebouncer(time.Millisecond, wallClock{})
	p.ingestDb = db

	// Корень: plain вне hub (выгрузка), два с именем в hub (оставлены),
	// один удержан журналом, known-каталог /d (спуск).
	seedPlainFile(t, p, store, "/new.txt", 5, base)
	seedPlainFile(t, p, store, "/kept-a.bin", 3, base)
	seedPlainFile(t, p, store, "/kept-b.bin", 4, base)
	seedPlainFile(t, p, store, "/held.bin", 6, base)
	if err := j.Add(JournalOp{Type: OpUpload, Path: "/held.bin"}); err != nil {
		t.Fatalf("journal add: %v", err)
	}
	seedDir(t, p, store, "/d", 101)
	seedPlaceholder(t, p, store, "/d/insync.bin", 102, 2, base, true, false)

	prev := logger.Level
	logger.SetLevel(logrus.InfoLevel)
	defer logger.SetLevel(prev)
	hook := &logCapture{}
	logger.AddHook(hook)

	if err := p.RunLocalScan(context.Background()); err != nil {
		t.Fatalf("RunLocalScan: %v", err)
	}
	want := "local scan: reason=startup dirs=2 entries=6 queued-upload=1 queued-delete=0 adopted=0 created-dirs=0 plain-kept=2 journal-held=1 unproven=0"
	if n := hook.count(want); n != 1 {
		for _, m := range hook.snapshotOf(want) {
			t.Logf("строка: %s", m)
		}
		t.Fatalf("строк итога формата %q = %d, ожидается 1", want, n)
	}
	if n := hook.count("local scan: reason="); n != 1 {
		t.Errorf("строк `local scan:` = %d, ожидается 1 (ровно одна за проход)", n)
	}
}

// TestReconcileLoopDirReconcileRestoresPlaceholder — спека «Плейсхолдер
// восстановлен без рестарта» и «hub недоступен» (change fix-cfapi-write-
// meta-create, группа 5.4): точечная сверка каталога по листингу hub
// создаёт плейсхолдер выгруженной записи и вносит пару (inode, путь) в
// индекс; ошибка листинга — Warn [dir_reconcile], цикл продолжает работу.
func TestReconcileLoopDirReconcileRestoresPlaceholder(t *testing.T) {
	p, backend, _, fstore, idx, _, _ := newReconcileProvider(t)
	hub := newScanHub(backend)
	p.backend = hub
	p.localRescanInterval = 10 * time.Second
	p.localRescanMinInterval = 5 * time.Millisecond

	// Выгруженная запись в hub (сценарий после отказа пересоздания).
	local := filepath.Join(p.root, "restore.txt")
	backend.mu.Lock()
	backend.files["/restore.txt"] = []byte("uploaded content")
	backend.inodes["/restore.txt"] = 321
	backend.mu.Unlock()

	prev := logger.Level
	logger.SetLevel(logrus.InfoLevel)
	defer logger.SetLevel(prev)
	hook := &logCapture{}
	logger.AddHook(hook)

	cancel, done := startReconcileLoop(t, p)
	defer cancel()
	p.requestDirReconcile("/", "recreate-failed")
	waitFor(t, func() bool {
		_, isPh, _ := fstore.StateOf(local)
		return isPh
	})
	if got, ok := idx.Path(321); !ok || got != "/restore.txt" {
		t.Errorf("idx.Path(321) = (%q, %v), ожидается /restore.txt", got, ok)
	}
	// Строка [dir_reconcile] пишется ПОСЛЕ populateDirectory (плейсхолдер
	// создаётся до лога): ждать строку, а не проверять счётчик сразу
	// (под -race падало 1/5 — финальное интеграционное ревью NIT).
	waitFor(t, func() bool { return hook.count("[dir_reconcile]") >= 1 })
	if n := hub.listCallsOf("/"); n > 1 {
		t.Errorf("листинг / вызван %d раз, ожидается ≤ 1 (коалесцирование запросов)", n)
	}

	// hub недоступен: Warn [dir_reconcile], цикл продолжает работу (отказ
	// листинга выставлен ДО запроса — цикл успевает исполнить его успешно).
	hub.setListErr(errFake("fake: hub unavailable"))
	p.requestDirReconcile("/", "list-fails")
	waitFor(t, func() bool { return hook.count("dir reconcile /: list:") >= 1 })
	hub.setListErr(nil)
	stopProvider(t, p)
	<-done
}

// snapshotOf — строки хука, содержащие подстроку (диагностика падений).
func (h *logCapture) snapshotOf(substr string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, m := range h.messages {
		if strings.Contains(m, substr) {
			out = append(out, m)
		}
	}
	return out
}

// TestRunLocalScanStopsBetweenDirs — ревью M3 (буквальный сценарий
// «Остановка во время скана»): закрытие канала остановки провайдера ПОСРЕДИ
// скана (при живом ctx) прерывает проход между каталогами — следующий
// каталог не перечисляется.
func TestRunLocalScanStopsBetweenDirs(t *testing.T) {
	p, _ := newRescanTestProvider(t)
	p.localRescanInterval = 10 * time.Second
	store := p.store.(*fakeStore)
	seedDir(t, p, store, "/d", 101) // следующий каталог после корня
	seedPlaceholder(t, p, store, "/d/x.bin", 102, 2, baseTime(), true, false)

	entered := make(chan struct{})
	release := make(chan struct{})
	visited := map[string]bool{}
	p.local = hookLocalLister{inner: p.local, hook: func(localDir string) {
		visited[localDir] = true
		if localDir == p.root {
			close(entered)
			<-release // скан удержан в перечислении корня
		}
	}}

	// Канал остановки провайдера создаётся до старта скана (в проде его
	// создаёт Start — stopChan снимается сканом на входе).
	p.stopMu.Lock()
	p.stop = make(chan struct{})
	p.stopMu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	scanDone := make(chan error, 1)
	go func() {
		scanDone <- p.RunLocalScan(ctx)
	}()
	<-entered
	// Остановка провайдера в паузе скана (ctx жив).
	p.stopMu.Lock()
	close(p.stop)
	p.stopMu.Unlock()
	close(release)
	if err := <-scanDone; err != nil {
		t.Fatalf("RunLocalScan = %v, ожидается nil (остановка — не ошибка)", err)
	}
	if !visited[p.root] {
		t.Error("корень не перечислен (фикстура сломана)")
	}
	// Следующий каталог не посещён: проход прерван между каталогами.
	if visited[filepath.Join(p.root, "d")] {
		t.Error("скан продолжился после закрытия stop-канала")
	}
}

// TestDirReconcileRetriesTransientListError — ревью M4: точечная сверка при
// транзиентном отказе листинга возвращается в очередь с паузой (не one-shot
// в памяти): восстановление плейсхолдера подтверждённой выгрузки доводится
// после восстановления hub; постоянный отказ — потолок повторов и Warn.
func TestDirReconcileRetriesTransientListError(t *testing.T) {
	p, backend, _, fstore, _, _, _ := newReconcileProvider(t)
	hub := newScanHub(backend)
	p.backend = hub
	p.localRescanInterval = 10 * time.Second
	p.localRescanMinInterval = 5 * time.Millisecond
	// Пауза повтора заметно шире шага waitFor: после первой попытки каталог
	// гарантированно ещё в очереди (потолок не исчерпан).
	p.dirReconcileRetryDelay = 30 * time.Millisecond

	local := filepath.Join(p.root, "restore.txt")
	backend.mu.Lock()
	backend.files["/restore.txt"] = []byte("uploaded content")
	backend.inodes["/restore.txt"] = 321
	backend.mu.Unlock()

	prev := logger.Level
	logger.SetLevel(logrus.InfoLevel)
	defer logger.SetLevel(prev)
	hook := &logCapture{}
	logger.AddHook(hook)

	cancel, done := startReconcileLoop(t, p)
	defer cancel()

	// Фаза 1: транзиентный отказ — каталог в очереди повторов, Warn с
	// ошибкой листинга; попытки идут.
	hub.setListErr(errFake("fake: hub unavailable"))
	p.requestDirReconcile("/", "recreate-failed")
	waitFor(t, func() bool { return hook.count("dir reconcile /: list:") >= 1 })
	if _, ok := p.pendingDirReconciles()["/"]; !ok {
		t.Error("каталог не возвращён в очередь после транзиентного отказа")
	}
	waitFor(t, func() bool { return hook.count("dir reconcile /: list:") >= 2 })

	// Фаза 2: hub восстановлен — плейсхолдер доведён, retries очищены.
	hub.setListErr(nil)
	waitFor(t, func() bool {
		_, isPh, _ := fstore.StateOf(local)
		return isPh
	})
	// Счётчик инкрементится сразу после populateDirectory — ждём его же
	// (успех сверки и есть условие).
	waitFor(t, func() bool { return p.dirReconcileCnt.Load() >= 1 })
	waitFor(t, func() bool { return len(p.pendingDirReconciles()) == 0 })
	if got, ok := p.idx.Path(321); !ok || got != "/restore.txt" {
		t.Errorf("idx.Path(321) = (%q, %v), ожидается /restore.txt", got, ok)
	}
	stopProvider(t, p)
	<-done
}

// TestDirReconcileRetriesCeiling — ревью M4: постоянный транзиентный отказ —
// после потолка dirReconcileRetriesMax каталог дропается с Warn (очередь не
// крутится вхолостую), цикл продолжает работу.
func TestDirReconcileRetriesCeiling(t *testing.T) {
	p, backend, _, _, _, _, _ := newReconcileProvider(t)
	hub := newScanHub(backend)
	p.backend = hub
	p.localRescanInterval = 10 * time.Second
	p.localRescanMinInterval = 5 * time.Millisecond
	p.dirReconcileRetryDelay = time.Millisecond

	prev := logger.Level
	logger.SetLevel(logrus.InfoLevel)
	defer logger.SetLevel(prev)
	hook := &logCapture{}
	logger.AddHook(hook)

	cancel, done := startReconcileLoop(t, p)
	defer cancel()
	hub.setListErr(errFake("fake: hub unavailable"))
	p.requestDirReconcile("/", "recreate-failed")
	waitFor(t, func() bool { return hook.count("retries exhausted") >= 1 })
	waitFor(t, func() bool { return len(p.pendingDirReconciles()) == 0 })
	time.Sleep(30 * time.Millisecond) // новых попыток нет
	// Ровно max+1 попытки (ревью финал 3b: потолок закреплён — мутант
	// «потолок 4» даёт 5 попыток и падает).
	if n := hook.count("dir reconcile /: list:"); n != dirReconcileRetriesMax+1 {
		t.Errorf("попыток листинга = %d, ожидается ровно %d+1", n, dirReconcileRetriesMax)
	}
	stopProvider(t, p)
	<-done
}

// TestWalkStartsAfterScanYields — ревью M5: обход, запрошенный под живым
// сканом, не выполняет BFS параллельно (список backend пуст, пока скан
// удержан) и стартует после того, как скан уступил между каталогами.
func TestWalkStartsAfterScanYields(t *testing.T) {
	root := t.TempDir()
	backend := &fakeBackend{dirs: map[string][]BackendEntry{"/": {}}}
	store := newFakeStore()
	p, _ := newTestProvider(t, root, backend, store)
	// Каталог /d — known (скан спустился бы в него без уступки).
	seedDir(t, p, store, "/d", 101)
	seedPlaceholder(t, p, store, "/d/y.bin", 102, 2, baseTime(), true, false)

	entered := make(chan struct{})
	release := make(chan struct{})
	visited := map[string]bool{}
	// Хук срабатывает и от обхода (populateDirectory перечисляет локально) —
	// удержание в корне ровно один раз.
	var holdOnce sync.Once
	p.local = hookLocalLister{inner: p.local, hook: func(localDir string) {
		visited[localDir] = true
		if localDir == p.root {
			holdOnce.Do(func() {
				close(entered)
				<-release // скан удержан в корне
			})
		}
	}}

	scanDone := make(chan error, 1)
	go func() {
		scanDone <- p.RunLocalScan(context.Background())
	}()
	<-entered
	// Обход под живым сканом: BFS не начат (бэкенд не листился).
	walkDone := make(chan error, 1)
	go func() {
		walkDone <- p.RunWalk(context.Background())
	}()
	time.Sleep(80 * time.Millisecond)
	if n := backend.listCalls(); n != 0 {
		t.Fatalf("обход листил hub под живым сканом: %d вызовов", n)
	}
	// Уступка: скан отпущен — после корня видит walkPending и завершается,
	// обход стартует и доводится.
	close(release)
	if err := <-scanDone; err != nil {
		t.Fatalf("RunLocalScan = %v", err)
	}
	if err := <-walkDone; err != nil {
		t.Fatalf("RunWalk = %v", err)
	}
	// visited читается ТОЛЬКО после завершения обхода: его воркеры пишут
	// туда же (populateDirectory перечисляет локально) — ревью финал M2.
	if visited[filepath.Join(p.root, "d")] {
		t.Error("скан не уступил запрошенному обходу")
	}
	if n := backend.listCalls(); n == 0 {
		t.Error("обход не начался после уступки скана")
	}
}

// TestWalkPendingClearedOnFailedStart — ревью финал M1: walkPending не
// залипает после отказа beginWalk. Отказ по отмене ctx и по бюджету
// (walkScanWaitBudget injectable) снимает сигнал уступки: следующий скан
// перечисляет каталоги целиком, последующий RunWalk проходит.
func TestWalkPendingClearedOnFailedStart(t *testing.T) {
	newCase := func(t *testing.T) (*Provider, *fakeBackend) {
		t.Helper()
		root := t.TempDir()
		backend := &fakeBackend{dirs: map[string][]BackendEntry{"/": {}}}
		store := newFakeStore()
		p, _ := newTestProvider(t, root, backend, store)
		seedDir(t, p, store, "/d", 101)
		seedPlaceholder(t, p, store, "/d/y.bin", 102, 2, baseTime(), true, false)
		return p, backend
	}

	t.Run("cancelled while waiting", func(t *testing.T) {
		p, backend := newCase(t)
		entered := make(chan struct{})
		release := make(chan struct{})
		var holdOnce sync.Once
		p.local = hookLocalLister{inner: p.local, hook: func(localDir string) {
			if localDir == p.root {
				holdOnce.Do(func() {
					close(entered)
					<-release
				})
			}
		}}

		ctx, cancel := context.WithCancel(context.Background())
		scanDone := make(chan error, 1)
		go func() {
			scanDone <- p.RunLocalScan(ctx)
		}()
		<-entered
		walkDone := make(chan error, 1)
		go func() {
			walkDone <- p.RunWalk(ctx)
		}()
		waitFor(t, func() bool { return p.walkPendingFlag() })
		// Отмена ctx во время ожидания уступки: beginWalk выходит без
		// слота и ОБЯЗАН снять walkPending (ревью финал M1).
		cancel()
		if err := <-walkDone; !errors.Is(err, ErrWalkRunning) {
			t.Fatalf("RunWalk = %v, ожидается ErrWalkRunning", err)
		}
		if p.walkPendingFlag() {
			t.Fatal("walkPending залип после отказа beginWalk по отмене")
		}
		close(release)
		if err := <-scanDone; err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("RunLocalScan = %v, ожидается nil или context.Canceled", err)
		}
		// Следующий скан перечисляет каталоги (нет уступки на первой
		// итерации); последующий RunWalk проходит.
		if err := p.RunLocalScan(context.Background()); err != nil {
			t.Fatalf("RunLocalScan после отказа = %v", err)
		}
		if err := p.RunWalk(context.Background()); err != nil {
			t.Fatalf("RunWalk после отказа = %v", err)
		}
		if n := backend.listCalls(); n == 0 {
			t.Error("RunWalk после отказа не листил hub")
		}
	})

	t.Run("budget expired", func(t *testing.T) {
		p, backend := newCase(t)
		p.walkScanWaitBudget = 30 * time.Millisecond
		entered := make(chan struct{})
		release := make(chan struct{})
		var holdOnce sync.Once
		p.local = hookLocalLister{inner: p.local, hook: func(localDir string) {
			if localDir == p.root {
				holdOnce.Do(func() {
					close(entered)
					<-release // скан держится дольше бюджета
				})
			}
		}}

		scanDone := make(chan error, 1)
		go func() {
			scanDone <- p.RunLocalScan(context.Background())
		}()
		<-entered
		walkDone := make(chan error, 1)
		go func() {
			walkDone <- p.RunWalk(context.Background())
		}()
		waitFor(t, func() bool { return p.walkPendingFlag() })
		// Бюджет истёк при живом скане: отказ beginWalk, флаг снят.
		time.Sleep(2 * p.walkScanWaitBudget)
		if err := <-walkDone; !errors.Is(err, ErrWalkRunning) {
			t.Fatalf("RunWalk = %v, ожидается ErrWalkRunning", err)
		}
		if p.walkPendingFlag() {
			t.Fatal("walkPending залип после отказа beginWalk по бюджету")
		}
		close(release)
		if err := <-scanDone; err != nil {
			t.Fatalf("RunLocalScan = %v", err)
		}
		if err := p.RunLocalScan(context.Background()); err != nil {
			t.Fatalf("RunLocalScan после отказа = %v", err)
		}
		if err := p.RunWalk(context.Background()); err != nil {
			t.Fatalf("RunWalk после отказа = %v", err)
		}
		if n := backend.listCalls(); n == 0 {
			t.Error("RunWalk после отказа не листил hub")
		}
	})
}

// TestDirReconcileSkipsWhileWalkRunning — ревью финал 3c: точечная сверка
// не исполняется под живым обходом (слот локальной активности занят),
// запрос снимается без листинга; после освобождения слота исполняется.
func TestDirReconcileSkipsWhileWalkRunning(t *testing.T) {
	p, backend, _, _, _, _, _ := newReconcileProvider(t)
	hub := newScanHub(backend)
	p.backend = hub
	lister := hub // List-счётчик — hub, не fakeIngestBackend
	p.localRescanInterval = 10 * time.Second
	p.localRescanMinInterval = 5 * time.Millisecond

	prev := logger.Level
	logger.SetLevel(logrus.DebugLevel)
	defer logger.SetLevel(prev)
	hook := &logCapture{}
	logger.AddHook(hook)

	cancel, done := startReconcileLoop(t, p)
	defer cancel()

	p.mu.Lock()
	p.walkRunning = true
	p.mu.Unlock()
	p.requestDirReconcile("/", "during-walk")
	waitFor(t, func() bool { return hook.count("dir reconcile /: skipped, walk or local scan is running") >= 1 })
	if n := lister.listCalls(); n != 0 {
		t.Fatalf("точечная сверка листила hub под живым обходом: %d вызовов", n)
	}
	if _, ok := p.pendingDirReconciles()["/"]; ok {
		t.Error("запрос остался в очереди (слот освобождён — исполнять некому)")
	}

	p.mu.Lock()
	p.walkRunning = false
	p.mu.Unlock()
	p.requestDirReconcile("/", "after-walk")
	waitFor(t, func() bool { return p.dirReconcileCnt.Load() >= 1 })
	if n := lister.listCalls(); n == 0 {
		t.Error("точечная сверка не исполнилась после освобождения слота")
	}
	stopProvider(t, p)
	<-done
}

// TestDirReconcileRetryCounterResetsOnSuccess — ревью финал 3c: успех
// сверки сбрасывает счётчик ретраев каталога — следующая серия транзиентных
// отказов снова получает полный бюджет dirReconcileRetriesMax попыток.
func TestDirReconcileRetryCounterResetsOnSuccess(t *testing.T) {
	p, backend, _, fstore, _, _, _ := newReconcileProvider(t)
	hub := newScanHub(backend)
	p.backend = hub
	p.localRescanInterval = 10 * time.Second
	p.localRescanMinInterval = 5 * time.Millisecond
	p.dirReconcileRetryDelay = 2 * time.Millisecond

	// Выгруженная запись в hub: успех сверки создаёт плейсхолдер и чистит
	// счётчик ретраев (rescan.go clearDirReconcileRetries).
	backend.mu.Lock()
	backend.files["/reset.txt"] = []byte("content")
	backend.inodes["/reset.txt"] = 77
	backend.mu.Unlock()

	prev := logger.Level
	logger.SetLevel(logrus.InfoLevel)
	defer logger.SetLevel(prev)
	hook := &logCapture{}
	logger.AddHook(hook)

	cancel, done := startReconcileLoop(t, p)
	defer cancel()

	// Серия 1: один отказ, затем успех — счётчик сброшен.
	hub.setListErr(errFake("fake: hub unavailable"))
	p.requestDirReconcile("/", "reset-check")
	waitFor(t, func() bool { return hook.count("dir reconcile /: list:") >= 1 })
	hub.setListErr(nil)
	waitFor(t, func() bool { return p.dirReconcileCnt.Load() >= 1 })
	before := hook.count("dir reconcile /: list:")

	// Серия 2: перманентный транзиентный отказ — полный бюджет попыток
	// (max+1), а не max-1 (счётчик не был бы сброшен успехом).
	hub.setListErr(errFake("fake: hub unavailable"))
	p.requestDirReconcile("/", "reset-check-2")
	waitFor(t, func() bool { return hook.count("retries exhausted") >= 1 })
	after := hook.count("dir reconcile /: list:") - before
	if after != dirReconcileRetriesMax+1 {
		t.Errorf("попыток в серии 2 = %d, ожидается ровно %d+1 (счётчик сброшен успехом)", after, dirReconcileRetriesMax)
	}
	stopProvider(t, p)
	<-done
	_ = fstore
}

// TestLocalScanQueuedUploadsOriginScan — таблица классов локального скана
// (финальное интеграционное ревью, тесты стыков): каждый класс, который
// RunLocalScan ставит в очередь выгрузки — suspect (нетрекнутая правка
// известного in-sync плейсхолдера), out-of-sync (плейсхолдер не in-sync),
// identityPlain (plain-файл вне индекса с именем вне hub) — несёт
// origin == originScan (origin задаёт вызывающий, replay 2/2 ревью 1
// MINOR 4: гвард регресса версии действует только на scan-очереди).
func TestLocalScanQueuedUploadsOriginScan(t *testing.T) {
	base := baseTime()
	cases := []struct {
		name     string
		wantPath string
		setup    func(t *testing.T, p *Provider, fstore *fakeStore)
	}{
		{
			name:     "suspect: untracked local edit",
			wantPath: "/suspect.bin",
			setup: func(t *testing.T, p *Provider, fstore *fakeStore) {
				local := seedPlaceholder(t, p, fstore, "/suspect.bin", 201, 3, base, true, false)
				fstore.mu.Lock()
				fstore.standard[local].ModifiedDataSize = 10 // in-sync с грязными байтами
				fstore.mu.Unlock()
			},
		},
		{
			name:     "out-of-sync: placeholder not in sync",
			wantPath: "/outsync.bin",
			setup: func(t *testing.T, p *Provider, fstore *fakeStore) {
				seedPlaceholder(t, p, fstore, "/outsync.bin", 202, 4, base, false, false)
			},
		},
		{
			name:     "identityPlain: plain file, name outside hub",
			wantPath: "/plain.bin",
			setup: func(t *testing.T, p *Provider, fstore *fakeStore) {
				// hub пуст (newRescanTestProvider) — имя вне hub: задача.
				seedPlainFile(t, p, fstore, "/plain.bin", 5, base)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := newRescanTestProvider(t)
			p.localRescanInterval = 10 * time.Second // без периодических сканов в окне теста
			fstore := p.store.(*fakeStore)
			j := withJournal(t, p)
			db := newIngestDebouncer(time.Millisecond, wallClock{})
			p.ingestDb = db
			tc.setup(t, p, fstore)

			if err := p.RunLocalScan(context.Background()); err != nil {
				t.Fatalf("RunLocalScan: %v", err)
			}
			task := recvTask(t, db.reqs)
			if task.fsPath != tc.wantPath {
				t.Errorf("fsPath = %q, ожидается %q", task.fsPath, tc.wantPath)
			}
			if task.origin != originScan {
				t.Errorf("origin = %v, ожидается originScan", task.origin)
			}
			// Поставлена в очередь коалисера, а не в журнал.
			if n := j.Len(); n != 0 {
				t.Errorf("журнал получил %d операций, ожидается 0 (задача в очереди)", n)
			}
		})
	}
}

// pendingDirReconciles — снимок очереди точечных сверок (диагностика/тесты).
func (p *Provider) pendingDirReconciles() map[string]string {
	p.rescanMu.Lock()
	defer p.rescanMu.Unlock()
	out := make(map[string]string, len(p.rescanDirs))
	for dir, reason := range p.rescanDirs {
		out[dir] = reason
	}
	return out
}
