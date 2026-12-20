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

// Ранний порядок «запрос гидратации предшествует первому TransferData»
// (change fix-cfapi-whole-file-single-read): константы спеки, переходы
// рукопожатия wholeFileHandshake, дословные тексты записи FETCH_WHOLE_EARLY
// и поведенческие тесты пути ответа и ранней задачи (задачи 2.4–2.22).
// Харнесс — newFetchTestProvider (fetch_test.go), wholeFileJob/wholeFileDrain/
// wholeFileRunAsync/wholeFileLogCapture/wholeFileLogLevels/wholeFileLogRecords/
// requireWholeFileHydration (fetch_wholefile_test.go), fakeStore
// (placeholders_test.go), newFakeClock (ingest_test.go: один advance — одно
// срабатывание; часы abandon fetchRun — реальное время). Тесты переходов
// рукопожатия и текстов не зависят от включённости механизма гидратации
// требования — выполняются и в сборке nowholefile; поведенческие начинаются
// с requireWholeFileHydration.
package cfprovider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// mutate_test_job_number: 70

// TestWholeFileEarlySpecConstants — литералы констант спеки (задача 2.1):
// предел ожидания 2 с, запас после уведомления 50 мс, New ставит предел в
// поле провайдера (0 выключает ранний порядок — тесты порядка линии).
func TestWholeFileEarlySpecConstants(t *testing.T) {
	if DefaultWholeFileIssueWait != 2*time.Second {
		t.Errorf("DefaultWholeFileIssueWait = %s, ожидается 2s", DefaultWholeFileIssueWait)
	}
	if wholeFileIssueGrace != 50*time.Millisecond {
		t.Errorf("wholeFileIssueGrace = %s, ожидается 50ms", wholeFileIssueGrace)
	}
	// New напрямую (харнесс newFetchTestProvider обнуляет срок — проверять
	// значение по умолчанию нужно на конструкторе).
	p := New(t.TempDir(), "early-vol", &fakeSyncRootAPI{registered: true}, nil)
	if p.wholeFileIssueWait != DefaultWholeFileIssueWait {
		t.Errorf("New: wholeFileIssueWait = %s, ожидается DefaultWholeFileIssueWait (%s)", p.wholeFileIssueWait, DefaultWholeFileIssueWait)
	}
}

// TestWholeFileEarlyHandshakeTransitions — таблица переходов рукопожатия
// (задача 2.2, спека «Состояния рукопожатия»): выдача → успех; завершение
// с ошибкой без выдачи; отзыв, затем попытка выдачи; таймаут при состоявшей
// выдаче; идемпотентность повторных вызовов; канал закрывается один раз;
// событие закрытия канала (closedEvent) — по факту закрывшего перехода, а не
// по текущему состоянию; решение после ответа — по состоянию рукопожатия;
// снятие реестра по identity; nil-карта — no-op.
func TestWholeFileEarlyHandshakeTransitions(t *testing.T) {
	const size = int64(1 << 20)
	p := New(t.TempDir(), "early-vol", &fakeSyncRootAPI{registered: true}, nil)

	t.Run("выдача затем успех", func(t *testing.T) {
		hs := newWholeFileHandshake(7, size, true)
		if err := hs.tryIssue(); err != nil {
			t.Fatalf("tryIssue = %v, ожидается nil", err)
		}
		if !hs.issued() {
			t.Error("issued = false после выдачи, ожидается true")
		}
		hs.finish(nil)
		st := hs.outcome()
		if !st.issued || !st.done || st.err != nil || st.withdrawn {
			t.Errorf("outcome = %+v, ожидается {issued done err=nil withdrawn=false}", st)
		}
		// Канал закрыт: приём возвращает сразу, дважды (закрыт ровно один раз —
		// повторное close было бы паникой).
		for i := 0; i < 2; i++ {
			select {
			case <-hs.resolvedCh():
			default:
				t.Fatal("канал resolved не закрыт после выдачи")
			}
		}
	})

	t.Run("завершение с ошибкой без выдачи", func(t *testing.T) {
		hs := newWholeFileHandshake(8, size, true)
		herr := errFake("fake: hydrate failed")
		hs.finish(herr)
		st := hs.outcome()
		if st.issued || !st.done || !errors.Is(st.err, herr) || st.withdrawn {
			t.Errorf("outcome = %+v, ожидается {done err<>nil issued=false withdrawn=false}", st)
		}
		select {
		case <-hs.resolvedCh():
		default:
			t.Fatal("канал resolved не закрыт завершением задачи")
		}
	})

	t.Run("отзыв затем попытка выдачи", func(t *testing.T) {
		hs := newWholeFileHandshake(9, size, true)
		if hs.claim(p) {
			t.Error("claim без выдачи вернул истину, ожидается false (отзыв)")
		}
		st := hs.outcome()
		if !st.withdrawn || st.issued || st.done {
			t.Errorf("outcome = %+v, ожидается {withdrawn issued=false done=false}", st)
		}
		if err := hs.tryIssue(); !errors.Is(err, errWholeFileWithdrawn) {
			t.Fatalf("tryIssue после отзыва = %v, ожидается errWholeFileWithdrawn", err)
		}
		// Повторный claim отозванной задачи — no-op.
		if hs.claim(p) {
			t.Error("повторный claim отозванной задачи вернул истину")
		}
	})

	t.Run("таймаут при состоявшейся выдаче", func(t *testing.T) {
		hs := newWholeFileHandshake(10, size, true)
		if err := hs.tryIssue(); err != nil {
			t.Fatalf("tryIssue = %v, ожидается nil", err)
		}
		// Выдача состоялась — отзыв невозможен, claim возвращает истину.
		if !hs.claim(p) {
			t.Fatal("claim после выдачи вернул false, ожидается true")
		}
		st := hs.outcome()
		if !st.issued || st.withdrawn {
			t.Errorf("outcome = %+v, ожидается {issued withdrawn=false}", st)
		}
		// Повторный claim после выдачи — истина без изменения состояния.
		if !hs.claim(p) || hs.outcome().withdrawn {
			t.Error("повторный claim после выдачи сделал отзыв")
		}
	})

	t.Run("повторные вызовы идемпотентны", func(t *testing.T) {
		hs := newWholeFileHandshake(11, size, true)
		if err := hs.tryIssue(); err != nil {
			t.Fatalf("tryIssue = %v, ожидается nil", err)
		}
		if err := hs.tryIssue(); err != nil {
			t.Fatalf("повторная tryIssue = %v, ожидается nil", err)
		}
		hs.finish(nil)
		hs.finish(errFake("fake: поздняя ошибка")) // первый вызов выигрывает
		st := hs.outcome()
		if !st.done || st.err != nil {
			t.Errorf("outcome = %+v, ожидается {done err=nil} (первый finish выигрывает)", st)
		}
		if !hs.claim(p) || !hs.claim(p) {
			t.Error("claim после выдачи не идемпотентен")
		}
		if hs.outcome().withdrawn {
			t.Error("повторные claim после выдачи отозвали задачу")
		}
		// Канал закрыт один раз — приём успешен и после всех переходов.
		select {
		case <-hs.resolvedCh():
		default:
			t.Fatal("канал resolved не закрыт")
		}
	})

	t.Run("событие закрытия канала — issued", func(t *testing.T) {
		hs := newWholeFileHandshake(14, size, true)
		if err := hs.tryIssue(); err != nil {
			t.Fatalf("tryIssue = %v, ожидается nil", err)
		}
		if ev := hs.closedEvent(); ev != wholeFileEarlyIssued {
			t.Errorf("closedEvent = %q, ожидается %q", ev, wholeFileEarlyIssued)
		}
	})

	t.Run("finish затем claim — событие закрытия остаётся done", func(t *testing.T) {
		hs := newWholeFileHandshake(15, size, true)
		hs.finish(nil)
		// Отзыв завершённой задачи (claim) канал не закрывает: событие
		// закрытия — то, что закрыло канал (finish), а не текущее состояние
		// (withdrawn выставлен claim'ом позже закрытия).
		if hs.claim(p) {
			t.Error("claim завершённой без выдачи задачи вернул истину")
		}
		if ev := hs.closedEvent(); ev != wholeFileEarlyDone {
			t.Errorf("closedEvent = %q, ожидается %q (канал закрыл finish)", ev, wholeFileEarlyDone)
		}
		st := hs.outcome()
		if !st.done || !st.withdrawn || st.issued {
			t.Errorf("outcome = %+v, ожидается {done withdrawn issued=false}", st)
		}
		select {
		case <-hs.resolvedCh():
		default:
			t.Fatal("канал resolved не закрыт завершением задачи")
		}
		// Повторные finish и claim канал повторно не закрывают (паники нет —
		// закрыт ровно один раз).
		hs.finish(errFake("fake: поздняя ошибка"))
		if hs.claim(p) {
			t.Error("повторный claim вернул истину")
		}
		select {
		case <-hs.resolvedCh():
		default:
			t.Fatal("канал resolved не закрыт после повторных вызовов")
		}
	})

	t.Run("claim затем finish — событие закрытия withdrawn", func(t *testing.T) {
		hs := newWholeFileHandshake(16, size, true)
		if hs.claim(p) {
			t.Fatal("claim без выдачи вернул истину")
		}
		if ev := hs.closedEvent(); ev != wholeFileEarlyWithdrawn {
			t.Errorf("closedEvent = %q, ожидается %q", ev, wholeFileEarlyWithdrawn)
		}
		// Позднее завершение отозванной задачи канал не закрывает — событие
		// остаётся withdrawn.
		hs.finish(nil)
		if ev := hs.closedEvent(); ev != wholeFileEarlyWithdrawn {
			t.Errorf("closedEvent после позднего finish = %q, ожидается %q", ev, wholeFileEarlyWithdrawn)
		}
		st := hs.outcome()
		if !st.withdrawn || !st.done || st.issued {
			t.Errorf("outcome = %+v, ожидается {withdrawn done issued=false}", st)
		}
		select {
		case <-hs.resolvedCh():
		default:
			t.Fatal("канал resolved не закрыт отзывом")
		}
	})

	t.Run("решение после ответа по состоянию рукопожатия", func(t *testing.T) {
		job := fetchJob(12, 0, size)
		path := `\SyncRoot\docs\early.bin`
		hs := newWholeFileHandshake(12, size, true)
		gate := &wholeFileGate{p: p, hs: hs, ctx: context.Background(), path: path}
		// Снимок ожидания снят без выдачи (await выбрал таймаут), но выдача
		// состоялась в момент таймаута: решение — по состоянию рукопожатия,
		// задача отката не ставится.
		gate.awaited = true
		if p.finishWholeFileEarly(job, gate) {
			t.Error("finishWholeFileEarly без выдачи вернул истину")
		}
		if err := hs.tryIssue(); err != nil {
			t.Fatalf("tryIssue = %v, ожидается nil", err)
		}
		if !p.finishWholeFileEarly(job, gate) {
			t.Error("finishWholeFileEarly при состоявшейся выдаче вернул false (решение по снимку ожидания)")
		}
		// Выдан, но ранняя гидратация отказала до конца ответа: регистрация
		// снята по identity, задача отката свободна.
		p.wholeFileMu.Lock()
		p.wholeFileInflight = map[uint64]*wholeFileHandshake{12: hs}
		p.wholeFileMu.Unlock()
		hs.finish(errFake("fake: platform rejected"))
		if p.finishWholeFileEarly(job, gate) {
			t.Error("finishWholeFileEarly при done&&err вернул истину")
		}
		if wholeFileInflightHolds(p, 12) {
			t.Error("регистрация отказавшей ранней задачи не снята")
		}
	})

	t.Run("снятие реестра по identity", func(t *testing.T) {
		hsLive := newWholeFileHandshake(13, size, false)
		p.wholeFileMu.Lock()
		p.wholeFileInflight = map[uint64]*wholeFileHandshake{13: hsLive}
		p.wholeFileMu.Unlock()
		// Чужая запись (иной объект) не снимает живую — ни отзыв, ни завершение.
		hsForeign := newWholeFileHandshake(13, size, true)
		p.releaseWholeFileHandshake(13, hsForeign)
		if !wholeFileInflightHolds(p, 13) {
			t.Fatal("releaseWholeFileHandshake по чужой записи сняла живую")
		}
		p.wholeFileDone(13, hsForeign)
		if !wholeFileInflightHolds(p, 13) {
			t.Fatal("wholeFileDone по чужой записи снял живую")
		}
		// Своя запись снимается обоими путями.
		p.releaseWholeFileHandshake(13, hsLive)
		if wholeFileInflightHolds(p, 13) {
			t.Fatal("releaseWholeFileHandshake по identity не сняла запись")
		}
		p.wholeFileMu.Lock()
		p.wholeFileInflight[13] = hsLive
		p.wholeFileMu.Unlock()
		p.wholeFileDone(13, hsLive)
		if wholeFileInflightHolds(p, 13) {
			t.Fatal("wholeFileDone по identity не снял запись")
		}
		// nil-запись — снятие по ключу, как прежде; nil-карта — no-op.
		p.wholeFileDone(13, nil)
		p.wholeFileMu.Lock()
		p.wholeFileInflight = nil
		p.wholeFileMu.Unlock()
		p.releaseWholeFileHandshake(13, hsLive)
		p.wholeFileDone(13, hsLive)
		if wholeFileInflightHolds(p, 13) {
			t.Error("запись появилась в nil-карте")
		}
	})
}

