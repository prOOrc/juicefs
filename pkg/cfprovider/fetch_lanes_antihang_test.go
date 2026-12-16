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

// Тесты антизависания полос (change add-fetch-worker-release-antihang,
// задачи 3.1–3.4): дедупликация перекрывающихся FETCH_DATA одного файла
// (правило трёх условий: тот же FileID, пересечение обязательных
// диапазонов, одинаковый класс размера 4 МиБ; HIGH не ждёт LOW; мелкая не
// ждёт гиганта), снятие блокировки после abandon, backoff файла после
// abandon/отвергнутых ответов (2/4/8 с, сброс по completed, TTL 10 мин,
// отказ чтения паузу не начинает), компенсация yielding при abandon.
// Паттерны — fetch_lanes_test.go (фейковые часы, acquireAsync); cldapi.dll
// не вызывается.
package cfprovider

import (
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// TestFetchLanesOverlapBlocked — спека «Перекрывающиеся FETCH_DATA одного
// файла не выполняются параллельно»: таблица правил трёх условий — та же
// полоса; HIGH ждёт HIGH; HIGH не ждёт LOW; мелкая не ждёт гиганта; без
// пересечения; чужой файл.
func TestFetchLanesOverlapBlocked(t *testing.T) {
	const MiB = int64(1) << 20
	// each: выполняемая R (fileID, off, len, admission length, self), ждущая
	// J, ожидание: true — J блокируется правилом, false — берётся.
	cases := []struct {
		name    string
		rFile   uint64
		rOff    int64
		rLen    int64
		rAdmit  int64
		rSelf   bool
		jFile   uint64
		jOff    int64
		jLen    int64
		jAdmit  int64
		jSelf   bool
		blocked bool
	}{
		{"та же полоса: гигант за гигантом перекрывается", 1, 0, 64 * MiB, 64 * MiB, true, 1, 0, 32 * MiB, 32 * MiB, true, true},
		{"HIGH ждёт выполняющуюся HIGH", 2, 0, 8 * MiB, 8 * MiB, false, 2, 0, 4 * MiB, 4 * MiB, false, true},
		{"HIGH не ждёт LOW", 3, 0, 64 * MiB, 64 * MiB, true, 3, 0, 32 * MiB, 32 * MiB, false, false},
		{"мелкая не ждёт гиганта", 4, 0, 64 * MiB, 64 * MiB, true, 4, 0, 4 << 10, 4 << 10, true, false},
		{"без пересечения диапазонов", 5, 0, 64 * MiB, 64 * MiB, true, 5, 64 * MiB, 8 * MiB, 8 * MiB, true, false},
		{"чужой файл не блокирует", 6, 0, 64 * MiB, 64 * MiB, true, 7, 0, 32 * MiB, 32 * MiB, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l, clock := newTestLanes(t, 2, nil)
			// Резерв под интерактив истёк: LOW-слоты без ограничений
			// (case 1 — две LOW-джобы на workers=2).
			clock.now = clock.now.Add(61 * time.Second)
			l.tick(clock.now)

			rJob := fetchJob(tc.rFile, tc.rOff, tc.rLen)
			l.admit(rJob, tc.rAdmit, tc.rSelf, false)
			running := acquireSync(t, l, false)
			if running.job.FileID != tc.rFile {
				t.Fatalf("выполняемая = %d, ожидается %d", running.job.FileID, tc.rFile)
			}

			jJob := fetchJob(tc.jFile, tc.jOff, tc.jLen)
			jJob.RequestKey = cfapiRequestKeyOf(tc.jFile)
			l.admit(jJob, tc.jAdmit, tc.jSelf, false)
			waiter := acquireAsync(l, false)
			if tc.blocked {
				assertBlockedAcquire(t, waiter, 150*time.Millisecond)
				// Освобождение выполняемой снимает блокировку правила.
				l.done(running)
				select {
				case r := <-waiter:
					if !r.ok || r.lj.job.FileID != tc.jFile {
						t.Fatalf("после done выполняемой получено %+v, ожидается джоба fileID=%d", r, tc.jFile)
					}
					l.done(r.lj)
				case <-time.After(3 * time.Second):
					t.Fatal("джоба не взята после снятия выполняемой")
				}
			} else {
				select {
				case r := <-waiter:
					if !r.ok || r.lj.job.FileID != tc.jFile {
						t.Fatalf("получено %+v, ожидается джоба fileID=%d (правило не должно блокировать)", r, tc.jFile)
					}
					l.done(r.lj)
				case <-time.After(3 * time.Second):
					t.Fatal("джоба не взята: правило блокирует сверх контракта")
				}
				l.done(running)
			}
		})
	}
}

