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

// Тесты маркеров прогресса (change add-progress-markers, задачи 5.1/5.2 и
// верификация 4.1): золотые строки контракта с клиентским change
// add-mount-progress-ui (agio-band/agio-drive — литералы дословно те же),
// правило эмиссии репортера (состояние серий), репортер с фейковым тикером
// (каденс, тишина в простое, финальная строка), неотрицательность queued,
// счётчики гидрации/выгрузки на подменных реализациях, полный набор ключей
// финальной walk-строки. cldapi.dll не вызывается — инвариант «Движок
// проверяется без CfAPI».
package cfprovider

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// Золотые строки — дословные форматы контракта «Маркеры движка» design.md
// клиентского change add-mount-progress-ui: `[progress] <kind>: active=<int>
// queued=<int> done=<int> failed=<int> bytes=<int>`, фиксированный порядок
// ключей. Одинаковые литералы в тестах обоих репо защищают от дрейфа.
const (
	goldenHydratePeriodic = "[progress] hydrate: active=3 queued=2 done=40 failed=1 bytes=1048576"
	goldenIngestPeriodic  = "[progress] ingest: active=2 queued=5 done=9 failed=0 bytes=5000"
	goldenHydrateFinal    = "[progress] hydrate: active=0 queued=0 done=42 failed=1 bytes=2097152"
	goldenIngestFinal     = "[progress] ingest: active=0 queued=0 done=9 failed=0 bytes=5000"
)

// progressHook — захват записей логгера cfprovider С уровнями: золотые
// строки и проверка уровня INFO (без verbose).
type progressHook struct {
	mu      sync.Mutex
	entries []*logrus.Entry
}

func (h *progressHook) Fire(e *logrus.Entry) error {
	h.mu.Lock()
	h.entries = append(h.entries, e)
	h.mu.Unlock()
	return nil
}

func (h *progressHook) Levels() []logrus.Level { return logrus.AllLevels }

// progressLines — сообщения-маркеры с данным префиксом.
func (h *progressHook) progressLines(prefix string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, e := range h.entries {
		if strings.HasPrefix(e.Message, prefix) {
			out = append(out, e.Message)
		}
	}
	return out
}

// levels — уровни всех захваченных записей.
func (h *progressHook) levels() []logrus.Level {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]logrus.Level, len(h.entries))
	for i, e := range h.entries {
		out[i] = e.Level
	}
	return out
}

// TestFormatProgressGolden — золотые строки контракта (задача 5.1):
// форматтер даёт дословно те же литералы, что зафиксированы в design.md
// клиентского change add-mount-progress-ui, порядок ключей фиксированный.
func TestFormatProgressGolden(t *testing.T) {
	cases := []struct {
		name string
		kind string
		snap progressSnapshot
		want string
	}{
		{"гидрация периодическая", "hydrate", progressSnapshot{active: 3, queued: 2, done: 40, failed: 1, bytes: 1048576}, goldenHydratePeriodic},
		{"выгрузка периодическая", "ingest", progressSnapshot{active: 2, queued: 5, done: 9, failed: 0, bytes: 5000}, goldenIngestPeriodic},
		{"гидрация финальная", "hydrate", progressSnapshot{active: 0, queued: 0, done: 42, failed: 1, bytes: 2097152}, goldenHydrateFinal},
		{"выгрузка финальная", "ingest", progressSnapshot{active: 0, queued: 0, done: 9, failed: 0, bytes: 5000}, goldenIngestFinal},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := formatProgress(c.kind, c.snap); got != c.want {
				t.Fatalf("formatProgress = %q, ожидается золотая строка %q", got, c.want)
			}
		})
	}
}