// TestWholeFileEarlyText — дословные тексты семи событий FETCH_WHOLE_EARLY
// (задача 2.3, спека «Тексты записей»): ключ waited по событию (нет у
// dedup/declined/withdrawn исполнителя; у withdrawn ожидающего — с waited),
// reason только у declined; timeout — Info, прочие — Debug.
func TestWholeFileEarlyText(t *testing.T) {
	const path = `\SyncRoot\docs\cold.bin`
	cases := []struct {
		name   string
		event  string
		reason string
		waited time.Duration
		want   string
	}{
		{
			"issued",
			wholeFileEarlyIssued, "", 3 * time.Millisecond,
			"FETCH_WHOLE_EARLY fileID=7 path=" + path + " size=1048576 event=issued waited=3ms",
		},
		{
			"timeout",
			wholeFileEarlyTimeout, "", 2000 * time.Millisecond,
			"FETCH_WHOLE_EARLY fileID=7 path=" + path + " size=1048576 event=timeout waited=2000ms",
		},
		{
			"done",
			wholeFileEarlyDone, "", 12 * time.Millisecond,
			"FETCH_WHOLE_EARLY fileID=7 path=" + path + " size=1048576 event=done waited=12ms",
		},
		{
			"stopped",
			wholeFileEarlyStopped, "", 5 * time.Millisecond,
			"FETCH_WHOLE_EARLY fileID=7 path=" + path + " size=1048576 event=stopped waited=5ms",
		},
		{
			"dedup",
			wholeFileEarlyDedup, "", -1,
			"FETCH_WHOLE_EARLY fileID=7 path=" + path + " size=1048576 event=dedup",
		},
		{
			"declined",
			wholeFileEarlyDeclined, "queue-full", -1,
			"FETCH_WHOLE_EARLY fileID=7 path=" + path + " size=1048576 event=declined reason=queue-full",
		},
		{
			"withdrawn",
			wholeFileEarlyWithdrawn, "", -1,
			"FETCH_WHOLE_EARLY fileID=7 path=" + path + " size=1048576 event=withdrawn",
		},
	}
	for _, tc := range cases {
		if got := fetchWholeFileEarlyText(7, path, 1048576, tc.event, tc.reason, tc.waited); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
	// withdrawn ожидающего требования — то же событие с фактическим waited
	// (функция одна, ключ выводится по знаку waited): канал закрыт отзывом
	// задачи другим ждущим. Исполнитель шлёт waited=-1 — без ключа (кейс
	// «withdrawn» выше). Отдельно от таблицы: в проверке уровней запись
	// ищется по событию — второй кейс withdrawn сломал бы счёт «одна запись
	// на событие».
	wantWaited := "FETCH_WHOLE_EARLY fileID=7 path=" + path + " size=1048576 event=withdrawn waited=7ms"
	if got := fetchWholeFileEarlyText(7, path, 1048576, wholeFileEarlyWithdrawn, "", 7*time.Millisecond); got != wantWaited {
		t.Errorf("withdrawn с waited:\n got %q\nwant %q", got, wantWaited)
	}

	// Уровни записей через logWholeFileEarly: timeout — Info (потеря одного
	// чтения видна без --verbose), прочие — Debug.
	p := New(t.TempDir(), "early-vol", &fakeSyncRootAPI{registered: true}, nil)
	hook := wholeFileLogCapture(t)
	for _, tc := range cases {
		p.logWholeFileEarly(7, path, 1048576, tc.event, tc.reason, tc.waited)
	}
	for _, tc := range cases {
		levels := wholeFileLogLevels(hook, "event="+tc.event)
		if len(levels) != 1 {
			t.Fatalf("%s: записей = %d, ожидается 1", tc.name, len(levels))
		}
		if tc.event == wholeFileEarlyTimeout {
			if levels[0] != logrus.InfoLevel {
				t.Errorf("%s: уровень = %v, ожидается Info", tc.name, levels[0])
			}
			continue
		}
		if levels[0] != logrus.DebugLevel {
			t.Errorf("%s: уровень = %v, ожидается Debug", tc.name, levels[0])
		}
	}
	if n := len(wholeFileLogRecords(hook, "FETCH_WHOLE_EARLY")); n != len(cases) {
		t.Errorf("записей FETCH_WHOLE_EARLY = %d, ожидается %d (по одной на событие)", n, len(cases))
	}
}

// --- Харнесс пути ответа раннего порядка (задачи 2.4–2.22). ---

// wholeFileEarlyFileID — FileID требования фикстуры (ключи заданий fetchJob
// считает от него).
const wholeFileEarlyFileID = 700

// wholeFileEarlyStore — хранилище раннего порядка: fakeStore с настоящим
// HydrateIssued и журналом порядка событий. Выдача — внутри веера (hook
// первого поддиапазона — последняя инструкция перед «вызовом платформы»,
// hydration.go), момент выдачи задаёт тест запуском исполнителя; hold
// «вызова платформы» — callGate в hydratePlaceholder-хуке. «Вызов
// платформы» — hydratePlaceholder-хук отдельного osStore (тот же поток
// hydrate → hydrateExplicit → hydrateRanges, что у osStore.Hydrate: сводка
// HYDRATE_SUMMARY с jobs=0, веер с fanout 1); StandardInfoOf fakeStore этот
// поток не вызывает — замеров у ранней задачи нет.
type wholeFileEarlyStore struct {
	*fakeStore
	// flow — хвост HydrateIssued (веер, сводка, хук платформы).
	flow *osStore
	// callGate — держание «вызова платформы»: до закрытия исполнитель
	// находится внутри вызова (выдача состоялась, Hydrate не вернулся);
	// исход вызова — callErr.
	callGate chan struct{}
	// holdHydrate — держание Hydrate задачи отката (до команды теста).
	holdHydrate chan struct{}
	// entered — закрыт при входе исполнителя в HydrateIssued.
	entered   chan struct{}
	enterOnce sync.Once

	mu      sync.Mutex
	callErr error
	onDisk  int64 // OnDiskDataSize STANDARD-ответа хвоста (0 — холодный)
	journal []string
}

// HydrateIssued — Hydrate с рукопожатием: выдача происходит внутри веера
// (hook первого поддиапазона), как у osStore.HydrateIssued в проде.
func (s *wholeFileEarlyStore) HydrateIssued(path string, gate hydrateGate) error {
	s.enterOnce.Do(func() { close(s.entered) })
	return s.flow.HydrateIssued(path, gate)
}

// Hydrate — Hydrate задачи отката: holdHydrate держит вызов до команды.
func (s *wholeFileEarlyStore) Hydrate(path string) error {
	if s.holdHydrate != nil {
		s.journalAdd("hydrate-held")
		<-s.holdHydrate
	}
	return s.fakeStore.Hydrate(path)
}

// TransferData — фиксация ответа в журнале (порядок относительно выдачи).
func (s *wholeFileEarlyStore) TransferData(conn cfapi.ConnectionKey, transferKey cfapi.TransferKey, requestKey cfapi.RequestKey, status cfapi.NTStatus, offset, length int64, buf []byte) error {
	err := s.fakeStore.TransferData(conn, transferKey, requestKey, status, offset, length, buf)
	s.journalAdd(fmt.Sprintf("transfer %d %d", offset, length))
	return err
}

// journalAdd — запись события журнала под замком (порядок сравним).
func (s *wholeFileEarlyStore) journalAdd(e string) {
	s.mu.Lock()
	s.journal = append(s.journal, e)
	s.mu.Unlock()
}

// journalCount — число событий журнала с префиксом.
func (s *wholeFileEarlyStore) journalCount(prefix string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, e := range s.journal {
		if strings.HasPrefix(e, prefix) {
			n++
		}
	}
	return n
}

// setCallErr — инъекция исхода «вызова платформы» (читается в момент вызова).
func (s *wholeFileEarlyStore) setCallErr(err error) {
	s.mu.Lock()
	s.callErr = err
	s.mu.Unlock()
}

func (s *wholeFileEarlyStore) callErrSnapshot() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.callErr
}

// setOnDisk — OnDiskDataSize STANDARD-ответа хвоста (size — «уже
// гидратирован»: HydrateIssued завершится без выдачи и без вызова).
func (s *wholeFileEarlyStore) setOnDisk(v int64) {
	s.mu.Lock()
	s.onDisk = v
	s.mu.Unlock()
}

func (s *wholeFileEarlyStore) onDiskSnapshot() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.onDisk
}

// wholeFileEarlyFixture — фикстура раннего порядка: провайдер с включённым
// сроком ожидания и фейковыми часами, backend-файл, хранилище с управляемой
// выдачей и журналом порядка.
type wholeFileEarlyFixture struct {
	p          *Provider
	backend    *fakeFetchBackend
	store      *wholeFileEarlyStore
	raw        *fakeStore // вложенный fakeStore (счётчики, вызовы)
	idx        *Index
	fc         *fakeClock // advance теста (внутри issueClock)
	issueClock *earlyIssueClock
	id         uint64
	size       int64
	path       string
	data       []byte
}

// earlyIssueClock — часы харнесса с сигналом «таймер ожидания взведён»:
// оборачивает fakeClock (один advance — одно срабатывание) и считает вызовы
// NewTimer. NewTimer в awaitWholeFileIssued стоит перед select, поэтому
// armed означает: горутина ответа дошла до ожидания выдачи — advance после
// сигнала детерминирован (без реальных пауз как уступок планировщику).
type earlyIssueClock struct {
	*fakeClock
	mu     sync.Mutex
	timers int
	armedC chan struct{}
	once   sync.Once
}

func newEarlyIssueClock(fc *fakeClock) *earlyIssueClock {
	return &earlyIssueClock{fakeClock: fc, armedC: make(chan struct{})}
}

func (c *earlyIssueClock) NewTimer(d time.Duration) ingestTimer {
	c.mu.Lock()
	c.timers++
	c.mu.Unlock()
	c.once.Do(func() { close(c.armedC) })
	return c.fakeClock.NewTimer(d)
}

// armed — первый таймер взведён (ожидание выдачи на пути ответа).
func (c *earlyIssueClock) armed() bool {
	select {
	case <-c.armedC:
		return true
	default:
		return false
	}
}

// armedTimers — число взведённых таймеров (await-таймеры требований, grace,
// наблюдение посадки): ожидание нескольких ждущих ответов.
func (c *earlyIssueClock) armedTimers() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.timers
}

// newWholeFileEarlyProvider — харнесс тестов пути ответа раннего порядка:
// провайдер newFetchTestProvider с wholeFileIssueWait = DefaultWholeFileIssueWait,
// часы — newFakeClock (один advance — одно срабатывание), хранилище держит
// Hydrate до команды теста; исполнитель ранней задачи запускается тестом
// явно (wholeFileRunAsync) — момент выдачи задаёт тест.
func newWholeFileEarlyProvider(t *testing.T, size int64) *wholeFileEarlyFixture {
	t.Helper()
	p, backend, raw, idx, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	ic := newEarlyIssueClock(fc)
	p.clock = ic
	p.wholeFileIssueWait = DefaultWholeFileIssueWait
	f := &wholeFileEarlyFixture{
		p:          p,
		backend:    backend,
		raw:        raw,
		idx:        idx,
		fc:         fc,
		issueClock: ic,
		id:         wholeFileEarlyFileID,
		size:       size,
		data:       patternBytes(int(size)),
	}
	backend.files["/early.bin"] = f.data
	if err := idx.Put(f.id, "/early.bin"); err != nil {
		t.Fatalf("idx put: %v", err)
	}
	f.path = localJoin(p.root, "/early.bin")
	f.store = &wholeFileEarlyStore{
		fakeStore: raw,
		entered:   make(chan struct{}),
	}
	f.store.flow = &osStore{
		fanout: 1, // один поддиапазон: один «вызов платформы» на гидратацию
		placeholderSize: func(string) (int64, error) {
			return size, nil
		},
		placeholderOnDisk: func(string) (int64, int64, error) {
			return f.store.onDiskSnapshot(), 0, nil
		},
		hydratePlaceholder: func(_ string, off, length int64) error {
			f.store.journalAdd(fmt.Sprintf("platform %d %d", off, length))
			if f.store.callGate != nil {
				// Тест держит «вызов платформы» до команды.
				<-f.store.callGate
			}
			if err := f.store.callErrSnapshot(); err != nil {
				return err
			}
			return nil
		},
	}
	p.store = f.store
	return f
}

// job — задание-требование фикстуры: [0, size), флаг 0, путь раскрыт.
func (f *wholeFileEarlyFixture) job() *cfapi.FetchDataJob {
	return wholeFileJob(f.id, f.size, f.path)
}

// wholeFileEarlyAggKey — FileKey задания агрегаторных тестов: гвард
// fetchOrRead требует ненулевой ключ (как aggJob в fetchagg_test.go).
const wholeFileEarlyAggKey = int64(7010)

// aggJob — задание-требование фикстуры с раскрытым FileKey: ответ идёт
// через агрегатор (len < окна), не монолитом.
func (f *wholeFileEarlyFixture) aggJob() *cfapi.FetchDataJob {
	job := f.job()
	job.FileKey = wholeFileEarlyAggKey
	return job
}

// requireAggregatorServed — доказательство пути агрегатора: окно открыто
// этой джобой (opens=1, misses=0 — монолит оставил бы miss и окна бы
// не создал; сброс окна при отмене счётчики не трогает).
func (f *wholeFileEarlyFixture) requireAggregatorServed(t *testing.T) {
	t.Helper()
	if f.p.fetchAgg == nil {
		t.Fatal("агрегатор не включён (WithFetchAggregate не вызван)")
	}
	if s := f.p.fetchAgg.snapshot(); s.Opens != 1 || s.Misses != 0 {
		t.Errorf("счётчики агрегатора: opens=%d misses=%d, ожидается opens=1 misses=0 (ответ монолитом)", s.Opens, s.Misses)
	}
}

// setStandard — «диск»: путь — плейсхолдер с OnDiskDataSize (STANDARD-ответ).
func (f *wholeFileEarlyFixture) setStandard(onDisk int64) {
	wholeFileStoreSet(f.raw, f.path, onDisk)
}

// wholeFileEarlyServe — ответ требования в горутине воркера (как в проде);
// возврат — канал с исходом handleFetchData (дедлайн — waitFor).
func wholeFileEarlyServe(job *cfapi.FetchDataJob, p *Provider) <-chan error {
	ch := make(chan error, 1)
	go func() {
		ch <- handleFetchData(context.Background(), p, job)
	}()
	return ch
}

// wholeFileEarlyServeDone — дожидается возврата ответа требования.
func wholeFileEarlyServeDone(t *testing.T, ch <-chan error) error {
	t.Helper()
	// waitFor переоценивает условие дважды (выход из цикла и повторная
	// проверка), а приём из канала — с побочным эффектом: значение уходит на
	// первой оценке, и повторная проверка терпит ложь. Собственный цикл
	// с дедлайном.
	deadline := time.Now().Add(3 * time.Second)
	for {
		select {
		case err := <-ch:
			return err
		default:
		}
		if !time.Now().Before(deadline) {
			t.Fatal("ответ требования не вернулся за 3 c")
		}
		time.Sleep(time.Millisecond)
	}
}

// wholeFileEarlyTask — дожидается постановки единственной задачи и забирает
// её: исполнитель запускается тестом явно (момент выдачи задаёт тест).
func wholeFileEarlyTask(t *testing.T, p *Provider) wholeFileTask {
	t.Helper()
	waitFor(t, func() bool { return len(p.wholeFileCh) == 1 })
	return wholeFileDrain(t, p)
}