// cfapiRequestKeyOf — уникальный RequestKey по fileID (ключи ответов).
func cfapiRequestKeyOf(fileID uint64) cfapi.RequestKey {
	return cfapi.RequestKey(9000 + fileID)
}

// TestFetchLanesOverlapReleasedByAbandon — спека «освобождение после
// abandon»: выполняемая джоба файла F оставлена (воркер вызвал done) —
// перекрывающаяся ждущая джоба файла F перестаёт блокироваться правилом.
func TestFetchLanesOverlapReleasedByAbandon(t *testing.T) {
	const MiB = int64(1) << 20
	l, clock := newTestLanes(t, 1, nil)
	clock.now = clock.now.Add(61 * time.Second)
	l.tick(clock.now)

	rJob := fetchJob(11, 0, 64*MiB)
	l.admit(rJob, 64*MiB, true, false)
	running := acquireSync(t, l, false)

	jJob := fetchJob(11, 0, 32*MiB)
	jJob.RequestKey = cfapiRequestKeyOf(11)
	l.admit(jJob, 32*MiB, true, false)
	waiter := acquireAsync(l, false)
	assertBlockedAcquire(t, waiter, 150*time.Millisecond)

	// Abandon: воркер покинул джобу — done снимает её с учёта дедупликации.
	l.done(running)
	select {
	case r := <-waiter:
		if !r.ok || r.lj.job.FileID != 11 {
			t.Fatalf("после abandon получено %+v, ожидается перекрывающаяся джоба fileID=11", r)
		}
		l.done(r.lj)
	case <-time.After(3 * time.Second):
		t.Fatal("перекрывающаяся джоба не взята после abandon выполняемой")
	}
}

// TestFetchLanesBackoffHoldsAndResets — спека «Backoff файла после abandon»:
// прогрессия 2/4/8 с по исходам abandon, сброс по completed, TTL 10 минут
// (фейковые часы l.now); джобы файла в паузе воркер не занимает.
func TestFetchLanesBackoffHoldsAndResets(t *testing.T) {
	const MiB = int64(1) << 20
	l, clock := newTestLanes(t, 2, nil)
	clock.now = clock.now.Add(61 * time.Second)
	l.tick(clock.now)

	// Прогрессия 2/4/8 с: три терминала abandon подряд — пауза удваивается
	// от базы до потолка; джобы файла в паузе не берутся, после срока
	// берётся тот же паркующийся воркер. Диапазоны не перекрываются —
	// изолируем backoff от дедупа.
	pauses := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second}
	offsets := []int64{0, 16 * MiB, 32 * MiB}
	for i, want := range pauses {
		l.noteOutcome(21, fetchOutcomeAbandoned)
		job := fetchJob(21, offsets[i], 8*MiB)
		job.RequestKey = cfapiRequestKeyOf(21)
		l.admit(job, 8*MiB, true, false)
		waiter := acquireAsync(l, false)
		// В паузе воркер не занимает (до срока — блокировка).
		clock.now = clock.now.Add(want - time.Second)
		l.tick(clock.now)
		assertBlockedAcquire(t, waiter, 100*time.Millisecond)
		// После срока джоба берётся тем же паркующимся воркером.
		clock.now = clock.now.Add(2 * time.Second)
		l.tick(clock.now)
		select {
		case r := <-waiter:
			if !r.ok || r.lj.job.FileID != 21 {
				t.Fatalf("итерация %d: получено %+v, ожидается джоба fileID=21", i, r)
			}
			l.done(r.lj)
		case <-time.After(3 * time.Second):
			t.Fatalf("итерация %d: джоба не взята после истечения паузы %s", i, want)
		}
	}

	// Сброс по completed: терминал completed файла снимает удержание.
	l.noteOutcome(21, fetchOutcomeOK)
	l.mu.Lock()
	_, held := l.backoff[21]
	l.mu.Unlock()
	if held {
		t.Fatal("терминал completed не снял паузу файла")
	}
	job := fetchJob(21, 48*MiB, 8*MiB)
	job.RequestKey = cfapiRequestKeyOf(21)
	l.admit(job, 8*MiB, true, false)
	got := acquireSync(t, l, false)
	if got.job.FileID != 21 {
		t.Fatalf("после completed джоба не взята: fileID=%d", got.job.FileID)
	}
	l.done(got)

	// TTL: серия старше 10 минут протухает — новый abandon начинает с базы
	// (2 с), а не с удвоения.
	l.noteOutcome(21, fetchOutcomeAbandoned) // серия: attempts=1, пауза 2 с
	clock.now = clock.now.Add(11 * time.Minute)
	l.noteOutcome(21, fetchOutcomeAbandoned) // запись старше TTL — новая серия
	l.mu.Lock()
	b := l.backoff[21]
	l.mu.Unlock()
	if b.attempts != 1 {
		t.Errorf("после TTL-протухания attempts = %d, ожидается 1 (новая серия с базы)", b.attempts)
	}
	if got := b.until.Sub(b.lastFailure); got != fetchBackoffBase {
		t.Errorf("пауза новой серии = %s, ожидается база %s", got, fetchBackoffBase)
	}
}

