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
// Отметка «потребитель ушёл» и нейтрализация отвергнутых ответов после
// ухода потребителя (change fix-cfapi-backoff-after-interrupted-hydration):
// предикат и тексты записей, наблюдатель отмены, регистрация при старте
// пула, серия Rejected под отметкой и её контроли.
// Паттерны — fetch_lanes_test.go (фейковые часы, acquireAsync); cldapi.dll
// не вызывается.
package cfprovider

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus"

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
		clock.set(l, clock.now.Add(want-time.Second))
		l.tick(clock.now)
		assertBlockedAcquire(t, waiter, 100*time.Millisecond)
		// После срока джоба берётся тем же паркующимся воркером.
		clock.set(l, clock.now.Add(2*time.Second))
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

// TestFetchLanesBackoffEscalatesAfterRepeatedAbandons — амендимент D8
// (живой факт стенда 17.12, итерация 2 ревью: часы продвигаются между
// исходами — пауза + время выполнения джобы до abandon'а, как в реальном
// цикле): первые три abandon'а серии — быстрый ритм 2/4/8 с (кап 30 с,
// транзиентные зависания); с четвёртого кап удваивается — 60/120/240/480 с —
// и с восьмого ДЕРЖИТСЯ стабильно на потолке 10 минут: серия НЕ сбрасывается
// собственным потолком (ревью MAJOR-1: гвард серии и TTL считаются от КОНЦА
// паузы, не от lastFailure); один completed в середине — полный сброс серии,
// следующий abandon начинает с базы.
func TestFetchLanesBackoffEscalatesAfterRepeatedAbandons(t *testing.T) {
	l, clock := newTestLanes(t, 2, nil)
	want := []time.Duration{
		fetchBackoffBase,    // 1: 2 с
		4 * time.Second,     // 2: 4 с
		8 * time.Second,     // 3: 8 с (кап ещё 30 с)
		60 * time.Second,    // 4: кап удвоился
		120 * time.Second,   // 5
		240 * time.Second,   // 6
		480 * time.Second,   // 7
		fetchBackoffLongCap, // 8: потолок 10 минут
		fetchBackoffLongCap, // 9: серия переживает собственный потолок
		fetchBackoffLongCap, // 10
		fetchBackoffLongCap, // 11
		fetchBackoffLongCap, // 12: стабильный потолок, сброса на 2 с нет
	}
	for i, w := range want {
		l.noteOutcome(80, fetchOutcomeAbandoned)
		l.mu.Lock()
		b := l.backoff[80]
		l.mu.Unlock()
		if b.attempts != i+1 {
			t.Fatalf("abandon #%d: attempts = %d, ожидается %d", i+1, b.attempts, i+1)
		}
		if got := b.until.Sub(b.lastFailure); got != w {
			t.Fatalf("abandon #%d: пауза = %s, ожидается %s", i+1, got, w)
		}
		// Часы продвигаются: джоба берётся после истечения паузы, abandon —
		// через 30 с выполнения (реальный цикл постоянного висяка).
		clock.now = b.until.Add(30 * time.Second)
	}
	// Долгий кап удерживает файл в паузе: за минуту до конца 10-минутной
	// паузы (30 с после 12-го исхода — «джоба взята») джобы файла воркером
	// не берутся.
	l.mu.Lock()
	held := l.heldLocked(clock.now.Add(-time.Minute), 80)
	l.mu.Unlock()
	if !held {
		t.Fatal("файл со стабильным капом 10 минут не удерживается в паузе")
	}
	// completed в середине цикла — полный сброс серии.
	l.noteOutcome(80, fetchOutcomeOK)
	l.mu.Lock()
	_, held = l.backoff[80]
	l.mu.Unlock()
	if held {
		t.Fatal("completed не сбросил эскалированную серию")
	}
	l.noteOutcome(80, fetchOutcomeAbandoned)
	l.mu.Lock()
	b := l.backoff[80]
	l.mu.Unlock()
	if b.attempts != 1 || b.until.Sub(b.lastFailure) != fetchBackoffBase {
		t.Fatalf("после сброса: attempts=%d пауза=%s, ожидается 1/%s", b.attempts, b.until.Sub(b.lastFailure), fetchBackoffBase)
	}
}

// TestFetchLanesBackoffLongCapBeatsIdleTTL — амендимент D8, итерация 2:
// TTL-чистка считает от КОНЦА паузы — запись живёт до until + IdleTTL.
// Достижимые состояния: живая пауза (until в будущем) — переживает чистку;
// тишина дольше until + IdleTTL — вычищена; исход после такой тишины —
// новая серия с базы (attempts=1).
func TestFetchLanesBackoffLongCapBeatsIdleTTL(t *testing.T) {
	l, clock := newTestLanes(t, 2, nil)

	// Живой long-cap: серия из восьми abandon'ов с продвижением часов
	// (2/4/8/60/120/240/480 с, восьмой — 10 минут); в её пределах (until в
	// будущем) запись переживает чистку чужим исходом.
	wantPauses := []time.Duration{
		fetchBackoffBase, 4 * time.Second, 8 * time.Second,
		60 * time.Second, 120 * time.Second, 240 * time.Second, 480 * time.Second,
		fetchBackoffLongCap,
	}
	for i, w := range wantPauses {
		l.noteOutcome(73, fetchOutcomeAbandoned)
		l.mu.Lock()
		b := l.backoff[73]
		l.mu.Unlock()
		if b.until.Sub(b.lastFailure) != w {
			t.Fatalf("пауза %d-го исхода = %s, ожидается %s", i+1, b.until.Sub(b.lastFailure), w)
		}
		clock.now = b.until.Add(30 * time.Second)
	}
	l.mu.Lock()
	b := l.backoff[73]
	l.mu.Unlock()
	l.noteOutcome(72, fetchOutcomeOK) // чистка на исходе чужого файла
	l.mu.Lock()
	_, held := l.backoff[73]
	l.mu.Unlock()
	if !held {
		t.Fatal("запись с живой паузой (until в будущем) вычищена TTL-чисткой")
	}

	// Тишина: now > until + IdleTTL (пауза закончилась 15 минут назад при
	// последних исходах 25 минут назад — 10м пауза + 30с выполнения + тишина)
	// — запись вычищена.
	clock.now = b.until.Add(fetchBackoffIdleTTL).Add(5 * time.Minute)
	l.noteOutcome(72, fetchOutcomeOK)
	l.mu.Lock()
	_, held = l.backoff[73]
	l.mu.Unlock()
	if held {
		t.Fatal("запись не вычищена после until + IdleTTL тишины")
	}

	// Исход после долгой тишины — новая серия с базы (файл «зажил заново»).
	l.noteOutcome(73, fetchOutcomeAbandoned)
	l.mu.Lock()
	b = l.backoff[73]
	l.mu.Unlock()
	if b.attempts != 1 || b.until.Sub(b.lastFailure) != fetchBackoffBase {
		t.Fatalf("после тишины: attempts=%d пауза=%s, ожидается новая серия 1/%s", b.attempts, b.until.Sub(b.lastFailure), fetchBackoffBase)
	}
}

// attachLogCapture — хук журнала на Debug-уровне (как в avstall_test.go):
// восстановление Hooks/Level в t.Cleanup.
func attachLogCapture(t *testing.T) *logCapture {
	t.Helper()
	hook := &logCapture{}
	prevHooks, prevLevel := logger.Hooks, logger.Level
	logger.AddHook(hook)
	logger.SetLevel(logrus.DebugLevel)
	t.Cleanup(func() {
		logger.Hooks = prevHooks
		logger.SetLevel(prevLevel)
	})
	return hook
}