// wholeFileEarlyAdvanceUntil — продвижение часов до условия: один advance —
// одно срабатывание на общем канале таймеров fakeClock; срабатывание может
// достаться любому ждущему таймеру (grace, наблюдение посадки), поэтому
// крутим с паузами до выполнения условия — дедлайн у waitFor.
func wholeFileEarlyAdvanceUntil(t *testing.T, fc *fakeClock, d time.Duration, cond func() bool) {
	t.Helper()
	for i := 0; i < 64 && !cond(); i++ {
		fc.advance(d)
		time.Sleep(2 * time.Millisecond)
	}
	waitFor(t, cond)
}

// TestFetchWholeFileEarlyIssuedBeforeFirstTransfer — спека «Порционный
// ответ», «Монолитный ответ», «Исполнитель выдаёт запрос до первого
// TransferData», «Ранняя задача не наблюдает посадку», «Запас после
// уведомления» (задача 2.4): уведомление записано раньше первого
// TransferData с данными; до advance(wholeFileIssueGrace) ответов нет;
// порции байт-в-байт равны backend, вторая и третья — без продвижения часов;
// RestartHydration не вызывался; StandardInfoOf равен нулю (замеров посадки
// нет); одна запись FETCH_WHOLE_FILE result=ok waited=0ms и одна
// HYDRATE_SUMMARY с jobs=0.
func TestFetchWholeFileEarlyIssuedBeforeFirstTransfer(t *testing.T) {
	requireWholeFileHydration(t)
	cases := []struct {
		name      string
		size      int64
		wantCalls int
	}{
		{"порционный ответ 24 МиБ", 24 << 20, 3},
		{"монолитный ответ 1 МиБ", 1 << 20, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newWholeFileEarlyProvider(t, tc.size)
			hook := wholeFileLogCapture(t)
			ansCh := wholeFileEarlyServe(f.job(), f.p)
			task := wholeFileEarlyTask(t, f.p)
			done := wholeFileRunAsync(f.p, context.Background(), make(chan struct{}), task)

			// Уведомление о выдаче — до ожидания ответа (это же событие
			// записывается раньше первого TransferData — см. журнал ниже).
			waitFor(t, func() bool { return f.store.journalCount("platform") >= 1 })
			// До advance(wholeFileIssueGrace) TransferData с данными нет:
			// доставка первой порции задержана запасом после уведомления.
			if n := len(f.raw.transferCalls()); n != 0 {
				t.Fatalf("до advance(wholeFileIssueGrace) ответов TRANSFER_DATA = %d, ожидается 0", n)
			}
			wholeFileEarlyAdvanceUntil(t, f.fc, wholeFileIssueGrace, func() bool {
				return len(f.raw.transferCalls()) >= 1
			})
			// Вторая и третья порции — без продвижения часов: после первой
			// доставки advance не вызывается, остальные порции доходят сами.
			wholeFileEarlyServeDone(t, ansCh)
			wholeFileWaitDone(t, done)

			calls := f.raw.transferCalls()
			if len(calls) != tc.wantCalls {
				t.Fatalf("ответов TRANSFER_DATA = %d, ожидается %d", len(calls), tc.wantCalls)
			}
			portion := hydrationPortion
			if tc.wantCalls == 1 {
				portion = tc.size
			}
			for i, c := range calls {
				if c.status != cfapi.StatusSuccess {
					t.Errorf("порция %d: status=%#x, ожидается SUCCESS", i, uint32(c.status))
				}
				if c.offset != int64(i)*portion || c.length != portion {
					t.Errorf("порция %d: [%d,+%d), ожидается [%d,+%d)", i, c.offset, c.length, int64(i)*portion, portion)
				}
				if !bytes.Equal(c.data, f.data[int64(i)*portion:int64(i)*portion+portion]) {
					t.Errorf("порция %d не совпала с backend байт-в-байт", i)
				}
			}
			// Уведомление записано раньше первого TransferData с данными:
			// первая запись «вызова платформы» (сразу после tryIssue) —
			// раньше первой доставки.
			issueIdx, transferIdx := -1, -1
			for i, e := range f.store.journal {
				if issueIdx == -1 && strings.HasPrefix(e, "platform") {
					issueIdx = i
				}
				if transferIdx == -1 && strings.HasPrefix(e, "transfer") {
					transferIdx = i
				}
			}
			if issueIdx == -1 || transferIdx == -1 || issueIdx > transferIdx {
				t.Errorf("журнал без порядка «выдача до первой доставки»: issue@%d transfer@%d (%v)", issueIdx, transferIdx, f.store.journal)
			}
			if n := len(f.raw.restartCalls()); n != 0 {
				t.Errorf("RestartHydration вызывался %d раз, ожидается 0", n)
			}
			if n := standardOfCallsSnapshot(f.raw); n != 0 {
				t.Errorf("StandardInfoOf на пути раннего порядка = %d вызовов, ожидается 0 (замеров посадки нет)", n)
			}
			// Ровно одна запись FETCH_WHOLE_FILE result=ok waited=0ms (Info)
			// и одна HYDRATE_SUMMARY с jobs=0.
			whf := wholeFileLogRecords(hook, "FETCH_WHOLE_FILE")
			if len(whf) != 1 || !strings.Contains(whf[0], "result=ok waited=0ms") {
				t.Fatalf("записи FETCH_WHOLE_FILE = %v, ожидается одна result=ok waited=0ms", whf)
			}
			if levels := wholeFileLogLevels(hook, "result=ok waited=0ms"); len(levels) != 1 || levels[0] != logrus.InfoLevel {
				t.Errorf("уровень записи result=ok = %v, ожидается [Info]", levels)
			}
			sum := fetchLines(hook, "HYDRATE_SUMMARY")
			if len(sum) != 1 || !strings.Contains(sum[0], "jobs=0") || !strings.Contains(sum[0], "result=ok") {
				t.Errorf("HYDRATE_SUMMARY = %v, ожидается одна запись jobs=0 result=ok", sum)
			}
			if n := f.store.journalCount("platform"); n != 1 {
				t.Errorf("вызовов платформы = %d, ожидается 1 (одна гидратация)", n)
			}
		})
	}
}

// TestFetchWholeFileEarlyNoSyncIOInWorker — спека «Ожидание в горутине
// воркера без I/O» (задача 2.5): при незавершённом Hydrate исполнителя
// счётчики StandardInfoOf и StatOf хранилища не выросли до возврата
// serveFetchJob; Hydrate вызван не горутиной ответа — ответ возвращён, пока
// хранилище держит вызов заблокированным. Размер задания меньше
// AVScanMonolithFloor, чтобы StatOf детектора после ответа (действующее
// поведение линии) не подмешивался в счётчики.
func TestFetchWholeFileEarlyNoSyncIOInWorker(t *testing.T) {
	requireWholeFileHydration(t)
	f := newWholeFileEarlyProvider(t, 16<<10)
	hook := wholeFileLogCapture(t)
	// Хранилище держит «вызов платформы»: выдача состоялась, Hydrate не вернулся.
	f.store.callGate = make(chan struct{})

	ansCh := wholeFileEarlyServe(f.job(), f.p)
	task := wholeFileEarlyTask(t, f.p)
	done := wholeFileRunAsync(f.p, context.Background(), make(chan struct{}), task)

	// Исполнитель вошёл в вызов хранилища и держит его.
	<-f.store.entered
	waitFor(t, func() bool { return f.store.journalCount("platform") >= 1 })
	wholeFileEarlyAdvanceUntil(t, f.fc, wholeFileIssueGrace, func() bool {
		return len(f.raw.transferCalls()) >= 1
	})
	if err := wholeFileEarlyServeDone(t, ansCh); err != nil {
		t.Fatalf("serveFetchJob: %v", err)
	}
	// Ответ возвращён, пока хранилище держит вызов заблокированным:
	// Hydrate вызван не горутиной ответа.
	if n := standardOfCallsSnapshot(f.raw); n != 0 {
		t.Errorf("StandardInfoOf до возврата serveFetchJob = %d, ожидается 0", n)
	}
	if n := f.raw.statOfCalls; n != 0 {
		t.Errorf("StatOf до возврата serveFetchJob = %d, ожидается 0", n)
	}
	if n := len(f.raw.hydrateCalls()); n != 0 {
		t.Errorf("Hydrate (fakeStore) вызван: %d", n)
	}
	calls := f.raw.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess || len(calls[0].data) != int(f.size) {
		t.Fatalf("ответ джобы: %+v, ожидается один успешный с данными", calls)
	}
	// Исполнитель доводит вызов: задача завершается после ответа.
	close(f.store.callGate)
	wholeFileWaitDone(t, done)
	if n := f.store.journalCount("platform"); n != 1 {
		t.Errorf("вызовов платформы = %d, ожидается 1", n)
	}
	if n := hook.count("result=ok"); n < 1 {
		t.Errorf("записи result=ok нет (задача не доведена)")
	}
}

// TestFetchWholeFileEarlyWaitTimeoutFallsBack — спека «Истёк срок
// ожидания» (задача 2.6): исполнители не запущены — первая порция прочитана
// из backend до истечения срока (чтение шло параллельно); после
// advance(DefaultWholeFileIssueWait) — Info-запись event=timeout waited=2000ms,
// ответ без ошибки, ранняя задача снята с реестра, после ответа в wholeFileCh
// одна задача порядка линии.
func TestFetchWholeFileEarlyWaitTimeoutFallsBack(t *testing.T) {
	requireWholeFileHydration(t)
	f := newWholeFileEarlyProvider(t, 24<<20) // три порции
	hook := wholeFileLogCapture(t)
	// Исполнителей нет: уведомление не придёт — срок истечёт.
	ansCh := wholeFileEarlyServe(f.job(), f.p)
	earlyTask := wholeFileEarlyTask(t, f.p) // ранняя задача в очереди, исполнителя нет

	// Первая порция прочитана из backend до истечения срока (чтение шло
	// параллельно): запись FETCH_JOB phase=piece пишется сразу после Pread
	// первой порции, до ожидания уведомления (счётчик файла подмены без
	// блокировки — сигнал по журналу, под замком logCapture).
	waitFor(t, func() bool { return hook.count("phase=piece") >= 1 })
	// Детерминированный сигнал «таймер ожидания взведён»: горутина ответа
	// стоит в select ожидания уведомления (NewTimer в awaitWholeFileIssued —
	// перед select), advance после сигнала даёт полный срок на фейковых
	// часах — waited=2000ms без реальных пауз.
	waitFor(t, func() bool { return f.issueClock.armed() })
	if n := len(f.raw.transferCalls()); n != 0 {
		t.Fatalf("до истечения срока ответов = %d, ожидается 0", n)
	}
	// Единственный ждущий таймер — ожидание уведомления: один advance — срок.
	f.fc.advance(DefaultWholeFileIssueWait)
	wholeFileEarlyServeDone(t, ansCh)

	want := fmt.Sprintf("FETCH_WHOLE_EARLY fileID=%d path=%s size=%d event=timeout waited=2000ms", f.id, f.path, f.size)
	records := wholeFileLogRecords(hook, "event=timeout")
	if len(records) != 1 || records[0] != want {
		t.Fatalf("запись timeout = %v, ожидается [%s]", records, want)
	}
	if levels := wholeFileLogLevels(hook, "event=timeout"); len(levels) != 1 || levels[0] != logrus.InfoLevel {
		t.Errorf("уровень записи timeout = %v, ожидается [Info]", levels)
	}
	// Ранняя задача снята с реестра отзывом (постановка отката смогла
	// зарегистрировать файл), ответ без ошибки; отозванная задача не
	// гидратирует (исполнителя не было — задача так и не взята).
	_ = earlyTask
	calls := f.raw.transferCalls()
	if len(calls) != 3 {
		t.Fatalf("ответов = %d, ожидается 3", len(calls))
	}
	for i, c := range calls {
		if c.status != cfapi.StatusSuccess || !bytes.Equal(c.data, f.data[int64(i)*hydrationPortion:(int64(i)+1)*hydrationPortion]) {
			t.Errorf("порция %d не совпала с backend", i)
		}
	}
	// После ответа — одна задача порядка линии (откат).
	if n := len(f.p.wholeFileCh); n != 1 {
		t.Fatalf("задач в wholeFileCh = %d, ожидается 1", n)
	}
}

// TestFetchWholeFileEarlyFallbackAfterAnswer — спека «Задача отката
// наблюдает посадку», «Откат после истечения срока», «Отзыв до вызова
// платформы» (задача 2.7): задача отката выполняет пять замеров
// (advance(wholeFileSettlePoll) ×5) и вызывает Hydrate с result=ok;
// исполнитель, запущенный позже с отозванной ранней задачей, Hydrate не
// вызывает (event=withdrawn); позднее завершение отозванной задачи не снимает
// запись задачи отката.
func TestFetchWholeFileEarlyFallbackAfterAnswer(t *testing.T) {
	requireWholeFileHydration(t)
	f := newWholeFileEarlyProvider(t, 24<<20)
	hook := wholeFileLogCapture(t)
	ansCh := wholeFileEarlyServe(f.job(), f.p)
	earlyTask := wholeFileEarlyTask(t, f.p) // ранняя задача взята — исполнитель появится позже
	// Срок истёк: единственный ждущий таймер — ожидание уведомления.
	f.fc.advance(DefaultWholeFileIssueWait)
	wholeFileEarlyServeDone(t, ansCh)
	if n := hook.count("event=timeout"); n != 1 {
		t.Fatalf("записей event=timeout = %d, ожидается 1", n)
	}
	// Регистрация отозванной ранней задачи снята отзывом: постановка отката
	// смогла зарегистрировать файл (дедуп бы отказал при занятой записи).
	if n := len(f.p.wholeFileCh); n != 1 {
		t.Fatalf("задач в wholeFileCh = %d, ожидается 1 (задача отката)", n)
	}
	// Задача отката — постановка порядка линии со своим рукопожатием.
	fallbackTask := wholeFileEarlyTask(t, f.p)
	if fallbackTask.handshake == earlyTask.handshake {
		t.Fatal("задача отката разделила рукопожатие с отозванной ранней задачей")
	}
	// Пять замеров без посадки → Hydrate; Hydrate держим — задача в работе.
	f.setStandard(0)
	base := standardOfCallsSnapshot(f.raw)
	f.store.holdHydrate = make(chan struct{})
	fbDone := wholeFileRunAsync(f.p, context.Background(), make(chan struct{}), fallbackTask)
	wholeFileTickPerMeasure(t, f.fc, f.raw, base, wholeFileSettleTicks)
	waitFor(t, func() bool { return f.store.journalCount("hydrate-held") >= 1 })

	// Исполнитель, запущенный позже с отозванной ранней задачей: Hydrate
	// не вызывает (event=withdrawn, вызова платформы нет).
	wdDone := wholeFileRunAsync(f.p, context.Background(), make(chan struct{}), earlyTask)
	wholeFileWaitDone(t, wdDone)
	if n := hook.count("event=withdrawn"); n != 1 {
		t.Errorf("записей event=withdrawn = %d, ожидается 1", n)
	}
	if n := len(f.raw.hydrateCalls()); n != 0 {
		t.Errorf("отозванная задача вызвала Hydrate: %d", n)
	}
	if n := f.store.journalCount("platform"); n != 0 {
		t.Errorf("отозванная задача дошла до вызова платформы: %d", n)
	}
	// Позднее завершение отозванной задачи не снимает запись задачи отката.
	if !wholeFileInflightHolds(f.p, f.id) {
		t.Error("позднее снятие отозванной задачи убрало запись задачи отката из реестра")
	}
	// Задача отката доведена: Hydrate, result=ok.
	close(f.store.holdHydrate)
	waitFor(t, func() bool { return len(f.raw.hydrateCalls()) == 1 })
	wholeFileWaitDone(t, fbDone)
	if wholeFileInflightHolds(f.p, f.id) {
		t.Error("задача отката не снята с учёта после завершения")
	}
	whf := wholeFileLogRecords(hook, "FETCH_WHOLE_FILE")
	if len(whf) != 1 || !strings.Contains(whf[0], "result=ok") {
		t.Errorf("записи FETCH_WHOLE_FILE = %v, ожидается одна result=ok (задача отката)", whf)
	}
}

