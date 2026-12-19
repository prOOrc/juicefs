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

// Тесты полос приоритетов FETCH_DATA (change add-fetch-priority-lanes,
// задачи 1.2, 2.2/2.3, 3.3, 4.2; сценарии спеки specs/fetch-priority-
// lanes/spec.md): таблица классификации; HIGH-first; ограничение LOW-слотов
// и адаптивный резерв; ровно одна уступка на ждущую HIGH (билеты); бюджет
// уступок и защита; пауза (HOLD, уступка вне бюджета, переживание
// рестарта, заморозка aging); aging не чаще одного в AgeAfter; выбрасывание
// отменённых при выборке; золотая строка маркера queue и правило эмиссии;
// снапшот со сбросом HighWaitMax; хук уступки в handleFetchData до ответа
// ядру; legacy-режим без полос; 100 Start/Stop без утечек горутин и с
// нулевыми счётчиками. cldapi.dll не вызывается (инвариант «Движок
// проверяется без CfAPI»); время — фейковые часы (ленивый tick), реальный
// таймер — только в тесте sentinel-цикла с PausePoll=20ms.
package cfprovider

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// goldenQueueMarker — золотая строка маркера очереди (спека «вид маркера»,
// задача 4.2): дословный контракт с Change B (add-hydration-queue-control).
const goldenQueueMarker = "[progress] queue: high=2 low=37 active=12 paused=false yielded=4 high_wait_ms=150"

// fakeLaneClock — фейковые часы планировщика: тесты двигают время вручную
// (l.now = clock.Now), каденс реального таймера не участвует.
type fakeLaneClock struct {
	now time.Time
}

func (c *fakeLaneClock) Now() time.Time { return c.now }

// set — запись времени часов под l.mu планировщика: припаркованный acquire
// читает now на каждом витке выборки (l.now под l.mu), запись без замка —
// DATA RACE под -race. Вызов — из теста между шагами таймлайна.
func (c *fakeLaneClock) set(l *fetchLanes, now time.Time) time.Time {
	l.mu.Lock()
	c.now = now
	l.mu.Unlock()
	return now
}

// newTestLanes — планировщик с фейковыми часами от эпохи; mutate правит
// конфиг (дефолты — defaultFetchLanesConfig с Enabled=true).
func newTestLanes(t *testing.T, workers int, mutate func(*fetchLanesConfig)) (*fetchLanes, *fakeLaneClock) {
	t.Helper()
	cfg := defaultFetchLanesConfig()
	cfg.Enabled = true
	if mutate != nil {
		mutate(&cfg)
	}
	clock := &fakeLaneClock{now: time.Unix(0, 0)}
	l := newFetchLanes(cfg, workers)
	l.now = clock.Now
	// Пересинхронизация lastHighAt с фейковыми часами (newFetchLanes
	// ставит момент создания по реальным часам).
	l.mu.Lock()
	l.lastHighAt = clock.now
	l.mu.Unlock()
	return l, clock
}

// laneAcquireResult — результат асинхронного acquire.
type laneAcquireResult struct {
	lj *laneJob
	ok bool
}

// acquireAsync — acquire в горутине: тесты ждут результат каналом.
func acquireAsync(l *fetchLanes, afterYield bool) <-chan laneAcquireResult {
	ch := make(chan laneAcquireResult, 1)
	go func() {
		lj, ok := l.acquire(afterYield)
		ch <- laneAcquireResult{lj: lj, ok: ok}
	}()
	return ch
}

// acquireSync — acquire с ожиданием результата (задание обязано быть).
func acquireSync(t *testing.T, l *fetchLanes, afterYield bool) *laneJob {
	t.Helper()
	select {
	case r := <-acquireAsync(l, afterYield):
		if !r.ok {
			t.Fatal("acquire вернул остановку пула, ожидается джоба")
		}
		return r.lj
	case <-time.After(3 * time.Second):
		t.Fatal("acquire не вернул джобу за 3 c")
		return nil
	}
}

// assertBlockedAcquire — паркующийся acquire не получает джобу за d:
// проверка блокировки (резерв/пауза/пустые полосы).
func assertBlockedAcquire(t *testing.T, ch <-chan laneAcquireResult, d time.Duration) {
	t.Helper()
	select {
	case r := <-ch:
		t.Fatalf("acquire вернул джобу, ожидается блокировка (ok=%v job=%v)", r.ok, r.lj)
	case <-time.After(d):
	}
}

// TestFetchLanesClassify — таблица классификации (спека «Планировщик ДОЛЖЕН
// классифицировать…»): foreign — всегда HIGH; self-гигант — LOW; self в
// пределах HighLenMax — HIGH; подсказка — HIGH даже для гиганта; граница
// порога — по включению.
func TestFetchLanesClassify(t *testing.T) {
	const max = int64(8) << 20
	cases := []struct {
		name   string
		length int64
		self   bool
		hinted bool
		want   fetchLane
	}{
		{"внешний читатель с гигантской джобой — HIGH", 64 << 20, false, false, laneHigh},
		{"гигантская джоба движка — LOW", 64 << 20, true, false, laneLow},
		{"мелкая джоба движка — HIGH", 4 << 20, true, false, laneHigh},
		{"подсказка поднимает гиганта движка — HIGH", 64 << 20, true, true, laneHigh},
		{"внешний мелкий читатель — HIGH", 4096, false, false, laneHigh},
		{"self ровно на пороге — HIGH", max, true, false, laneHigh},
		{"self на байт больше порога — LOW", max + 1, true, false, laneLow},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := classifyFetch(max, c.length, c.self, c.hinted); got != c.want {
				t.Fatalf("classifyFetch(len=%d self=%v hinted=%v) = %v, ожидается %v", c.length, c.self, c.hinted, got, c.want)
			}
		})
	}
}