// TestProgressEmissionRule — правило эмиссии на вид (design.md D2):
// активность — строка на каждый тик; переход серии в простой — одна финальная
// строка с active=0 queued=0; изменение в простое (задание завершилось между
// тиками) — одна строка; простой без изменений — тишина.
func TestProgressEmissionRule(t *testing.T) {
	snap := func(active, queued, done, failed, bytes int64) progressSnapshot {
		return progressSnapshot{active: active, queued: queued, done: done, failed: failed, bytes: bytes}
	}
	cases := []struct {
		name string
		seq  []progressSnapshot
		want []bool
	}{
		{"простой — тишина", []progressSnapshot{snap(0, 0, 0, 0, 0), snap(0, 0, 0, 0, 0), snap(0, 0, 0, 0, 0)}, []bool{false, false, false}},
		{"активность — строка на каждый тик", []progressSnapshot{snap(2, 1, 0, 0, 0), snap(2, 1, 0, 0, 0)}, []bool{true, true}},
		{"переход в простой — одна финальная", []progressSnapshot{snap(2, 1, 3, 0, 100), snap(0, 0, 3, 0, 100), snap(0, 0, 3, 0, 100)}, []bool{true, true, false}},
		{"задание завершилось между тиками", []progressSnapshot{snap(0, 0, 0, 0, 0), snap(0, 0, 1, 0, 10), snap(0, 0, 1, 0, 10)}, []bool{false, true, false}},
		{"новая серия после финала", []progressSnapshot{snap(2, 0, 5, 0, 100), snap(0, 0, 6, 0, 110), snap(0, 0, 6, 0, 110), snap(3, 0, 6, 0, 110)}, []bool{true, true, false, true}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st := &progressKindState{kind: "hydrate"}
			for i, s := range c.seq {
				line := st.step(s)
				if (line != "") != c.want[i] {
					t.Fatalf("шаг %d (active=%d queued=%d): строка %q, ожидается эмиссия %v", i, s.active, s.queued, line, c.want[i])
				}
				if line != "" && line != formatProgress("hydrate", s) {
					t.Fatalf("шаг %d: строка %q не соответствует снапшоту %v", i, line, s)
				}
			}
		})
	}
	// Финальная строка серии несёт active=0 queued=0 (спека «Периодический
	// маркер гидрации»).
	st := &progressKindState{kind: "hydrate"}
	st.step(snap(2, 1, 1, 0, 5))
	final := st.step(snap(0, 0, 1, 0, 5))
	if !strings.Contains(final, "active=0 queued=0") {
		t.Fatalf("финальная строка без active=0 queued=0: %q", final)
	}
}