// TestFetchWholeFileEarlyDoneWithoutIssue — спека «Задача завершилась без
// выдачи» (задача 2.8): хранилище завершило HydrateIssued успехом без
// уведомления (файл уже гидратирован) — путь ответа продолжен сразу, без
// продвижения часов; Debug-запись event=done; после ответа поставлена задача
// порядка линии. В конце — прямая проверка окна «done без выдачи»: запись
// ещё числится в реестре (её снимает отложенный wholeFileDone исполнителя),
// решение после ответа обязано освободить файл по identity, иначе постановка
// отката в этом окне молча отказала бы.
func TestFetchWholeFileEarlyDoneWithoutIssue(t *testing.T) {
	requireWholeFileHydration(t)
	f := newWholeFileEarlyProvider(t, 1<<20)
	hook := wholeFileLogCapture(t)
	// «Файл уже гидратирован»: STANDARD-ответ хвоста — OnDiskDataSize равен
	// размеру; HydrateIssued завершится успехом без выдачи и без вызова.
	f.setStandard(f.size)
	f.store.setOnDisk(f.size)

	ansCh := wholeFileEarlyServe(f.job(), f.p)
	task := wholeFileEarlyTask(t, f.p)
	done := wholeFileRunAsync(f.p, context.Background(), make(chan struct{}), task)
	// Путь ответа продолжен сразу: ни одного advance не вызывано.
	wholeFileEarlyServeDone(t, ansCh)
	wholeFileWaitDone(t, done)

	if n := f.store.journalCount("platform"); n != 0 {
		t.Errorf("вызовов платформы (уведомлений о выдаче) = %d, ожидается 0 (файл уже гидратирован)", n)
	}
	records := wholeFileLogRecords(hook, "event=done")
	if len(records) != 1 || !strings.Contains(records[0], "event=done waited=0ms") {
		t.Fatalf("запись done = %v, ожидается одна event=done waited=0ms", records)
	}
	if levels := wholeFileLogLevels(hook, "event=done"); len(levels) != 1 || levels[0] != logrus.DebugLevel {
		t.Errorf("уровень записи done = %v, ожидается [Debug]", levels)
	}
	calls := f.raw.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess {
		t.Fatalf("ответ джобы: %+v, ожидается один успешный", calls)
	}
	// После ответа поставлена задача порядка линии.
	if n := len(f.p.wholeFileCh); n != 1 {
		t.Fatalf("задач в wholeFileCh = %d, ожидается 1", n)
	}

	// Окно «done без выдачи»: finish закрыл канал рукопожатия, запись ещё
	// в реестре — finishWholeFileEarly снимает её по identity.
	hs := newWholeFileHandshake(f.id, f.size, true)
	f.p.wholeFileMu.Lock()
	f.p.wholeFileInflight[f.id] = hs
	f.p.wholeFileMu.Unlock()
	hs.finish(nil) // done && !issued
	gate := &wholeFileGate{p: f.p, hs: hs, ctx: context.Background(), path: f.path}
	if f.p.finishWholeFileEarly(f.job(), gate) {
		t.Error("finishWholeFileEarly при done без выдачи вернул истину")
	}
	if wholeFileInflightHolds(f.p, f.id) {
		t.Error("запись done-без-выдачи не снята решением после ответа")
	}
}

// TestFetchWholeFileEarlySingleLinePerFile — спека «Ранняя задача»
// («Одна строка на файл», задача 2.9): два подслучая — ранняя задача
// завершила Hydrate до конца ответа и после него; в обоих задача после
// ответа не ставится, в логе одна запись result=ok и один Hydrate.
func TestFetchWholeFileEarlySingleLinePerFile(t *testing.T) {
	requireWholeFileHydration(t)
	const size = int64(1 << 20)

	t.Run("задача завершила Hydrate до конца ответа", func(t *testing.T) {
		f := newWholeFileEarlyProvider(t, size)
		hook := wholeFileLogCapture(t)
		ansCh := wholeFileEarlyServe(f.job(), f.p)
		task := wholeFileEarlyTask(t, f.p)
		done := wholeFileRunAsync(f.p, context.Background(), make(chan struct{}), task)
		// Ранняя задача завершила Hydrate, пока ответ ждёт grace.
		waitFor(t, func() bool { return hook.count("FETCH_WHOLE_FILE") >= 1 })
		wholeFileEarlyAdvanceUntil(t, f.fc, wholeFileIssueGrace, func() bool {
			return len(f.raw.transferCalls()) >= 1
		})
		wholeFileEarlyServeDone(t, ansCh)
		wholeFileWaitDone(t, done)
		// Задача после ответа не ставится: одна строка, один Hydrate.
		if n := len(f.p.wholeFileCh); n != 0 {
			t.Errorf("задач в wholeFileCh = %d, ожидается 0", n)
		}
		if n := hook.count("FETCH_WHOLE_FILE"); n != 1 {
			t.Errorf("записей FETCH_WHOLE_FILE = %d, ожидается 1", n)
		}
		if n := hook.count("result=ok"); n != 2 { // FETCH_WHOLE_FILE + HYDRATE_SUMMARY
			t.Errorf("записей result=ok = %d, ожидается 2 (задача и сводка)", n)
		}
		if n := f.store.journalCount("platform"); n != 1 {
			t.Errorf("гидратаций (вызовов платформы) = %d, ожидается 1", n)
		}
	})

	t.Run("задача завершила Hydrate после ответа", func(t *testing.T) {
		f := newWholeFileEarlyProvider(t, size)
		hook := wholeFileLogCapture(t)
		f.store.callGate = make(chan struct{})
		ansCh := wholeFileEarlyServe(f.job(), f.p)
		task := wholeFileEarlyTask(t, f.p)
		done := wholeFileRunAsync(f.p, context.Background(), make(chan struct{}), task)
		waitFor(t, func() bool { return f.store.journalCount("platform") >= 1 })
		wholeFileEarlyAdvanceUntil(t, f.fc, wholeFileIssueGrace, func() bool {
			return len(f.raw.transferCalls()) >= 1
		})
		wholeFileEarlyServeDone(t, ansCh)
		// Ответ завершён, Hydrate не вернулся — задача после ответа не
		// ставится (ранняя задача владеет файлом).
		if n := len(f.p.wholeFileCh); n != 0 {
			t.Errorf("задач в wholeFileCh = %d, ожидается 0", n)
		}
		if n := hook.count("FETCH_WHOLE_FILE"); n != 0 {
			t.Errorf("до возврата Hydrate записей FETCH_WHOLE_FILE = %d, ожидается 0", n)
		}
		// Возврат Hydrate: одна запись result=ok, один Hydrate.
		close(f.store.callGate)
		wholeFileWaitDone(t, done)
		if n := hook.count("FETCH_WHOLE_FILE"); n != 1 {
			t.Errorf("записей FETCH_WHOLE_FILE = %d, ожидается 1", n)
		}
		if n := hook.count("result=ok"); n != 2 {
			t.Errorf("записей result=ok = %d, ожидается 2 (задача и сводка)", n)
		}
		if n := f.store.journalCount("platform"); n != 1 {
			t.Errorf("гидратаций (вызовов платформы) = %d, ожидается 1", n)
		}
		if wholeFileInflightHolds(f.p, f.id) {
			t.Error("задача не снята с учёта после завершения")
		}
	})
}

// TestFetchWholeFileEarlyTaskOutlivesAnswer — спека «Задача живёт до конца
// гидратации» (задача 2.10): ответ завершён, Hydrate не вернулся — задача
// числится в работе, записей event=timeout и event=withdrawn нет; после
// возврата Hydrate — одна запись result=ok, реестр пуст.
func TestFetchWholeFileEarlyTaskOutlivesAnswer(t *testing.T) {
	requireWholeFileHydration(t)
	f := newWholeFileEarlyProvider(t, 1<<20)
	hook := wholeFileLogCapture(t)
	f.store.callGate = make(chan struct{})
	ansCh := wholeFileEarlyServe(f.job(), f.p)
	task := wholeFileEarlyTask(t, f.p)
	done := wholeFileRunAsync(f.p, context.Background(), make(chan struct{}), task)
	waitFor(t, func() bool { return f.store.journalCount("platform") >= 1 })
	wholeFileEarlyAdvanceUntil(t, f.fc, wholeFileIssueGrace, func() bool {
		return len(f.raw.transferCalls()) >= 1
	})
	wholeFileEarlyServeDone(t, ansCh)

	// Ответ завершён, задача в работе: запись в реестре, событий отзыва нет.
	if !wholeFileInflightHolds(f.p, f.id) {
		t.Error("задача не числится в работе после ответа")
	}
	if n := hook.count("event=timeout"); n != 0 {
		t.Errorf("записей event=timeout = %d, ожидается 0", n)
	}
	if n := hook.count("event=withdrawn"); n != 0 {
		t.Errorf("записей event=withdrawn = %d, ожидается 0", n)
	}
	if n := len(f.p.wholeFileCh); n != 0 {
		t.Errorf("задач в wholeFileCh = %d, ожидается 0 (ранняя задача владеет файлом)", n)
	}
	// Возврат Hydrate: одна запись result=ok, реестр пуст.
	close(f.store.callGate)
	wholeFileWaitDone(t, done)
	waitFor(t, func() bool { return !wholeFileInflightHolds(f.p, f.id) })
	if n := hook.count("result=ok"); n != 2 {
		t.Errorf("записей result=ok = %d, ожидается 2 (FETCH_WHOLE_FILE и HYDRATE_SUMMARY)", n)
	}
}

// TestFetchWholeFileEarlyDedup — спека «Дедупликация» (задача 2.11): десять
// требований файла при живой ранней задаче — одна задача, один Hydrate,
// девять Debug-записей event=dedup, одна запись FETCH_WHOLE_FILE.
func TestFetchWholeFileEarlyDedup(t *testing.T) {
	requireWholeFileHydration(t)
	const n = 10
	f := newWholeFileEarlyProvider(t, 1<<20)
	hook := wholeFileLogCapture(t)

	ansChs := make([]<-chan error, n)
	for i := 0; i < n; i++ {
		job := f.job()
		job.TransferKey = cfapi.TransferKey(8000 + i)
		job.RequestKey = cfapi.RequestKey(9000 + i)
		ansChs[i] = wholeFileEarlyServe(job, f.p)
	}
	// Одна задача, девять дедупов.
	waitFor(t, func() bool { return hook.count("event=dedup") == n-1 })
	task := wholeFileEarlyTask(t, f.p)
	done := wholeFileRunAsync(f.p, context.Background(), make(chan struct{}), task)
	waitFor(t, func() bool { return f.store.journalCount("platform") >= 1 })
	// Каждый ответ ждёт своё срабатывание grace на общем канале таймеров.
	wholeFileEarlyAdvanceUntil(t, f.fc, wholeFileIssueGrace, func() bool {
		return len(f.raw.transferCalls()) >= n
	})
	for i := 0; i < n; i++ {
		wholeFileEarlyServeDone(t, ansChs[i])
	}
	wholeFileWaitDone(t, done)

	if got := len(f.raw.transferCalls()); got != n {
		t.Errorf("ответов = %d, ожидается %d", got, n)
	}
	if got := hook.count("event=dedup"); got != n-1 {
		t.Errorf("записей event=dedup = %d, ожидается %d", got, n-1)
	}
	if got := f.store.journalCount("platform"); got != 1 {
		t.Errorf("гидратаций = %d, ожидается 1 (задача одна)", got)
	}
	whf := wholeFileLogRecords(hook, "FETCH_WHOLE_FILE")
	if len(whf) != 1 || !strings.Contains(whf[0], "result=ok") {
		t.Errorf("записей FETCH_WHOLE_FILE = %v, ожидается одна result=ok", whf)
	}
	if wholeFileInflightHolds(f.p, f.id) {
		t.Error("задача не снята с учёта")
	}
}