// TestFetchLanesDefaults — дефолты параметров (спека «Пул без
// переопределений…») и проводка их через New; HighLenMax — порог
// порционирования.
func TestFetchLanesDefaults(t *testing.T) {
	cfg := defaultFetchLanesConfig()
	if cfg.Enabled {
		t.Error("дефолт: полосы выключены (legacy FIFO)")
	}
	if cfg.HighLenMax != hydrationPortion {
		t.Errorf("HighLenMax = %d, ожидается порог порционирования %d", cfg.HighLenMax, hydrationPortion)
	}
	if cfg.PausePoll != 2*time.Second || cfg.PreemptAfter != time.Second || cfg.MaxPreempt != 3 ||
		cfg.AgeAfter != 60*time.Second || cfg.HighGrace != 60*time.Second || cfg.ReserveRatio != 3 {
		t.Errorf("дефолты параметров не совпали: %+v", cfg)
	}
	p := New(t.TempDir(), "lanes-def-vol", nil, nil)
	if p.fetchLanesCfg != cfg {
		t.Errorf("конфиг New = %+v, ожидается дефолт %+v", p.fetchLanesCfg, cfg)
	}
	// With*-переопределения тем же механизмом, что workers.
	p.WithFetchLanes(true, `C:\state\hydration-paused`).WithFetchLanePausePoll(time.Second).
		WithFetchLanePreemptAfter(2 * time.Second).WithFetchLaneMaxPreempt(5).
		WithFetchLaneAgeAfter(10 * time.Second).WithFetchLaneHighGrace(20 * time.Second).
		WithFetchLaneReserveRatio(2)
	if !p.fetchLanesCfg.Enabled || p.fetchLanesCfg.PauseFile != `C:\state\hydration-paused` ||
		p.fetchLanesCfg.PausePoll != time.Second || p.fetchLanesCfg.PreemptAfter != 2*time.Second ||
		p.fetchLanesCfg.MaxPreempt != 5 || p.fetchLanesCfg.AgeAfter != 10*time.Second ||
		p.fetchLanesCfg.HighGrace != 20*time.Second || p.fetchLanesCfg.ReserveRatio != 2 {
		t.Errorf("переопределения не применились: %+v", p.fetchLanesCfg)
	}
	if p.newFetchLanesIfEnabled() == nil {
		t.Error("при Enabled планировщик обязан создаваться")
	}
}

// TestFetchLanesHighFirst — спека «HIGH не ждёт LOW»: из непустых полос
// берётся голова HIGH; внутри полосы — FIFO.
func TestFetchLanesHighFirst(t *testing.T) {
	l, _ := newTestLanes(t, 4, nil)
	l.admit(fetchJob(1, 0, 64<<20), 64<<20, true, false) // self-гигант → LOW
	l.admit(fetchJob(2, 0, 64<<20), 64<<20, true, false) // self-гигант → LOW
	l.admit(fetchJob(3, 0, 1<<20), 1<<20, false, false)  // foreign → HIGH
	if got := acquireSync(t, l, false); got.job.FileID != 3 {
		t.Fatalf("первая выборка fileID=%d, ожидается HIGH fileID=3", got.job.FileID)
	}
	if got := acquireSync(t, l, false); got.job.FileID != 1 {
		t.Fatalf("вторая выборка fileID=%d, ожидается голова LOW fileID=1 (FIFO)", got.job.FileID)
	}
	if got := acquireSync(t, l, false); got.job.FileID != 2 {
		t.Fatalf("третья выборка fileID=%d, ожидается fileID=2 (FIFO)", got.job.FileID)
	}
	if s := l.snapshot(); s.high != 0 || s.low != 0 || s.active != 3 {
		t.Errorf("снапшот после выборки: %+v, ожидается high=0 low=0 active=3", s)
	}
}