// warnLines — Warn-записи хука с подстрокой, целиком (проверка деталей
// терминальной FETCH_JOB: фаза и HRESULT).
func warnLines(h *logCapture, substr string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for i, m := range h.messages {
		if h.levels[i] == logrus.WarnLevel && strings.Contains(m, substr) {
			out = append(out, m)
		}
	}
	return out
}

// backoffOf — снимок записи паузы файла под l.mu (ok — запись есть).
func backoffOf(l *fetchLanes, fileID uint64) (fetchBackoff, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.backoff[fileID]
	return b, ok
}

// consumerGoneOf — момент отметки «потребитель ушёл» под l.mu (ok — отметка
// есть).
func consumerGoneOf(l *fetchLanes, fileID uint64) (time.Time, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	at, ok := l.consumerGone[fileID]
	return at, ok
}

// TestConsumerGoneCancel — чистый предикат отметки «потребитель ушёл»
// (сценарии «Отметка по отмене молодого задания», «Отметка не ставится по
// таймауту фильтра») и литералы констант: порог 45 с = 3/4 таймаута
// фильтра, срок отметки — 2 минуты.
func TestConsumerGoneCancel(t *testing.T) {
	if fetchConsumerGoneMaxAge != 45*time.Second {
		t.Fatalf("fetchConsumerGoneMaxAge = %s, ожидается 45 с", fetchConsumerGoneMaxAge)
	}
	if fetchConsumerGoneTTL != 2*time.Minute {
		t.Fatalf("fetchConsumerGoneTTL = %s, ожидается 2 минуты", fetchConsumerGoneTTL)
	}
	cases := []struct {
		name  string
		age   time.Duration
		flags uint32
		want  bool
	}{
		{"молодая отмена без флага", 3400 * time.Millisecond, 0, true},
		{"молодая отмена с флагом IO aborted", 10 * time.Second, 0x2, true},
		{"на 1 нс моложе порога", fetchConsumerGoneMaxAge - time.Nanosecond, 0, true},
		{"ровно порог", fetchConsumerGoneMaxAge, 0, false},
		{"таймаут фильтра без флага", 60 * time.Second, 0, false},
		{"таймаут фильтра с флагом IO timeout", 60 * time.Second, 0x1, false},
		{"флаг IO timeout при молодом задании", 3 * time.Second, 0x1, false},
		{"флаги IO timeout и IO aborted", 3 * time.Second, 0x1 | 0x2, false},
		{"отрицательный возраст", -time.Second, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := consumerGoneCancel(tc.age, tc.flags); got != tc.want {
				t.Fatalf("consumerGoneCancel(%s, %#x) = %t, ожидается %t", tc.age, tc.flags, got, tc.want)
			}
		})
	}
}

// TestFetchBackoffRecordTexts — золотые строки двух Debug-записей
// (design.md «Integration Points»): отметка и нейтрализация.
func TestFetchBackoffRecordTexts(t *testing.T) {
	if got := fetchBackoffMarkText(117795, 3375*time.Millisecond, 0); got != "FETCH_BACKOFF fileID=117795: consumer gone mark set (cancel age=3375ms flags=0x0)" {
		t.Fatalf("текст отметки = %q", got)
	}
	if got := fetchBackoffNeutralizedText(117795, 8050*time.Millisecond); got != "FETCH_BACKOFF fileID=117795: rejected outcome neutralized (consumer gone mark set 8.05s ago)" {
		t.Fatalf("текст нейтрализации = %q", got)
	}
	if got := fetchBackoffHeldNeutralizedText(117795, 1500*time.Millisecond); got != "FETCH_BACKOFF fileID=117795: rejected outcome neutralized (cancel held 1.5s ago)" {
		t.Fatalf("текст нейтрализации удержания = %q", got)
	}
}

// TestFetchLanesConsumerGoneObserver — сценарии «Отметка по отмене молодого
// задания» и «Отметка не ставится по таймауту фильтра» на уровне наблюдателя:
// молодая отмена с флагами 0x0/0x2 ставит отметку и пишет одну Debug-запись;
// отмена 60-секундного задания, флаг IO timeout, задания без FileID или без
// момента постановки и снятый планировщик отметки не ставят.
func TestFetchLanesConsumerGoneObserver(t *testing.T) {
	setup := func(t *testing.T) (*Provider, *fetchLanes, func(*cfapi.FetchDataJob, *cfapi.CancelFetchDataJob), *logCapture) {
		t.Helper()
		p, _, _, _, _ := newFetchTestProvider(t)
		p.WithFetchLanes(true, "")
		lanes := p.newFetchLanesIfEnabled()
		if lanes == nil {
			t.Fatal("планировщик полос не создан")
		}
		p.fetchLanesPtr.Store(lanes)
		return p, lanes, p.fetchLanesOnCancel(lanes), attachLogCapture(t)
	}

	t.Run("молодая отмена без флага ставит отметку", func(t *testing.T) {
		_, lanes, observe, hook := setup(t)
		hit := fetchJob(95, 0, 1<<20)
		hit.QueuedAt = time.Now().Add(-3400 * time.Millisecond)
		observe(hit, &cfapi.CancelFetchDataJob{Flags: 0})
		if _, marked := consumerGoneOf(lanes, 95); !marked {
			t.Fatal("молодая отмена без флага не поставила отметку")
		}
		if n := hook.count("FETCH_BACKOFF fileID=95: consumer gone mark set"); n != 1 {
			t.Fatalf("записей отметки = %d, ожидается 1", n)
		}
	})

	t.Run("молодая отмена с флагом IO aborted ставит отметку", func(t *testing.T) {
		_, lanes, observe, _ := setup(t)
		hit := fetchJob(95, 0, 1<<20)
		hit.QueuedAt = time.Now().Add(-10 * time.Second)
		observe(hit, &cfapi.CancelFetchDataJob{Flags: cfapi.CallbackCancelFlagIOAborted})
		if _, marked := consumerGoneOf(lanes, 95); !marked {
			t.Fatal("молодая отмена с флагом IO aborted не поставила отметку")
		}
	})

	t.Run("отмена 60-секундного задания отметки не ставит", func(t *testing.T) {
		_, lanes, observe, hook := setup(t)
		hit := fetchJob(95, 0, 1<<20)
		hit.QueuedAt = time.Now().Add(-60 * time.Second)
		observe(hit, &cfapi.CancelFetchDataJob{Flags: 0})
		observe(hit, &cfapi.CancelFetchDataJob{Flags: cfapi.CallbackCancelFlagIOTimeout})
		if _, marked := consumerGoneOf(lanes, 95); marked {
			t.Fatal("отмена 60-секундного задания поставила отметку")
		}
		if n := hook.count("consumer gone mark set"); n != 0 {
			t.Fatalf("записей отметки = %d, ожидается 0", n)
		}
	})

	t.Run("флаг IO timeout отметки не даёт при молодом задании", func(t *testing.T) {
		_, lanes, observe, _ := setup(t)
		hit := fetchJob(95, 0, 1<<20)
		hit.QueuedAt = time.Now().Add(-3 * time.Second)
		observe(hit, &cfapi.CancelFetchDataJob{Flags: cfapi.CallbackCancelFlagIOTimeout})
		if _, marked := consumerGoneOf(lanes, 95); marked {
			t.Fatal("отмена с флагом IO timeout поставила отметку")
		}
	})

	t.Run("без FileID или без момента постановки отметки нет", func(t *testing.T) {
		_, lanes, observe, _ := setup(t)
		noFile := fetchJob(95, 0, 1<<20)
		noFile.FileID = 0
		noFile.QueuedAt = time.Now().Add(-3 * time.Second)
		observe(noFile, &cfapi.CancelFetchDataJob{Flags: 0})
		noQueue := fetchJob(95, 0, 1<<20)
		observe(noQueue, &cfapi.CancelFetchDataJob{Flags: 0})
		if _, marked := consumerGoneOf(lanes, 95); marked {
			t.Fatal("отметка поставлена заданию без FileID или без момента постановки")
		}
	})

	t.Run("снятый планировщик отметки не ставит", func(t *testing.T) {
		p, lanes, observe, _ := setup(t)
		p.fetchLanesPtr.Store(nil) // Stop: указателя нет
		hit := fetchJob(95, 0, 1<<20)
		hit.QueuedAt = time.Now().Add(-3400 * time.Millisecond)
		observe(hit, &cfapi.CancelFetchDataJob{Flags: 0})
		if _, marked := consumerGoneOf(lanes, 95); marked {
			t.Fatal("наблюдатель пережил остановку пула и поставил отметку")
		}
	})
}