// TestFetchWholeFileEarlyInflightOtherTaskNoWait — спека «Файл занят задачей
// иного рода» (задача 2.12): у файла задача отката/продолжения либо запись с
// иным FileSize — требование отвечено без ожидания (без advance), новая
// задача не ставится, Debug-запись event=declined reason=inflight либо
// reason=size-mismatch; запись отозванной ранней задачи заменяется новой.
func TestFetchWholeFileEarlyInflightOtherTaskNoWait(t *testing.T) {
	requireWholeFileHydration(t)
	const size = int64(1 << 20)

	seed := func(f *wholeFileEarlyFixture, hs *wholeFileHandshake) {
		f.p.wholeFileMu.Lock()
		if f.p.wholeFileInflight == nil { // карта создаётся лениво — как в линии
			f.p.wholeFileInflight = make(map[uint64]*wholeFileHandshake)
		}
		f.p.wholeFileInflight[f.id] = hs
		f.p.wholeFileMu.Unlock()
	}

	t.Run("задача отката в работе — declined inflight", func(t *testing.T) {
		f := newWholeFileEarlyProvider(t, size)
		hook := wholeFileLogCapture(t)
		seed(f, newWholeFileHandshake(f.id, size, false)) // задача порядка линии
		pre := f.fc.Now()

		ansCh := wholeFileEarlyServe(f.job(), f.p)
		wholeFileEarlyServeDone(t, ansCh)

		if n := hook.count("event=declined reason=inflight"); n != 1 {
			t.Errorf("записей event=declined reason=inflight = %d, ожидается 1", n)
		}
		if levels := wholeFileLogLevels(hook, "event=declined"); len(levels) != 1 || levels[0] != logrus.DebugLevel {
			t.Errorf("уровень записи declined = %v, ожидается [Debug]", levels)
		}
		calls := f.raw.transferCalls()
		if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess {
			t.Errorf("ответ джобы: %v, ожидается один успешный без ожидания", calls)
		}
		if !f.fc.Now().Equal(pre) {
			t.Error("часы продвигались — требование ждало уведомление")
		}
		if n := len(f.p.wholeFileCh); n != 0 {
			t.Errorf("задач в wholeFileCh = %d, ожидается 0 (новая задача не ставится)", n)
		}
		if n := hook.count("event=dedup"); n != 0 {
			t.Errorf("записей event=dedup = %d, ожидается 0", n)
		}
	})

	t.Run("иной FileSize — declined size-mismatch", func(t *testing.T) {
		f := newWholeFileEarlyProvider(t, size)
		hook := wholeFileLogCapture(t)
		seed(f, newWholeFileHandshake(f.id, size+1, true)) // ранняя задача иного размера
		pre := f.fc.Now()

		ansCh := wholeFileEarlyServe(f.job(), f.p)
		wholeFileEarlyServeDone(t, ansCh)

		if n := hook.count("event=declined reason=size-mismatch"); n != 1 {
			t.Errorf("записей event=declined reason=size-mismatch = %d, ожидается 1", n)
		}
		if n := hook.count("event=declined reason=inflight"); n != 0 {
			t.Errorf("записей reason=inflight = %d, ожидается 0 (размер назван отдельно)", n)
		}
		if n := len(f.raw.transferCalls()); n != 1 || f.raw.transferCalls()[0].status != cfapi.StatusSuccess {
			t.Errorf("ответ джобы: %v, ожидается один успешный без ожидания", f.raw.transferCalls())
		}
		if !f.fc.Now().Equal(pre) {
			t.Error("часы продвигались — требование ждало уведомление")
		}
		if n := len(f.p.wholeFileCh); n != 0 {
			t.Errorf("задач в wholeFileCh = %d, ожидается 0 (новая задача не ставится)", n)
		}
	})

	t.Run("запись отозванной ранней задачи заменяется новой", func(t *testing.T) {
		f := newWholeFileEarlyProvider(t, size)
		hook := wholeFileLogCapture(t)
		hsW := newWholeFileHandshake(f.id, size, true)
		if hsW.claim(f.p) {
			t.Fatal("claim без выдачи вернул истину")
		}
		seed(f, hsW) // запись отозванной ранней задачи ещё в реестре

		ansCh := wholeFileEarlyServe(f.job(), f.p)
		task := wholeFileEarlyTask(t, f.p)
		if task.handshake == hsW {
			t.Fatal("новая задача переиспользовала рукопожатие отозванной")
		}
		done := wholeFileRunAsync(f.p, context.Background(), make(chan struct{}), task)
		waitFor(t, func() bool { return f.store.journalCount("platform") >= 1 })
		wholeFileEarlyAdvanceUntil(t, f.fc, wholeFileIssueGrace, func() bool {
			return len(f.raw.transferCalls()) >= 1
		})
		wholeFileEarlyServeDone(t, ansCh)
		wholeFileWaitDone(t, done)

		if n := hook.count("event=declined"); n != 0 {
			t.Errorf("записей event=declined = %d, ожидается 0 (запись заменена)", n)
		}
		if n := hook.count("event=dedup"); n != 0 {
			t.Errorf("записей event=dedup = %d, ожидается 0", n)
		}
		whf := wholeFileLogRecords(hook, "FETCH_WHOLE_FILE")
		if len(whf) != 1 || !strings.Contains(whf[0], "result=ok") {
			t.Errorf("записей FETCH_WHOLE_FILE = %v, ожидается одна result=ok", whf)
		}
		if wholeFileInflightHolds(f.p, f.id) {
			t.Error("заменившая задача не снята с учёта")
		}
	})
}

// TestFetchWholeFileEarlyConcurrentRequirements — спека «Одновременные
// требования» (задача 2.13): шесть требований одного файла одновременно —
// все ответы байт-в-байт равны backend, задача одна, Hydrate один, после
// задач реестр пуст (-race без DATA_RACE).
func TestFetchWholeFileEarlyConcurrentRequirements(t *testing.T) {
	requireWholeFileHydration(t)
	const n = 6
	f := newWholeFileEarlyProvider(t, 1<<20)
	hook := wholeFileLogCapture(t)

	ansChs := make([]<-chan error, n)
	for i := 0; i < n; i++ {
		job := f.job()
		job.TransferKey = cfapi.TransferKey(8100 + i)
		job.RequestKey = cfapi.RequestKey(9100 + i)
		ansChs[i] = wholeFileEarlyServe(job, f.p)
	}
	task := wholeFileEarlyTask(t, f.p)
	done := wholeFileRunAsync(f.p, context.Background(), make(chan struct{}), task)
	waitFor(t, func() bool { return f.store.journalCount("platform") >= 1 })
	// Каждый ответ ждёт своё срабатывание grace на общем канале таймеров.
	wholeFileEarlyAdvanceUntil(t, f.fc, wholeFileIssueGrace, func() bool {
		return len(f.raw.transferCalls()) >= n
	})
	for i := 0; i < n; i++ {
		wholeFileEarlyServeDone(t, ansChs[i])
	}
	wholeFileWaitDone(t, done)

	calls := f.raw.transferCalls()
	if len(calls) != n {
		t.Fatalf("ответов = %d, ожидается %d", len(calls), n)
	}
	for i, c := range calls {
		if c.status != cfapi.StatusSuccess || !bytes.Equal(c.data, f.data) {
			t.Errorf("ответ %d не совпал с backend (status=%#x)", i, uint32(c.status))
		}
	}
	if got := f.store.journalCount("platform"); got != 1 {
		t.Errorf("гидратаций = %d, ожидается 1 (задача одна)", got)
	}
	if got := hook.count("event=dedup"); got != n-1 {
		t.Errorf("записей event=dedup = %d, ожидается %d", got, n-1)
	}
	if got := hook.count("FETCH_WHOLE_FILE"); got != 1 {
		t.Errorf("записей FETCH_WHOLE_FILE = %d, ожидается 1", got)
	}
	// После задач реестр пуст.
	waitFor(t, func() bool { return !wholeFileInflightHolds(f.p, f.id) })
}

// TestFetchWholeFileEarlyQueueFullFallsBack — спека «Очередь полна»
// (задача 2.14): канал wholeFileCh полон — ранняя задача не ставится, ответ
// без ожидания, Debug-запись event=declined reason=queue-full, запись
// FETCH_WHOLE_FILE result=drop не пишется; после ответа порядок линии даёт
// result=drop reason=queue-full.
func TestFetchWholeFileEarlyQueueFullFallsBack(t *testing.T) {
	requireWholeFileHydration(t)
	f := newWholeFileEarlyProvider(t, 1<<20)
	hook := wholeFileLogCapture(t)
	// Заполнение очереди: wholeFileQueueCap задач разных файлов.
	for i := 0; i < wholeFileQueueCap; i++ {
		path := filepath.Join(f.p.root, fmt.Sprintf("q%d.bin", i))
		if !f.p.scheduleWholeFileHydration(wholeFileJob(uint64(2000+i), 1<<20, path)) {
			t.Fatalf("постановка %d отклонена на пустом канале", i)
		}
	}

	ansCh := wholeFileEarlyServe(f.job(), f.p)
	wholeFileEarlyServeDone(t, ansCh)

	if n := hook.count("event=declined reason=queue-full"); n != 1 {
		t.Errorf("записей event=declined reason=queue-full = %d, ожидается 1", n)
	}
	if levels := wholeFileLogLevels(hook, "event=declined"); len(levels) != 1 || levels[0] != logrus.DebugLevel {
		t.Errorf("уровень записи declined = %v, ожидается [Debug]", levels)
	}
	// Отказ ранней постановки не пишет FETCH_WHOLE_FILE result=drop: запись
	// drop ровно одна — от постановки порядка линии после ответа.
	if n := hook.count("result=drop reason=queue-full"); n != 1 {
		t.Errorf("записей result=drop reason=queue-full = %d, ожидается 1 (после ответа)", n)
	}
	if n := hook.count("FETCH_WHOLE_EARLY"); n != 1 {
		t.Errorf("записей FETCH_WHOLE_EARLY = %d, ожидается 1 (только declined)", n)
	}
	calls := f.raw.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess {
		t.Errorf("ответ джобы при полной очереди: %+v, ожидается один успешный без ожидания", calls)
	}
	if n := len(f.p.wholeFileCh); n != wholeFileQueueCap {
		t.Errorf("длина очереди = %d, ожидается %d (ранняя задача не ставилась)", n, wholeFileQueueCap)
	}
	if wholeFileInflightHolds(f.p, f.id) {
		t.Error("файл числится в работе — отказ постановки должен был оставить реестр свободным")
	}
}

// TestFetchWholeFileEarlyNotStartedOutsideScope — спека «Вне области
// действия ранней задачи» (задача 2.15): требование в активной сессии, с
// флагом explicit, с меткой «битый», отменённое до начала обслуживания и
// ranged-джоба — ранняя задача не ставится, ожидания нет, записей
// FETCH_WHOLE_EARLY нет.
func TestFetchWholeFileEarlyNotStartedOutsideScope(t *testing.T) {
	requireWholeFileHydration(t)
	const size = int64(1 << 20)
	cases := []struct {
		name   string
		wiring func(t *testing.T, f *wholeFileEarlyFixture, job *cfapi.FetchDataJob)
	}{
		{"активная сессия явной гидратации", func(t *testing.T, f *wholeFileEarlyFixture, job *cfapi.FetchDataJob) {
			job.FileKey = 555
			f.p.hydration.add(job.FileKey, 0, size, hydrationBlock)
		}},
		{"флаг explicit", func(t *testing.T, f *wholeFileEarlyFixture, job *cfapi.FetchDataJob) {
			job.Flags = cfapi.CallbackFetchDataFlagExplicitHydration
		}},
		{"метка битый", func(t *testing.T, f *wholeFileEarlyFixture, job *cfapi.FetchDataJob) {
			mark := BrokenMark{Ino: job.FileID, Path: job.Path, Reason: "missing", Since: time.Now()}
			if _, err := f.p.broken.Mark(mark); err != nil {
				t.Fatalf("broken mark: %v", err)
			}
		}},
		{"отмена до начала обслуживания", func(t *testing.T, f *wholeFileEarlyFixture, job *cfapi.FetchDataJob) {
			job.Cancel.Store(true)
		}},
		{"ranged-джоба", func(t *testing.T, f *wholeFileEarlyFixture, job *cfapi.FetchDataJob) {
			job.RequiredOffset = 65536
			job.RequiredLength = size - 65536
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newWholeFileEarlyProvider(t, size)
			hook := wholeFileLogCapture(t)
			job := f.job()
			pre := f.fc.Now()
			tc.wiring(t, f, job)

			ansCh := wholeFileEarlyServe(job, f.p)
			wholeFileEarlyServeDone(t, ansCh)

			if n := hook.count("FETCH_WHOLE_EARLY"); n != 0 {
				t.Errorf("записей FETCH_WHOLE_EARLY = %d, ожидается 0", n)
			}
			if n := len(f.p.wholeFileCh); n != 0 {
				t.Errorf("задач в wholeFileCh = %d, ожидается 0 (ранняя задача не ставится)", n)
			}
			if wholeFileInflightHolds(f.p, f.id) {
				t.Error("файл числится в работе — ранняя задача поставлена вне скоупа")
			}
			if !f.fc.Now().Equal(pre) {
				t.Error("часы продвигались — было ожидание уведомления")
			}
			if n := len(f.raw.hydrateCalls()); n != 0 {
				t.Errorf("Hydrate вызван: %d", n)
			}
			if n := len(f.raw.transferCalls()); n == 0 {
				t.Error("задание не отвечено")
			}
		})
	}
}

// TestFetchWholeFileEarlyCancelBeforeIssue — спека «Отмена до выдачи»
// (задача 2.16): флаг отмены выставлен, пока путь ответа ждёт уведомление —
// ответ StatusCloudFileRequestCanceled на всё задание без TransferData с
// данными; ранняя задача отозвана, Hydrate не вызван.
func TestFetchWholeFileEarlyCancelBeforeIssue(t *testing.T) {
	requireWholeFileHydration(t)
	f := newWholeFileEarlyProvider(t, 24<<20)
	hook := wholeFileLogCapture(t)
	// Исполнителей нет: запрос не выдан.
	job := f.job()
	ansCh := wholeFileEarlyServe(job, f.p)
	task := wholeFileEarlyTask(t, f.p) // ранняя задача взята — исполнитель появится позже
	// Путь ответа ждёт уведомление: первая порция прочитана (чтение шло
	// параллельно; сигнал — запись piece сразу после Pread первой порции).
	waitFor(t, func() bool { return hook.count("phase=piece") >= 1 })
	// Отмена выставлена во время ожидания; ожидание доигрывает до срока.
	job.Cancel.Store(true)
	f.fc.advance(DefaultWholeFileIssueWait)
	wholeFileEarlyServeDone(t, ansCh)

	// Ответ — отмена на всё задание (доставленных порций нет), без данных.
	calls := f.raw.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusCloudFileRequestCanceled {
		t.Fatalf("ответы %v, ожидается один ответ отмены на всё задание", calls)
	}
	if calls[0].offset != 0 || calls[0].length != f.size || len(calls[0].data) != 0 {
		t.Errorf("ответ отмены: [%d,+%d) data=%d, ожидается [0,%d) без данных", calls[0].offset, calls[0].length, len(calls[0].data), f.size)
	}
	// Ранняя задача отозвана, Hydrate не вызван (исполнителей не было):
	// регистрация снята отзывом — постановка отката зарегистрировала файл.
	if n := f.store.journalCount("platform"); n != 0 {
		t.Errorf("вызовов платформы = %d, ожидается 0", n)
	}
	if n := len(f.raw.hydrateCalls()); n != 0 {
		t.Errorf("Hydrate вызван: %d", n)
	}
	// Исполнитель, взявший отозванную задачу: платформу не вызывает.
	done := wholeFileRunAsync(f.p, context.Background(), make(chan struct{}), task)
	wholeFileWaitDone(t, done)
	if n := hook.count("event=withdrawn"); n != 1 {
		t.Errorf("записей event=withdrawn = %d, ожидается 1", n)
	}
	if n := len(f.raw.hydrateCalls()); n != 0 {
		t.Errorf("Hydrate вызван после отзыва: %d", n)
	}
	if n := f.store.journalCount("platform"); n != 0 {
		t.Errorf("вызовов платформы после отзыва = %d, ожидается 0", n)
	}
}