// TestFetchLanesBackoffNoHoldOnReadError — спека «отказ чтения не начинает
// паузу»: терминал с отказом чтения backend классифицируется
// fetchOutcomeOf (EIO — не abandon и не отвергнутый HRESULT → OK) и паузу
// не начинает, следующая джоба берётся сразу (ревью MINOR 9a: через
// fetchOutcomeOf, не прямым fetchOutcomeOK).
func TestFetchLanesBackoffNoHoldOnReadError(t *testing.T) {
	const MiB = int64(1) << 20
	p, _, _, _, _ := newFetchTestProvider(t)
	l, clock := newTestLanes(t, 2, nil)
	clock.now = clock.now.Add(61 * time.Second)
	l.tick(clock.now)

	// EIO-терминал: чтение не состоялось, ответ-отказ доставлен без
	// ошибочного HRESULT CfExecute — классификация исхода через
	// fetchOutcomeOf (тот же путь, что на живом терминале serveFetchJob).
	out := fetchOutcomeOf(newFetchRun(p, fetchJob(31, 0, 1<<20)), &fetchTerm{status: cfapi.StatusIODeviceError, errText: "input/output error"})
	if out != fetchOutcomeOK {
		t.Fatalf("fetchOutcomeOf(EIO) = %v, ожидается OK (пауза не начинается)", out)
	}
	l.noteOutcome(31, out)
	job := fetchJob(31, 0, 8*MiB)
	l.admit(job, 8*MiB, true, false)
	lj := acquireSync(t, l, false)
	if lj.job.FileID != 31 {
		t.Fatalf("получена джоба %+v, ожидается fileID=31 без паузы", lj.job.FileID)
	}
	l.mu.Lock()
	_, held := l.backoff[31]
	l.mu.Unlock()
	if held {
		t.Error("запись backoff начата отказом чтения backend")
	}
	l.done(lj)
}

// TestFetchLanesShouldYieldAfterDoneNoLeak — ревью MINOR 3 (зонд 3): воркер
// покинул джобу по abandon (done снял её с running) РАНЬШЕ, чем обработчик
// дошёл до shouldYield — уступки нет, yielding не растёт (инвариант I3),
// ждущая HIGH берётся.
func TestFetchLanesShouldYieldAfterDoneNoLeak(t *testing.T) {
	l, clock := newTestLanes(t, 1, func(c *fetchLanesConfig) {
		c.PreemptAfter = time.Second
	})
	clock.now = clock.now.Add(61 * time.Second)
	l.tick(clock.now)
	l.admit(fetchJob(51, 0, 64<<20), 64<<20, true, false) // self-гигант → LOW
	low := acquireSync(t, l, false)
	l.admit(fetchJob(52, 0, 1<<20), 1<<20, false, false) // ждущая HIGH
	clock.now = clock.now.Add(2 * time.Second)
	l.done(low) // воркер: errFetchAbandoned → lanes.done(lj) до shouldYield

	if l.shouldYield(low) {
		t.Fatal("shouldYield мёртвой джобы вернул true (уступка без владельца)")
	}
	l.mu.Lock()
	yielding, pending, running := l.yielding, low.yieldPending, len(l.running)
	l.mu.Unlock()
	if yielding != 0 || pending || running != 0 {
		t.Fatalf("после done+shouldYield: yielding=%d yieldPending=%v running=%d, ожидается 0/false/0 (утечки I3 нет)", yielding, pending, running)
	}
	lj := acquireSync(t, l, false)
	if lj.job.FileID != 52 {
		t.Fatalf("после abandon получена джоба fileID=%d, ожидается HIGH 52", lj.job.FileID)
	}
	l.done(lj)
}