// TestFetchLanesTimeoutCancelDoesNotMark — сценарий 17.12 без изменений
// (якорь неизменности): таймаутная отмена (возраст 60 с, флаги 0x0 и 0x1)
// отметки не ставит, и пять отвергнутых ответов без отметки строят прежнюю
// серию 2/4/8/60/120 с.
func TestFetchLanesTimeoutCancelDoesNotMark(t *testing.T) {
	p, _, _, _, _ := newFetchTestProvider(t)
	p.WithFetchLanes(true, "")
	lanes := p.newFetchLanesIfEnabled()
	p.fetchLanesPtr.Store(lanes)

	hit := fetchJob(98, 0, 1<<20)
	hit.QueuedAt = time.Now().Add(-60 * time.Second)
	observe := p.fetchLanesOnCancel(lanes)
	observe(hit, &cfapi.CancelFetchDataJob{Flags: 0})
	observe(hit, &cfapi.CancelFetchDataJob{Flags: cfapi.CallbackCancelFlagIOTimeout})
	if _, marked := consumerGoneOf(lanes, 98); marked {
		t.Fatal("таймаутная отмена поставила отметку")
	}

	queued := time.Now().Add(-time.Second)
	want := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 60 * time.Second, 120 * time.Second}
	for i, w := range want {
		lanes.noteOutcome(98, fetchOutcomeRejected, queued)
		b, held := backoffOf(lanes, 98)
		if !held {
			t.Fatalf("исход #%d: запись паузы не создана (сценарий 17.12 должен остаться прежним)", i+1)
		}
		if b.attempts != i+1 {
			t.Fatalf("исход #%d: attempts = %d, ожидается %d", i+1, b.attempts, i+1)
		}
		if got := b.until.Sub(b.lastFailure); got != w {
			t.Fatalf("исход #%d: пауза = %s, ожидается %s", i+1, got, w)
		}
	}
}

// TestFetchLanesConsumerGoneNeutralizesRejectedSeries — сценарий «Серия
// отвергнутых ответов после ухода потребителя» (таймлайн W5ka на фейковых
// часах): отметка по отмене молодого задания, OK отменённой джобы, пять
// отвергнутых ответов заданий, поставленных до отметки, — записи паузы нет,
// каждая нейтрализация даёт одну Debug-запись; LOW-джоба повторного
// открытия берётся сразу.
func TestFetchLanesConsumerGoneNeutralizesRejectedSeries(t *testing.T) {
	const MiB = int64(1) << 20
	l, clock := newTestLanes(t, 2, nil)
	hook := attachLogCapture(t)
	// Резерв под интерактив истёк (как TestFetchLanesBackoffHoldsAndResets).
	clock.now = clock.now.Add(61 * time.Second)
	l.tick(clock.now)
	base := clock.now // аналог 18:57:07.15 — постановка джоб эпизода

	// 18:57:10.526 — отмена при возрасте джобы 3,4 с: отметка.
	clock.now = base.Add(3400 * time.Millisecond)
	l.noteConsumerGone(91, 3400*time.Millisecond, 0)
	// 18:57:18.502 — отменённая джоба ответила отменой: исход OK.
	clock.now = base.Add(11350 * time.Millisecond)
	l.noteOutcome(91, fetchOutcomeOK, base)
	// 18:57:18.576 … 18:57:19.361 — пять отвергнутых ответов заданий,
	// поставленных в очередь до отметки.
	for i := 1; i <= 5; i++ {
		clock.now = base.Add(time.Duration(11350+i*171) * time.Millisecond)
		l.noteOutcome(91, fetchOutcomeRejected, base)
	}
	clock.now = base.Add(12210 * time.Millisecond)

	if b, held := backoffOf(l, 91); held {
		t.Fatalf("запись backoff[91] с attempts=%d; acquireSync не вернул джобу за 3 с", b.attempts)
	}
	if n := hook.count("FETCH_BACKOFF fileID=91: rejected outcome neutralized"); n != 5 {
		t.Fatalf("записей нейтрализации = %d, ожидается 5", n)
	}
	if n := hook.count("consumer gone mark set (cancel age="); n != 1 {
		t.Fatalf("записей отметки = %d, ожидается 1", n)
	}

	// Повторное открытие (18:57:31.8): LOW-джоба файла берётся сразу.
	clock.now = base.Add(24650 * time.Millisecond)
	l.tick(clock.now)
	job := fetchJob(91, 187346944, 36<<20)
	job.RequestKey = cfapiRequestKeyOf(91)
	l.admit(job, 36<<20, true, false)
	lj := acquireSync(t, l, false)
	if lj.job.FileID != 91 {
		t.Fatalf("повторное открытие: получена джоба fileID=%d, ожидается 91", lj.job.FileID)
	}
	l.done(lj)
}

// TestFetchLanesRejectedSeriesWithoutMarkControl — сценарий «отвергнутый
// ответ без отметки начинает паузу» (контроль по таймлайну стенда F2): та же
// серия из пяти отвергнутых ответов БЕЗ отметки строит паузу 120 с;
// LOW-джоба файла блокирована до конца паузы и взята после неё.
func TestFetchLanesRejectedSeriesWithoutMarkControl(t *testing.T) {
	const MiB = int64(1) << 20
	l, clock := newTestLanes(t, 2, nil)
	clock.now = clock.now.Add(61 * time.Second)
	l.tick(clock.now)

	for i := 0; i < 5; i++ {
		l.noteOutcome(91, fetchOutcomeRejected)
	}
	b, held := backoffOf(l, 91)
	if !held {
		t.Fatal("серия отвергнутых ответов без отметки не создала запись паузы")
	}
	if b.attempts != 5 {
		t.Fatalf("attempts = %d, ожидается 5", b.attempts)
	}
	if got := b.until.Sub(b.lastFailure); got != 120*time.Second {
		t.Fatalf("пауза 5-го исхода = %s, ожидается 120 с", got)
	}

	// LOW-джоба файла: блокирована за 1 с до конца паузы, взята через 2 с
	// после неё (по tick).
	job := fetchJob(91, 64*MiB, 36<<20)
	job.RequestKey = cfapiRequestKeyOf(91)
	l.admit(job, 36<<20, true, false)
	waiter := acquireAsync(l, false)
	clock.set(l, b.until.Add(-time.Second))
	l.tick(clock.now)
	assertBlockedAcquire(t, waiter, 150*time.Millisecond)
	clock.set(l, b.until.Add(2*time.Second))
	l.tick(clock.now)
	select {
	case r := <-waiter:
		if !r.ok || r.lj.job.FileID != 91 {
			t.Fatalf("после паузы получено %+v, ожидается джоба fileID=91", r)
		}
		l.done(r.lj)
	case <-time.After(3 * time.Second):
		t.Fatal("джоба не взята после истечения паузы")
	}
}