// TestFetchWholeFileEarlyCancelAfterIssue — спека «Отмена после выдачи»
// (задача 2.17): запрос выдан, отмена выставлена до доставки первой порции —
// ответ отменой на всё задание; Hydrate ранней задачи вернул код отмены:
// Warn-запись result=err, Debug-запись подавления события, отметка
// «требование прервано» (event=armed), событий FETCH_AV_STALL нет. Запись
// подавления требует живого наблюдения детектора — его ставит успешный
// монолит первого требования того же файла (в порядке «до ответа» требование
// тоже приходит и выдаёт запрос; отмена ответом на остаток здесь — флаг
// Cancel до доставки первой порции).
func TestFetchWholeFileEarlyCancelAfterIssue(t *testing.T) {
	requireWholeFileHydration(t)
	f := newWholeFileEarlyProvider(t, 1<<20)
	hook := wholeFileLogCapture(t)
	t.Cleanup(f.p.avScan.stopLanding)
	// Наблюдение посадки живо: успешный монолит первого требования ставит
	// его (замер размера детектора — по индексу и StatOf).
	f.setStandard(0)
	f.raw.mu.Lock()
	f.raw.stats = map[string]fakeStat{f.path: {size: f.size}}
	f.raw.mu.Unlock()
	// Требование 1: успешный монолит с выданным запросом — задача после
	// ответа не ставится (ранняя задача владеет файлом).
	ansCh := wholeFileEarlyServe(f.job(), f.p)
	task := wholeFileEarlyTask(t, f.p)
	done := wholeFileRunAsync(f.p, context.Background(), make(chan struct{}), task)
	waitFor(t, func() bool { return f.store.journalCount("platform") >= 1 })
	wholeFileEarlyAdvanceUntil(t, f.fc, wholeFileIssueGrace, func() bool {
		return len(f.raw.transferCalls()) >= 1
	})
	wholeFileEarlyServeDone(t, ansCh)
	wholeFileWaitDone(t, done)
	// Реестр свободен для второго требования.
	waitFor(t, func() bool { return !wholeFileInflightHolds(f.p, f.id) })

	// Требование 2: запрос выдан, отмена до доставки первой порции;
	// Hydrate ранней задачи вернёт код отмены (0x800703E3).
	f.store.setCallErr(hrOf(0x800703E3))
	job := f.job()
	ansCh = wholeFileEarlyServe(job, f.p)
	task = wholeFileEarlyTask(t, f.p)
	done = wholeFileRunAsync(f.p, context.Background(), make(chan struct{}), task)
	waitFor(t, func() bool { return f.store.journalCount("platform") >= 2 })
	job.Cancel.Store(true)
	wholeFileEarlyAdvanceUntil(t, f.fc, wholeFileIssueGrace, func() bool {
		return len(f.raw.transferCalls()) >= 2 // ответ требования 1 + отмена требования 2
	})
	wholeFileEarlyServeDone(t, ansCh)
	wholeFileWaitDone(t, done)

	// Ответ отменой на всё задание.
	calls := f.raw.transferCalls()
	last := calls[len(calls)-1]
	if last.status != cfapi.StatusCloudFileRequestCanceled || last.offset != 0 || last.length != f.size || len(last.data) != 0 {
		t.Errorf("ответ отмены: [%d,+%d) data=%d status=%#x, ожидается [0,%d) без данных",
			last.offset, last.length, len(last.data), uint32(last.status), f.size)
	}
	// Хвост ранней задачи: Warn result=err (waited=0ms), подавление события,
	// отметка «требование прервано».
	if n := hook.countWarn("result=err waited=0ms"); n != 1 {
		t.Errorf("Warn result=err waited=0ms = %d, ожидается 1", n)
	}
	if n := hook.count(fmt.Sprintf("av-stall: whole-file hydration canceled, event suppressed fileID=%d hresult=0x800703e3", f.id)); n != 1 {
		t.Errorf("Debug-записей подавления = %d, ожидается 1: %v", n, hook.snapshotOf("event suppressed"))
	}
	if n := hook.count("event=armed"); n != 1 {
		t.Errorf("записей event=armed = %d, ожидается 1", n)
	}
	if _, live := f.p.wholeFileInterruptedLive(f.id, f.size); !live {
		t.Error("отметка «требование прервано» не поставлена")
	}
	if n := hook.count("FETCH_AV_STALL"); n != 0 {
		t.Errorf("записей FETCH_AV_STALL = %d, ожидается 0 (отмена — не событие)", n)
	}
	if n := hook.count("[progress] av-stall:"); n != 0 {
		t.Errorf("маркеров av-stall = %d, ожидается 0", n)
	}
}

// TestFetchWholeFileEarlyBackendFailureMidAnswer — спека «Отказ backend в
// середине ответа при выданном запросе» (задача 2.18): первая порция
// доставлена, чтение второй вернуло ошибку, Hydrate ранней задачи вернул
// ошибку без кода отмены — ответ код отказа на остаток [off+delivered,
// off+len); ровно одна Warn result=err с waited=0ms; отметки нет; событий
// FETCH_AV_STALL нет; задача снята с учёта.
func TestFetchWholeFileEarlyBackendFailureMidAnswer(t *testing.T) {
	requireWholeFileHydration(t)
	f := newWholeFileEarlyProvider(t, 24<<20)
	hook := wholeFileLogCapture(t)
	// Hydrate ранней задачи откажет без кода отмены.
	f.store.setCallErr(errFake("fake: backend недоступен"))
	// Чтение второй порции вернёт ошибку backend.
	f.backend.mu.Lock()
	f.backend.fileHook = func(file *fakeFetchFile) {
		file.onRead = func(call int, off int64) {
			if off >= hydrationPortion {
				file.readErr = syscall.EIO
			}
		}
	}
	f.backend.mu.Unlock()

	ansCh := wholeFileEarlyServe(f.job(), f.p)
	task := wholeFileEarlyTask(t, f.p)
	done := wholeFileRunAsync(f.p, context.Background(), make(chan struct{}), task)
	// Отказ ранней задачи — до конца ответа (ответ ждёт grace).
	waitFor(t, func() bool { return hook.countWarn("result=err waited=0ms") == 1 })
	wholeFileEarlyAdvanceUntil(t, f.fc, wholeFileIssueGrace, func() bool {
		return len(f.raw.transferCalls()) >= 2 // порция 1 + отказ на остаток
	})
	wholeFileEarlyServeDone(t, ansCh)
	wholeFileWaitDone(t, done)

	calls := f.raw.transferCalls()
	if len(calls) != 2 {
		t.Fatalf("ответов = %d, ожидается 2 (порция 1 + отказ на остаток)", len(calls))
	}
	if calls[0].status != cfapi.StatusSuccess || calls[0].offset != 0 || calls[0].length != hydrationPortion ||
		!bytes.Equal(calls[0].data, f.data[:hydrationPortion]) {
		t.Errorf("порция 1 не совпала с backend: [%d,+%d)", calls[0].offset, calls[0].length)
	}
	if calls[1].status == cfapi.StatusSuccess || calls[1].offset != hydrationPortion ||
		calls[1].length != f.size-hydrationPortion || len(calls[1].data) != 0 {
		t.Errorf("отказ на остаток: [%d,+%d) data=%d, ожидается [%d,+%d) без данных",
			calls[1].offset, calls[1].length, len(calls[1].data), hydrationPortion, f.size-hydrationPortion)
	}
	// Ровно одна Warn result=err с waited=0ms.
	if n := hook.countWarn("result=err waited=0ms"); n != 1 {
		t.Errorf("Warn result=err waited=0ms = %d, ожидается 1", n)
	}
	// Отметки нет (код без отмены — отметка снята), событий нет.
	if _, live := f.p.wholeFileInterruptedLive(f.id, f.size); live {
		t.Error("поставлена отметка «требование прервано» без кода отмены")
	}
	if n := hook.count("FETCH_AV_STALL"); n != 0 {
		t.Errorf("записей FETCH_AV_STALL = %d, ожидается 0 (наблюдения ещё нет)", n)
	}
	// Задача снята с учёта.
	waitFor(t, func() bool { return !wholeFileInflightHolds(f.p, f.id) })
}

// TestFetchWholeFileEarlyHydrateRejectAfterIssue — спека «Отказ платформы
// сразу после выдачи», «Ранний отказ и откат» (задача 2.19): CfHydratePlaceholder
// ранней задачи вернул 0x8007017C до конца успешного ответа — Warn result=err,
// после ответа одна задача отката, доведённая до result=ok (и второй
// подслучай — до result=skip); две записи FETCH_WHOLE_FILE; событий
// FETCH_AV_STALL нет.
func TestFetchWholeFileEarlyHydrateRejectAfterIssue(t *testing.T) {
	requireWholeFileHydration(t)
	cases := []struct {
		name       string
		onDisk     int64
		wantResult string
	}{
		{"задача отката доведена до result=ok", 0, "result=ok"},
		{"задача отката доведена до result=skip", -1, "result=skip"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newWholeFileEarlyProvider(t, 1<<20)
			hook := wholeFileLogCapture(t)
			// CfHydratePlaceholder ранней задачи отвечает 0x8007017C
			// (RESTART_HYDRATION на требование платформой отвергнут).
			f.store.setCallErr(hrOf(0x8007017C))
			ansCh := wholeFileEarlyServe(f.job(), f.p)
			task := wholeFileEarlyTask(t, f.p)
			done := wholeFileRunAsync(f.p, context.Background(), make(chan struct{}), task)
			// Отказ — до конца успешного ответа (ответ ждёт grace).
			waitFor(t, func() bool { return hook.countWarn("result=err waited=0ms") == 1 })
			wholeFileEarlyAdvanceUntil(t, f.fc, wholeFileIssueGrace, func() bool {
				return len(f.raw.transferCalls()) >= 1
			})
			wholeFileEarlyServeDone(t, ansCh)
			wholeFileWaitDone(t, done)
			if n := hook.count("FETCH_AV_STALL"); n != 0 {
				t.Fatalf("записей FETCH_AV_STALL = %d, ожидается 0 (наблюдения ещё нет)", n)
			}
			// После ответа — одна задача отката.
			fallback := wholeFileEarlyTask(t, f.p)
			if tc.onDisk >= 0 {
				f.setStandard(tc.onDisk) // посадки нет — пять замеров до Hydrate
			} else {
				f.setStandard(f.size) // посажено целиком — skip на первом замере
			}
			fbDone := wholeFileRunAsync(f.p, context.Background(), make(chan struct{}), fallback)
			if tc.onDisk >= 0 {
				base := standardOfCallsSnapshot(f.raw)
				wholeFileTickPerMeasure(t, f.fc, f.raw, base, wholeFileSettleTicks)
				waitFor(t, func() bool { return len(f.raw.hydrateCalls()) == 1 })
			} else {
				f.fc.advance(wholeFileSettlePoll)
				waitFor(t, func() bool { return standardOfCallsSnapshot(f.raw) >= 1 })
			}
			wholeFileWaitDone(t, fbDone)
			// Две записи FETCH_WHOLE_FILE: err ранней задачи и результат отката.
			whf := wholeFileLogRecords(hook, "FETCH_WHOLE_FILE")
			if len(whf) != 2 {
				t.Fatalf("записей FETCH_WHOLE_FILE = %d (%v), ожидается 2", len(whf), whf)
			}
			if n := hook.count(tc.wantResult); n == 0 {
				t.Errorf("записи %q нет: %v", tc.wantResult, whf)
			}
			if n := hook.count("FETCH_AV_STALL"); n != 0 {
				t.Errorf("записей FETCH_AV_STALL = %d, ожидается 0", n)
			}
			if wholeFileInflightHolds(f.p, f.id) {
				t.Error("задача отката не снята с учёта")
			}
		})
	}
}

// TestFetchWholeFileEarlyFileGoneDuringAnswer — спека «Файл удалён во время
// ответа» (задача 2.20): Hydrate ранней задачи вернул ошибку без кода отмены
// (файл удалён) — Warn result=err, отметка снята, событий FETCH_AV_STALL
// нет, задача снята с учёта; ответ требования неуспешен (объекта нет в
// backend) — задача отката не ставится.
func TestFetchWholeFileEarlyFileGoneDuringAnswer(t *testing.T) {
	requireWholeFileHydration(t)
	f := newWholeFileEarlyProvider(t, 1<<20)
	hook := wholeFileLogCapture(t)
	// Файл удалён: объекта нет в backend — ответ откажется.
	delete(f.backend.files, "/early.bin")
	// Отказ Hydrate ранней задачи без кода отмены.
	f.store.setCallErr(errFake("fake: placeholder gone"))
	// Предварительно поставленная отметка (прошлое прерывание) — отказ без
	// кода отмены снимает её.
	f.p.wholeFileMu.Lock()
	f.p.wholeFileInterrupted = map[uint64]wholeFileInterrupt{
		f.id: {size: f.size, onDisk: 0, at: time.Now()},
	}
	f.p.wholeFileMu.Unlock()
	// Порядок детерминирован: чтение первой порции держится, пока ранняя
	// задача не доведёт отказ (Warn result=err), — отказ задачи до конца
	// ответа.
	f.backend.mu.Lock()
	f.backend.fileHook = func(file *fakeFetchFile) {
		file.onRead = func(call int, off int64) {
			deadline := time.Now().Add(3 * time.Second)
			for hook.countWarn("result=err waited=0ms") == 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
		}
	}
	f.backend.mu.Unlock()

	ansCh := wholeFileEarlyServe(f.job(), f.p)
	task := wholeFileEarlyTask(t, f.p)
	done := wholeFileRunAsync(f.p, context.Background(), make(chan struct{}), task)
	wholeFileEarlyServeDone(t, ansCh)
	wholeFileWaitDone(t, done)

	if n := hook.countWarn("result=err waited=0ms"); n != 1 {
		t.Errorf("Warn result=err waited=0ms = %d, ожидается 1", n)
	}
	if _, live := f.p.wholeFileInterruptedLive(f.id, f.size); live {
		t.Error("отметка «требование прервано» не снята отказом без кода отмены")
	}
	if n := hook.count("FETCH_AV_STALL"); n != 0 {
		t.Errorf("записей FETCH_AV_STALL = %d, ожидается 0", n)
	}
	if n := hook.count("[progress] av-stall:"); n != 0 {
		t.Errorf("маркеров av-stall = %d, ожидается 0", n)
	}
	// Задача снята с учёта; задача отката не ставится (ответ неуспешен).
	waitFor(t, func() bool { return !wholeFileInflightHolds(f.p, f.id) })
	if n := len(f.p.wholeFileCh); n != 0 {
		t.Errorf("задач в wholeFileCh = %d, ожидается 0 (ответ неуспешен)", n)
	}
	calls := f.raw.transferCalls()
	if len(calls) != 1 || calls[0].status == cfapi.StatusSuccess {
		t.Errorf("ответ джобы: %+v, ожидается один отказ (объекта нет)", calls)
	}
}