// TestProgressReporterFakeTicker — репортер с фейковым тикером (задача 5.2):
// золотые строки в канале лога (задача 5.1), каденс при активности, тишина в
// простое, финальные строки серий, уровень INFO без verbose. Тики подаются
// тестом (канал без буфера — каждый следующий тик гарантирует обработку
// предыдущего), значения счётчиков меняются только между тиками.
func TestProgressReporterFakeTicker(t *testing.T) {
	p, _, _, _, d := newFetchTestProvider(t)
	hook := &progressHook{}
	logger.AddHook(hook)

	// Журнал выгрузки (пустой на старте — простое без активности); операции
	// добавляются перед фазой серии: ожидающие операции — queued выгрузки.
	j, err := NewJournal(t.TempDir())
	if err != nil {
		t.Fatalf("NewJournal: %v", err)
	}
	t.Cleanup(func() { _ = j.Close() })
	p.WithJournal(j)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := make(chan struct{})
	ticks := make(chan time.Time)
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.progressReporter(ctx, stop, ticks)
	}()
	tick := func() { ticks <- time.Now() }

	// 1) Тишина в простое: тики без активности — строк нет (спека: в простое
	// строка не выводится).
	for i := 0; i < 4; i++ {
		tick()
	}
	if n := len(hook.progressLines("[progress]")); n != 0 {
		t.Fatalf("в простое эмиссировано строк: %d, ожидается 0", n)
	}

	// 7 ожидающих операций журнала — queued выгрузки = 7 − active.
	for _, path := range []string{"/j1", "/j2", "/j3", "/j4", "/j5", "/j6", "/j7"} {
		if err := j.Add(JournalOp{Type: OpUpload, Path: path}); err != nil {
			t.Fatalf("journal add %s: %v", path, err)
		}
	}

	// 2) Серия: гидрация active=3 queued=2 (два задания в очереди
	// FETCH_DATA), выгрузка active=2 queued=5 (7 в журнале − 2 active).
	p.progress.hydrateActive.Store(3)
	p.progress.hydrateDone.Store(40)
	p.progress.hydrateFailed.Store(1)
	p.progress.hydrateBytes.Store(1 << 20)
	if err := d.OnFetchData(fetchJob(31, 0, 4096)); err != nil {
		t.Fatalf("OnFetchData: %v", err)
	}
	if err := d.OnFetchData(fetchJob(32, 0, 4096)); err != nil {
		t.Fatalf("OnFetchData: %v", err)
	}
	p.progress.ingestActive.Store(2)
	p.progress.ingestDone.Store(9)
	p.progress.ingestBytes.Store(5000)

	tick()
	waitForWithin(t, 3*time.Second, func() bool {
		return len(hook.progressLines(goldenHydratePeriodic)) >= 1 && len(hook.progressLines(goldenIngestPeriodic)) >= 1
	}, "золотые строки серии не эмиссированы на тик активности")

	// 3) Каденс: значения не менялись, активность продолжается — строка на
	// каждый тик.
	tick()
	waitForWithin(t, 3*time.Second, func() bool {
		return len(hook.progressLines(goldenHydratePeriodic)) >= 2 && len(hook.progressLines(goldenIngestPeriodic)) >= 2
	}, "повторные строки серии не эмиссированы")

	// 4) Конец серий: очередь опустошена, активных заданий нет, журнал
	// исполнен — одна финальная строка на вид с active=0 queued=0.
	if job := <-d.FetchData(); job == nil {
		t.Fatal("очередь FETCH_DATA пуста до её осушения")
	}
	if job := <-d.FetchData(); job == nil {
		t.Fatal("очередь FETCH_DATA пуста до её осушения")
	}
	p.progress.hydrateActive.Store(0)
	p.progress.hydrateDone.Store(42)
	p.progress.hydrateBytes.Store(2 << 20)
	p.progress.ingestActive.Store(0)
	for _, op := range j.Ops() {
		if err := j.Ack(op); err != nil {
			t.Fatalf("journal ack: %v", err)
		}
	}
	tick()
	waitForWithin(t, 3*time.Second, func() bool {
		return len(hook.progressLines(goldenHydrateFinal)) == 1 && len(hook.progressLines(goldenIngestFinal)) == 1
	}, "финальные строки серий не эмиссированы")

	// 5) Тишина после финала: значения не меняются — новых строк нет.
	// (Снимок до/после: тик N+1 гарантированно завершает обработку тика N;
	// значения с финалов не менялись — ни один следующий тик не эмиссирует.)
	before := len(hook.progressLines("[progress]"))
	tick()
	tick()
	if after := len(hook.progressLines("[progress]")); after != before {
		t.Fatalf("после финалов появились новые строки: было %d, стало %d: %v",
			before, after, hook.progressLines("[progress]")[before:])
	}

	// 6) Уровень INFO без verbose: маркеры идут уровнем Info, уровень
	// логгера — дефолтный Info (serve без verbose).
	for _, lvl := range hook.levels() {
		if lvl != logrus.InfoLevel {
			t.Fatalf("маркер эмиссирован уровнем %s, ожидается INFO", lvl)
		}
	}
	if logger.Level < logrus.InfoLevel {
		t.Fatalf("уровень логгера %s — INFO не проходит без verbose", logger.Level)
	}

	// 7) Остановка по отмене ctx (design.md D2).
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("репортер не завершился по отмене ctx")
	}
}

// TestProgressSnapshotQueuedNonNegative — неотрицательность queued (спека
// «Монотонность»): отрицательный результат гонки чтений журнала, окна
// коалисера и счётчика active зажимается в 0.
func TestProgressSnapshotQueuedNonNegative(t *testing.T) {
	p, _, _, _, _ := newFetchTestProvider(t)
	j, err := NewJournal(t.TempDir())
	if err != nil {
		t.Fatalf("NewJournal: %v", err)
	}
	t.Cleanup(func() { _ = j.Close() })
	if err := j.Add(JournalOp{Type: OpUpload, Path: "/one.txt"}); err != nil {
		t.Fatalf("journal add: %v", err)
	}
	p.WithJournal(j)
	p.progress.ingestActive.Store(3) // журнал 1 − active 3 → −2

	s := p.ingestSnapshot()
	if s.queued < 0 {
		t.Fatalf("queued = %d, ожидается неотрицательное (зажатое в 0)", s.queued)
	}
	if s.queued != 0 {
		t.Fatalf("queued = %d, ожидается 0", s.queued)
	}
}