// TestFetchLanesConsumerGoneOnlyBeforeMark — сценарий «Отметка действует
// только на задания до неё»: исход задания, поставленного в момент отметки,
// нейтрален; на 1 нс позже — учитывается (пауза 2 с); нулевой queuedAt —
// учитывается.
func TestFetchLanesConsumerGoneOnlyBeforeMark(t *testing.T) {
	l, clock := newTestLanes(t, 2, nil)
	clock.now = clock.now.Add(61 * time.Second)
	l.tick(clock.now)

	m := clock.now
	l.noteConsumerGone(91, time.Second, 0)

	// Ровно в момент отметки — нейтрален.
	l.noteOutcome(91, fetchOutcomeRejected, m)
	if b, held := backoffOf(l, 91); held {
		t.Fatalf("нейтральных исходов нет: attempts=%d после первого исхода", b.attempts)
	}

	// На 1 нс позже отметки — учитывается: пауза 2 с.
	l.noteOutcome(91, fetchOutcomeRejected, m.Add(time.Nanosecond))
	b, held := backoffOf(l, 91)
	if !held {
		t.Fatal("исход задания после отметки не учтён")
	}
	if b.attempts != 1 || b.until.Sub(b.lastFailure) != fetchBackoffBase {
		t.Fatalf("после первого учтённого исхода: attempts=%d пауза=%s, ожидается 1/%s", b.attempts, b.until.Sub(b.lastFailure), fetchBackoffBase)
	}

	// Нулевой queuedAt — учитывается (второй исход серии).
	l.noteOutcome(91, fetchOutcomeRejected)
	b, _ = backoffOf(l, 91)
	if b.attempts != 2 {
		t.Fatalf("исход с нулевым queuedAt не учтён: attempts=%d, ожидается 2", b.attempts)
	}
}

// TestFetchLanesAbandonedSeriesUnchangedByMark — сценарий «Отметка не меняет
// серию abandon» (якорь неизменности амендимента 17.12): при живой отметке
// пять abandon'ов заданий до отметки строят прежнюю серию 2/4/8/60/120 с.
func TestFetchLanesAbandonedSeriesUnchangedByMark(t *testing.T) {
	l, clock := newTestLanes(t, 2, nil)
	clock.now = clock.now.Add(61 * time.Second)
	l.tick(clock.now)

	m := clock.now
	l.noteConsumerGone(91, time.Second, 0)

	want := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 60 * time.Second, 120 * time.Second}
	before := m.Add(-time.Second)
	for i, w := range want {
		l.noteOutcome(91, fetchOutcomeAbandoned, before)
		b, held := backoffOf(l, 91)
		if !held {
			t.Fatalf("abandon #%d: запись паузы не создана", i+1)
		}
		if b.attempts != i+1 {
			t.Fatalf("abandon #%d: attempts = %d, ожидается %d", i+1, b.attempts, i+1)
		}
		if got := b.until.Sub(b.lastFailure); got != w {
			t.Fatalf("abandon #%d: пауза = %s, ожидается %s", i+1, got, w)
		}
	}
}

// TestFetchLanesOKClearsPauseUnderMark — сценарий «Успех снимает паузу и
// сохраняет отметку»: два abandon'а строят паузу; отметка; OK снимает запись
// паузы целиком, отметка жива; отвергнутый ответ задания до отметки после OK
// записи не создаёт (серия не начинается заново).
func TestFetchLanesOKClearsPauseUnderMark(t *testing.T) {
	l, clock := newTestLanes(t, 2, nil)
	clock.now = clock.now.Add(61 * time.Second)
	l.tick(clock.now)

	before := clock.now.Add(-time.Second)
	l.noteOutcome(91, fetchOutcomeAbandoned, before)
	l.noteOutcome(91, fetchOutcomeAbandoned, before)
	if b, held := backoffOf(l, 91); !held || b.attempts != 2 {
		t.Fatalf("серия двух abandon'ов: attempts=%d held=%t, ожидается 2/true", b.attempts, held)
	}

	l.noteConsumerGone(91, time.Second, 0)

	// OK снимает запись паузы целиком; отметка сохранена.
	l.noteOutcome(91, fetchOutcomeOK, before)
	if _, held := backoffOf(l, 91); held {
		t.Fatal("OK не снял запись паузы под отметкой")
	}
	if _, marked := consumerGoneOf(l, 91); !marked {
		t.Fatal("OK снял отметку «потребитель ушёл»")
	}

	// Отвергнутый ответ задания до отметки — нейтрален: записи нет.
	l.noteOutcome(91, fetchOutcomeRejected, before)
	if _, held := backoffOf(l, 91); held {
		t.Fatal("Rejected после OK создал запись")
	}
}

// TestFetchLanesHighLaneNotHeldAfterMark — сценарий «Серия отвергнутых
// ответов после ухода потребителя» (HIGH): после нейтрализованной серии
// явная джоба файла берётся из HIGH сразу — удержание на файл не действует.
func TestFetchLanesHighLaneNotHeldAfterMark(t *testing.T) {
	l, clock := newTestLanes(t, 2, nil)
	clock.now = clock.now.Add(61 * time.Second)
	l.tick(clock.now)
	base := clock.now

	clock.now = base.Add(3400 * time.Millisecond)
	l.noteConsumerGone(91, 3400*time.Millisecond, 0)
	clock.now = base.Add(11350 * time.Millisecond)
	l.noteOutcome(91, fetchOutcomeOK, base)
	for i := 1; i <= 5; i++ {
		clock.now = base.Add(time.Duration(11350+i*171) * time.Millisecond)
		l.noteOutcome(91, fetchOutcomeRejected, base)
	}

	// Явная джоба файла 4 МиБ (explicit → HIGH) берётся сразу.
	clock.now = base.Add(24650 * time.Millisecond)
	l.tick(clock.now)
	job := fetchJob(91, 0, 4<<20)
	l.admit(job, 4<<20, true, false, true)
	select {
	case r := <-acquireAsync(l, false):
		if !r.ok || r.lj.job.FileID != 91 {
			t.Fatalf("получено %+v, ожидается явная джоба fileID=91", r)
		}
		l.done(r.lj)
	case <-time.After(3 * time.Second):
		t.Fatal("джоба HIGH удержана")
	}
}