// TestFetchWholeFileEarlyStopDuringWait — спека «Остановка во время
// ожидания» (задача 2.21): контекст задания отменён (Stop провайдера), пока
// путь ответа ждёт уведомление — Debug-запись event=stopped, ранняя задача
// отозвана, Stop завершился в пределах stopWait, Hydrate после остановки не
// вызван.
func TestFetchWholeFileEarlyStopDuringWait(t *testing.T) {
	requireWholeFileHydration(t)
	f := newWholeFileEarlyProvider(t, 24<<20)
	hook := wholeFileLogCapture(t)
	// Провайдер в состоянии «как после Start»: Stop закроет stop и отменит
	// контекст serve, который наследует jctx задания.
	f.p.stopMu.Lock()
	f.p.stop = make(chan struct{})
	f.p.stopCtx, f.p.stopCancel = context.WithCancel(context.Background())
	f.p.stopMu.Unlock()
	f.p.conn = &cfapi.Connection{SyncRootPath: f.p.root, Key: cfapi.ConnectionKey{Internal: 1}}
	f.p.running = true

	job := f.job()
	ansCh := make(chan error, 1)
	go func() {
		ansCh <- handleFetchData(f.p.stopCtx, f.p, job)
	}()
	// Ранняя задача в очереди: исполнителя нет — выдача не случится, Stop
	// прервёт ожидание отменой контекста задания.
	task := wholeFileEarlyTask(t, f.p)
	// Путь ответа ждёт уведомление: первая порция прочитана (чтение шло
	// параллельно; сигнал — запись piece сразу после Pread первой порции).
	waitFor(t, func() bool { return hook.count("phase=piece") >= 1 })
	// Stop во время ожидания: контекст задания отменён — ожидание прерывается.
	stopStart := time.Now()
	if err := f.p.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if elapsed := time.Since(stopStart); elapsed > f.p.stopWait {
		t.Errorf("Stop занял %s, потолок stopWait %s", elapsed, f.p.stopWait)
	}
	wholeFileEarlyServeDone(t, ansCh)

	// Debug-запись event=stopped.
	if n := hook.count("event=stopped"); n != 1 {
		t.Fatalf("записей event=stopped = %d, ожидается 1: %v", n, hook.snapshotOf("event=stopped"))
	}
	if levels := wholeFileLogLevels(hook, "event=stopped"); len(levels) != 1 || levels[0] != logrus.DebugLevel {
		t.Errorf("уровень записи stopped = %v, ожидается [Debug]", levels)
	}
	// Ранняя задача отозвана (запись снята отзывом), Hydrate после остановки
	// не вызван: задача слита Stop'ом, исполнителей нет.
	_ = task
	if n := len(f.raw.hydrateCalls()); n != 0 {
		t.Errorf("Hydrate вызван после остановки: %d", n)
	}
	if n := f.store.journalCount("platform"); n != 0 {
		t.Errorf("вызовов платформы = %d, ожидается 0", n)
	}
}

// TestFetchWholeFileEarlyFailedAfterAnswerEvent — спека «Отказ после
// ответа» (задача 2.22): ранняя задача отказалась без кода отмены после
// успешного ответа при живом наблюдении детектора — событие FETCH_AV_STALL
// с basis=whole-file-hydration-failed, как у задачи линии; тот же отказ до
// конца успешного ответа события не даёт.
func TestFetchWholeFileEarlyFailedAfterAnswerEvent(t *testing.T) {
	requireWholeFileHydration(t)
	const size = int64(1 << 20) // монолит не ниже AVScanMonolithFloor

	t.Run("отказ до конца ответа — события нет", func(t *testing.T) {
		f := newWholeFileEarlyProvider(t, size)
		hook := wholeFileLogCapture(t)
		t.Cleanup(f.p.avScan.stopLanding)
		// Замер размера детектора: путь из индекса и StatOf дают монолит.
		f.setStandard(0)
		f.raw.mu.Lock()
		f.raw.stats = map[string]fakeStat{f.path: {size: size}}
		f.raw.mu.Unlock()
		// Отказ платформы без кода отмены — до конца ответа.
		f.store.setCallErr(errFake("fake: backend недоступен"))
		ansCh := wholeFileEarlyServe(f.job(), f.p)
		task := wholeFileEarlyTask(t, f.p)
		done := wholeFileRunAsync(f.p, context.Background(), make(chan struct{}), task)
		waitFor(t, func() bool { return hook.countWarn("result=err waited=0ms") == 1 })
		if n := hook.count("FETCH_AV_STALL"); n != 0 {
			t.Fatalf("записей FETCH_AV_STALL до ответа = %d, ожидается 0 (наблюдения ещё нет)", n)
		}
		wholeFileEarlyAdvanceUntil(t, f.fc, wholeFileIssueGrace, func() bool {
			return len(f.raw.transferCalls()) >= 1
		})
		wholeFileEarlyServeDone(t, ansCh)
		wholeFileWaitDone(t, done)
		// Ответ успешен: наблюдение детектора поставлено им, но отказ ранней
		// задачи случился ДО ответа — событие не возникает (основа C ищет
		// наблюдение в момент отказа).
		if n := hook.count("FETCH_AV_STALL"); n != 0 {
			t.Errorf("записей FETCH_AV_STALL = %d, ожидается 0", n)
		}
		if n := hook.count("[progress] av-stall:"); n != 0 {
			t.Errorf("маркеров av-stall = %d, ожидается 0", n)
		}
		if n := hook.countWarn("result=err waited=0ms"); n != 1 {
			t.Errorf("Warn result=err waited=0ms = %d, ожидается 1", n)
		}
	})

	t.Run("отказ после ответа — событие как у задачи линии", func(t *testing.T) {
		f := newWholeFileEarlyProvider(t, size)
		hook := wholeFileLogCapture(t)
		t.Cleanup(f.p.avScan.stopLanding)
		f.setStandard(0)
		f.raw.mu.Lock()
		f.raw.stats = map[string]fakeStat{f.path: {size: size}}
		f.raw.mu.Unlock()
		// Выдача состоялась, «вызов платформы» держится: ответ успеет
		// завершиться успешно, наблюдение детектора — живо.
		f.store.callGate = make(chan struct{})
		ansCh := wholeFileEarlyServe(f.job(), f.p)
		task := wholeFileEarlyTask(t, f.p)
		done := wholeFileRunAsync(f.p, context.Background(), make(chan struct{}), task)
		waitFor(t, func() bool { return f.store.journalCount("platform") >= 1 })
		wholeFileEarlyAdvanceUntil(t, f.fc, wholeFileIssueGrace, func() bool {
			return len(f.raw.transferCalls()) >= 1
		})
		wholeFileEarlyServeDone(t, ansCh)
		if n := hook.count("FETCH_AV_STALL"); n != 0 {
			t.Fatalf("записей FETCH_AV_STALL после успешного ответа = %d, ожидается 0", n)
		}
		// Теперь отказ платформы без кода отмены: наблюдение живо — событие.
		f.store.setCallErr(errFake("fake: backend недоступен"))
		close(f.store.callGate)
		wholeFileWaitDone(t, done)
		if n := hook.countWarn("basis=whole-file-hydration-failed"); n != 1 {
			t.Fatalf("Warn FETCH_AV_STALL основы C = %d, ожидается 1: %v", n, hook.snapshotOf("FETCH_AV_STALL"))
		}
		if n := hook.count("[progress] av-stall: events=1 files=1"); n != 1 {
			t.Errorf("маркеров av-stall = %d, ожидается 1", n)
		}
		if n := hook.countWarn("result=err waited=0ms"); n != 1 {
			t.Errorf("Warn result=err waited=0ms = %d, ожидается 1", n)
		}
		if wholeFileInflightHolds(f.p, f.id) {
			t.Error("отказавшая задача не снята с учёта")
		}
	})
}

// --- Агрегаторная точка ожидания (ревью: путь fetchAggAnswer без
// юнит-покрытия; перепроверка abandon и отмены после gate.await). ---

// waitForAggregatorArmed — дожидается сигнала «таймер ожидания взведён»:
// горутина ответа стоит в select ожидания выдачи.
func waitForAggregatorArmed(t *testing.T, f *wholeFileEarlyFixture) {
	t.Helper()
	waitFor(t, func() bool { return f.issueClock.armed() })
}

// TestFetchWholeFileEarlyAggregatorIssuedBeforeFirstTransfer — выдача на
// агрегаторном ответе (ревью, п. 2): требование len < окна агрегатора
// (FileKey раскрыт) отвечает через fetchAggAnswer; уведомление о выдаче —
// раньше первого TransferData с данными, одна запись event=issued; после
// ответа задача порядка линии не ставится. Путь агрегатора доказан счётчиками
// (opens=1, misses=0) и окном, открытым этой джобой.
func TestFetchWholeFileEarlyAggregatorIssuedBeforeFirstTransfer(t *testing.T) {
	requireWholeFileHydration(t)
	f := newWholeFileEarlyProvider(t, 1<<20)
	f.p.WithFetchAggregate(true)
	hook := wholeFileLogCapture(t)

	ansCh := wholeFileEarlyServe(f.aggJob(), f.p)
	task := wholeFileEarlyTask(t, f.p)
	done := wholeFileRunAsync(f.p, context.Background(), make(chan struct{}), task)

	// Уведомление о выдаче — до ожидания grace; до advance доставок нет.
	waitFor(t, func() bool { return f.store.journalCount("platform") >= 1 })
	if n := len(f.raw.transferCalls()); n != 0 {
		t.Fatalf("до advance(wholeFileIssueGrace) ответов TRANSFER_DATA = %d, ожидается 0", n)
	}
	wholeFileEarlyAdvanceUntil(t, f.fc, wholeFileIssueGrace, func() bool {
		return len(f.raw.transferCalls()) >= 1
	})
	wholeFileEarlyServeDone(t, ansCh)
	wholeFileWaitDone(t, done)

	// Доказательство пути агрегатора: окно открыто этой джобой.
	f.requireAggregatorServed(t)
	st := aggState(f.p.fetchAgg, wholeFileEarlyAggKey)
	if !st.exists || len(st.windows) != 1 {
		t.Fatalf("окно агрегатора не открылось: exists=%v windows=%d", st.exists, len(st.windows))
	}
	if w := st.windows[0]; w.off != 0 || w.filled != f.size {
		t.Errorf("окно агрегатора: off=%d filled=%d, ожидается off=0 filled=%d", w.off, w.filled, f.size)
	}
	// Одна запись event=issued; выдача в журнале раньше первой доставки.
	records := wholeFileLogRecords(hook, "event=issued")
	if len(records) != 1 {
		t.Fatalf("записей event=issued = %v, ожидается одна", records)
	}
	issueIdx, transferIdx := -1, -1
	for i, e := range f.store.journal {
		if issueIdx == -1 && strings.HasPrefix(e, "platform") {
			issueIdx = i
		}
		if transferIdx == -1 && strings.HasPrefix(e, "transfer") {
			transferIdx = i
		}
	}
	if issueIdx == -1 || transferIdx == -1 || issueIdx > transferIdx {
		t.Errorf("журнал без порядка «выдача до первой доставки»: issue@%d transfer@%d (%v)", issueIdx, transferIdx, f.store.journal)
	}
	// Ответ — один успех с данными backend (монолитный размер, окно агрегатора).
	calls := f.raw.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess || !bytes.Equal(calls[0].data, f.data) {
		t.Fatalf("ответ джобы: %+v, ожидается один успешный с данными backend", calls)
	}
	// Одна гидратация, одна строка задачи (ранняя задача владеет файлом),
	// задача порядка линии после ответа не ставится.
	if n := f.store.journalCount("platform"); n != 1 {
		t.Errorf("вызовов платформы = %d, ожидается 1", n)
	}
	whf := wholeFileLogRecords(hook, "FETCH_WHOLE_FILE")
	if len(whf) != 1 || !strings.Contains(whf[0], "result=ok waited=0ms") {
		t.Errorf("записи FETCH_WHOLE_FILE = %v, ожидается одна result=ok waited=0ms", whf)
	}
	if n := len(f.p.wholeFileCh); n != 0 {
		t.Errorf("задач в wholeFileCh = %d, ожидается 0 (ранняя задача владеет файлом)", n)
	}
}