// TestHydrateCounters — счётчики гидрации (задачи 1.2/1.3): успешное задание
// — done и прочитанные байты (сумма порций), любой неуспех — failed, активность
// снята после задания; queued — длины очереди FETCH_DATA и канала переполнения;
// отброшенное при переполнении задание — failed после ответа отменой.
func TestHydrateCounters(t *testing.T) {
	t.Run("успешное задание: done и байты", func(t *testing.T) {
		p, backend, _, idx, _ := newFetchTestProvider(t)
		data := patternBytes(10 << 20)
		backend.files["/file.bin"] = data
		if err := idx.Put(7, "/file.bin"); err != nil {
			t.Fatalf("index put: %v", err)
		}
		handleFetchData(context.Background(), p, fetchJob(7, 0, int64(len(data))))
		if got := p.progress.hydrateDone.Load(); got != 1 {
			t.Errorf("hydrateDone = %d, ожидается 1", got)
		}
		if got := p.progress.hydrateBytes.Load(); got != int64(len(data)) {
			t.Errorf("hydrateBytes = %d, ожидается %d", got, len(data))
		}
		if got := p.progress.hydrateFailed.Load(); got != 0 {
			t.Errorf("hydrateFailed = %d, ожидается 0", got)
		}
		if got := p.progress.hydrateActive.Load(); got != 0 {
			t.Errorf("hydrateActive после задания = %d, ожидается 0", got)
		}
	})
	t.Run("отказ backend — failed", func(t *testing.T) {
		p, backend, _, _, _ := newFetchTestProvider(t)
		backend.openErr = syscall.EIO
		handleFetchData(context.Background(), p, fetchJob(8, 0, 1<<20))
		if got := p.progress.hydrateFailed.Load(); got != 1 {
			t.Errorf("hydrateFailed = %d, ожидается 1", got)
		}
		if got := p.progress.hydrateDone.Load(); got != 0 {
			t.Errorf("hydrateDone = %d, ожидается 0", got)
		}
	})
	t.Run("отменённое задание — failed", func(t *testing.T) {
		p, _, _, _, _ := newFetchTestProvider(t)
		job := fetchJob(9, 0, 1<<20)
		job.Cancel.Store(true)
		handleFetchData(context.Background(), p, job)
		if got := p.progress.hydrateFailed.Load(); got != 1 {
			t.Errorf("hydrateFailed = %d, ожидается 1 (каждое задание учитывается ровно один раз)", got)
		}
	})
	t.Run("queued — очереди FETCH_DATA и переполнения", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		small := cfapi.NewDispatcher(cfapi.QueueOptions{FetchData: 1, FetchDataOverflow: 2})
		p.dispatch = small
		if err := small.OnFetchData(fetchJob(41, 0, 4096)); err != nil {
			t.Fatalf("первое задание не встало в очередь: %v", err)
		}
		_ = small.OnFetchData(fetchJob(42, 0, 4096)) // переполнение → overflow
		_ = small.OnFetchData(fetchJob(43, 0, 4096)) // переполнение → overflow

		if got := p.hydrateSnapshot(small).queued; got != 3 {
			t.Fatalf("queued = %d, ожидается 3 (1 очередь + 2 переполнение)", got)
		}
		// Дренаж переполнения: каждое отброшенное задание — неудачная
		// гидрация; после ответа оно покидает queued.
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.fetchOverflowDrain(ctx, small, stop)
		}()
		waitForWithin(t, 3*time.Second, func() bool {
			return p.progress.hydrateFailed.Load() == 2 && p.hydrateSnapshot(small).queued == 1
		}, "дренаж переполнения не ответил на оба задания")
		close(stop)
		wg.Wait()
		if n := len(store.transferCalls()); n != 2 {
			t.Errorf("ответов переполнения = %d, ожидается 2", n)
		}
	})
}