// TestFetchLanesConsumerGoneMarkTTL — сценарий «Срок отметки»: отвергнутый
// ответ задания до отметки нейтрален, пока отметка моложе 2 минут; после
// срока исход учитывается с базы, запись отметки вычищена.
func TestFetchLanesConsumerGoneMarkTTL(t *testing.T) {
	l, clock := newTestLanes(t, 2, nil)
	clock.now = clock.now.Add(61 * time.Second)
	l.tick(clock.now)

	m := clock.now
	l.noteConsumerGone(91, time.Second, 0)
	before := m.Add(-time.Second)

	// За 1 с до срока отметки исход нейтрален.
	clock.now = m.Add(fetchConsumerGoneTTL - time.Second)
	l.noteOutcome(91, fetchOutcomeRejected, before)
	if _, held := backoffOf(l, 91); held {
		t.Fatal("исход до истечения срока учтён")
	}

	// Через 1 с после срока — учитывается с базы; отметка вычищена.
	clock.now = m.Add(fetchConsumerGoneTTL + time.Second)
	l.noteOutcome(91, fetchOutcomeRejected, before)
	b, held := backoffOf(l, 91)
	if !held {
		t.Fatal("исход после истечения срока отметки не учтён")
	}
	if b.attempts != 1 || b.until.Sub(b.lastFailure) != fetchBackoffBase {
		t.Fatalf("после срока отметки: attempts=%d пауза=%s, ожидается 1/%s", b.attempts, b.until.Sub(b.lastFailure), fetchBackoffBase)
	}
	if _, marked := consumerGoneOf(l, 91); marked {
		t.Fatal("запись отметки не вычищена по TTL")
	}
}

// TestFetchLanesNeutralOutcomeKeepsExistingPause — свойства нейтрального
// исхода «не удлиняет и не снимает» (design.md D5, инвариант I3) на
// СУЩЕСТВУЮЩЕЙ серии: два abandon'а строят attempts=2 и паузу 4 с, отметка,
// затем отвергнутый ответ задания до отметки — запись на месте (ни удаления,
// ни роста attempts, ни сдвига until/lastFailure); LOW-джоба файла ждёт до
// прежнего until и берётся после него.
func TestFetchLanesNeutralOutcomeKeepsExistingPause(t *testing.T) {
	const MiB = int64(1) << 20
	l, clock := newTestLanes(t, 2, nil)
	clock.now = clock.now.Add(61 * time.Second)
	l.tick(clock.now)

	// Серия из двух abandon'ов: attempts=2, пауза 4 с.
	before := clock.now.Add(-time.Second)
	l.noteOutcome(99, fetchOutcomeAbandoned, before)
	l.noteOutcome(99, fetchOutcomeAbandoned, before)
	b0, held := backoffOf(l, 99)
	if !held || b0.attempts != 2 || b0.until.Sub(b0.lastFailure) != 4*time.Second {
		t.Fatalf("серия двух abandon'ов: attempts=%d пауза=%s held=%t, ожидается 2/4s/true", b0.attempts, b0.until.Sub(b0.lastFailure), held)
	}

	// Отметка (молодая отмена без флага IO timeout). Часы сдвинуты на 1 с
	// (припаркованных горутин ещё нет): иначе abandons и нейтральный исход
	// приходят в одно мгновение часов и проверка «lastFailure не сдвинут»
	// вырождается — мутация сдвига только lastFailure выживает.
	clock.set(l, clock.now.Add(time.Second))
	l.noteConsumerGone(99, time.Second, 0)

	// Отвергнутый ответ задания до отметки — нейтрален относительно
	// существующей серии.
	l.noteOutcome(99, fetchOutcomeRejected, before)
	b1, held := backoffOf(l, 99)
	if !held {
		t.Fatal("нейтральный исход снял существующую серию (мутация m25: delete)")
	}
	if b1.attempts != b0.attempts {
		t.Fatalf("нейтральный исход нарастил серию: attempts=%d, ожидается %d (мутация m27: attempts++)", b1.attempts, b0.attempts)
	}
	if !b1.until.Equal(b0.until) {
		t.Fatalf("нейтральный исход сдвинул паузу: until=%v, ожидается прежний %v", b1.until, b0.until)
	}
	if !b1.lastFailure.Equal(b0.lastFailure) {
		t.Fatalf("нейтральный исход сдвинул момент последнего исхода: %v, ожидается прежний %v", b1.lastFailure, b0.lastFailure)
	}

	// LOW-джоба файла: блокирована до конца прежней паузы, взята после неё.
	job := fetchJob(99, 0, 36<<20)
	job.RequestKey = cfapiRequestKeyOf(99)
	l.admit(job, 36<<20, true, false)
	waiter := acquireAsync(l, false)
	clock.set(l, b0.until.Add(-time.Second))
	l.tick(clock.now)
	assertBlockedAcquire(t, waiter, 150*time.Millisecond)
	clock.set(l, b0.until.Add(2*time.Second))
	l.tick(clock.now)
	select {
	case r := <-waiter:
		if !r.ok || r.lj.job.FileID != 99 {
			t.Fatalf("после паузы получено %+v, ожидается джоба fileID=99", r)
		}
		l.done(r.lj)
	case <-time.After(3 * time.Second):
		t.Fatal("джоба не взята после истечения прежней паузы")
	}
}

// TestFetchLanesConsumerGoneMarkRefresh — семантика «обновить» (design.md
// D4): повторная noteConsumerGone перезаписывает момент отметки, и
// нейтральность с её сроком считаются от ВТОРОЙ отметки — задание,
// поставленное между первой и второй отметками, нейтрально (поставлено не
// позже второй), а TTL отметки истекает по второй.
func TestFetchLanesConsumerGoneMarkRefresh(t *testing.T) {
	l, clock := newTestLanes(t, 2, nil)
	clock.now = clock.now.Add(61 * time.Second)
	l.tick(clock.now)

	m1 := clock.now
	l.noteConsumerGone(99, time.Second, 0)
	clock.set(l, clock.now.Add(30*time.Second))
	m2 := clock.now
	l.noteConsumerGone(99, time.Second, 0)
	mark, marked := consumerGoneOf(l, 99)
	if !marked || !mark.Equal(m2) {
		t.Fatalf("момент отметки = %v, ожидается второй отметке %v", mark, m2)
	}

	// Задание между отметками: позже первой, но не позже второй — нейтрально
	// именно от второй отметки (при отметке m1 исход был бы учтён).
	queued := m1.Add(10 * time.Second)
	l.noteOutcome(99, fetchOutcomeRejected, queued)
	if _, held := backoffOf(l, 99); held {
		t.Fatal("исход задания между отметками учтён — нейтральность не от второй отметки")
	}

	// Срок отметки — от второй: за 1 с до m2+TTL исход нейтрален.
	clock.set(l, m2.Add(fetchConsumerGoneTTL-time.Second))
	l.noteOutcome(99, fetchOutcomeRejected, queued)
	if _, held := backoffOf(l, 99); held {
		t.Fatal("исход до срока второй отметки учтён")
	}
	// Через 1 с после m2+TTL — учтён с базы, отметка вычищена.
	clock.set(l, m2.Add(fetchConsumerGoneTTL+time.Second))
	l.noteOutcome(99, fetchOutcomeRejected, queued)
	b, held := backoffOf(l, 99)
	if !held || b.attempts != 1 || b.until.Sub(b.lastFailure) != fetchBackoffBase {
		t.Fatalf("исход после срока второй отметки: attempts=%d пауза=%s held=%t, ожидается 1/%s/true", b.attempts, b.until.Sub(b.lastFailure), held, fetchBackoffBase)
	}
	if _, marked := consumerGoneOf(l, 99); marked {
		t.Fatal("запись отметки не вычищена по TTL от второй отметки")
	}
}