// TestFetchWholeFileEarlyAggregatorCancelDuringWait — отмена до выдачи на
// агрегаторном ответе (ревью, п. 1/2): флаг отмены выставлен, пока ответ
// ждёт в gate.await() — перепроверка отмены после ожидания отвечает
// StatusCloudFileRequestCanceled на всё задание без данных; diag.cancel
// виден как cause=filter-cancel на терминальной FETCH_JOB; ранняя задача
// отозвана и платформу не вызывает; задача порядка линии не ставится
// (ответ неуспешен) — поведение монолита 2.16.
func TestFetchWholeFileEarlyAggregatorCancelDuringWait(t *testing.T) {
	requireWholeFileHydration(t)
	f := newWholeFileEarlyProvider(t, 1<<20)
	f.p.WithFetchAggregate(true)
	hook := wholeFileLogCapture(t)
	job := f.aggJob()
	ansCh := wholeFileEarlyServe(job, f.p)
	task := wholeFileEarlyTask(t, f.p) // ранняя задача взята — исполнителя нет

	// Ответ ждёт в gate.await(): таймер ожидания взведён.
	waitForAggregatorArmed(t, f)
	// Отмена во время ожидания; ожидание доигрывает до срока.
	job.Cancel.Store(true)
	f.fc.advance(DefaultWholeFileIssueWait)
	wholeFileEarlyServeDone(t, ansCh)

	// Ответ — отмена на всё задание, данных нет.
	calls := f.raw.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusCloudFileRequestCanceled {
		t.Fatalf("ответы %v, ожидается один ответ отмены на всё задание", calls)
	}
	if calls[0].offset != 0 || calls[0].length != f.size || len(calls[0].data) != 0 {
		t.Errorf("ответ отмены: [%d,+%d) data=%d, ожидается [0,%d) без данных", calls[0].offset, calls[0].length, len(calls[0].data), f.size)
	}
	// diag.cancel выставлен: cause=filter-cancel на терминальной записи.
	if n := hook.count("phase=canceled"); n != 1 {
		t.Fatalf("терминальных FETCH_JOB phase=canceled = %d, ожидается 1: %v", n, hook.snapshotOf("FETCH_JOB"))
	}
	if n := hook.count("cause=filter-cancel"); n != 1 {
		t.Errorf("cause=filter-cancel = %d, ожидается 1 (diag.cancel выставлен)", n)
	}
	// Ранняя задача отозвана (claim при таймауте), платформа не вызывалась;
	// исполнитель отозванной задачи пишет event=withdrawn.
	if n := f.store.journalCount("platform"); n != 0 {
		t.Errorf("вызовов платформы = %d, ожидается 0", n)
	}
	done := wholeFileRunAsync(f.p, context.Background(), make(chan struct{}), task)
	wholeFileWaitDone(t, done)
	if n := hook.count("event=withdrawn"); n != 1 {
		t.Errorf("записей event=withdrawn = %d, ожидается 1", n)
	}
	if n := f.store.journalCount("platform"); n != 0 {
		t.Errorf("вызовов платформы после отзыва = %d, ожидается 0", n)
	}
	if n := len(f.raw.hydrateCalls()); n != 0 {
		t.Errorf("Hydrate вызван: %d", n)
	}
	// Путь агрегатора; после ответа задача порядка линии НЕ ставится
	// (ответ неуспешен).
	f.requireAggregatorServed(t)
	if n := len(f.p.wholeFileCh); n != 0 {
		t.Errorf("задач в wholeFileCh = %d, ожидается 0 (ответ неуспешен)", n)
	}
}

// TestFetchWholeFileEarlyAggregatorAbandonDuringWait — abandon часов на
// агрегаторном ответе (ревью, п. 2): дедлайн первого байта (реальные часы)
// истекает, пока ответ ждёт выдачу на фейковых часах, — ответ abandon-ветки
// (cancel на всё задание, errFetchAbandoned), Debug event=stopped; ранняя
// задача отозвана, платформу не вызывает; задача порядка линии не ставится.
func TestFetchWholeFileEarlyAggregatorAbandonDuringWait(t *testing.T) {
	requireWholeFileHydration(t)
	f := newWholeFileEarlyProvider(t, 1<<20)
	f.p.WithFetchAggregate(true)
	// Дедлайн первого байта — реальные часы; ожидание выдачи — фейковые
	// (тест их не продвигает): abandon настигает ответ в ожидании. Запас
	// против прежних 100 мс — пятикратный: ответ обязан дойти до
	// gate.await() до истечения дедлайна даже при подгрузке планировщика
	// (шаги до ожидания — постановка ранней задачи и чтение первой порции
	// из in-memory backend — микросекунды). При опоздании abandon настигает
	// ответ ДО ожидания, и падение «ожидается один ответ отмены» вводит в
	// заблуждение; прогон остаётся ~0,5 с.
	f.p.WithFetchFirstByteTimeout(500 * time.Millisecond)
	hook := wholeFileLogCapture(t)

	ansCh := wholeFileEarlyServe(f.aggJob(), f.p)
	task := wholeFileEarlyTask(t, f.p)
	// Ответ ждёт в gate.await(): таймер ожидания взведён. Если abandon
	// реальных часов настиг ответ РАНЬШЕ взведения (сигнал armed не
	// выставлен к моменту возврата ответа) — тестируемый сценарий «abandon
	// во время ожидания выдачи» не воспроизведён: это свойство окружения
	// (горутина ответа не дошла до ожидания за срок дедлайна на загруженной
	// машине), а не поведение кода, поэтому Skip с пояснением, а не падение:
	// иначе прогон на перегруженной машине стабильно красен вне связи с
	// изменениями кода.
	deadline := time.Now().Add(3 * time.Second)
	var ansErr error
	ansDone := false
	for {
		select {
		case ansErr = <-ansCh:
			ansDone = true
			if !f.issueClock.armed() {
				if ansErr == errFetchAbandoned {
					t.Skip("abandon настиг ответ до взведения таймера ожидания (загруженная машина): сценарий «abandon во время ожидания выдачи» не воспроизведён")
				}
				t.Fatalf("handleFetchData err = %v до взведения таймера ожидания, ожидается errFetchAbandoned", ansErr)
			}
		default:
		}
		if f.issueClock.armed() {
			break
		}
		if !time.Now().Before(deadline) {
			t.Fatal("таймер ожидания не взведён за 3 c (ответ не дошёл до gate.await и не вернулся)")
		}
		time.Sleep(time.Millisecond)
	}
	// Дожидаемся возврата ответа, прерванного abandon (если ещё не вернулся).
	if !ansDone {
		ansErr = wholeFileEarlyServeDone(t, ansCh)
	}
	if ansErr != errFetchAbandoned {
		t.Fatalf("handleFetchData err = %v, ожидается errFetchAbandoned", ansErr)
	}
	// Ответ abandon-ветки — отмена на всё задание, данных нет.
	calls := f.raw.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusCloudFileRequestCanceled ||
		calls[0].offset != 0 || calls[0].length != f.size || len(calls[0].data) != 0 {
		t.Fatalf("ответы %v, ожидается один ответ отмены на всё задание без данных", calls)
	}
	// Ожидание прервано контекстом задания: Debug event=stopped.
	if n := hook.count("event=stopped"); n != 1 {
		t.Errorf("записей event=stopped = %d, ожидается 1", n)
	}
	// Ранняя задача отозвана, платформу не вызывает; исполнитель отозванной
	// задачи пишет event=withdrawn.
	if n := f.store.journalCount("platform"); n != 0 {
		t.Errorf("вызовов платформы = %d, ожидается 0", n)
	}
	done := wholeFileRunAsync(f.p, context.Background(), make(chan struct{}), task)
	wholeFileWaitDone(t, done)
	if n := hook.count("event=withdrawn"); n != 1 {
		t.Errorf("записей event=withdrawn = %d, ожидается 1", n)
	}
	if n := f.store.journalCount("platform"); n != 0 {
		t.Errorf("вызовов платформы после отзыва = %d, ожидается 0", n)
	}
	// Путь агрегатора; после ответа задача порядка линии не ставится
	// (ответ неуспешен).
	f.requireAggregatorServed(t)
	if n := len(f.p.wholeFileCh); n != 0 {
		t.Errorf("задач в wholeFileCh = %d, ожидается 0 (ответ неуспешен)", n)
	}
}

// TestFetchWholeFileEarlyAggregatorWaitTimeoutFallsBack — откат при истёкшем
// сроке на агрегаторном ответе (ревью, п. 2; ср. 2.6): исполнители не
// запущены — ответ ждёт в gate.await() (сигнал «таймер взведён»), после
// advance(DefaultWholeFileIssueWait) — Info-запись event=timeout
// waited=2000ms, ответ успехом порядком линии, после ответа поставлена
// задача порядка линии.
func TestFetchWholeFileEarlyAggregatorWaitTimeoutFallsBack(t *testing.T) {
	requireWholeFileHydration(t)
	f := newWholeFileEarlyProvider(t, 1<<20)
	f.p.WithFetchAggregate(true)
	hook := wholeFileLogCapture(t)

	ansCh := wholeFileEarlyServe(f.aggJob(), f.p)
	_ = wholeFileEarlyTask(t, f.p) // ранняя задача в очереди, исполнителя нет

	// Ответ ждёт в gate.await(): таймер ожидания взведён.
	waitForAggregatorArmed(t, f)
	if n := len(f.raw.transferCalls()); n != 0 {
		t.Fatalf("до истечения срока ответов = %d, ожидается 0", n)
	}
	// Единственный ждущий таймер — ожидание уведомления: один advance — срок.
	f.fc.advance(DefaultWholeFileIssueWait)
	wholeFileEarlyServeDone(t, ansCh)

	want := fmt.Sprintf("FETCH_WHOLE_EARLY fileID=%d path=%s size=%d event=timeout waited=2000ms", f.id, f.path, f.size)
	records := wholeFileLogRecords(hook, "event=timeout")
	if len(records) != 1 || records[0] != want {
		t.Fatalf("запись timeout = %v, ожидается [%s]", records, want)
	}
	if levels := wholeFileLogLevels(hook, "event=timeout"); len(levels) != 1 || levels[0] != logrus.InfoLevel {
		t.Errorf("уровень записи timeout = %v, ожидается [Info]", levels)
	}
	// Ответ идёт порядком линии: один успех с данными backend.
	calls := f.raw.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess || !bytes.Equal(calls[0].data, f.data) {
		t.Fatalf("ответ джобы: %+v, ожидается один успешный с данными backend", calls)
	}
	// Путь агрегатора; после ответа поставлена задача порядка линии (откат).
	f.requireAggregatorServed(t)
	if n := len(f.p.wholeFileCh); n != 1 {
		t.Fatalf("задач в wholeFileCh = %d, ожидается 1", n)
	}
}

// TestFetchWholeFileEarlyDedupWaitWithdrawnEvent — различение отзыва на
// месте done (ревью, п. 3): два требования одного файла разделяют
// рукопожатие (dedup), одно завершает ожидание таймаутом (claim → отзыв,
// канал закрыт), второе, ждавшее тот же сигнал, различает отзыв от
// завершения задачи по событию закрытия канала — event=withdrawn, а не
// event=done, с фактическим waited (ключ есть); исполнитель отозванной
// задачи пишет event=withdrawn без ключа waited (задача отозвана до вызова
// платформы).
func TestFetchWholeFileEarlyDedupWaitWithdrawnEvent(t *testing.T) {
	requireWholeFileHydration(t)
	f := newWholeFileEarlyProvider(t, 1<<20)
	hook := wholeFileLogCapture(t)

	const n = 2
	ansChs := make([]<-chan error, n)
	for i := 0; i < n; i++ {
		job := f.job()
		job.TransferKey = cfapi.TransferKey(8300 + i)
		job.RequestKey = cfapi.RequestKey(9300 + i)
		ansChs[i] = wholeFileEarlyServe(job, f.p)
	}
	// Одна ранняя задача, второе требование — dedup того же рукопожатия.
	waitFor(t, func() bool { return hook.count("event=dedup") == 1 })
	task := wholeFileEarlyTask(t, f.p) // исполнителя нет — выдачи не будет
	// Оба ответа ждут выдачу: два взведённых await-таймера.
	waitFor(t, func() bool { return f.issueClock.armedTimers() >= 2 })
	// Один advance — одно срабатывание на общем канале таймеров: тот, чей
	// таймер сработал, получает timeout и отзывает задачу; второй выходит
	// из ожидания по закрытому каналу рукопожатия.
	f.fc.advance(DefaultWholeFileIssueWait)
	for i := 0; i < n; i++ {
		wholeFileEarlyServeDone(t, ansChs[i])
	}

	// Отзыв различён по событию закрытия канала: ждущий пишет withdrawn с
	// фактическим waited (ключ есть — ожидание состоялось, прервано отзывом
	// другого ждущего); timeout ровно один (одно срабатывание на двоих
	// ждущих).
	waiterRecords := wholeFileLogRecords(hook, "event=withdrawn")
	if len(waiterRecords) != 1 {
		t.Fatalf("записей event=withdrawn (ожидающий) = %v, ожидается 1", waiterRecords)
	}
	if !strings.Contains(waiterRecords[0], "waited=") {
		t.Errorf("запись ждущего без ключа waited: %q, ожидается waited=<мс>", waiterRecords[0])
	}
	if got := hook.count("event=done"); got != 0 {
		t.Errorf("записей event=done = %d, ожидается 0 (отзыв пишется withdrawn)", got)
	}
	if got := hook.count("event=timeout"); got != 1 {
		t.Errorf("записей event=timeout = %d, ожидается 1", got)
	}
	// Отозванная задача платформу не вызывает; оба ответа — успех порядком
	// линии.
	if got := f.store.journalCount("platform"); got != 0 {
		t.Errorf("вызовов платформы = %d, ожидается 0", got)
	}
	calls := f.raw.transferCalls()
	if len(calls) != n {
		t.Fatalf("ответов = %d, ожидается %d", len(calls), n)
	}
	for i, c := range calls {
		if c.status != cfapi.StatusSuccess || !bytes.Equal(c.data, f.data) {
			t.Errorf("ответ %d не совпал с backend (status=%#x)", i, uint32(c.status))
		}
	}
	// Исполнитель отозванной задачи — вторая запись withdrawn БЕЗ ключа
	// waited (задача отозвана до вызова платформы): два смысла withdrawn в
	// текстах различимы. Порядок записей детерминирован: запись ждущего
	// написана горутиной ответа до его возврата, исполнитель запущен после.
	done := wholeFileRunAsync(f.p, context.Background(), make(chan struct{}), task)
	wholeFileWaitDone(t, done)
	executorRecords := wholeFileLogRecords(hook, "event=withdrawn")
	if len(executorRecords) != 2 {
		t.Fatalf("записей event=withdrawn после исполнителя = %v, ожидается 2 (ожидающий и исполнитель)", executorRecords)
	}
	if strings.Contains(executorRecords[1], "waited=") {
		t.Errorf("запись исполнителя с ключом waited: %q, ожидается без ключа (waited=-1)", executorRecords[1])
	}
}