// TestIngestCounters — счётчики выгрузки (задачи 2.1/2.2): успешная
// финализация — done и байты; skip (уже in-sync) не учитывается; failed —
// существующий p.ingestFailed; queued — журнал + окно коалисера − active.
func TestIngestCounters(t *testing.T) {
	t.Run("успешная выгрузка: done и байты", func(t *testing.T) {
		p, backend, store, _, _, _ := newIngestTestProvider(t)
		local := filepath.Join(p.root, "doc.txt")
		data := []byte("progress-marker")
		if err := os.WriteFile(local, data, 0o644); err != nil {
			t.Fatalf("write local: %v", err)
		}
		backend.mu.Lock()
		backend.files["/doc.txt"] = []byte("old")
		backend.inodes["/doc.txt"] = 42
		backend.mu.Unlock()
		store.setStandard(local, cfapi.InSyncStateNotInSync)

		p.runIngest(context.Background(), ingestTask{fsPath: "/doc.txt", local: local, key: "/doc.txt"})

		if got := p.progress.ingestDone.Load(); got != 1 {
			t.Errorf("ingestDone = %d, ожидается 1 (доведено до in-sync)", got)
		}
		if got := p.progress.ingestBytes.Load(); got != int64(len(data)) {
			t.Errorf("ingestBytes = %d, ожидается %d", got, len(data))
		}
		if got := p.progress.ingestActive.Load(); got != 0 {
			t.Errorf("ingestActive после выгрузки = %d, ожидается 0", got)
		}
	})
	t.Run("уже in-sync — не учитывается", func(t *testing.T) {
		p, _, store, _, _, _ := newIngestTestProvider(t)
		local := filepath.Join(p.root, "synced.txt")
		if err := os.WriteFile(local, []byte("data"), 0o644); err != nil {
			t.Fatalf("write local: %v", err)
		}
		store.setStandard(local, cfapi.InSyncStateInSync)
		p.runIngest(context.Background(), ingestTask{fsPath: "/synced.txt", local: local, key: "/synced.txt"})
		if got := p.progress.ingestDone.Load(); got != 0 {
			t.Errorf("ingestDone = %d, ожидается 0 (выгрузки не было)", got)
		}
	})
	t.Run("failed — существующий ingestFailed", func(t *testing.T) {
		p, _, _, _, _, _ := newIngestTestProvider(t)
		p.ingestFailed.Store(3)
		if got := p.ingestSnapshot().failed; got != 3 {
			t.Errorf("snapshot.failed = %d, ожидается 3 (passthrough ingestFailed)", got)
		}
	})
	t.Run("queued — журнал + окно коалисера − active", func(t *testing.T) {
		p, _, _, _, _, _ := newIngestTestProvider(t)
		j, err := NewJournal(t.TempDir())
		if err != nil {
			t.Fatalf("NewJournal: %v", err)
		}
		t.Cleanup(func() { _ = j.Close() })
		for _, path := range []string{"/q1.txt", "/q2.txt"} {
			if err := j.Add(JournalOp{Type: OpUpload, Path: path}); err != nil {
				t.Fatalf("journal add %s: %v", path, err)
			}
		}
		p.WithJournal(j)

		// Окно коалисера: одно задание принято, не выпущено (delay велик —
		// таймер не срабатывает за время теста).
		db := newIngestDebouncer(30*time.Second, wallClock{})
		ctx, cancel := context.WithCancel(context.Background())
		stop := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			db.run(ctx, stop)
		}()
		db.submit(ingestTask{fsPath: "/w.txt", local: "w", key: "/w.txt"})
		waitForWithin(t, 3*time.Second, func() bool { return db.Pending() == 1 },
			"коалисер не принял задание")
		p.ingestDbMu.Lock()
		p.ingestDb = db
		p.ingestDbMu.Unlock()

		// queued = журнал 2 + окно 1 − active 1.
		p.progress.ingestActive.Store(1)
		if got := p.ingestSnapshot().queued; got != 2 {
			t.Errorf("queued = %d, ожидается 2 (журнал 2 + окно 1 − active 1)", got)
		}
		cancel()
		close(stop)
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("коалисер не завершился")
		}
	})
	t.Run("гейдж коалисера без утечки на повторные уведомления", func(t *testing.T) {
		// Серия уведомлений одного пути в окне коалисера (watcher шлёт без
		// дедупликации) — +1 при ПЕРВОМ уведомлении ключа, перезаписи без
		// инкремента; после выпуска Pending возвращается в 0 (иначе queued
		// навсегда завышен — тишина в простое и финал с queued=0 нарушены).
		clock := newFakeClock(time.Unix(0, 0))
		db := newIngestDebouncer(2*time.Second, clock)
		ctx, cancel := context.WithCancel(context.Background())
		stop := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			db.run(ctx, stop)
		}()
		defer func() {
			cancel()
			close(stop)
			<-done
		}()

		task := ingestTask{fsPath: "/repeat.txt", local: "r", key: "/repeat.txt"}
		db.submit(task)
		db.submit(task)
		db.submit(task)
		waitFor(t, func() bool { return db.Received() == 3 })
		if got := db.Pending(); got != 1 {
			t.Fatalf("Pending после 3 уведомлений одного пути = %d, ожидается 1", got)
		}

		// Выпуск единственного задания — гейдж возвращается в 0.
		clock.advance(2 * time.Second)
		waitFor(t, func() bool { return db.FiredConsumed() == 1 })
		if got := recvTask(t, db.out); got.fsPath != "/repeat.txt" {
			t.Fatalf("задание = %+v, ожидается /repeat.txt", got)
		}
		waitFor(t, func() bool { return db.Pending() == 0 })
		if got := db.Pending(); got != 0 {
			t.Fatalf("Pending после выпуска = %d, ожидается 0", got)
		}
	})
}