// TestFetchLanesLowSlotsAndReserve — спека «резерв держит воркеры под
// интерактив»: workers=12, ratio=3 — LOW занимает не больше 8; девятый
// acquire блокируется, HIGH обходит его; после истечения HighGrace слот
// освобождается (tick будит паркующегося, цепочка сигналов раздаёт остаток).
func TestFetchLanesLowSlotsAndReserve(t *testing.T) {
	l, clock := newTestLanes(t, 12, func(c *fetchLanesConfig) {
		c.ReserveRatio = 3
		c.HighGrace = 60 * time.Second
	})
	l.admit(fetchJob(100, 0, 1<<20), 1<<20, false, false) // HIGH: lastHighAt = T0
	if got := acquireSync(t, l, false); got.job.FileID != 100 {
		t.Fatalf("первая выборка fileID=%d, ожидается HIGH fileID=100", got.job.FileID)
	}
	for i := 1; i <= 12; i++ {
		l.admit(fetchJob(uint64(i), 0, 64<<20), 64<<20, true, false) // self-гигант → LOW
	}
	// Активен резерв (60 c с поступления HIGH): LOW занимает ≤ 8 слотов.
	for i := 1; i <= 8; i++ {
		if got := acquireSync(t, l, false); got.job.FileID != uint64(i) {
			t.Fatalf("выборка %d: fileID=%d, ожидается %d (FIFO LOW)", i, got.job.FileID, i)
		}
	}
	// Девятый LOW-воркер блокируется резервом (8 = workers - reserve).
	ninth := acquireAsync(l, false)
	assertBlockedAcquire(t, ninth, 150*time.Millisecond)
	// HIGH обходит паркующегося.
	l.admit(fetchJob(200, 0, 1<<20), 1<<20, false, false)
	select {
	case r := <-ninth:
		if !r.ok || r.lj.job.FileID != 200 {
			t.Fatalf("паркующийся acquire получил %+v, ожидается HIGH fileID=200", r)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("HIGH не досталась паркующемуся воркеру")
	}
	// Ещё 4 паркуются: LOW-слоты исчерпаны (активен резерв).
	parked := make([]<-chan laneAcquireResult, 0, 4)
	for i := 0; i < 4; i++ {
		parked = append(parked, acquireAsync(l, false))
	}
	assertBlockedAcquire(t, parked[0], 150*time.Millisecond)
	// Истечение HighGrace: tick с новыми часами — reserve 0; один сигнал +
	// цепочка после выборки раздаёт l9..l12 всем паркующимся.
	clock.set(l, clock.now.Add(61*time.Second))
	l.tick(clock.now)
	// Порядок пробуждения паркующихся не детерминирован — сверяем НАБОР
	// выданных джоб (все четыре должны получить ровно l9..l12).
	got := make(map[uint64]bool)
	for i := 0; i < 4; i++ {
		select {
		case r := <-parked[i]:
			if !r.ok {
				t.Fatalf("паркующийся воркер %d получил остановку пула", i)
			}
			got[r.lj.job.FileID] = true
		case <-time.After(3 * time.Second):
			t.Fatalf("воркер %d не получил LOW-джобу после истечения HighGrace", i)
		}
	}
	for id := uint64(9); id <= 12; id++ {
		if !got[id] {
			t.Fatalf("после истечения резерва не доставлена джоба fileID=%d (выдано: %v)", id, got)
		}
	}
	if s := l.snapshot(); s.active != 14 || s.low != 0 || s.high != 0 {
		t.Errorf("снапшот: %+v, ожидается active=14 (2 HIGH + 12 LOW) low=0 high=0", s)
	}
}

// TestFetchLanesYieldOneTicketPerWaitingHigh — спека «ровно одна уступка на
// одну ждущую HIGH»: 12 воркеров заняты LOW, одна HIGH ждёт дольше
// PreemptAfter — уступает ровно одна, счётчик уступок 1, остальные
// продолжают; уступивший воркер берёт HIGH.
func TestFetchLanesYieldOneTicketPerWaitingHigh(t *testing.T) {
	l, clock := newTestLanes(t, 12, func(c *fetchLanesConfig) {
		c.PreemptAfter = time.Second
	})
	held := make([]*laneJob, 0, 12)
	for i := 1; i <= 12; i++ {
		l.admit(fetchJob(uint64(i), 0, 64<<20), 64<<20, true, false) // self-гигант → LOW
	}
	// Истечение HighGrace до выборок: резерв 0 — все 12 воркеров занимают
	// LOW (при активном резерве LOW-слотов только 8).
	clock.now = clock.now.Add(61 * time.Second)
	for i := 1; i <= 12; i++ {
		held = append(held, acquireSync(t, l, false))
	}
	l.admit(fetchJob(200, 0, 1<<20), 1<<20, false, false)
	clock.now = clock.now.Add(2 * time.Second) // голова HIGH ждёт > PreemptAfter

	yielded := 0
	for _, lj := range held {
		if l.shouldYield(lj) {
			yielded++
		}
	}
	if yielded != 1 {
		t.Fatalf("уступили %d джоб, ожидается ровно 1", yielded)
	}
	first := held[0]
	if !first.ticket {
		t.Error("уступившая джоба без билета")
	}
	l.yieldBack(first)
	if first.preempt != 1 {
		t.Errorf("preempt = %d, ожидается 1", first.preempt)
	}
	// Уступивший воркер берёт ждущую HIGH (acquire после yieldBack).
	if got := acquireSync(t, l, true); got.job.FileID != 200 {
		t.Fatalf("после yieldBack воркер получил fileID=%d, ожидается HIGH fileID=200", got.job.FileID)
	}
	if s := l.snapshot(); s.yielded != 1 || s.low != 1 || s.active != 12 {
		t.Errorf("снапшот: %+v, ожидается yielded=1 low=1 active=12", s)
	}
}

// TestFetchLanesPreemptBudget — спека «бюджет уступок»: MaxPreempt=2 — две
// уступки, на третье ожидание HIGH джоба не уступает (защита).
func TestFetchLanesPreemptBudget(t *testing.T) {
	l, clock := newTestLanes(t, 2, func(c *fetchLanesConfig) {
		c.PreemptAfter = time.Second
		c.MaxPreempt = 2
	})
	l.admit(fetchJob(1, 0, 64<<20), 64<<20, true, false) // self-гигант → LOW
	j := acquireSync(t, l, false)
	for round := 1; round <= 2; round++ {
		l.admit(fetchJob(uint64(100+round), 0, 1<<20), 1<<20, false, false)
		clock.now = clock.now.Add(2 * time.Second)
		if !l.shouldYield(j) {
			t.Fatalf("раунд %d: shouldYield = false, ожидается уступка (preempt=%d < 2)", round, j.preempt)
		}
		l.yieldBack(j)
		h := acquireSync(t, l, true)
		l.done(h)
		// Повторный заход на джобу (воркер взял её снова из хвоста LOW).
		j = acquireSync(t, l, false)
		if j.job.FileID != 1 {
			t.Fatalf("раунд %d: получена джоба %d, ожидается наша fileID=1", round, j.job.FileID)
		}
	}
	// Бюджет исчерпан: защита.
	l.admit(fetchJob(103, 0, 1<<20), 1<<20, false, false)
	clock.now = clock.now.Add(2 * time.Second)
	if l.shouldYield(j) {
		t.Error("джоба с исчерпанным бюджетом уступила")
	}
	if !j.protected {
		t.Error("защита не выставлена после исчерпания MaxPreempt")
	}
	if s := l.snapshot(); s.yielded != 2 {
		t.Errorf("yielded = %d, ожидается 2", s.yielded)
	}
}

// TestFetchLanesProtectedYieldsOnPause — пауза сильнее защиты (ревью-фикс,
// спека «Пауза LOW-полосы»: carve-out'а для защищённых нет — «не позже
// PausePoll плюс одна граница порции ни одна LOW-джоба не выполняется»):
// джоба с исчерпанным бюджетом MaxPreempt уступает по sentinel-файлу;
// паузная уступка не тратит бюджет и не выдаёт билет — после снятия паузы
// защита сохраняется, ждущая HIGH уступки не вызывает.
func TestFetchLanesProtectedYieldsOnPause(t *testing.T) {
	pauseFile := filepath.Join(t.TempDir(), "hydration-paused")
	l, clock := newTestLanes(t, 2, func(c *fetchLanesConfig) {
		c.PauseFile = pauseFile
		c.PreemptAfter = time.Second
		c.MaxPreempt = 2
	})
	l.admit(fetchJob(1, 0, 64<<20), 64<<20, true, false) // self-гигант → LOW
	j := acquireSync(t, l, false)
	// Исчерпание бюджета: две уступки из-за HIGH.
	for round := 1; round <= 2; round++ {
		l.admit(fetchJob(uint64(100+round), 0, 1<<20), 1<<20, false, false)
		clock.now = clock.now.Add(2 * time.Second)
		if !l.shouldYield(j) {
			t.Fatalf("раунд %d: shouldYield = false, ожидается уступка (preempt=%d < 2)", round, j.preempt)
		}
		l.yieldBack(j)
		h := acquireSync(t, l, true)
		l.done(h)
		j = acquireSync(t, l, false)
		if j.job.FileID != 1 {
			t.Fatalf("раунд %d: получена джоба %d, ожидается наша fileID=1", round, j.job.FileID)
		}
	}
	if !j.protected {
		t.Fatal("защита не выставлена после исчерпания MaxPreempt")
	}
	// Пауза: защищённая джоба уступает на следующей проверке.
	if err := os.WriteFile(pauseFile, nil, 0o644); err != nil {
		t.Fatalf("create pause file: %v", err)
	}
	clock.now = clock.now.Add(time.Second)
	l.tick(clock.now)
	if !l.shouldYield(j) {
		t.Fatal("защищённая (бюджет исчерпан) джоба не уступила при паузе")
	}
	l.yieldBack(j)
	if j.preempt != 2 {
		t.Errorf("паузная уступка посчитана в бюджет: preempt=%d", j.preempt)
	}
	if j.ticket {
		t.Error("паузная уступка выдала билет")
	}
	// Снятие паузы: защита сохраняется — ждущая HIGH не вызывает уступку.
	if err := os.Remove(pauseFile); err != nil {
		t.Fatalf("remove pause file: %v", err)
	}
	clock.now = clock.now.Add(time.Second)
	l.tick(clock.now)
	l.admit(fetchJob(200, 0, 1<<20), 1<<20, false, false)
	clock.now = clock.now.Add(2 * time.Second)
	if l.shouldYield(j) {
		t.Error("защита потеряна после паузной уступки")
	}
	if s := l.snapshot(); s.yielded != 2 {
		t.Errorf("yielded = %d, ожидается 2 (паузные уступки не считаются)", s.yielded)
	}
}

// TestFetchLanesPauseHoldAndBudgetFree — спека «Пауза LOW-полосы» (HOLD):
// с файлом LOW не отдаётся и выполняемые уступают на следующей проверке
// вне бюджета и вне yielded; HIGH выполняются; снятие файла возобновляет
// FIFO.
func TestFetchLanesPauseHoldAndBudgetFree(t *testing.T) {
	pauseFile := filepath.Join(t.TempDir(), "hydration-paused")
	l, clock := newTestLanes(t, 2, func(c *fetchLanesConfig) {
		c.PauseFile = pauseFile
		c.HighGrace = 60 * time.Second
	})
	l.admit(fetchJob(1, 0, 64<<20), 64<<20, true, false) // self-гигант → LOW
	l.admit(fetchJob(2, 0, 64<<20), 64<<20, true, false)
	j := acquireSync(t, l, false)

	if err := os.WriteFile(pauseFile, nil, 0o644); err != nil {
		t.Fatalf("create pause file: %v", err)
	}
	clock.now = clock.now.Add(time.Second)
	l.tick(clock.now) // опрос sentinel — пауза

	if !l.shouldYield(j) {
		t.Fatal("выполняемая LOW не уступила на проверке при паузе")
	}
	l.yieldBack(j)
	if j.preempt != 0 {
		t.Errorf("паузная уступка посчитана в бюджет: preempt=%d", j.preempt)
	}
	if s := l.snapshot(); s.paused != true || s.yielded != 0 {
		t.Errorf("снапшот при паузе: %+v, ожидается paused=true yielded=0", s)
	}
	// LOW не отдаётся (HOLD), паркующийся воркер ждёт.
	waiter := acquireAsync(l, true)
	assertBlockedAcquire(t, waiter, 150*time.Millisecond)
	// HIGH выполняются независимо от паузы.
	l.admit(fetchJob(50, 0, 1<<20), 1<<20, false, false)
	select {
	case r := <-waiter:
		if !r.ok || r.lj.job.FileID != 50 {
			t.Fatalf("при паузе получено %+v, ожидается HIGH fileID=50", r)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("HIGH не прошла при паузе")
	}
	// Снятие паузы — LOW возобновляется в порядке FIFO (голова — джоба 2).
	if err := os.Remove(pauseFile); err != nil {
		t.Fatalf("remove pause file: %v", err)
	}
	clock.now = clock.now.Add(time.Second)
	l.tick(clock.now)
	if got := acquireSync(t, l, false); got.job.FileID != 2 {
		t.Fatalf("после снятия паузы получена fileID=%d, ожидается голова LOW fileID=2", got.job.FileID)
	}
	if s := l.snapshot(); s.paused != false {
		t.Errorf("снапшот после снятия паузы: %+v", s)
	}
}

// TestFetchLanesPausePersistAtStart — спека «пауза переживает рестарт»:
// файл, существующий при старте пула, читается первичным опросом run —
// LOW не диспетчеризуется до удаления файла; реальный таймер PausePoll=20ms.
func TestFetchLanesPausePersistAtStart(t *testing.T) {
	pauseFile := filepath.Join(t.TempDir(), "hydration-paused")
	if err := os.WriteFile(pauseFile, nil, 0o644); err != nil {
		t.Fatalf("create pause file: %v", err)
	}
	l := newFetchLanes(fetchLanesConfig{
		Enabled:      true,
		PauseFile:    pauseFile,
		PausePoll:    20 * time.Millisecond,
		HighLenMax:   hydrationPortion,
		PreemptAfter: DefaultFetchLanePreemptAfter,
		MaxPreempt:   DefaultFetchLaneMaxPreempt,
		AgeAfter:     DefaultFetchLaneAgeAfter,
		HighGrace:    DefaultFetchLaneHighGrace,
		ReserveRatio: DefaultFetchLaneReserveRatio,
	}, 2)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.run(stop)
	}()
	time.Sleep(100 * time.Millisecond) // первичный опрос sentinel

	// LOW держится в полосе.
	l.admit(fetchJob(1, 0, 64<<20), 64<<20, true, false) // self-гигант → LOW
	low := acquireAsync(l, false)
	assertBlockedAcquire(t, low, 200*time.Millisecond)
	// HIGH проходит.
	l.admit(fetchJob(2, 0, 1<<20), 1<<20, false, false)
	select {
	case r := <-low:
		if !r.ok || r.lj.job.FileID != 2 {
			t.Fatalf("при стартовой паузе получено %+v, ожидается HIGH fileID=2", r)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("HIGH не прошла при стартовой паузе")
	}
	// Удаление файла — после очередного опроса LOW диспетчеризуется.
	second := acquireAsync(l, false)
	if err := os.Remove(pauseFile); err != nil {
		t.Fatalf("remove pause file: %v", err)
	}
	select {
	case r := <-second:
		if !r.ok || r.lj.job.FileID != 1 {
			t.Fatalf("после снятия паузы получено %+v, ожидается LOW fileID=1", r)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("LOW не диспетчеризована после удаления sentinel")
	}
	close(stop)
	<-done
}

// TestFetchLanesPauseFreezesAging — спека aging: «время паузы не
// считается»; перенос головы LOW в HIGH происходит только после того, как
// реальное (безпаузное) ожидание дотянет до AgeAfter.
func TestFetchLanesPauseFreezesAging(t *testing.T) {
	pauseFile := filepath.Join(t.TempDir(), "hydration-paused")
	l, clock := newTestLanes(t, 1, func(c *fetchLanesConfig) {
		c.PauseFile = pauseFile
		c.AgeAfter = 60 * time.Second
		c.HighGrace = -time.Second // резерв всегда: LOW не начнётся без слота
	})
	l.admit(fetchJob(1, 0, 64<<20), 64<<20, true, false) // self-гигант → LOW

	clock.now = clock.now.Add(50 * time.Second)
	l.tick(clock.now)
	if s := l.snapshot(); s.high != 0 {
		t.Fatalf("перенос раньше AgeAfter: %+v", s)
	}
	// Пауза на 60 c: переносы не выполняются, ожидание замораживается.
	if err := os.WriteFile(pauseFile, nil, 0o644); err != nil {
		t.Fatalf("create pause file: %v", err)
	}
	clock.now = clock.now.Add(1 * time.Second) // T0+51: пауза
	l.tick(clock.now)
	clock.now = clock.now.Add(59 * time.Second) // T0+110: ещё пауза
	l.tick(clock.now)
	if s := l.snapshot(); s.paused != true || s.high != 0 {
		t.Fatalf("aging во время паузы: %+v", s)
	}
	// Снятие паузы: замороженное ожидание 50 c — перенос после 10 c.
	if err := os.Remove(pauseFile); err != nil {
		t.Fatalf("remove pause file: %v", err)
	}
	clock.now = clock.now.Add(1 * time.Second) // T0+111: снятие
	l.tick(clock.now)
	clock.now = clock.now.Add(4 * time.Second) // T0+115: 55 c — рано
	l.tick(clock.now)
	if s := l.snapshot(); s.high != 0 {
		t.Fatalf("перенос с учётом времени паузы: %+v", s)
	}
	clock.now = clock.now.Add(6 * time.Second) // T0+121: 61 c реального ожидания
	l.tick(clock.now)
	s := l.snapshot()
	if s.high != 1 || s.low != 0 {
		t.Fatalf("перенос не выполнен после реальных %s ожидания: %+v", 61*time.Second, s)
	}
	if s.highWait != 0 {
		t.Errorf("защищённая (перенесённая) джоба учтена в high_wait: %+v", s)
	}
}

// TestFetchLanesAgingOncePerAgeAfter — перенос не чаще одного за AgeAfter:
// вторая голова, ждущая достаточно, переносится только по истечении
// интервала с прошлого переноса.
func TestFetchLanesAgingOncePerAgeAfter(t *testing.T) {
	l, clock := newTestLanes(t, 1, func(c *fetchLanesConfig) {
		c.AgeAfter = 60 * time.Second
		c.HighGrace = -time.Second
	})
	l.admit(fetchJob(1, 0, 64<<20), 64<<20, true, false) // self-гигант → LOW
	l.admit(fetchJob(2, 0, 64<<20), 64<<20, true, false)

	clock.now = clock.now.Add(61 * time.Second)
	l.tick(clock.now)
	if s := l.snapshot(); s.high != 1 || s.low != 1 {
		t.Fatalf("первый перенос: %+v, ожидается high=1 low=1", s)
	}
	clock.now = clock.now.Add(5 * time.Second)
	l.tick(clock.now)
	if s := l.snapshot(); s.high != 1 || s.low != 1 {
		t.Fatalf("второй перенос раньше интервала AgeAfter: %+v", s)
	}
	clock.now = clock.now.Add(55 * time.Second)
	l.tick(clock.now)
	if s := l.snapshot(); s.high != 2 || s.low != 0 {
		t.Fatalf("второй перенос: %+v, ожидается high=2 low=0", s)
	}
}

// TestFetchLanesDropsCancelled — спека «Отменённые ядром джобы ДОЛЖНЫ
// выбрасываться при выборке»: отменённая не занимает воркер, onDrop снимает
// её с учёта диспетчера.
func TestFetchLanesDropsCancelled(t *testing.T) {
	_, _, _, _, d := newFetchTestProvider(t)
	l, _ := newTestLanes(t, 4, nil)
	l.onDrop = d.Complete

	canceled := fetchJob(51, 0, 64<<20)
	canceled.Cancel.Store(true)
	if err := d.OnFetchData(canceled); err != nil {
		t.Fatalf("OnFetchData: %v", err)
	}
	l.admit(canceled, 64<<20, true, false)                // self-гигант → LOW
	l.admit(fetchJob(52, 0, 64<<20), 64<<20, true, false) // self-гигант → LOW
	l.admit(fetchJob(53, 0, 64<<20), 64<<20, true, false) // self-гигант → LOW

	first := acquireSync(t, l, false)
	if first.job.FileID != 52 {
		t.Fatalf("первая выборка fileID=%d, ожидается 52 (отменённая 51 выброшена)", first.job.FileID)
	}
	if got := d.ActiveFetch(); got != 0 {
		t.Errorf("отменённая не снята с учёта диспетчера: ActiveFetch=%d", got)
	}
	second := acquireSync(t, l, false)
	if second.job.FileID != 53 {
		t.Fatalf("вторая выборка fileID=%d, ожидается 53", second.job.FileID)
	}
	if s := l.snapshot(); s.low != 0 {
		t.Errorf("в LOW остались джобы: %+v", s)
	}
	// Отменённая HIGH тоже выбрасывается при выборке.
	hc := fetchJob(54, 0, 1<<20)
	hc.Cancel.Store(true)
	l.admit(hc, 1<<20, false, false)
	l.admit(fetchJob(55, 0, 1<<20), 1<<20, false, false)
	if got := acquireSync(t, l, false); got.job.FileID != 55 {
		t.Fatalf("выборка после отменённой HIGH: fileID=%d, ожидается 55", got.job.FileID)
	}
}

// TestFetchLanesDropCancelledResetsAggWindows — ревью-фикс: отменённая в
// полосе джоба минует handleFetchData, но сброс пер-файловых окон
// агрегатора обязан состояться (спека add-fetch-aggregator «Границы и сброс
// состояния агрегации»): продакшен-обвязка fetchLanesOnDrop сбрасывает
// состояние файла и снимает джобу с учёта диспетчера.
func TestFetchLanesDropCancelledResetsAggWindows(t *testing.T) {
	p, backend, _, idx := newAggTestProvider(t, true)
	data := patternBytes(8 << 20)
	backend.files["/agg.bin"] = data
	if err := idx.Put(71, "/agg.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	// Окно файла открывается штатным путём агрегатора.
	handleFetchData(context.Background(), p, aggJob(71, 7100, 1<<20, 4096))
	if st := aggState(p.fetchAgg, 7100); !st.exists {
		t.Fatal("окно файла не открылось до отмены")
	}

	l, _ := newTestLanes(t, 4, nil)
	l.onDrop = p.fetchLanesOnDrop(p.fetchDispatcher())
	canceled := aggJob(71, 7100, 1<<20, 4096)
	canceled.Cancel.Store(true)
	if err := p.fetchDispatcher().OnFetchData(canceled); err != nil {
		t.Fatalf("OnFetchData: %v", err)
	}
	l.admit(canceled, 4096, true, false)              // отменённая — выбрасывается при выборке
	l.admit(fetchJob(72, 0, 4096), 4096, true, false) // за ней — обычная (воркер занимается ею)
	if got := acquireSync(t, l, false); got.job.FileID != 72 {
		t.Fatalf("выборка fileID=%d, ожидается 72 (отменённая 71 выброшена)", got.job.FileID)
	}
	if st := aggState(p.fetchAgg, 7100); st.exists {
		t.Fatal("пер-файловое состояние агрегатора не сброшено при выбрасывании отменённой джобы")
	}
	if got := p.fetchDispatcher().ActiveFetch(); got != 0 {
		t.Errorf("отменённая не снята с учёта диспетчера: ActiveFetch=%d", got)
	}
}

// TestFetchLanesMarkerGolden — золотая строка маркера очереди (задача 4.2):
// формат и порядок ключей — дословный контракт Change B.
func TestFetchLanesMarkerGolden(t *testing.T) {
	s := fetchQueueSnapshot{high: 2, low: 37, active: 12, paused: false, yielded: 4, highWait: 150 * time.Millisecond}
	if got := formatQueueMarker(s); got != goldenQueueMarker {
		t.Fatalf("formatQueueMarker = %q, ожидается %q", got, goldenQueueMarker)
	}
}

// TestFetchLanesMarkerEmission — правило эмиссии маркера (спека «Движок
// ДОЛЖЕН выводить маркер очереди»): каждый тик при непустом состоянии
// (K>0 || N+M>0 || B); одна финальная строка при переходе в простой;
// изменение в простом — одна строка; простой без паузы — тишина.
func TestFetchLanesMarkerEmission(t *testing.T) {
	mk := func(high, low, active int, paused bool, yielded int, w time.Duration) fetchQueueSnapshot {
		return fetchQueueSnapshot{high: high, low: low, active: active, paused: paused, yielded: yielded, highWait: w}
	}
	idle := mk(0, 0, 0, false, 0, 0)
	cases := []struct {
		name string
		seq  []fetchQueueSnapshot
		want []bool
	}{
		{"простой — тишина", []fetchQueueSnapshot{idle, idle, idle}, []bool{false, false, false}},
		{"непустой — строка на каждый тик", []fetchQueueSnapshot{mk(1, 2, 3, false, 0, 0), mk(1, 2, 3, false, 0, 0)}, []bool{true, true}},
		{"переход в простой — одна финальная", []fetchQueueSnapshot{mk(1, 2, 3, false, 0, 0), idle, idle}, []bool{true, true, false}},
		{"изменение в простом (уступка накопилась)", []fetchQueueSnapshot{idle, mk(0, 0, 0, false, 1, 0), mk(0, 0, 0, false, 1, 0)}, []bool{false, true, false}},
		{"пауза одна — маркер", []fetchQueueSnapshot{mk(0, 0, 0, true, 0, 0), mk(0, 0, 0, true, 0, 0)}, []bool{true, true}},
		{"снятие паузы — финал", []fetchQueueSnapshot{mk(0, 0, 0, true, 0, 0), idle, idle}, []bool{true, true, false}},
		{"сброс high_wait в простом — тишина", []fetchQueueSnapshot{mk(1, 0, 1, false, 0, 5*time.Second), mk(0, 0, 0, false, 0, 0), mk(0, 0, 0, false, 0, 3*time.Second)}, []bool{true, true, false}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st := &queueMarkerState{}
			for i, s := range c.seq {
				line := st.step(s)
				if (line != "") != c.want[i] {
					t.Fatalf("шаг %d (%s): строка %q, ожидается эмиссия %v", i, formatQueueMarker(s), line, c.want[i])
				}
				if line != "" && line != formatQueueMarker(s) {
					t.Fatalf("шаг %d: строка %q не соответствует снапшоту %q", i, line, formatQueueMarker(s))
				}
			}
		})
	}
}

// TestFetchLanesSnapshotHighWaitReset — снапшот ждущих незащищённых HIGH и
// сброс HighWaitMax после вывода: ждущая джоба даёт своё ТЕКУЩЕЕ ожидание в
// каждом снапшоте, накопленная часть (выборки между выводами) сбрасывается.
func TestFetchLanesSnapshotHighWaitReset(t *testing.T) {
	l, clock := newTestLanes(t, 2, nil)
	l.admit(fetchJob(1, 0, 1<<20), 1<<20, false, false) // HIGH
	clock.now = clock.now.Add(5 * time.Second)
	s := l.snapshot()
	if s.highWait != 5*time.Second {
		t.Fatalf("highWait = %s, ожидается 5s", s.highWait)
	}
	// Джоба всё ещё ждёт — текущее ожидание (5s) dominate каждый снапшот.
	if s2 := l.snapshot(); s2.highWait != 5*time.Second {
		t.Fatalf("highWait ждущей джобы = %s, ожидается 5s", s2.highWait)
	}
	// Выборка: ожидание взятой HIGH (7s) попадает в накопленную часть
	// следующего маркера.
	clock.now = clock.now.Add(2 * time.Second)
	lj := acquireSync(t, l, false)
	if lj.job.FileID != 1 {
		t.Fatalf("выборка fileID=%d", lj.job.FileID)
	}
	l.done(lj)
	if s := l.snapshot(); s.highWait != 7*time.Second {
		t.Fatalf("highWait после выборки = %s, ожидается 7s (5+2)", s.highWait)
	}
	// Накопленная часть сброшена выводом — при пустых полосах W = 0.
	if s := l.snapshot(); s.highWait != 0 {
		t.Fatalf("highWait не сброшен после вывода: %+v", s)
	}
}

// TestFetchLanesReporterQueueMarker — маркер очереди в репоттере на тике
// (задача 4.1): серия при непустом состоянии, финальная строка при
// опустошении, тишина в простое.
func TestFetchLanesReporterQueueMarker(t *testing.T) {
	p, _, _, _, _ := newFetchTestProvider(t)
	l, clock := newTestLanes(t, 2, nil)
	p.fetchLanesPtr.Store(l)
	hook := &progressHook{}
	logger.AddHook(hook)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := make(chan struct{})
	ticks := make(chan time.Time)
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.progressReporter(ctx, stop, ticks)
	}()
	tick := func() { ticks <- time.Time{} }

	// Непустое состояние — маркер на тике.
	l.admit(fetchJob(1, 0, 1<<20), 1<<20, false, false)
	clock.now = clock.now.Add(3 * time.Second)
	tick()
	waitFor(t, func() bool { return len(hook.progressLines("[progress] queue:")) >= 1 })
	if lines := hook.progressLines("[progress] queue:"); !strings.Contains(lines[0], "high=1") {
		t.Fatalf("первый маркер очереди: %q, ожидается high=1", lines[0])
	}
	// Джоба взята и обслужена — финальная строка серии (high=0 active=0).
	lj := acquireSync(t, l, false)
	l.done(lj)
	tick()
	waitFor(t, func() bool { return len(hook.progressLines("[progress] queue:")) >= 2 })
	lines := hook.progressLines("[progress] queue:")
	if last := lines[len(lines)-1]; !strings.Contains(last, "high=0") || !strings.Contains(last, "active=0") {
		t.Fatalf("финальная строка серии: %q", last)
	}
	// Простой — тишина.
	n := len(hook.progressLines("[progress] queue:"))
	tick()
	tick()
	if got := len(hook.progressLines("[progress] queue:")); got != n {
		t.Fatalf("в простое эмиссированы строки queue: было %d, стало %d", n, got)
	}
	close(stop)
	<-done
}

// TestFetchLanesYieldHookReturnsBeforeAnswer — задачи 2.2/2.3: хук,
// сработавший перед второй порцией 10 МиБ-джобы, возвращает errFetchYielded
// БЕЗ ответа ядру (только первая порция доставлена), без учёта done/failed
// и с возвратом буфера; повторный вызов доводит джобу до конца.
func TestFetchLanesYieldHookReturnsBeforeAnswer(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	data := patternBytes(10 << 20)
	backend.files["/file.bin"] = data
	if err := idx.Put(7, "/file.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	job := fetchJob(7, 0, int64(len(data)))

	checks := 0
	yld := func() bool {
		checks++
		return checks == 2 // перед второй порцией
	}
	err := handleFetchData(context.Background(), p, job, yld)
	if !errors.Is(err, errFetchYielded) {
		t.Fatalf("handleFetchData err = %v, ожидается errFetchYielded", err)
	}
	calls := store.transferCalls()
	if len(calls) != 1 {
		t.Fatalf("ответов до уступки = %d, ожидается 1 (первая порция)", len(calls))
	}
	if c := calls[0]; c.status != cfapi.StatusSuccess || c.offset != 0 || c.length != hydrationPortion {
		t.Errorf("первая порция: status=%#x offset=%d length=%d", uint32(c.status), c.offset, c.length)
	}
	if done := p.progress.hydrateDone.Load(); done != 0 {
		t.Errorf("уступка посчитана done: %d", done)
	}
	if failed := p.progress.hydrateFailed.Load(); failed != 0 {
		t.Errorf("уступка посчитана failed: %d", failed)
	}
	if active := p.progress.hydrateActive.Load(); active != 0 {
		t.Errorf("датчик активности не снят при уступке: %d", active)
	}
	if busy := p.bufs.Busy(); busy != 0 {
		t.Errorf("буфер порции не возвращён пулу: Busy=%d", busy)
	}

	// Повторное обслуживание (без хука) доводит джобу до конца.
	if err := handleFetchData(context.Background(), p, job); err != nil {
		t.Fatalf("повторное обслуживание: %v", err)
	}
	calls = store.transferCalls()
	if len(calls) != 3 {
		t.Fatalf("всего ответов = %d, ожидается 3 (уступившая пере-доставляет порции с начала)", len(calls))
	}
	for i, c := range calls[1:] {
		if c.status != cfapi.StatusSuccess {
			t.Errorf("порция %d повторного прогона: status=%#x", i, uint32(c.status))
		}
	}
	last := calls[2]
	if last.offset != hydrationPortion || last.length != int64(len(data))-hydrationPortion {
		t.Errorf("финальная порция: offset=%d length=%d, ожидается [%d,%d)", last.offset, last.length, hydrationPortion, len(data))
	}
	if done := p.progress.hydrateDone.Load(); done != 1 {
		t.Errorf("done = %d, ожидается 1", done)
	}
	if failed := p.progress.hydrateFailed.Load(); failed != 0 {
		t.Errorf("failed = %d, ожидается 0", failed)
	}
}

// TestFetchLanesFeederClassification — проводка классификации фидером:
// foreign-гигант → HIGH, self-гигант → LOW, self-мелкая → HIGH (решение
// кодера: len-правило работает при initiator=self для всех джоб живого
// трафика).
func TestFetchLanesFeederClassification(t *testing.T) {
	p, _, _, _, d := newFetchTestProvider(t)
	p.ownConnKey = cfapi.ConnectionKey{Internal: 1}
	l, _ := newTestLanes(t, 4, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.fetchLanesFeeder(ctx, d, l, stop)
	}()

	foreign := fetchJob(1, 0, 64<<20)
	foreign.ConnectionKey = cfapi.ConnectionKey{Internal: 2}
	if err := d.OnFetchData(foreign); err != nil {
		t.Fatalf("OnFetchData foreign: %v", err)
	}
	selfGiant := fetchJob(2, 0, 64<<20)
	selfGiant.ConnectionKey = p.ownConnKey
	if err := d.OnFetchData(selfGiant); err != nil {
		t.Fatalf("OnFetchData self giant: %v", err)
	}
	selfSmall := fetchJob(3, 0, 64<<10)
	selfSmall.ConnectionKey = p.ownConnKey
	if err := d.OnFetchData(selfSmall); err != nil {
		t.Fatalf("OnFetchData self small: %v", err)
	}
	waitDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(waitDeadline) {
		if s := l.snapshot(); s.high == 2 && s.low == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if s := l.snapshot(); s.high != 2 || s.low != 1 {
		t.Fatalf("классификация фидером: %+v, ожидается high=2 low=1", s)
	}
	close(stop)
	<-done
}

// TestFetchLanesLegacyMode — спека «legacy-режим»: без WithFetchLanes пул
// после Start работает по-прежнему (планировщика нет, джобы обслуживаются),
// sentinel и маркер очереди неактивны.
func TestFetchLanesLegacyMode(t *testing.T) {
	api := &fakeSyncRootAPI{registered: true}
	backend := &fakeBackend{dirs: map[string][]BackendEntry{"/": nil}}
	store := &fakeStore{local: map[string]bool{}, localReal: map[string]bool{}}
	dataBackend := &fakeFetchBackend{files: map[string][]byte{"/g.bin": patternBytes(64 << 10)}}
	idx, err := NewIndex(t.TempDir())
	if err != nil {
		t.Fatalf("NewIndex: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	if err := idx.Put(40, "/g.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	p := New(t.TempDir(), "lanes-legacy-vol", api, cfapi.NewDispatcher(cfapi.QueueOptions{FetchData: 4}))
	p.backend = backend
	p.store = store
	p.idx = idx
	p.fbackend = dataBackend
	p.retryDelay = time.Millisecond
	p.fetchWorkers = 2
	// Полосы не включались (дефолт) — как все существующие вызовы.

	if err := p.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if p.fetchLanesPtr.Load() != nil {
		t.Fatal("в legacy-режиме планировщик создан")
	}
	d := p.dispatch.(*cfapi.Dispatcher)
	for i := 0; i < 3; i++ {
		if err := d.OnFetchData(fetchJob(40, 0, 64<<10)); err != nil {
			t.Fatalf("OnFetchData(%d): %v", i, err)
		}
	}
	waitFor(t, func() bool { return len(store.transferCalls()) == 3 })
	if err := p.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

// TestFetchLanesStartStop100 — задача 3.3: 100 Start/Stop с включёнными
// полосами без утечки горутин; счётчики последнего планировщика в нуле;
// после Stop указателя нет.
func TestFetchLanesStartStop100(t *testing.T) {
	api := &fakeSyncRootAPI{registered: true}
	backend := &fakeBackend{dirs: map[string][]BackendEntry{"/": nil}}
	store := &fakeStore{local: map[string]bool{}, localReal: map[string]bool{}}
	dataBackend := &fakeFetchBackend{files: map[string][]byte{"/g.bin": patternBytes(64 << 10)}}
	idx, err := NewIndex(t.TempDir())
	if err != nil {
		t.Fatalf("NewIndex: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	if err := idx.Put(40, "/g.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	p := New(t.TempDir(), "lanes-cycle-vol", api, cfapi.NewDispatcher(cfapi.QueueOptions{FetchData: 4}))
	p.backend = backend
	p.store = store
	p.idx = idx
	p.fbackend = dataBackend
	p.retryDelay = time.Millisecond
	p.fetchWorkers = 2
	p.WithFetchLanes(true, filepath.Join(t.TempDir(), "hydration-paused"))

	baseline := runtime.NumGoroutine()
	for i := 0; i < 100; i++ {
		if err := p.Start(context.Background()); err != nil {
			t.Fatalf("Start #%d: %v", i, err)
		}
		l := p.fetchLanesPtr.Load()
		if l == nil {
			t.Fatalf("Start #%d: планировщик полос не создан", i)
		}
		if err := p.Stop(); err != nil {
			t.Fatalf("Stop #%d: %v", i, err)
		}
		if p.fetchLanesPtr.Load() != nil {
			t.Fatalf("Stop #%d: указатель планировщика не снят", i)
		}
		if s := l.snapshot(); s.high != 0 || s.low != 0 || s.active != 0 || s.paused {
			t.Fatalf("Stop #%d: счётчики не в нуле: %+v", i, s)
		}
	}
	// Воркеры/фидер/run завершились (wg.Wait в Stop) — горутины не текут.
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > baseline && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > baseline {
		t.Errorf("утечка горутин: было %d, стало %d", baseline, n)
	}
}