// TestFetchLanesAgeTickSkipsOverlappedHead — ревью MINOR 9в: aging переносит
// только НЕперекрытую голову LOW (design.md D7): перекрытая выполняемой
// джобой голова остаётся в LOW, после терминала выполняемой — переносится.
func TestFetchLanesAgeTickSkipsOverlappedHead(t *testing.T) {
	const MiB = int64(1) << 20
	l, clock := newTestLanes(t, 2, func(c *fetchLanesConfig) {
		c.AgeAfter = 10 * time.Second
		c.HighGrace = -time.Second // резерв всегда: перенос — единственный путь в HIGH
	})
	l.admit(fetchJob(60, 0, 64*MiB), 64*MiB, true, false) // выполняемая: file 60 [0,64МиБ)
	running := acquireSync(t, l, false)
	l.admit(fetchJob(60, 0, 32*MiB), 32*MiB, true, false)      // голова LOW: перекрыта выполняемой
	l.admit(fetchJob(61, 64*MiB, 16*MiB), 16*MiB, true, false) // вторая LOW (не голова, не перекрыта)

	clock.now = clock.now.Add(11 * time.Second)
	l.tick(clock.now)
	if s := l.snapshot(); s.high != 0 || s.low != 2 {
		t.Fatalf("перекрытая голова перенесена в HIGH: %+v, ожидается high=0 low=2", s)
	}

	// Терминал выполняемой: правило перекрытия снято — голова переносится.
	l.done(running)
	l.tick(clock.now)
	s := l.snapshot()
	if s.high != 1 || s.low != 1 {
		t.Fatalf("после терминала выполняемой голова не перенесена: %+v, ожидается high=1 low=1", s)
	}
}

// TestFetchLanesYieldingCompensationOnAbandon — спека «счётчики полос
// симметричны»: оставленная джоба успела запросить уступку до abandon —
// yielding возвращается к значению до уступки компенсацией в done
// (design.md D5, инвариант I3).
func TestFetchLanesYieldingCompensationOnAbandon(t *testing.T) {
	const MiB = int64(1) << 20
	l, clock := newTestLanes(t, 1, func(c *fetchLanesConfig) {
		c.PreemptAfter = time.Second
	})
	clock.now = clock.now.Add(61 * time.Second)
	l.tick(clock.now)

	// Единственный воркер занят LOW-гигантом; ждущая HIGH старше
	// PreemptAfter — shouldYield даёт уступку (yielding++).
	lowJob := fetchJob(41, 0, 64*MiB)
	l.admit(lowJob, 64*MiB, true, false)
	low := acquireSync(t, l, false)
	l.admit(fetchJob(42, 0, 1*MiB), 1*MiB, false, false)
	clock.now = clock.now.Add(2 * time.Second)
	if !l.shouldYield(low) {
		t.Fatal("shouldYield = false, ожидается уступка ждущей HIGH")
	}
	l.mu.Lock()
	yielding := l.yielding
	pending := low.yieldPending
	l.mu.Unlock()
	if yielding != 1 || !pending {
		t.Fatalf("после shouldYield: yielding=%d yieldPending=%v, ожидается 1/true", yielding, pending)
	}

	// Abandon: воркер покинул уступить-цикл — done с компенсацией
	// возвращает yielding к исходному и снимает флаг.
	l.done(low)
	l.mu.Lock()
	yielding = l.yielding
	pending = low.yieldPending
	l.mu.Unlock()
	if yielding != 0 || pending {
		t.Fatalf("после done-компенсации: yielding=%d yieldPending=%v, ожидается 0/false", yielding, pending)
	}
	// Ждущая HIGH берётся (слот свободен, слота-уступки не требуется).
	lj := acquireSync(t, l, false)
	if lj.job.FileID != 42 {
		t.Fatalf("после abandon получена джоба fileID=%d, ожидается HIGH 42", lj.job.FileID)
	}
	l.done(lj)
}