// assertWalkKeys — набор и порядок ключей строки walk совпадают с
// периодической `walk:` (задача 4.1, общий форматтер walkStats.logf).
func assertWalkKeys(t *testing.T, line, prefix string) {
	t.Helper()
	const wantKeys = "dirs= files= skipped= conflicts= failed= pending= elapsed="
	body := strings.TrimPrefix(line, prefix+" ")
	keys := ""
	for _, tok := range strings.Fields(body) {
		eq := strings.Index(tok, "=")
		if eq < 0 {
			t.Fatalf("токен без «=» в строке %q: %q (суффикс логгера недопустим в тесте)", line, tok)
		}
		keys += tok[:eq+1] + " "
	}
	if strings.TrimRight(keys, " ") != wantKeys {
		t.Fatalf("ключи строки %q = %q, ожидается %q (как у периодической walk:)", line, keys, wantKeys)
	}
}

// TestWalkCompleteFinalLineKeys — спека «Финальный маркер walk с полной
// статистикой» (задача 4.1): `walk complete:` — тот же набор ключей в том же
// порядке, что у периодической `walk:`, ровно одна строка, pending=0.
func TestWalkCompleteFinalLineKeys(t *testing.T) {
	root := t.TempDir()
	backend := newRecordingBackend(walkTree())
	store := &simStore{fakeStore: fakeStore{local: map[string]bool{}, localReal: map[string]bool{}}}
	p, _ := newWalkTestProvider(t, root, backend, store, mapLocal{store})

	hook := &progressHook{}
	logger.AddHook(hook)

	if err := populateTopLevel(context.Background(), p); err != nil {
		t.Fatalf("populateTopLevel: %v", err)
	}
	runWalkOnce(t, p, p.takeRootSubdirs())

	lines := hook.progressLines("walk complete:")
	if len(lines) != 1 {
		t.Fatalf("строк `walk complete:` %d, ожидается ровно 1: %v", len(lines), lines)
	}
	assertWalkKeys(t, lines[0], "walk complete:")
	if !strings.Contains(lines[0], "pending=0") {
		t.Fatalf("walk complete с pending != 0: %q", lines[0])
	}
}
