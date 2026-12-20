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

// Юнит-контракт бюджетов зависших вызовов и потолка Stop (change
// cfapi-ingest-read-deadline, design.md §6, тесты 1–13b). Стиль: блокирующие
// фейки с каналами entered/release (по образцу slowAnswerStore), бюджеты и
// stopWait — инъекционные поля, без time.Sleep для упорядочивания; верхние
// границы — не меньше 5× бюджета. Прогон с -race. Живых фейков cldapi.dll
// нет — DLL-вызовы только в интеграции.
package cfprovider

import (
	"context"
	"errors"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// ---------------------------------------------------------------------------
// Примитив (тесты 1–5).
// ---------------------------------------------------------------------------

// TestCallWithBudgetReturnsResult — тест 1: вызов вернулся до бюджета —
// результат и ошибка переданы вызвавшему, late не вызван.
func TestCallWithBudgetReturnsResult(t *testing.T) {
	var lateCalled atomic.Bool
	v, err := callWithBudget(context.Background(), 5*time.Second, func() (int, error) {
		return 42, errFake("boom")
	}, func(int, error) {
		lateCalled.Store(true)
	})
	if v != 42 {
		t.Errorf("результат = %d, ожидается 42", v)
	}
	if err == nil || err.Error() != "boom" {
		t.Errorf("ошибка = %v, ожидается boom", err)
	}
	if lateCalled.Load() {
		t.Error("late вызван при возврате до бюджета")
	}
}

// TestCallWithBudgetAbandonsAndLateOwnsResult — тест 2: после бюджета —
// errBudget; после release late вызван ровно один раз с результатом вызова.
func TestCallWithBudgetAbandonsAndLateOwnsResult(t *testing.T) {
	release := make(chan struct{})
	lateC := make(chan callOutcome[int], 1)
	v, err := callWithBudget(context.Background(), 30*time.Millisecond, func() (int, error) {
		<-release
		return 7, nil
	}, func(n int, rerr error) {
		lateC <- callOutcome[int]{v: n, err: rerr}
	})
	if !errors.Is(err, errBudget) {
		t.Fatalf("ошибка = %v, ожидается errBudget", err)
	}
	if v != 0 {
		t.Errorf("результат отдан вызвавшему после бюджета: %d", v)
	}
	close(release)
	select {
	case r := <-lateC:
		if r.v != 7 || r.err != nil {
			t.Errorf("late получил (%d, %v), ожидается (7, nil)", r.v, r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("late не вызван после release")
	}
}

// TestCallWithBudgetHandoffRace — тест 3: 200 итераций возврата на границе
// бюджета — владение ровно одно: либо вызвавший получил результат (late не
// вызывается никогда), либо late получил его ровно один раз.
func TestCallWithBudgetHandoffRace(t *testing.T) {
	ctx := context.Background()
	for i := 0; i < 200; i++ {
		release := make(chan struct{})
		// Граница бюджета: возврат вызова в окне [0, 2мс] вокруг бюджета
		// 1мс — часть итераций возвращается на самой границе (handoff под
		// мьютексом проверяется с обеих сторон).
		d := time.Duration(rand.Int63n(int64(2 * time.Millisecond)))
		time.AfterFunc(d, func() { close(release) })
		var lateOnce atomic.Int32
		v, err := callWithBudget(ctx, time.Millisecond, func() (int, error) {
			<-release
			return 1, nil
		}, func(int, error) {
			lateOnce.Add(1)
		})
		callerGot := err == nil
		if callerGot {
			if v != 1 {
				t.Fatalf("итерация %d: результат искажён: %d", i, v)
			}
			if n := lateOnce.Load(); n != 0 {
				t.Fatalf("итерация %d: результат у двух владельцев (late=%d)", i, n)
			}
			continue
		}
		if !errors.Is(err, errBudget) {
			t.Fatalf("итерация %d: неожиданная ошибка %v", i, err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for lateOnce.Load() == 0 && time.Now().Before(deadline) {
			runtime.Gosched()
		}
		if n := lateOnce.Load(); n != 1 {
			t.Fatalf("итерация %d: результат не достался никому (late=%d)", i, n)
		}
	}
}

// TestCallWithBudgetCtxCancel — тест 4: отмена ctx раньше бюджета —
// ctx.Err() вызвавшему; результат после release достаётся late.
func TestCallWithBudgetCtxCancel(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{})
	lateC := make(chan callOutcome[int], 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Отмена после входа вызова (канал entered — упорядочивание без sleep).
	go func() {
		<-entered
		cancel()
	}()
	v, err := callWithBudget(ctx, time.Hour, func() (int, error) {
		close(entered)
		<-release
		return 9, nil
	}, func(n int, rerr error) {
		lateC <- callOutcome[int]{v: n, err: rerr}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ошибка = %v, ожидается context.Canceled", err)
	}
	if v != 0 {
		t.Errorf("результат отдан вызвавшему при отмене: %d", v)
	}
	close(release)
	select {
	case r := <-lateC:
		if r.v != 9 || r.err != nil {
			t.Errorf("late получил (%d, %v), ожидается (9, nil)", r.v, r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("late не вызван после release")
	}
}

// TestCallWithBudgetNoLeak — тест 5: горутина вызова выходит после late
// (late — её последнее действие; завершение late — выход горутины).
func TestCallWithBudgetNoLeak(t *testing.T) {
	release := make(chan struct{})
	goroutineDone := make(chan struct{})
	_, _ = callWithBudget(context.Background(), 20*time.Millisecond, func() (int, error) {
		<-release
		return 0, nil
	}, func(int, error) {
		close(goroutineDone)
	})
	close(release)
	select {
	case <-goroutineDone:
	case <-time.After(5 * time.Second):
		t.Fatal("горутина вызова не вышла после late")
	}
}

// ---------------------------------------------------------------------------
// Бюджет открытия (тесты 6–7) и бюджет чтения (тест 8).
// ---------------------------------------------------------------------------

// TestIngestOpenBudgetHangNoRetry — тест 6 (спека «Зависший вызов
// открытия»): ingestOpenLocal вызван 1 раз, исход errSourceStuck за бюджет;
// запись реестра (путь, open) жива; OpUpload в журнале; после release файл
// удаляем — хендл закрыт (поздний возврат: close в late).
func TestIngestOpenBudgetHangNoRetry(t *testing.T) {
	p, _, _, _, _, j, _ := notifyJournalTestProvider(t)
	p.ingestOpenBudget = 80 * time.Millisecond
	local := filepath.Join(p.root, "hung-open.txt")
	data := []byte("hung open")
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	task := ingestTask{fsPath: "/hung-open.txt", local: local, key: "/hung-open.txt"}
	release := make(chan struct{})
	var opens atomic.Int64
	prev := ingestOpenLocal
	defer func() { ingestOpenLocal = prev }()
	ingestOpenLocal = func(name string) (*os.File, error) {
		opens.Add(1)
		<-release // CfOpenFileWithOplock-морфология: вызов не возвращается
		return os.Open(name)
	}
	done := make(chan error, 1)
	go func() {
		done <- p.runIngest(context.Background(), task)
	}()
	waitFor(t, func() bool { return opens.Load() == 1 })
	select {
	case err := <-done:
		if !errors.Is(err, errSourceStuck) {
			t.Fatalf("runIngest = %v, ожидается errSourceStuck", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("задача не завершилась после бюджета открытия")
	}
	if n := opens.Load(); n != 1 {
		t.Errorf("вызовов открытия = %d, ожидается 1 (без ретраев)", n)
	}
	if !p.ingestStuckGate(task.key) {
		t.Fatal("запись реестра (путь, open) не поставлена")
	}
	if live := p.ingestStuckLive(task.key); len(live) != 1 || live[0].phase != ingestPhaseOpen {
		t.Fatalf("запись реестра = %+v, ожидается ровно одна с фазой open", live)
	}
	ops := j.Ops()
	if len(ops) != 1 || ops[0].Type != OpUpload || ops[0].Path != task.fsPath {
		t.Fatalf("журнал = %+v, ожидается upload %s", ops, task.fsPath)
	}
	if _, blocked := blockedEntryOf(p, task.key); !blocked {
		t.Error("кулдаун пути не активен после stuck-исхода")
	}
	// Поздний возврат: release → late закрывает дескриптор и снимает запись.
	close(release)
	waitFor(t, func() bool { return !p.ingestStuckGate(task.key) })
	// Дескриптор закрыт: на Windows файл с открытым хендлом не удаляется.
	if err := os.Remove(local); err != nil {
		t.Errorf("файл не удалён после late — дескриптор не закрыт: %v", err)
	}
}

// TestIngestOpenBusyRetriesUnchanged — тест 7 (спека «Мгновенный отказ
// открытия»): занято обрабатывается как раньше — ingestOpenAttempts попыток,
// исход errSourceBlocked, запись реестра зависших вызовов не создаётся.
func TestIngestOpenBusyRetriesUnchanged(t *testing.T) {
	p, _, _, _, _, j, _ := notifyJournalTestProvider(t)
	local := filepath.Join(p.root, "busy-quick.txt")
	if err := os.WriteFile(local, []byte("busy"), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	task := ingestTask{fsPath: "/busy-quick.txt", local: local, key: "/busy-quick.txt"}
	opens, restoreOpen := stubIngestOpen(func(name string) (*os.File, error) {
		return nil, sharingOpenErr(name)
	})
	defer restoreOpen()
	if err := p.runIngest(context.Background(), task); !errors.Is(err, errSourceBlocked) {
		t.Fatalf("runIngest = %v, ожидается errSourceBlocked", err)
	}
	if n := opens.Load(); n != ingestOpenAttempts {
		t.Errorf("вызовов открытия = %d, ожидается %d", n, ingestOpenAttempts)
	}
	if p.ingestStuckGate(task.key) {
		t.Error("запись реестра зависших вызовов создана при занятом источнике")
	}
	if n := len(j.Ops()); n != 1 {
		t.Errorf("журнал = %d записей, ожидается 1 (OpUpload)", n)
	}
}

// TestIngestReadBudgetStuckSource — тест 8 (спека «Зависшая порция
// чтения»): источник без данных (os.Pipe); исход errSourceStuck за бюджет;
// дескриптор не закрывается задачей (ownedFile), OpUpload в журнале; после
// закрытия писателя запись снята и дескриптор закрыт (late).
func TestIngestReadBudgetStuckSource(t *testing.T) {
	p, backend, _, _, _, j, _ := notifyJournalTestProvider(t)
	p.ingestReadBudget = 80 * time.Millisecond
	local := filepath.Join(p.root, "stuck-read.txt")
	if err := os.WriteFile(local, []byte("data"), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	task := ingestTask{fsPath: "/stuck-read.txt", local: local, key: "/stuck-read.txt"}
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	defer pw.Close()
	defer pr.Close()
	prev := ingestOpenLocal
	defer func() { ingestOpenLocal = prev }()
	ingestOpenLocal = func(name string) (*os.File, error) {
		return pr, nil // источник без данных: ReadFull блокируется
	}
	if err := p.runIngest(context.Background(), task); !errors.Is(err, errSourceStuck) {
		t.Fatalf("runIngest = %v, ожидается errSourceStuck", err)
	}
	if got := backend.content(task.fsPath); len(got) != 0 {
		t.Errorf("порция доехала до Pwrite: %d байт", len(got))
	}
	if !p.ingestStuckGate(task.key) {
		t.Fatal("запись реестра (путь, read) не поставлена")
	}
	if live := p.ingestStuckLive(task.key); len(live) != 1 || live[0].phase != ingestPhaseRead {
		t.Fatalf("запись реестра = %+v, ожидается ровно одна с фазой read", live)
	}
	ops := j.Ops()
	if len(ops) != 1 || ops[0].Type != OpUpload || ops[0].Path != task.fsPath {
		t.Fatalf("журнал = %+v, ожидается upload %s", ops, task.fsPath)
	}
	// Закрытие писателя — ReadFull вернёт EOF, late закроет дескриптор
	// ровно один раз и снимет запись (задача ушла с MarkAbandoned).
	if err := pw.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}
	waitFor(t, func() bool { return !p.ingestStuckGate(task.key) })
	buf := make([]byte, 1)
	if _, rerr := pr.Read(buf); !errors.Is(rerr, os.ErrClosed) {
		t.Errorf("чтение после late = %v, ожидается os.ErrClosed (дескриптор закрыт late'ом)", rerr)
	}
}

// ---------------------------------------------------------------------------
// Бюджет финализации (тест 9) и реестр (тесты 10–11).
// ---------------------------------------------------------------------------

// TestIngestFinalizeBudgetStuckSetInSync — тест 9 (спека «SetInSync не
// возвращается в задаче выгрузки»): блокирующий SetInSync — задача-отказ за
// бюджет; хвост (idx.Put, счётчик успешных) не выполнен; вторая задача
// пропущена без вызовов (гейт реестра); после release задача пути
// завершается без новых операций журнала.
func TestIngestFinalizeBudgetStuckSetInSync(t *testing.T) {
	p, _, store, _, idx, j, log := notifyJournalTestProvider(t)
	p.ingestFinalizeBudget = 80 * time.Millisecond
	clock := newFakeClock(time.Unix(0, 0))
	p.clock = clock
	local := filepath.Join(p.root, "stuck-fin.txt")
	if err := os.WriteFile(local, []byte("finalize stuck"), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	// Путь — плейсхолдер вне in-sync (модель): финализация идёт по ветке SetInSync.
	store.setStandard(local, cfapi.InSyncStateNotInSync)
	task := ingestTask{fsPath: "/stuck-fin.txt", local: local, key: "/stuck-fin.txt"}
	gate := make(chan struct{})
	store.mu.Lock()
	store.setSyncGate = gate
	store.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		done <- p.runIngest(context.Background(), task)
	}()
	waitFor(t, func() bool { return logHas(log, "insync-entered:"+local) })
	select {
	case err := <-done:
		if !errors.Is(err, errSourceStuck) {
			t.Fatalf("runIngest = %v, ожидается errSourceStuck", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("задача не завершилась после бюджета финализации")
	}
	// Хвост не выполнен: idx.Put нет, счётчик успешных не растёт.
	if _, ok := idx.LookupPath(task.fsPath); ok {
		t.Error("idx.Put выполнен после stuck-исхода")
	}
	if n := p.progress.ingestDone.Load(); n != 0 {
		t.Errorf("счётчик успешных = %d, ожидается 0", n)
	}
	ops := j.Ops()
	if len(ops) != 1 || ops[0].Type != OpUpload || ops[0].Path != task.fsPath {
		t.Fatalf("журнал = %+v, ожидается upload %s", ops, task.fsPath)
	}
	if _, blocked := blockedEntryOf(p, task.key); !blocked {
		t.Error("кулдаун пути не активен после stuck-исхода")
	}
	// Вторая задача пропущена без вызовов: истечение кулдауна по фейковым
	// часам → гейт реестра (живая запись finalize) переносит задачу.
	clock.advance(ingestBlockedCooldown + time.Second)
	if err := p.runIngest(context.Background(), task); !errors.Is(err, errSourceStuck) {
		t.Fatalf("вторая задача = %v, ожидается errSourceStuck (гейт реестра)", err)
	}
	if n := logCount(log, "insync-entered:"); n != 1 {
		t.Errorf("вызовов SetInSync после гейта = %d, ожидается 1 (нуль новых)", n)
	}
	if n := len(j.Ops()); n != 1 {
		t.Errorf("журнал после гейта = %d записей, ожидается 1 (дедуп)", n)
	}
	// Release: поздний возврат завершает SetInSync оставленной горутины
	// (дескриптор закрывает сама функция, E7) и снимает запись реестра.
	close(gate)
	waitFor(t, func() bool { return !p.ingestStuckGate(task.key) })
	// Задача пути после снятия записи выполняется: состояние уже in-sync
	// (поздний SetInSync завершился) — skip без единого нового вызова.
	// Намерение журнала при этом СНИМАЕТСЯ (change fix-cfapi-replay-idempotency,
	// спека «Намерение выгрузки в журнале», сценарий «Пропуск гейтом»).
	if err := p.runIngest(context.Background(), task); err != nil {
		t.Fatalf("runIngest после release = %v, ожидается nil", err)
	}
	if n := len(j.Ops()); n != 0 {
		t.Errorf("журнал после восстановления = %d записей, ожидается 0 (гейт снял намерение)", n)
	}
}

// TestIngestStuckRegistryOnePerPathPhase — тест 10 (спека «Вторая задача
// зависшего пути»): ingest на пути с живой записью finalize — в полёте
// ровно один вызов; повторная отметка той же фазы второй записи не
// добавляет; гейт отклоняет задачу пути до вызова SetInSync.
func TestIngestStuckRegistryOnePerPathPhase(t *testing.T) {
	p, _, store, _, _, _, log := notifyJournalTestProvider(t)
	p.ingestFinalizeBudget = 80 * time.Millisecond
	local := filepath.Join(p.root, "one-per-key.txt")
	if err := os.WriteFile(local, []byte("x"), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	store.setStandard(local, cfapi.InSyncStateNotInSync)
	task := ingestTask{fsPath: "/one-per-key.txt", local: local, key: "/one-per-key.txt"}
	gate := make(chan struct{})
	store.mu.Lock()
	store.setSyncGate = gate
	store.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		done <- p.runIngest(context.Background(), task)
	}()
	waitFor(t, func() bool { return logHas(log, "insync-entered:"+local) })
	if err := <-done; !errors.Is(err, errSourceStuck) {
		t.Fatalf("runIngest = %v, ожидается errSourceStuck", err)
	}
	if live := p.ingestStuckLive(task.key); len(live) != 1 || live[0].phase != ingestPhaseFinalize {
		t.Fatalf("записи реестра = %+v, ожидается ровно одна (finalize)", live)
	}
	// Повторная отметка той же фазы (морфология: задача + применитель на
	// одном пути) живую запись не дублирует.
	p.ingestStuckMark(task.key, ingestPhaseFinalize, false)
	if live := p.ingestStuckLive(task.key); len(live) != 1 {
		t.Fatalf("записей после повторной отметки = %d, ожидается 1", len(live))
	}
	if !p.ingestStuckGate(task.key) {
		t.Fatal("гейт реестра не видит живую запись")
	}
	close(gate)
	waitFor(t, func() bool { return !p.ingestStuckGate(task.key) })
	if n := logCount(log, "insync-entered:"); n != 1 {
		t.Errorf("вызовов SetInSync = %d, ожидается ровно 1 (второй отклонён гейтом)", n)
	}
}

// TestIngestStuckRegistryLazyTTLClear — тест 11 (спека «Истечение TTL»):
// запись старше ingestStuckTTL считается истёкшей при обращении (гейт) и
// снимается лениво; до срока — жива.
func TestIngestStuckRegistryLazyTTLClear(t *testing.T) {
	p, _, _, _, _, _, _ := notifyJournalTestProvider(t)
	clock := newFakeClock(time.Unix(0, 0))
	p.clock = clock
	key := "/ttl.txt"
	p.ingestStuckMark(key, ingestPhaseRead, false)
	if !p.ingestStuckGate(key) {
		t.Fatal("запись не жива сразу после отметки")
	}
	clock.advance(ingestStuckTTL - time.Minute)
	if !p.ingestStuckGate(key) {
		t.Fatal("запись снята раньше TTL")
	}
	clock.advance(2 * time.Minute) // суммарно больше ingestStuckTTL
	if p.ingestStuckGate(key) {
		t.Fatal("истёкшая запись не снята при обращении к гейту")
	}
	if live := p.ingestStuckSnapshot(); len(live) != 0 {
		t.Fatalf("снимок реестра после TTL = %+v, ожидается пусто", live)
	}
}

// ---------------------------------------------------------------------------
// Гейт расхождения in-sync плейсхолдера: бюджет сброса и гард реестра
// (change insync-size-mismatch-gate, design.md §3/§6 G9-G10).
// ---------------------------------------------------------------------------

// TestRunIngestInSyncResetBudgetTimeoutStillUploads — G9 (спека «Сброс не
// уложился в бюджет», в том числе под живым чужим оплоком): блокирующий
// сброс — Warn insync_reset_failed, задача НЕ прерывается: выгрузка
// доносит контент, финализация возвращает in-sync; запись stuck-реестра
// сбросом НЕ ставится (реестр — для фаз выгрузки), гейт реестра после
// задачи путь не держит.
func TestRunIngestInSyncResetBudgetTimeoutStillUploads(t *testing.T) {
	p, backend, store, fstore, idx, log := newIngestTestProvider(t)
	p.ingestFinalizeBudget = 80 * time.Millisecond
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	const name = "gate9.txt"
	const uploaded, edited = 10, 23
	entry, local := gateDivergedInSyncSetup(t, p, backend, fstore, idx, store, name, uploaded, edited)
	gatePrimeLister(lister, "/", entry)
	task := ingestTask{fsPath: "/" + name, local: local, key: "/" + name}
	gate := make(chan struct{})
	store.mu.Lock()
	store.setSyncStateGate = gate
	store.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		done <- p.runIngest(context.Background(), task)
	}()
	waitFor(t, func() bool { return logHas(log, "insync-state-entered:"+local) })
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runIngest = %v, ожидается nil (неуспех сброса не прерывает задачу)", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("задача не завершилась после бюджета сброса")
	}
	if n := hook.count("[insync_reset_failed]"); n != 1 {
		t.Errorf("маркеров insync_reset_failed = %d, ожидается 1", n)
	}
	// выгрузка после неудачного сброса: запись уже в backend — ветка
	// OpenWrite (Create отвечает EEXIST)
	if !logHas(log, "open:/"+name) {
		t.Error("выгрузки после неудачного сброса нет (open в opLog не зафиксирован)")
	}
	if n := len(store.setSyncs); n != 1 {
		t.Errorf("SetInSync (финализация) = %d, ожидается 1", n)
	}
	if p.ingestStuckGate(task.key) {
		t.Error("сброс поставил запись stuck-реестра (реестр — только для фаз выгрузки)")
	}
	close(gate) // отпустить оставленную горутину сброса
}

// TestRunIngestInSyncPathInStuckRegistryNoResetAttempt — G10 (design.md §6,
// R4): путь жив в реестре зависших вызовов (любая фаза) — попытки сброса
// нет (поздний брошенный SetInSync поверх нашего NotInSync законсервировал
// бы расхождение: late снял бы запись, а эффект применён фильтром); маркер
// insync_reset_failed с причиной в логе; задача переносится гейтом реестра
// как прежде (errSourceStuck).
func TestRunIngestInSyncPathInStuckRegistryNoResetAttempt(t *testing.T) {
	p, backend, store, fstore, idx, log := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	const name = "gate10.txt"
	const uploaded, edited = 10, 23
	entry, local := gateDivergedInSyncSetup(t, p, backend, fstore, idx, store, name, uploaded, edited)
	gatePrimeLister(lister, "/", entry)
	task := ingestTask{fsPath: "/" + name, local: local, key: "/" + name}
	p.ingestStuckMark(task.key, ingestPhaseOpen, false) // живая запись реестра — вручную

	if err := p.runIngest(context.Background(), task); !errors.Is(err, errSourceStuck) {
		t.Fatalf("runIngest = %v, ожидается errSourceStuck (гейт реестра переносит задачу)", err)
	}
	if resets := store.setSyncStateCalls(); len(resets) != 0 {
		t.Errorf("сбросы in-sync = %+v, ожидается 0 (гард реестра)", resets)
	}
	if n := logCount(log, "create:/"+name); n != 1 {
		t.Errorf("creates = %d, ожидается 1 (только выгрузка фикстуры)", n)
	}
	if n := hook.count("[insync_reset_failed]"); n != 1 {
		t.Errorf("маркеров insync_reset_failed = %d, ожидается 1", n)
	}
	if n := hook.count("in-sync reset skipped: stuck registry live"); n != 1 {
		t.Errorf("строки гейта с причиной «stuck registry live» в логе нет (%d)", n)
	}
}

// ---------------------------------------------------------------------------
// Потолок Stop (тесты 12, 12b, 13).
// ---------------------------------------------------------------------------

// stopCapWait — инъецированный потолок Stop теста 12 (drain = 100мс, фаза A
// = 300мс; бюджеты воркеров 1ч — закрыть Stop мог только гард).
const stopCapWait = 400 * time.Millisecond

// newStopCapProvider — запущенный провайдер для теста 12: budgets 1ч
// (освободить Stop мог только гард), stopWait инъецирован, istore/ibackend
// подменные (без обращений к cldapi.dll и meta), журнал подключён. Start без
// data path (backend/idx ставятся после Start) — в p.wg только горутины,
// добавленные тестом.
func newStopCapProvider(t *testing.T) (*Provider, *Journal, *fakeIngestStore, *opLog) {
	t.Helper()
	j, err := NewJournal(t.TempDir())
	if err != nil {
		t.Fatalf("NewJournal: %v", err)
	}
	t.Cleanup(func() { _ = j.Close() })
	log := &opLog{}
	p := New(t.TempDir(), "stop-cap", &fakeSyncRootAPI{registered: true}, nil)
	p.journal = j
	p.istore = newFakeIngestStore(log)
	p.ingestOpenBudget = time.Hour
	p.ingestReadBudget = time.Hour
	p.ingestFinalizeBudget = time.Hour
	p.stopWait = stopCapWait
	if err := p.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	// После Start (Start без data path не запускает фоновых воркеров —
	// в p.wg только горутины теста); backend нужен циклу чтения (Create),
	// idx — хвосту финализации.
	p.ibackend = newFakeIngestBackend(log)
	idx, err := NewIndex(t.TempDir())
	if err != nil {
		t.Fatalf("NewIndex: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	p.idx = idx
	return p, j, p.istore.(*fakeIngestStore), log
}

// runStuckWorker — запустить задачу выгрузки как горутину в p.wg (тест 12:
// зависший воркер под потолком Stop).
func runStuckWorker(p *Provider, task ingestTask) <-chan error {
	done := make(chan error, 1)
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		done <- p.runIngest(context.Background(), task)
	}()
	return done
}

// assertStopCapWindow — двусторонняя граница теста 12: Stop вернулся не
// раньше конца фазы A (stopWait−drain — воркер завис, раньше не мог) и не
// позднее stopWait+1с (спека «Потолок завершения Stop»).
func assertStopCapWindow(t *testing.T, elapsed time.Duration) {
	t.Helper()
	drain := stopCapWait / 4
	if elapsed < stopCapWait-drain {
		t.Errorf("Stop вернулся слишком рано: %s < фазы A %s", elapsed.Truncate(time.Millisecond), (stopCapWait - drain).Truncate(time.Millisecond))
	}
	if elapsed > stopCapWait+time.Second {
		t.Errorf("Stop превысил потолок: %s > %s", elapsed.Truncate(time.Millisecond), (stopCapWait + time.Second).Truncate(time.Millisecond))
	}
}

// TestStopCapWithStuckWorker — тест 12, таблица по трём фазам (design.md
// §6): Stop с зависшим в фазе open/read/finalize воркером возвращается в
// окне потолка, пишет ровно одно Warn [ingest_stop_cap] со снимком реестра
// нужной фазы, OpUpload остаётся в журнале; после release фейка новых
// операций журнала нет, запись снята.
func TestStopCapWithStuckWorker(t *testing.T) {
	t.Run("open", func(t *testing.T) {
		p, j, _, _ := newStopCapProvider(t)
		hook := &logCapture{}
		logger.AddHook(hook)
		local := filepath.Join(p.root, "cap-open.txt")
		if err := os.WriteFile(local, []byte("x"), 0o644); err != nil {
			t.Fatalf("write local: %v", err)
		}
		task := ingestTask{fsPath: "/cap-open.txt", local: local, key: "/cap-open.txt"}
		release := make(chan struct{})
		var opens atomic.Int64
		prev := ingestOpenLocal
		defer func() { ingestOpenLocal = prev }()
		ingestOpenLocal = func(name string) (*os.File, error) {
			opens.Add(1)
			<-release
			return os.Open(name)
		}
		done := runStuckWorker(p, task)
		waitFor(t, func() bool { return opens.Load() == 1 })
		started := time.Now()
		if err := p.Stop(); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		assertStopCapWindow(t, time.Since(started))
		if n := hook.count("[ingest_stop_cap]"); n != 1 {
			t.Errorf("Warn [ingest_stop_cap] = %d, ожидается 1", n)
		}
		live := p.ingestStuckLive(task.key)
		if len(live) != 1 || live[0].phase != ingestPhaseOpen || !live[0].byStop {
			t.Fatalf("снимок реестра = %+v, ожидается (open, по Stop)", live)
		}
		assertStuckJournal(t, j, task.fsPath)
		close(release)
		waitFor(t, func() bool { return !p.ingestStuckGate(task.key) })
		if err := <-done; !errors.Is(err, errSourceStuck) {
			t.Errorf("задача = %v, ожидается errSourceStuck", err)
		}
		if n := len(j.Ops()); n != 1 {
			t.Errorf("новых операций журнала после release: %d", n-1)
		}
	})
	t.Run("read", func(t *testing.T) {
		p, j, _, log := newStopCapProvider(t)
		hook := &logCapture{}
		logger.AddHook(hook)
		local := filepath.Join(p.root, "cap-read.txt")
		if err := os.WriteFile(local, []byte("payload"), 0o644); err != nil {
			t.Fatalf("write local: %v", err)
		}
		task := ingestTask{fsPath: "/cap-read.txt", local: local, key: "/cap-read.txt"}
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatalf("pipe: %v", err)
		}
		defer pw.Close()
		defer pr.Close()
		prev := ingestOpenLocal
		defer func() { ingestOpenLocal = prev }()
		ingestOpenLocal = func(name string) (*os.File, error) {
			return pr, nil
		}
		done := runStuckWorker(p, task)
		// Воркер в ReadFull: Create backend прошёл (лог), чтение из пустой
		// трубы блокируется — упорядочивание без time.Sleep.
		waitFor(t, func() bool { return logHas(log, "create:"+task.fsPath) })
		started := time.Now()
		if err := p.Stop(); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		assertStopCapWindow(t, time.Since(started))
		if n := hook.count("[ingest_stop_cap]"); n != 1 {
			t.Errorf("Warn [ingest_stop_cap] = %d, ожидается 1", n)
		}
		live := p.ingestStuckLive(task.key)
		if len(live) != 1 || live[0].phase != ingestPhaseRead || !live[0].byStop {
			t.Fatalf("снимок реестра = %+v, ожидается (read, по Stop)", live)
		}
		assertStuckJournal(t, j, task.fsPath)
		_ = pw.Close()
		waitFor(t, func() bool { return !p.ingestStuckGate(task.key) })
		if err := <-done; !errors.Is(err, errSourceStuck) {
			t.Errorf("задача = %v, ожидается errSourceStuck", err)
		}
		if n := len(j.Ops()); n != 1 {
			t.Errorf("новых операций журнала после release: %d", n-1)
		}
	})
	t.Run("finalize", func(t *testing.T) {
		p, j, store, log := newStopCapProvider(t)
		hook := &logCapture{}
		logger.AddHook(hook)
		local := filepath.Join(p.root, "cap-fin.txt")
		if err := os.WriteFile(local, []byte("payload"), 0o644); err != nil {
			t.Fatalf("write local: %v", err)
		}
		store.setStandard(local, cfapi.InSyncStateNotInSync)
		task := ingestTask{fsPath: "/cap-fin.txt", local: local, key: "/cap-fin.txt"}
		gate := make(chan struct{})
		store.mu.Lock()
		store.setSyncGate = gate
		store.mu.Unlock()
		done := runStuckWorker(p, task)
		waitFor(t, func() bool { return logHas(log, "insync-entered:"+local) })
		started := time.Now()
		if err := p.Stop(); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		assertStopCapWindow(t, time.Since(started))
		if n := hook.count("[ingest_stop_cap]"); n != 1 {
			t.Errorf("Warn [ingest_stop_cap] = %d, ожидается 1", n)
		}
		live := p.ingestStuckLive(task.key)
		if len(live) != 1 || live[0].phase != ingestPhaseFinalize || !live[0].byStop {
			t.Fatalf("снимок реестра = %+v, ожидается (finalize, по Stop)", live)
		}
		assertStuckJournal(t, j, task.fsPath)
		close(gate)
		waitFor(t, func() bool { return !p.ingestStuckGate(task.key) })
		if err := <-done; !errors.Is(err, errSourceStuck) {
			t.Errorf("задача = %v, ожидается errSourceStuck", err)
		}
		if n := len(j.Ops()); n != 1 {
			t.Errorf("новых операций журнала после release: %d", n-1)
		}
	})
}

// assertStuckJournal — OpUpload пути остаётся в журнале после Stop со
// срывом потолка (спека «Потолок завершения Stop»).
func assertStuckJournal(t *testing.T, j *Journal, fsPath string) {
	t.Helper()
	ops := j.Ops()
	if len(ops) != 1 || ops[0].Type != OpUpload || ops[0].Path != fsPath {
		t.Fatalf("журнал = %+v, ожидается ровно upload %s", ops, fsPath)
	}
}

// TestStopWaitDefaultWithinBudget — тест 12b: дефолт stopWait == константе
// ingestStopWait и сама константа не больше 2с (спека «Потолок завершения
// Stop»: не позднее 2 секунд).
func TestStopWaitDefaultWithinBudget(t *testing.T) {
	p := New(t.TempDir(), "default-wait", &fakeSyncRootAPI{registered: true}, nil)
	if p.stopWait != ingestStopWait {
		t.Errorf("дефолт stopWait = %s, ожидается %s", p.stopWait, ingestStopWait)
	}
	if ingestStopWait > 2*time.Second {
		t.Errorf("ingestStopWait = %s, потолок спеки 2s", ingestStopWait)
	}
}

// TestStopNormalPathUnchanged — тест 13 (спека «Обычный путь»): без
// зависаний Stop быстрый, без предупреждения [ingest_stop_cap], снимок
// реестра пуст.
func TestStopNormalPathUnchanged(t *testing.T) {
	hook := &logCapture{}
	logger.AddHook(hook)
	p := New(t.TempDir(), "normal-stop", &fakeSyncRootAPI{registered: true}, nil)
	p.stopWait = stopCapWait
	if err := p.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	started := time.Now()
	if err := p.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 5*stopCapWait {
		t.Errorf("Stop занял %s без зависаний, граница %s", elapsed.Truncate(time.Millisecond), (5 * stopCapWait).Truncate(time.Millisecond))
	}
	if n := hook.count("[ingest_stop_cap]"); n != 0 {
		t.Errorf("Warn [ingest_stop_cap] при обычном пути: %d раз", n)
	}
	if live := p.ingestStuckSnapshot(); len(live) != 0 {
		t.Errorf("снимок реестра не пуст: %+v", live)
	}
}

// ---------------------------------------------------------------------------
// Хелперы.
// ---------------------------------------------------------------------------

// logHas — есть ли в журнале вызовов строка s (упорядочивание тестов без
// time.Sleep).
func logHas(log *opLog, s string) bool {
	for _, op := range log.snapshot() {
		if op == s {
			return true
		}
	}
	return false
}

// logCount — число строк журнала вызовов с префиксом prefix.
func logCount(log *opLog, prefix string) int {
	n := 0
	for _, op := range log.snapshot() {
		if len(op) >= len(prefix) && op[:len(prefix)] == prefix {
			n++
		}
	}
	return n
}