// TestFetchRejectedTerminalNeutralizedAfterConsumerGone — сквозной путь
// (handleFetchData → serveFetchJob → noteFetchOutcome): отвергнутый
// CfExecute (0x8007018e) терминала джобы с отметкой не строит паузу и даёт
// одну Debug-запись нейтрализации; контроль без отметки — пауза начата
// с базы.
func TestFetchRejectedTerminalNeutralizedAfterConsumerGone(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	data := patternBytes(1 << 20)
	backend.files["/file.bin"] = data
	if err := idx.Put(96, "/file.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	if err := idx.Put(97, "/file.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	p.store = &avRejectStore{fakeStore: store, rejects: map[int64]uint32{65536: hresultCancelResponseRejected}}
	p.WithFetchLanes(true, "")
	lanes := p.newFetchLanesIfEnabled()
	p.fetchLanesPtr.Store(lanes)
	hook := attachLogCapture(t)

	// Отметка наблюдателем: джоба поставлена 3 с назад, отмена без флага.
	job := fetchJob(96, 65536, 4096)
	job.QueuedAt = time.Now().Add(-3 * time.Second)
	p.fetchLanesOnCancel(lanes)(job, &cfapi.CancelFetchDataJob{Flags: 0})
	if _, marked := consumerGoneOf(lanes, 96); !marked {
		t.Fatal("наблюдатель не поставил отметку файла")
	}

	// Терминал: чтение успешно (монолит), CfExecute отверг ответ — Warn
	// FETCH_JOB phase=completed hresult=0x8007018e; паузы нет.
	if err := handleFetchData(context.Background(), p, job); err != nil {
		t.Fatalf("handleFetchData: %v", err)
	}
	// Терминальная запись (design.md, Testing): ровно одна Warn FETCH_JOB с
	// фазой completed (монолит, статус успеха) и кодом отвергнутого ответа.
	jobWarns := warnLines(hook, "FETCH_JOB fileID=96")
	if len(jobWarns) != 1 {
		t.Fatalf("Warn-записей FETCH_JOB fileID=96 = %d, ожидается 1", len(jobWarns))
	}
	if !strings.Contains(jobWarns[0], "phase=completed") || !strings.Contains(jobWarns[0], "hresult=0x8007018e") {
		t.Fatalf("терминал fileID=96 не содержит phase=completed и hresult=0x8007018e: %q", jobWarns[0])
	}
	if _, held := backoffOf(lanes, 96); held {
		t.Fatal("отметка стоит, запись паузы появилась")
	}
	if n := hook.count("FETCH_BACKOFF fileID=96: rejected outcome neutralized"); n != 1 {
		t.Fatalf("записей нейтрализации = %d, ожидается 1", n)
	}

	// Контроль без отметки: тот же отвергнутый терминал начинает серию.
	jobCtrl := fetchJob(97, 65536, 4096)
	jobCtrl.QueuedAt = time.Now().Add(-3 * time.Second)
	if err := handleFetchData(context.Background(), p, jobCtrl); err != nil {
		t.Fatalf("handleFetchData(контроль): %v", err)
	}
	b, held := backoffOf(lanes, 97)
	if !held {
		t.Fatal("контроль без отметки: запись паузы не создана")
	}
	if b.attempts != 1 || b.until.Sub(b.lastFailure) != fetchBackoffBase {
		t.Fatalf("контроль без отметки: attempts=%d пауза=%s, ожидается 1/%s", b.attempts, b.until.Sub(b.lastFailure), fetchBackoffBase)
	}

	// Проба после ответа — fire-and-forget горутина (fetch.go: без
	// NormalizedPath она завершается записью probe-ok). Дождаться финальных
	// записей обеих проб до выхода: t.Cleanup восстанавливает logger.Hooks
	// ПОСЛЕ последнего чтения хуков горутинами — без гонки под -race.
	waitFor(t, func() bool {
		return hook.count("fetch-phase=probe-ok")+hook.count("fetch-phase=probe-fail")+hook.count("fetch-phase=probe-skip") >= 2
	})
}

// TestFetchLanesConsumerGoneRegisteredAtStart — регистрация наблюдателя при
// старте пула (по образцу TestFetchLanesLegacyMode): адрес ровным диапазоном
// и остаток порционной доставки (вложенный диапазон) ставят отметку (флаг
// Cancel — только адресованной отмене), IO-таймаут отметки не даёт; в legacy
// FIFO наблюдателя нет — та же отмена проходит без паники.
func TestFetchLanesConsumerGoneRegisteredAtStart(t *testing.T) {
	api := &fakeSyncRootAPI{registered: true}
	backend := &fakeBackend{dirs: map[string][]BackendEntry{"/": nil}}
	store := &fakeStore{local: map[string]bool{}, localReal: map[string]bool{}}
	dataBackend := &fakeFetchBackend{files: map[string][]byte{
		"/a.bin": patternBytes(64 << 10),
		"/b.bin": patternBytes(64 << 10),
		"/c.bin": patternBytes(64 << 10),
	}}
	idx, err := NewIndex(t.TempDir())
	if err != nil {
		t.Fatalf("NewIndex: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	if err := idx.Put(92, "/a.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	if err := idx.Put(93, "/b.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	if err := idx.Put(94, "/c.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	p := New(t.TempDir(), "lanes-cgon-vol", api, cfapi.NewDispatcher(cfapi.QueueOptions{FetchData: 4}))
	p.backend = backend
	p.store = store
	p.idx = idx
	p.retryDelay = time.Millisecond
	p.fetchWorkers = 2
	p.WithFetchLanes(true, filepath.Join(t.TempDir(), "hydration-paused"))
	release := make(chan struct{})
	p.fbackend = &stalledFetchBackend{inner: dataBackend, release: release}
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})

	if err := p.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	lanes := p.fetchLanesPtr.Load()
	if lanes == nil {
		t.Fatal("планировщик полос не создан при старте пула")
	}
	d := p.dispatch.(*cfapi.Dispatcher)

	// Файл 92: адресованная отмена ровным диапазоном молодого задания —
	// отметка и флаг Cancel.
	job92 := fetchJob(92, 0, 64<<10)
	if err := d.OnFetchData(job92); err != nil {
		t.Fatalf("OnFetchData(92): %v", err)
	}
	waitFor(t, func() bool { return dataBackend.opens() >= 1 })
	if err := d.OnCancelFetchData(&cfapi.CancelFetchDataJob{TransferKey: job92.TransferKey, FileOffset: 0, Length: 64 << 10, Flags: 0}); err != nil {
		t.Fatalf("OnCancelFetchData(92): %v", err)
	}
	if _, marked := consumerGoneOf(lanes, 92); !marked {
		t.Fatal("отметки нет — наблюдатель не зарегистрирован")
	}
	if !job92.Cancel.Load() {
		t.Fatal("адресованная отмена не поставила флаг Cancel")
	}

	// Файл 93: отмена остатком порционной доставки (диапазон вложен, не
	// равен) — отметка есть, флаг Cancel не поставлен.
	job93 := fetchJob(93, 0, 64<<10)
	if err := d.OnFetchData(job93); err != nil {
		t.Fatalf("OnFetchData(93): %v", err)
	}
	waitFor(t, func() bool { return dataBackend.opens() >= 2 })
	if err := d.OnCancelFetchData(&cfapi.CancelFetchDataJob{TransferKey: job93.TransferKey, FileOffset: 8 << 10, Length: 56 << 10, Flags: 0}); err != nil {
		t.Fatalf("OnCancelFetchData(93): %v", err)
	}
	if _, marked := consumerGoneOf(lanes, 93); !marked {
		t.Fatal("отмена остатка порционной доставки не поставила отметку")
	}
	if job93.Cancel.Load() {
		t.Fatal("вложенный диапазон поставил флаг Cancel (адресом не является)")
	}

	// Файл 94: отмена с флагом IO timeout — отметки нет.
	job94 := fetchJob(94, 0, 64<<10)
	if err := d.OnFetchData(job94); err != nil {
		t.Fatalf("OnFetchData(94): %v", err)
	}
	if err := d.OnCancelFetchData(&cfapi.CancelFetchDataJob{TransferKey: job94.TransferKey, FileOffset: 0, Length: 64 << 10, Flags: cfapi.CallbackCancelFlagIOTimeout}); err != nil {
		t.Fatalf("OnCancelFetchData(94): %v", err)
	}
	if _, marked := consumerGoneOf(lanes, 94); marked {
		t.Fatal("отмена с флагом IO timeout поставила отметку")
	}

	close(release)
	if err := p.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	// Legacy FIFO (полосы не включались): планировщика нет, та же отмена
	// остатком порционной доставки — без паники.
	p2 := New(t.TempDir(), "lanes-cgon-legacy-vol", &fakeSyncRootAPI{registered: true}, cfapi.NewDispatcher(cfapi.QueueOptions{FetchData: 4}))
	p2.backend = &fakeBackend{dirs: map[string][]BackendEntry{"/": nil}}
	p2.store = &fakeStore{local: map[string]bool{}, localReal: map[string]bool{}}
	p2.idx = idx
	p2.fbackend = &fakeFetchBackend{files: map[string][]byte{"/a.bin": patternBytes(64 << 10)}}
	p2.retryDelay = time.Millisecond
	p2.fetchWorkers = 1
	if err := p2.Start(context.Background()); err != nil {
		t.Fatalf("Start(legacy): %v", err)
	}
	if p2.fetchLanesPtr.Load() != nil {
		t.Fatal("в legacy-режиме планировщик создан")
	}
	d2 := p2.dispatch.(*cfapi.Dispatcher)
	jobL := fetchJob(92, 0, 64<<10)
	if err := d2.OnFetchData(jobL); err != nil {
		t.Fatalf("OnFetchData(legacy): %v", err)
	}
	if err := d2.OnCancelFetchData(&cfapi.CancelFetchDataJob{TransferKey: jobL.TransferKey, FileOffset: 8 << 10, Length: 56 << 10, Flags: 0}); err != nil {
		t.Fatalf("OnCancelFetchData(legacy): %v", err)
	}
	if err := p2.Stop(); err != nil {
		t.Fatalf("Stop(legacy): %v", err)
	}
}

// TestFetchRejectedTerminalNeutralizedAfterHeldCancel — сценарии «Повторный
// запрос не строит паузу», «Отметка действует сверх отметки «потребитель
// ушёл»», «Нейтральный исход не меняет существующую серию», «Срок отметки»,
// «Legacy FIFO» (change fix-cfapi-avstall-reject-after-hold): живая отметка
// «отмена удержана» делает отвергнутый исход джобы файла нейтральным —
// запись backoff не трогается, одна Debug-запись; сама удержанная джоба
// (поставленная до отметки) нейтральна тоже; по истечении срока и в legacy
// FIFO — действующие правила (по образцу
// TestFetchRejectedTerminalNeutralizedAfterConsumerGone).
func TestFetchRejectedTerminalNeutralizedAfterHeldCancel(t *testing.T) {
	// heldLanes — провайдер с полосами и хранилищем, отвергающим смещение
	// 65536 (терминал hrFail 0x8007018e без отмены).
	heldLanes := func(t *testing.T, fileID uint64) (*Provider, *fetchLanes, *fakeClock, *logCapture) {
		t.Helper()
		p, backend, store, idx, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		backend.files["/file.bin"] = patternBytes(1 << 20)
		if err := idx.Put(fileID, "/file.bin"); err != nil {
			t.Fatalf("index put: %v", err)
		}
		p.store = &avRejectStore{fakeStore: store, rejects: map[int64]uint32{65536: hresultCancelResponseRejected}}
		p.WithFetchLanes(true, "")
		lanes := p.newFetchLanesIfEnabled()
		p.fetchLanesPtr.Store(lanes)
		return p, lanes, fc, attachLogCapture(t)
	}
	rejectedJob := func(fileID uint64, queuedAt time.Time) *cfapi.FetchDataJob {
		job := fetchJob(fileID, 65536, 4096)
		job.QueuedAt = queuedAt
		return job
	}
	// waitProbes — дождаться финальных записей FETCH-проб до конца подтеста
	// (проба — fire-and-forget горутина: без ожидания её Debug-запись гонится
	// с восстановлением хука в Cleanup — как в
	// TestFetchRejectedTerminalNeutralizedAfterConsumerGone).
	waitProbes := func(t *testing.T, hook *logCapture, want int) {
		t.Helper()
		waitFor(t, func() bool {
			return hook.count("fetch-phase=probe-ok")+hook.count("fetch-phase=probe-fail")+hook.count("fetch-phase=probe-skip") >= want
		})
	}

	t.Run("задание позже отметки — нейтрален", func(t *testing.T) {
		p, lanes, _, hook := heldLanes(t, 113)
		p.noteWholeFileCancelHeld(113)

		// Задание поставлено позже любой отметки «потребитель ушёл» (тех
		// нет вовсе) — единственная причина нейтральности — удержание.
		if err := handleFetchData(context.Background(), p, rejectedJob(113, time.Now().Add(-time.Second))); err != nil {
			t.Fatalf("handleFetchData: %v", err)
		}
		if _, held := backoffOf(lanes, 113); held {
			t.Fatal("отвергнутый исход при живой отметке удержания начал серию паузы")
		}
		if n := hook.count("FETCH_BACKOFF fileID=113: rejected outcome neutralized (cancel held 0s ago)"); n != 1 {
			t.Fatalf("записей нейтрализации = %d, ожидается 1", n)
		}
		if n := hook.count("consumer gone mark set"); n != 0 {
			t.Errorf("записей отметки «потребитель ушёл» = %d, ожидается 0", n)
		}
		waitProbes(t, hook, 1)
	})

	t.Run("сама удержанная джоба — нейтрален", func(t *testing.T) {
		p, lanes, _, hook := heldLanes(t, 113)
		// Джоба поставлена ДО отметки (возраст 4 с): различие по моменту
		// постановки сделало бы её учитываемой — действует отметка (D4).
		job := rejectedJob(113, time.Now().Add(-4*time.Second))
		p.noteWholeFileCancelHeld(113)

		if err := handleFetchData(context.Background(), p, job); err != nil {
			t.Fatalf("handleFetchData: %v", err)
		}
		if _, held := backoffOf(lanes, 113); held {
			t.Fatal("отвергнутый исход удержанной джобы начал серию паузы")
		}
		if n := hook.count("rejected outcome neutralized (cancel held"); n != 1 {
			t.Fatalf("записей нейтрализации = %d, ожидается 1", n)
		}
		waitProbes(t, hook, 1)
	})

	t.Run("существующая серия не изменена, completed снимает", func(t *testing.T) {
		p, lanes, _, hook := heldLanes(t, 113)
		p.noteWholeFileCancelHeld(113)
		lanes.noteOutcome(113, fetchOutcomeAbandoned)
		lanes.noteOutcome(113, fetchOutcomeAbandoned)
		b0, held := backoffOf(lanes, 113)
		if !held || b0.attempts != 2 {
			t.Fatalf("серия после двух abandon: held=%t attempts=%d, ожидается true/2", held, b0.attempts)
		}

		// Отвергнутый терминал при живой отметке серию не меняет.
		if err := handleFetchData(context.Background(), p, rejectedJob(113, time.Now().Add(-time.Second))); err != nil {
			t.Fatalf("handleFetchData: %v", err)
		}
		b1, held := backoffOf(lanes, 113)
		if !held {
			t.Fatal("запись паузы удалена отвергнутым исходом")
		}
		if b1.attempts != b0.attempts || !b1.until.Equal(b0.until) {
			t.Fatalf("серия изменена отвергнутым исходом: attempts=%d→%d until=%v→%v, ожидается без изменений",
				b0.attempts, b1.attempts, b0.until, b1.until)
		}
		if n := hook.count("rejected outcome neutralized (cancel held"); n != 1 {
			t.Errorf("записей нейтрализации = %d, ожидается 1", n)
		}

		// completed при живой отметке — действующее «успех снимает паузу».
		jobOK := fetchJob(113, 262144, 4096) // смещение вне rejects — ответ успешен
		jobOK.QueuedAt = time.Now()
		if err := handleFetchData(context.Background(), p, jobOK); err != nil {
			t.Fatalf("handleFetchData(completed): %v", err)
		}
		if _, held := backoffOf(lanes, 113); held {
			t.Fatal("completed-терминал при живой отметке не снял запись паузы")
		}
		waitProbes(t, hook, 2)
	})

	t.Run("срок отметки истёк — исход учитывается", func(t *testing.T) {
		p, lanes, fc, hook := heldLanes(t, 113)
		p.noteWholeFileCancelHeld(113)
		fc.advance(wholeFileCancelHeldTTL)

		if err := handleFetchData(context.Background(), p, rejectedJob(113, time.Now().Add(-time.Second))); err != nil {
			t.Fatalf("handleFetchData: %v", err)
		}
		b, held := backoffOf(lanes, 113)
		if !held {
			t.Fatal("запись паузы не создана после истечения отметки")
		}
		if b.attempts != 1 || b.until.Sub(b.lastFailure) != fetchBackoffBase {
			t.Errorf("серия attempts=%d пауза=%s, ожидается 1/%s", b.attempts, b.until.Sub(b.lastFailure), fetchBackoffBase)
		}
		if n := hook.count("cancel held"); n != 0 {
			t.Errorf("записей cancel held = %d, ожидается 0 (отметка истекла)", n)
		}
		waitProbes(t, hook, 1)
	})

	t.Run("legacy FIFO — нейтрализации нет", func(t *testing.T) {
		p, backend, store, idx, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		backend.files["/file.bin"] = patternBytes(1 << 20)
		if err := idx.Put(114, "/file.bin"); err != nil {
			t.Fatalf("index put: %v", err)
		}
		p.store = &avRejectStore{fakeStore: store, rejects: map[int64]uint32{65536: hresultCancelResponseRejected}}
		hook := attachLogCapture(t)
		p.noteWholeFileCancelHeld(114)

		if err := handleFetchData(context.Background(), p, rejectedJob(114, time.Now().Add(-time.Second))); err != nil {
			t.Fatalf("handleFetchData: %v", err)
		}
		if p.fetchLanesPtr.Load() != nil {
			t.Fatal("планировщик полос опубликован в legacy-режиме")
		}
		if n := hook.count("FETCH_BACKOFF"); n != 0 {
			t.Errorf("записей FETCH_BACKOFF = %d, ожидается 0 (legacy FIFO)", n)
		}
		waitProbes(t, hook, 1)
	})

	t.Run("задание без момента постановки — нейтрален", func(t *testing.T) {
		p, lanes, _, hook := heldLanes(t, 113)
		p.noteWholeFileCancelHeld(113)

		// Нулевой QueuedAt (задание вне диспетчера): нейтрализация не зависит
		// от момента постановки (сценарий «Отметка действует сверх отметки
		// „потребитель ушёл“», альтернатива «заданию без известного момента»).
		if err := handleFetchData(context.Background(), p, rejectedJob(113, time.Time{})); err != nil {
			t.Fatalf("handleFetchData: %v", err)
		}
		if _, held := backoffOf(lanes, 113); held {
			t.Fatal("отвергнутый исход задания без момента постановки начал серию паузы")
		}
		if n := hook.count("rejected outcome neutralized (cancel held"); n != 1 {
			t.Fatalf("записей нейтрализации = %d, ожидается 1", n)
		}
		waitProbes(t, hook, 1)
	})

	t.Run("обе отметки живы — одна строка cancel held", func(t *testing.T) {
		p, lanes, _, hook := heldLanes(t, 113)
		// Реальная отметка «потребитель ушёл» наблюдателем отмены (своя
		// Debug-запись consumer gone mark set — одна, до терминала).
		cgJob := rejectedJob(113, time.Now().Add(-3*time.Second))
		p.fetchLanesOnCancel(lanes)(cgJob, &cfapi.CancelFetchDataJob{Flags: 0})
		if _, marked := consumerGoneOf(lanes, 113); !marked {
			t.Fatal("наблюдатель не поставил отметку «потребитель ушёл»")
		}
		p.noteWholeFileCancelHeld(113)

		// Отвергнутый терминал задания, поставленного до отметки «потребитель
		// ушёл» (без раннего возврата сработало бы и её правило): при живых обеих отметках выводится одна строка — cancel held
		// (более частная причина); нейтрализация consumer gone и запись series
		// не появляются, серия не начата.
		if err := handleFetchData(context.Background(), p, rejectedJob(113, time.Now().Add(-time.Second))); err != nil {
			t.Fatalf("handleFetchData: %v", err)
		}
		if _, held := backoffOf(lanes, 113); held {
			t.Fatal("отвергнутый исход при обеих отметках начал серию паузы")
		}
		if n := hook.count("rejected outcome neutralized (cancel held"); n != 1 {
			t.Fatalf("записей нейтрализации cancel held = %d, ожидается 1", n)
		}
		if n := hook.count("rejected outcome neutralized (consumer gone"); n != 0 {
			t.Errorf("записей нейтрализации consumer gone = %d, ожидается 0 (одна строка на терминал — cancel held)", n)
		}
		if n := hook.count("consumer gone mark set"); n != 1 {
			t.Errorf("записей consumer gone mark set = %d, ожидается 1 (только от наблюдателя)", n)
		}
		waitProbes(t, hook, 1)
	})

	t.Run("исход Abandoned при живой отметке — серия растёт", func(t *testing.T) {
		p, lanes, _, hook := heldLanes(t, 113)
		p.noteWholeFileCancelHeld(113)
		lanes.noteOutcome(113, fetchOutcomeAbandoned)
		b0, held := backoffOf(lanes, 113)
		if !held || b0.attempts != 1 {
			t.Fatalf("серия после abandon: held=%t attempts=%d, ожидается true/1", held, b0.attempts)
		}

		// Abandoned-терминал (часы прогресса, ответ отменой на остаток) при
		// живой отметке: нейтрализация — только отвергнутый исход (J4),
		// abandon учитывается в серии — как прежде.
		job := rejectedJob(113, time.Now().Add(-time.Second))
		run := newFetchRun(p, job)
		run.mu.Lock()
		run.abandoned = true
		run.mu.Unlock()
		term := &fetchTerm{status: cfapi.StatusCloudFileRequestCanceled}
		p.noteFetchOutcome(job, run, term)

		b1, held := backoffOf(lanes, 113)
		if !held {
			t.Fatal("запись паузы удалена abandon-исходом")
		}
		if b1.attempts != b0.attempts+1 {
			t.Fatalf("серия после abandon-исхода: attempts=%d→%d, ожидается рост на 1", b0.attempts, b1.attempts)
		}
		if n := hook.count("rejected outcome neutralized"); n != 0 {
			t.Errorf("записей нейтрализации = %d, ожидается 0 (abandon не нейтрален)", n)
		}
	})
}
