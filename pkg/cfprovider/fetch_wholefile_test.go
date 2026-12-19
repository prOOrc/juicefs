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

// Явная гидратация по требованию платформы «весь файл» (change
// fix-cfapi-write-cold-placeholder, задачи 2.2): предикат требования,
// постановка после ответа, наблюдение посадки, исполнители, диагностика.
// Харнесс — newFetchTestProvider/fetchJob/fakeStore/logCapture
// (fetch_test.go, placeholders_test.go, provider_test.go); часы — fakeClock
// (ingest_test.go): замеры ведутся срабатываниями таймера на инъектируемых
// часах провайдера.
package cfprovider

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// mutate_test_job_number: 50

// wholeFileSettleTicks — число тиков fakeClock до потолка наблюдения
// задачи без посадки: замеры на waited 0/250/500/750/1000 мс — пятый
// возвращает Pending и задача зовёт Hydrate.
const wholeFileSettleTicks = int(wholeFileSettleMax/wholeFileSettlePoll) + 1

// wholeFileJob — задание-требование «весь файл»: [0, size), флаг 0,
// FileSize = size (копия колбэка), путь раскрыт (NormalizedPath).
func wholeFileJob(fileID uint64, size int64, path string) *cfapi.FetchDataJob {
	job := fetchJob(fileID, 0, size)
	job.FileSize = size
	job.Path = path
	return job
}

// wholeFileStoreSet — «диск»: путь — плейсхолдер с OnDiskDataSize
// (STANDARD-ответ fakeStore).
func wholeFileStoreSet(store *fakeStore, path string, onDisk int64) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.standard == nil {
		store.standard = map[string]*cfapi.CFPlaceholderStandardInfo{}
	}
	store.standard[path] = &cfapi.CFPlaceholderStandardInfo{OnDiskDataSize: onDisk}
	store.local[path] = true
}

// wholeFileOnDiskSet — правка OnDiskDataSize между замерами (рост посадки).
// Запись карты заменяется НОВОЙ структурой, а не мутируется: замер
// исполнителя читает поле за пределами блокировки fakeStore
// (StandardInfoOf возвращает указатель), замена снимка публикуется
// блокировкой и после публикации не меняется — без гонок.
func wholeFileOnDiskSet(store *fakeStore, path string, onDisk int64) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if _, ok := store.standard[path]; ok {
		store.standard[path] = &cfapi.CFPlaceholderStandardInfo{OnDiskDataSize: onDisk}
	}
}

// wholeFileDrain — забрать единственную задачу из очереди (тест ставит
// задачу синхронно до вызова — канал не пуст).
func wholeFileDrain(t *testing.T, p *Provider) wholeFileTask {
	t.Helper()
	select {
	case task := <-p.wholeFileCh:
		return task
	default:
		t.Fatal("очередь задач wholeFileCh пуста — задача не поставлена")
		return wholeFileTask{}
	}
}

// wholeFileRunAsync — задача в горутине-исполнителе (вне пула FETCH, как в
// проде); возвращает канал завершения.
func wholeFileRunAsync(p *Provider, ctx context.Context, stop chan struct{}, task wholeFileTask) chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.runWholeFileHydrate(ctx, stop, task)
	}()
	return done
}

// wholeFileWaitDone — ожидание завершения задачи с потолком (защита теста
// от зависания).
func wholeFileWaitDone(t *testing.T, done chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("задача whole-file не завершилась за 3 c")
	}
}

// wholeFileInflightHolds — файл числится в реестре задач в работе.
func wholeFileInflightHolds(p *Provider, fileID uint64) bool {
	p.wholeFileMu.Lock()
	defer p.wholeFileMu.Unlock()
	_, ok := p.wholeFileInflight[fileID]
	return ok
}

// requireWholeFileHydration — пропуск тестов, которым нужен ВКЛЮЧЁННЫЙ
// механизм гидратации требования «весь файл»: в тест-сборке с тегом
// nowholefile (change fix-cfapi-av-scan-stall, итерация 3, гейт S10)
// scheduleWholeFileHydration задачи не ставит, и такие тесты ожидали бы
// постановку зря. Тесты чистых функций (requirement/landing/тексты) и
// исполнителя (wholeFileRunAsync — хук задачи не отключается тегом) скип не
// вызывают и остаются под обоими наборами тегов.
func requireWholeFileHydration(t *testing.T) {
	t.Helper()
	if !wholeFileHydrationEnabled() {
		t.Skip("whole-file hydration disabled by the nowholefile build tag")
	}
}

// wholeFileLogCapture — hook лога на Debug-уровне (logCapture не снимается
// до конца прогона; уровень пакета по умолчанию Info — Debug-строки skip
// он не выдаёт). Восстановление уровня — по Cleanup (логгер — синглтон
// пакета).
func wholeFileLogCapture(t *testing.T) *logCapture {
	t.Helper()
	hook := &logCapture{}
	prevLevel := logger.GetLevel()
	logger.AddHook(hook)
	logger.SetLevel(logrus.DebugLevel)
	t.Cleanup(func() { logger.SetLevel(prevLevel) })
	return hook
}

// wholeFileLogLevels — уровни записей лога с подстрокой (проверки skip —
// Debug, ok — Info, err — Warn).
func wholeFileLogLevels(hook *logCapture, substr string) []logrus.Level {
	hook.mu.Lock()
	defer hook.mu.Unlock()
	var levels []logrus.Level
	for i, m := range hook.messages {
		if strings.Contains(m, substr) {
			levels = append(levels, hook.levels[i])
		}
	}
	return levels
}

// wholeFileLogRecords — копии сообщений лога с подстрокой (проверки
// дословного текста записи: префикс с waited=, суффикс dur=0ms).
func wholeFileLogRecords(hook *logCapture, substr string) []string {
	hook.mu.Lock()
	defer hook.mu.Unlock()
	var records []string
	for _, m := range hook.messages {
		if strings.Contains(m, substr) {
			records = append(records, m)
		}
	}
	return records
}

// transferFailStore — TransferData отвечает ошибкой CfExecute (ревью):
// чтение backend успешно, статус Success, но ответ до фильтра не дошёл —
// терминал с hrFail (HRESULTError — тот же тип, что распознаёт
// hresultOfErr), задача «весь файл» ставиться не должна.
type transferFailStore struct {
	*fakeStore
}

func (f *transferFailStore) TransferData(conn cfapi.ConnectionKey, transferKey cfapi.TransferKey, requestKey cfapi.RequestKey, status cfapi.NTStatus, offset, length int64, buf []byte) error {
	if err := f.fakeStore.TransferData(conn, transferKey, requestKey, status, offset, length, buf); err != nil {
		return err
	}
	return &cfapi.HRESULTError{Call: "CfExecute", Code: cfapi.HRESULT(-2147478498)} // 0x8007018e
}

// TestWholeFileSpecConstants — литералы констант спеки (ревью: оракул «не
// раньше wholeFileSettleMax» вычисляется из констант — мутация значений
// должна ломать тесты явно): poll 250 мс, потолок 1 с, очередь 1024,
// исполнители 32, порог требования 1.
func TestWholeFileSpecConstants(t *testing.T) {
	if wholeFileFloor != 1 {
		t.Errorf("wholeFileFloor = %d, ожидается 1", wholeFileFloor)
	}
	if wholeFileSettlePoll != 250*time.Millisecond {
		t.Errorf("wholeFileSettlePoll = %s, ожидается 250ms", wholeFileSettlePoll)
	}
	if wholeFileSettleMax != time.Second {
		t.Errorf("wholeFileSettleMax = %s, ожидается 1s", wholeFileSettleMax)
	}
	if wholeFileQueueCap != 1024 {
		t.Errorf("wholeFileQueueCap = %d, ожидается 1024", wholeFileQueueCap)
	}
	if wholeFileWorkers != 32 {
		t.Errorf("wholeFileWorkers = %d, ожидается 32", wholeFileWorkers)
	}
}

// wholeFileTickPerMeasure — advance на каждый следующий замер: интервал
// обязателен, потому что буфер канала срабатываний fakeClock конечен (16) —
// подряд посланные тики теряются. base — счётчик замеров до запуска задачи,
// ticks — число тиков (последний доводит задачу без посадки до Hydrate).
func wholeFileTickPerMeasure(t *testing.T, fc *fakeClock, store *fakeStore, base, ticks int) {
	t.Helper()
	for i := 1; i <= ticks; i++ {
		fc.advance(wholeFileSettlePoll)
		want := base + i
		waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= want })
	}
}

// TestWholeFileRequirement — геометрия требования «весь файл» (спека
// «Размер файла копируется в задание» / «Геометрия требования»): нулевой
// offset, длина равна FileSize, размер не ниже порога, флаг explicit снят,
// верхнего потолка размера нет.
func TestWholeFileRequirement(t *testing.T) {
	const size = int64(4 << 20)
	cases := []struct {
		name string
		off  int64
		len  int64
		size int64
		want bool
	}{
		{"требование", 0, size, size, true},
		{"ranged-чтение с offset", 65536, size - 65536, size, false},
		{"ranged-чтение короткое", 0, 4096, size, false},
		{"длина больше размера колбэка", 0, size + 1, size, false},
		{"нулевые размер и длина", 0, 0, 0, false},
		{"верхнего потолка нет — 1 ТиБ", 0, 1099511627776, 1099511627776, true},
	}
	for _, tc := range cases {
		job := fetchJob(7, tc.off, tc.len)
		job.FileSize = tc.size
		if got := wholeFileRequirement(job); got != tc.want {
			t.Errorf("%s: wholeFileRequirement = %v, ожидается %v", tc.name, got, tc.want)
		}
	}
	// Флаг явной гидратации (0x2) исключает требование: гидратация уже идёт.
	job := fetchJob(7, 0, size)
	job.FileSize = size
	job.Flags = cfapi.CallbackFetchDataFlagExplicitHydration
	if wholeFileRequirement(job) {
		t.Error("задание с флагом explicit распознано как требование «весь файл»")
	}
}

// TestWholeFileRequirementInitiatorIgnored — классификация не зависит от
// инициатора (спека «Инициатор не влияет»).
func TestWholeFileRequirementInitiatorIgnored(t *testing.T) {
	const size = int64(1 << 20)
	a := fetchJob(7, 0, size)
	a.FileSize = size
	a.ConnectionKey = cfapi.ConnectionKey{Internal: 1}
	b := fetchJob(7, 0, size)
	b.FileSize = size
	b.ConnectionKey = cfapi.ConnectionKey{Internal: 987654321}
	if wholeFileRequirement(a) != wholeFileRequirement(b) {
		t.Error("классификация требования зависит от ConnectionKey")
	}
	if !wholeFileRequirement(a) || !wholeFileRequirement(b) {
		t.Error("одинаковая геометрия дала разные вердикты классификации")
	}
}

// TestWholeFileLanding — чистая функция решения по соседним замерам:
// первый замер, полный размер, рост, частично гидратированный без роста
// (спека «Задача весь файл ждёт посадки данных читателем»).
func TestWholeFileLanding(t *testing.T) {
	const size = int64(4 << 20)
	cases := []struct {
		name       string
		size       int64
		onDisk     int64
		prevOnDisk int64
		want       bool
	}{
		{"первый замер — посадки не видно", size, 0, -1, false},
		{"первый замер — частичный без истории", size, 262144, -1, false},
		{"данные на диске целиком", size, size, -1, true},
		{"больше размера — тоже посажен", size, size + 4096, -1, true},
		{"рост между замерами", size, 2 << 20, 1 << 20, true},
		{"частично гидратированный без роста", size, 262144, 262144, false},
		{"ноль без роста", size, 0, 0, false},
	}
	for _, tc := range cases {
		if got := wholeFileLanding(tc.size, tc.onDisk, tc.prevOnDisk); got != tc.want {
			t.Errorf("%s: wholeFileLanding = %v, ожидается %v", tc.name, got, tc.want)
		}
	}
}

// TestFetchWholeFileSchedulesExplicitHydration — спека «Правка холодного
// файла» + «Воркер не гидратирует»: требование отвечено прежним правилом
// (ровно один TransferData с данными, RestartHydration не вызывался), после
// ответа в wholeFileCh одна задача, записи FETCH_WHOLE_FILE при постановке
// нет; без запущенных исполнителей Hydrate не вызван и замеры не начаты;
// после ручного запуска исполнителя появляются замеры и Hydrate.
func TestFetchWholeFileSchedulesExplicitHydration(t *testing.T) {
	requireWholeFileHydration(t)
	p, backend, store, idx, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	p.clock = fc
	data := patternBytes(4 << 20)
	backend.files["/file.bin"] = data
	if err := idx.Put(7, "/file.bin"); err != nil {
		t.Fatalf("idx put: %v", err)
	}
	path := filepath.Join(p.root, "file.bin")
	hook := wholeFileLogCapture(t)

	job := wholeFileJob(7, int64(len(data)), path)
	handleFetchData(context.Background(), p, job)

	// Ответ прежними правилами: ровно один TransferData с данными.
	calls := store.transferCalls()
	if len(calls) != 1 {
		t.Fatalf("ответов TRANSFER_DATA = %d, ожидается 1 (монолит 4 МиБ ≤ P)", len(calls))
	}
	if calls[0].status != cfapi.StatusSuccess || calls[0].offset != 0 || calls[0].length != int64(len(data)) {
		t.Errorf("ответ: status=%#x offset=%d length=%d", uint32(calls[0].status), calls[0].offset, calls[0].length)
	}
	if len(calls[0].data) != len(data) {
		t.Errorf("ответ без данных: %d байт, ожидается %d", len(calls[0].data), len(data))
	}
	if n := len(store.restartCalls()); n != 0 {
		t.Errorf("RestartHydration вызывался %d раз, ожидается 0 (RESTART запрещён)", n)
	}
	// После ответа — ровно одна задача, без записи FETCH_WHOLE_FILE.
	if n := len(p.wholeFileCh); n != 1 {
		t.Fatalf("задач в wholeFileCh = %d, ожидается 1", n)
	}
	if n := hook.count("FETCH_WHOLE_FILE"); n != 0 {
		t.Errorf("записей FETCH_WHOLE_FILE при постановке = %d, ожидается 0", n)
	}
	// Без исполнителей Hydrate не вызван, замеры по задаче не начаты.
	if n := len(store.hydrateCalls()); n != 0 {
		t.Errorf("Hydrate вызван без исполнителей: %d", n)
	}
	if n := standardOfCallsSnapshot(store); n != 0 {
		t.Errorf("замеров StandardInfoOf до исполнителя = %d, ожидается 0", n)
	}
	// Ручной запуск исполнителя: замеры посадки и Hydrate появляются.
	task := wholeFileDrain(t, p)
	if task.fileID != 7 || task.path != path || task.size != int64(len(data)) {
		t.Errorf("задача %+v не совпала с требованием (fileID/path/size)", task)
	}
	wholeFileStoreSet(store, path, 0) // посадки нет — дойдёт до Hydrate
	done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)
	wholeFileTickPerMeasure(t, fc, store, 0, wholeFileSettleTicks)
	waitFor(t, func() bool { return len(store.hydrateCalls()) == 1 })
	wholeFileWaitDone(t, done)
	if got := store.hydrateCalls(); len(got) != 1 || got[0] != path {
		t.Errorf("Hydrate вызван %v, ожидается [%s]", got, path)
	}
}

// TestFetchWholeFileSettleReaderLanded — спека «Читатель посадил данные»:
// первый замер OnDiskDataSize == FileSize → задача завершена без Hydrate,
// один замер, запись result=skip уровнем Debug с waited= и dur=0ms.
func TestFetchWholeFileSettleReaderLanded(t *testing.T) {
	p, _, store, _, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	p.clock = fc
	const size = int64(1 << 20) // 1048576
	path := filepath.Join(p.root, "whole.bin")
	wholeFileStoreSet(store, path, size) // читатель посадил всё
	hook := wholeFileLogCapture(t)

	done := wholeFileRunAsync(p, context.Background(), make(chan struct{}),
		wholeFileTask{fileID: 7, path: path, size: size})
	fc.advance(wholeFileSettlePoll)
	waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= 1 })
	wholeFileWaitDone(t, done)

	if n := len(store.hydrateCalls()); n != 0 {
		t.Errorf("Hydrate вызван %d раз, ожидается 0 (данные сажает читатель)", n)
	}
	if n := standardOfCallsSnapshot(store); n != 1 {
		t.Errorf("замеров StandardInfoOf = %d, ожидается 1 (повторных замеров нет)", n)
	}
	if n := hook.count("FETCH_WHOLE_FILE"); n != 1 {
		t.Fatalf("записей FETCH_WHOLE_FILE = %d, ожидается 1", n)
	}
	if n := hook.count("result=skip"); n != 1 {
		t.Errorf("записей result=skip = %d, ожидается 1", n)
	}
	if levels := wholeFileLogLevels(hook, "result=skip"); len(levels) != 1 || levels[0] != logrus.DebugLevel {
		t.Errorf("уровень записи skip = %v, ожидается [Debug]", levels)
	}
	// Дословная форма: префикс с фиксированным порядком ключей и waited=,
	// суффикс dur=0ms (гидратации не было — спека «Читатель посадил данные»).
	records := wholeFileLogRecords(hook, "FETCH_WHOLE_FILE")
	if len(records) != 1 {
		t.Fatalf("записей для сверки формы = %d, ожидается 1", len(records))
	}
	wantPrefix := "FETCH_WHOLE_FILE fileID=7 path=" + path + " size=1048576 result=skip waited="
	if !strings.HasPrefix(records[0], wantPrefix) || !strings.HasSuffix(records[0], " dur=0ms") {
		t.Errorf("запись skip %q не совпала: префикс %q, суффикс \" dur=0ms\"", records[0], wantPrefix)
	}
}

// TestFetchWholeFileSettleReaderLanding — спека «Посадка идёт»: рост
// OnDiskDataSize между соседними замерами → задача завершена без Hydrate.
func TestFetchWholeFileSettleReaderLanding(t *testing.T) {
	p, _, store, _, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	p.clock = fc
	const size = int64(16 << 20)
	path := filepath.Join(p.root, "landing.bin")
	wholeFileStoreSet(store, path, 2097152) // первый замер — 2 МиБ
	hook := wholeFileLogCapture(t)

	done := wholeFileRunAsync(p, context.Background(), make(chan struct{}),
		wholeFileTask{fileID: 8, path: path, size: size})
	fc.advance(wholeFileSettlePoll)
	waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= 1 })
	wholeFileOnDiskSet(store, path, 4194304) // второй замер — рост до 4 МиБ
	fc.advance(wholeFileSettlePoll)
	waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= 2 })
	wholeFileWaitDone(t, done)

	if n := len(store.hydrateCalls()); n != 0 {
		t.Errorf("Hydrate вызван %d раз, ожидается 0 (посадка видна)", n)
	}
	if n := hook.count("result=skip"); n != 1 {
		t.Errorf("записей result=skip = %d, ожидается 1", n)
	}
}

// TestFetchWholeFileSettleNoLanding — спеки «Посадки нет», «Файл был
// частично гидратирован», «Отказ STANDARD-запроса»: Hydrate вызван ровно
// один раз и не раньше wholeFileSettleMax на часах (кроме отказа запроса).
func TestFetchWholeFileSettleNoLanding(t *testing.T) {
	const size = int64(4 << 20)
	cases := []struct {
		name     string
		onDisk   int64
		standard bool
		queryErr bool
	}{
		{name: "посадки нет — OnDiskDataSize 0", onDisk: 0, standard: true},
		{name: "частично гидратированный без роста", onDisk: 262144, standard: true},
		{name: "отказ STANDARD-запроса", queryErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, _, store, _, _ := newFetchTestProvider(t)
			fc := newFakeClock(time.Now())
			p.clock = fc
			path := filepath.Join(p.root, "cold.bin")
			if tc.standard {
				wholeFileStoreSet(store, path, tc.onDisk)
			} else {
				store.mu.Lock()
				store.standardOfErr = map[string]error{path: errFake("fake: query failed")}
				store.mu.Unlock()
			}

			done := wholeFileRunAsync(p, context.Background(), make(chan struct{}),
				wholeFileTask{fileID: 9, path: path, size: size})
			if tc.queryErr {
				// Отказ запроса прекращает ожидание на первом замере.
				fc.advance(wholeFileSettlePoll)
				waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= 1 })
			} else {
				// До потолка Hydrate не вызван: замеры идут, гидрации нет.
				for i := 1; i < wholeFileSettleTicks; i++ {
					fc.advance(wholeFileSettlePoll)
					waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= i })
					if n := len(store.hydrateCalls()); n != 0 {
						t.Fatalf("Hydrate вызван до потолка наблюдения (замер %d из %d)", i, wholeFileSettleTicks)
					}
				}
				fc.advance(wholeFileSettlePoll)
				waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= wholeFileSettleTicks })
			}
			waitFor(t, func() bool { return len(store.hydrateCalls()) == 1 })
			wholeFileWaitDone(t, done)
			if got := store.hydrateCalls(); len(got) != 1 || got[0] != path {
				t.Errorf("Hydrate вызван %v, ожидается [%s]", got, path)
			}
		})
	}
}

// TestFetchWholeFileSettleStop — спека «Остановка во время наблюдения»:
// отмена ctx или закрытие stop во время наблюдения → Hydrate не вызван,
// задача снята с учёта, ни одной записи FETCH_WHOLE_FILE.
func TestFetchWholeFileSettleStop(t *testing.T) {
	requireWholeFileHydration(t)
	const size = int64(2 << 20)
	cases := []struct {
		name  string
		viaSt bool // true — закрытие stop, false — отмена ctx
	}{
		{name: "закрытие stop", viaSt: true},
		{name: "отмена ctx", viaSt: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, _, store, _, _ := newFetchTestProvider(t)
			fc := newFakeClock(time.Now())
			p.clock = fc
			path := filepath.Join(p.root, "stopped.bin")
			wholeFileStoreSet(store, path, 0)
			hook := wholeFileLogCapture(t)

			// Задача в работе: постановка регистрирует файл в inflight.
			if !p.scheduleWholeFileHydration(wholeFileJob(11, size, path)) {
				t.Fatal("задача не поставлена")
			}
			task := wholeFileDrain(t, p)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stop := make(chan struct{})
			done := wholeFileRunAsync(p, ctx, stop, task)
			fc.advance(wholeFileSettlePoll)
			waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= 1 })
			fc.advance(wholeFileSettlePoll)
			waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= 2 })
			// Остановка во время наблюдения (до потолка остались бы ещё
			// минимум три замера).
			if tc.viaSt {
				close(stop)
			} else {
				cancel()
			}
			wholeFileWaitDone(t, done)

			if n := len(store.hydrateCalls()); n != 0 {
				t.Errorf("Hydrate вызван после остановки: %d раз", n)
			}
			if wholeFileInflightHolds(p, 11) {
				t.Error("задача не снята с учёта (inflight занят)")
			}
			if n := hook.count("FETCH_WHOLE_FILE"); n != 0 {
				t.Errorf("записей FETCH_WHOLE_FILE = %d, ожидается 0", n)
			}
		})
	}
}

// TestFetchWholeFileSingleFlight — спека «Дедупликация»: десять требований
// подряд → одна задача, один Hydrate, ровно одна запись FETCH_WHOLE_FILE.
func TestFetchWholeFileSingleFlight(t *testing.T) {
	requireWholeFileHydration(t)
	p, _, store, _, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	p.clock = fc
	const size = int64(1 << 20)
	path := filepath.Join(p.root, "dedup.bin")
	wholeFileStoreSet(store, path, 0) // посадки нет
	hook := wholeFileLogCapture(t)

	job := wholeFileJob(12, size, path)
	for i := 0; i < 10; i++ {
		if got := p.scheduleWholeFileHydration(job); got != (i == 0) {
			t.Fatalf("постановка %d: got %v, ожидается %v", i, got, i == 0)
		}
	}
	if n := len(p.wholeFileCh); n != 1 {
		t.Fatalf("задач в wholeFileCh = %d, ожидается 1 (дедуп по FileID)", n)
	}

	task := wholeFileDrain(t, p)
	done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)
	wholeFileTickPerMeasure(t, fc, store, 0, wholeFileSettleTicks)
	waitFor(t, func() bool { return len(store.hydrateCalls()) == 1 })
	wholeFileWaitDone(t, done)

	if n := len(store.hydrateCalls()); n != 1 {
		t.Errorf("вызовов Hydrate = %d, ожидается 1", n)
	}
	if n := hook.count("FETCH_WHOLE_FILE"); n != 1 {
		t.Errorf("записей FETCH_WHOLE_FILE = %d, ожидается 1", n)
	}
	if n := hook.count("result=ok"); n != 1 {
		t.Errorf("записей result=ok = %d, ожидается 1", n)
	}
	// Спека «Результат гидратации»: result=ok — уровнем Info (skip — Debug,
	// err — Warn проверены в своих тестах).
	if levels := wholeFileLogLevels(hook, "result=ok"); len(levels) != 1 || levels[0] != logrus.InfoLevel {
		t.Errorf("уровень записи ok = %v, ожидается [Info]", levels)
	}
}

// TestFetchWholeFileNotScheduledOutsideScope — спека «Вне области
// действия»: активная сессия явной гидратации, флаг explicit, метка «битый»,
// отмена, ответ отвергнут CfExecute — задача не ставится.
func TestFetchWholeFileNotScheduledOutsideScope(t *testing.T) {
	const size = int64(4 << 20)
	cases := []struct {
		name   string
		wiring func(t *testing.T, p *Provider, job *cfapi.FetchDataJob)
	}{
		{"активная сессия явной гидратации", func(t *testing.T, p *Provider, job *cfapi.FetchDataJob) {
			job.FileKey = 555
			p.hydration.add(job.FileKey, 0, size, hydrationBlock)
		}},
		{"флаг explicit", func(t *testing.T, p *Provider, job *cfapi.FetchDataJob) {
			job.Flags = cfapi.CallbackFetchDataFlagExplicitHydration
		}},
		{"метка битый", func(t *testing.T, p *Provider, job *cfapi.FetchDataJob) {
			mark := BrokenMark{Ino: job.FileID, Path: job.Path, Reason: "missing", Since: time.Now()}
			if _, err := p.broken.Mark(mark); err != nil {
				t.Fatalf("broken mark: %v", err)
			}
		}},
		{"отмена задания", func(t *testing.T, p *Provider, job *cfapi.FetchDataJob) {
			job.Cancel.Store(true)
		}},
		{"ответ отвергнут CfExecute", func(t *testing.T, p *Provider, job *cfapi.FetchDataJob) {
			// Ревью: TransferData отвечает ошибкой CfExecute — чтение
			// успешно, статус Success, но ответ до фильтра не дошёл
			// (term.hrFail): платформа файл не читает, гидратация была бы
			// впустую.
			p.store = &transferFailStore{fakeStore: p.store.(*fakeStore)}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, backend, store, idx, _ := newFetchTestProvider(t)
			data := patternBytes(int(size))
			backend.files["/cold.bin"] = data
			if err := idx.Put(21, "/cold.bin"); err != nil {
				t.Fatalf("idx put: %v", err)
			}
			hook := wholeFileLogCapture(t)
			job := wholeFileJob(21, size, filepath.Join(p.root, "cold.bin"))
			tc.wiring(t, p, job)

			handleFetchData(context.Background(), p, job)

			// Ответ во всех случаях попытан ровно один раз (в hrFail-кейсе —
			// отвергнут: иначе пустой канал доказывал бы пропуск условия).
			if n := len(store.transferCalls()); n != 1 {
				t.Errorf("ответов TRANSFER_DATA = %d, ожидается 1", n)
			}
			if n := len(p.wholeFileCh); n != 0 {
				t.Errorf("задач в wholeFileCh = %d, ожидается 0", n)
			}
			if wholeFileInflightHolds(p, 21) {
				t.Error("файл числится в работе — задача поставлена вопреки гварду")
			}
			if n := len(store.hydrateCalls()); n != 0 {
				t.Errorf("Hydrate вызван: %d", n)
			}
			if n := hook.count("FETCH_WHOLE_FILE"); n != 0 {
				t.Errorf("записей FETCH_WHOLE_FILE = %d, ожидается 0", n)
			}
		})
	}
	// Неуспешный ответ: объекта нет в backend — отказ, постановки нет.
	t.Run("неуспешный ответ", func(t *testing.T) {
		p, _, store, idx, _ := newFetchTestProvider(t)
		if err := idx.Put(22, "/gone.bin"); err != nil {
			t.Fatalf("idx put: %v", err)
		}
		hook := wholeFileLogCapture(t)
		job := wholeFileJob(22, size, filepath.Join(p.root, "gone.bin"))

		handleFetchData(context.Background(), p, job)

		calls := store.transferCalls()
		if len(calls) == 0 {
			t.Fatal("отказного ответа нет — задание не отвечено")
		}
		if calls[len(calls)-1].status == cfapi.StatusSuccess {
			t.Error("ответ успешен без данных backend")
		}
		if n := len(p.wholeFileCh); n != 0 {
			t.Errorf("задач в wholeFileCh = %d, ожидается 0", n)
		}
		if n := len(store.hydrateCalls()); n != 0 {
			t.Errorf("Hydrate вызван: %d", n)
		}
		if n := hook.count("FETCH_WHOLE_FILE"); n != 0 {
			t.Errorf("записей FETCH_WHOLE_FILE = %d, ожидается 0", n)
		}
	})
}

// TestFetchWholeFileNoSyncIOOnAnswerPath — спека «Нет синхронного I/O на
// пути ответа»: до возврата serveFetchJob счётчики StandardInfoOf, StatOf и
// Hydrate не выросли. Размер задания меньше AVScanMonolithFloor, чтобы
// наблюдение детектора AV-stall (его StatOf после ответа — действующее
// поведение линии) не подмешивалось в счётчики.
func TestFetchWholeFileNoSyncIOOnAnswerPath(t *testing.T) {
	requireWholeFileHydration(t)
	p, backend, store, idx, _ := newFetchTestProvider(t)
	const size = int64(4096)
	data := patternBytes(int(size))
	backend.files["/tiny.bin"] = data
	if err := idx.Put(30, "/tiny.bin"); err != nil {
		t.Fatalf("idx put: %v", err)
	}
	job := wholeFileJob(30, size, filepath.Join(p.root, "tiny.bin"))

	handleFetchData(context.Background(), p, job)

	if n := standardOfCallsSnapshot(store); n != 0 {
		t.Errorf("StandardInfoOf на пути ответа: %d вызовов, ожидается 0", n)
	}
	if n := store.statOfCalls; n != 0 {
		t.Errorf("StatOf на пути ответа: %d вызовов, ожидается 0", n)
	}
	if n := len(store.hydrateCalls()); n != 0 {
		t.Errorf("Hydrate на пути ответа: %d вызовов, ожидается 0", n)
	}
	if n := len(p.wholeFileCh); n != 1 {
		t.Errorf("задач в wholeFileCh = %d, ожидается 1 (требование распознано)", n)
	}
}

// TestFetchWholeFileQueueFullDrops — спека «Очередь полна»: канал заполнен
// на wholeFileQueueCap → отказ без блокировки, inflight файла не занят,
// ответ джобы возвращён, одна Debug-запись result=drop reason=queue-full.
func TestFetchWholeFileQueueFullDrops(t *testing.T) {
	requireWholeFileHydration(t)
	p, backend, store, idx, _ := newFetchTestProvider(t)
	hook := wholeFileLogCapture(t)
	// Заполнение очереди: wholeFileQueueCap задач разных файлов.
	for i := 0; i < wholeFileQueueCap; i++ {
		path := filepath.Join(p.root, fmt.Sprintf("f%d.bin", i))
		job := wholeFileJob(uint64(1000+i), 1<<20, path)
		if !p.scheduleWholeFileHydration(job) {
			t.Fatalf("постановка %d отклонена на пустом канале", i)
		}
	}
	// Новое требование при полной очереди — отвечает данными как прежде.
	const size = int64(1 << 20)
	data := patternBytes(int(size))
	backend.files["/drop.bin"] = data
	if err := idx.Put(5000, "/drop.bin"); err != nil {
		t.Fatalf("idx put: %v", err)
	}
	job := wholeFileJob(5000, size, filepath.Join(p.root, "drop.bin"))

	handleFetchData(context.Background(), p, job)

	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess || calls[0].length != size {
		t.Fatalf("ответ джобы при полной очереди: %+v, ожидается один успешный ответ с данными", calls)
	}
	if n := len(p.wholeFileCh); n != wholeFileQueueCap {
		t.Errorf("длина очереди = %d, ожидается %d (задача не поставлена)", n, wholeFileQueueCap)
	}
	if wholeFileInflightHolds(p, 5000) {
		t.Error("файл числится в работе — отказ постановки должен был оставить inflight свободным")
	}
	if n := hook.count("result=drop reason=queue-full"); n != 1 {
		t.Errorf("записей result=drop reason=queue-full = %d, ожидается 1", n)
	}
	if levels := wholeFileLogLevels(hook, "result=drop"); len(levels) != 1 || levels[0] != logrus.DebugLevel {
		t.Errorf("уровень записи drop = %v, ожидается [Debug]", levels)
	}
}

// TestFetchWholeFileWorkersLifecycle — спека «Запуск и остановка»:
// startWholeFileHydrators запускает wholeFileWorkers горутин (32 задачи
// взяты в наблюдение одновременно), закрытие stop / Stop провайдера их
// завершает.
func TestFetchWholeFileWorkersLifecycle(t *testing.T) {
	requireWholeFileHydration(t)
	p, _, store, _, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	p.clock = fc
	// Провайдер в состоянии «как после Start»: свой канал остановки и
	// соединение — Stop закрывает stop и ожидает горутины в p.wg.
	p.stopMu.Lock()
	p.stop = make(chan struct{})
	p.stopCtx, p.stopCancel = context.WithCancel(context.Background())
	p.stopMu.Unlock()
	p.conn = &cfapi.Connection{SyncRootPath: p.root, Key: cfapi.ConnectionKey{Internal: 1}}
	p.running = true

	p.startWholeFileHydrators(context.Background(), p.stopChan())

	// wholeFileWorkers горутин одновременно: 32 задачи в наблюдении —
	// каждая держит воркер, ни одна не доходит до Hydrate (по одному тику).
	hook := wholeFileLogCapture(t)
	base := standardOfCallsSnapshot(store)
	for i := 0; i < wholeFileWorkers; i++ {
		path := filepath.Join(p.root, fmt.Sprintf("w%d.bin", i))
		wholeFileStoreSet(store, path, 0) // посадки нет — задачи ждут тиков
		job := wholeFileJob(uint64(300+i), 1<<20, path)
		if !p.scheduleWholeFileHydration(job) {
			t.Fatalf("постановка задачи %d отклонена", i)
		}
	}
	for i := 1; i <= wholeFileWorkers; i++ {
		fc.advance(wholeFileSettlePoll)
		want := base + i
		waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= want })
	}
	if n := len(store.hydrateCalls()); n != 0 {
		t.Errorf("Hydrate вызван: %d (задачи должны оставаться в наблюдении)", n)
	}
	for i := 0; i < wholeFileWorkers; i++ {
		if !wholeFileInflightHolds(p, uint64(300+i)) {
			t.Errorf("задача %d не в работе — воркер взял больше одной задачи", 300+i)
		}
	}

	// Stop провайдера: исполнители завершены, задачи сняты с учёта.
	if err := p.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	wgDone := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(wgDone)
	}()
	waitFor(t, func() bool {
		select {
		case <-wgDone:
			return true
		default:
			return false
		}
	})
	for i := 0; i < wholeFileWorkers; i++ {
		if wholeFileInflightHolds(p, uint64(300+i)) {
			t.Errorf("после Stop задача %d не снята с учёта", 300+i)
		}
	}
	if n := hook.count("FETCH_WHOLE_FILE"); n != 0 {
		t.Errorf("записей FETCH_WHOLE_FILE после остановки = %d, ожидается 0", n)
	}
}

// TestFetchWholeFileStopDrainsQueue — ревью: Stop сливает очередь задач и
// чистит реестр — задача, стоявшая в wholeFileCh на момент Stop, не
// исполняется после остановки и после повторного запуска исполнителей
// (Stop→Start в одном процессе не должен доводить гидратации прошлого
// запуска).
func TestFetchWholeFileStopDrainsQueue(t *testing.T) {
	requireWholeFileHydration(t)
	p, _, store, _, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	p.clock = fc
	// Провайдер в состоянии «как после Start».
	p.stopMu.Lock()
	p.stop = make(chan struct{})
	p.stopCtx, p.stopCancel = context.WithCancel(context.Background())
	p.stopMu.Unlock()
	p.conn = &cfapi.Connection{SyncRootPath: p.root, Key: cfapi.ConnectionKey{Internal: 1}}
	p.running = true
	p.startWholeFileHydrators(context.Background(), p.stopChan())

	// 32 задачи-держателя: все исполнители уходят в наблюдение (посадки нет —
	// замеры только по тикам) и освобождаются для очереди.
	const size = int64(1 << 20)
	base := standardOfCallsSnapshot(store)
	for i := 0; i < wholeFileWorkers; i++ {
		path := filepath.Join(p.root, fmt.Sprintf("hold%d.bin", i))
		wholeFileStoreSet(store, path, 0)
		if !p.scheduleWholeFileHydration(wholeFileJob(uint64(400+i), size, path)) {
			t.Fatalf("задача-держатель %d не поставлена", i)
		}
	}
	// Тик — по одному на исполнителя (один тик будит ровно одного): после
	// 32 замеров все исполнители заняты задачами-держателями в наблюдении.
	for i := 1; i <= wholeFileWorkers; i++ {
		fc.advance(wholeFileSettlePoll)
		want := base + i
		waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= want })
	}

	// Очередная задача пути с отказом STANDARD-запроса: исполнение такой
	// задачи (Hydrate) видно БЕЗ тиков часов — сильный оракул для проверки
	// «не исполнилась после Stop». Все исполнители заняты — она ждёт в
	// очереди на момент Stop.
	drainedPath := filepath.Join(p.root, "drained.bin")
	store.mu.Lock()
	store.standardOfErr = map[string]error{drainedPath: errFake("fake: query failed")}
	store.mu.Unlock()
	if !p.scheduleWholeFileHydration(wholeFileJob(500, size, drainedPath)) {
		t.Fatal("задача для слива не поставлена")
	}
	if n := len(p.wholeFileCh); n != 1 {
		t.Fatalf("задач в очереди на момент Stop = %d, ожидается 1 (исполнители заняты)", n)
	}

	// Stop: исполнители завершены, очередь слита, реестр очищен.
	if err := p.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if n := len(p.wholeFileCh); n != 0 {
		t.Fatalf("после Stop в очереди %d задач, ожидается 0 (слив)", n)
	}
	p.wholeFileMu.Lock()
	inflight := p.wholeFileInflight
	p.wholeFileMu.Unlock()
	if inflight != nil {
		t.Errorf("после Stop реестр inflight = %v, ожидается nil", inflight)
	}

	// Повторный запуск исполнителей («повторный Start»): слитая задача не
	// исполняется. Оракул тиковый: первый замер задачи идёт после тика,
	// отказ STANDARD-запроса → Hydrate сразу. Если бы слитая задача осталась
	// в очереди, она и санити-задача обе дошли бы до Hydrate за два тика;
	// работающий слив даёт ровно одну гидратацию — по санити-пути.
	p.stopMu.Lock()
	p.stop = make(chan struct{})
	p.stopCtx, p.stopCancel = context.WithCancel(context.Background())
	p.stopMu.Unlock()
	p.running = true
	p.startWholeFileHydrators(context.Background(), p.stopChan())
	sanityPath := filepath.Join(p.root, "sanity.bin")
	store.mu.Lock()
	store.standardOfErr[sanityPath] = errFake("fake: query failed")
	store.mu.Unlock()
	if !p.scheduleWholeFileHydration(wholeFileJob(501, size, sanityPath)) {
		t.Fatal("санити-задача не поставлена после рестарта")
	}
	// Один тик: санити-задача измеряется (отказ запроса) и доходит до
	// Hydrate; слитая задача в очереди не числится — второй гидратации нет.
	measured := standardOfCallsSnapshot(store)
	fc.advance(wholeFileSettlePoll)
	waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= measured+1 })
	waitFor(t, func() bool { return len(store.hydrateCalls()) == 1 })
	if got := store.hydrateCalls(); len(got) != 1 || got[0] != sanityPath {
		t.Fatalf("после рестарта Hydrate %v, ожидается ровно [%s] (слитая задача не исполняется)", got, sanityPath)
	}
}

// TestFetchWholeFileHydrateErrorReleases — спеки «Отмена или отказ во время
// гидратации», «Повторная постановка», «Ответ требования не задет»: ошибка
// Hydrate → одна Warn result=err с err=, снятие с учёта, повторная
// постановка, ответ требования и счётчики без изменений, SetInSyncState и
// метка «битый» не вызывались.
func TestFetchWholeFileHydrateErrorReleases(t *testing.T) {
	requireWholeFileHydration(t)
	p, backend, store, idx, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	p.clock = fc
	const size = int64(1 << 20)
	data := patternBytes(int(size))
	backend.files["/err.bin"] = data
	if err := idx.Put(33, "/err.bin"); err != nil {
		t.Fatalf("idx put: %v", err)
	}
	path := filepath.Join(p.root, "err.bin")
	wholeFileStoreSet(store, path, 0) // посадки нет — дойдёт до Hydrate
	hydrateErr := errFake("fake: backend недоступен")
	store.mu.Lock()
	store.hydrateErrs = map[string]error{path: hydrateErr}
	store.mu.Unlock()
	hook := wholeFileLogCapture(t)

	job := wholeFileJob(33, size, path)
	handleFetchData(context.Background(), p, job)
	// Снимки ответа требования: ровно один ответ с данными, счётчики.
	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess {
		t.Fatalf("ответ требования до задачи: %+v", calls)
	}
	doneCount := p.progress.hydrateDone.Load()
	failCount := p.progress.hydrateFailed.Load()

	task := wholeFileDrain(t, p)
	done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)
	wholeFileTickPerMeasure(t, fc, store, 0, wholeFileSettleTicks)
	waitFor(t, func() bool { return len(store.hydrateCalls()) == 1 })
	wholeFileWaitDone(t, done)

	// Ровно одна Warn result=err с текстом ошибки.
	if n := hook.count("FETCH_WHOLE_FILE"); n != 1 {
		t.Fatalf("записей FETCH_WHOLE_FILE = %d, ожидается 1", n)
	}
	if n := hook.count("result=err"); n != 1 {
		t.Errorf("записей result=err = %d, ожидается 1", n)
	}
	if n := hook.count("err=" + hydrateErr.Error()); n != 1 {
		t.Errorf("текста ошибки в записи нет: %d совпадений", n)
	}
	if levels := wholeFileLogLevels(hook, "result=err"); len(levels) != 1 || levels[0] != logrus.WarnLevel {
		t.Errorf("уровень записи err = %v, ожидается [Warn]", levels)
	}
	// Ответ первого требования не задет задачей: ответ и счётчики те же.
	calls = store.transferCalls()
	if len(calls) != 1 {
		t.Fatalf("ответов TRANSFER_DATA после задачи = %d, ожидается 1", len(calls))
	}
	if n := p.progress.hydrateDone.Load(); n != doneCount {
		t.Errorf("progress.hydrateDone = %d, ожидается %d (задача не меняет счётчики)", n, doneCount)
	}
	if n := p.progress.hydrateFailed.Load(); n != failCount {
		t.Errorf("progress.hydrateFailed = %d, ожидается %d (задача не меняет счётчики)", n, failCount)
	}
	// Снятие с учёта и повторная постановка.
	if wholeFileInflightHolds(p, 33) {
		t.Error("задача не снята с учёта после ошибки Hydrate")
	}
	if n := len(p.wholeFileCh); n != 0 {
		t.Fatalf("в очереди %d задач до повторного требования, ожидается 0", n)
	}
	handleFetchData(context.Background(), p, job)
	if n := len(p.wholeFileCh); n != 1 {
		t.Fatalf("повторное требование не поставлено: задач %d, ожидается 1", n)
	}
	// Второе требование легитимно сдвинуло счётчики и ответ своим ответом —
	// новые снимки; задача второго требования их менять не должна.
	calls = store.transferCalls()
	if len(calls) != 2 {
		t.Fatalf("ответов TRANSFER_DATA после второго требования = %d, ожидается 2", len(calls))
	}
	doneCount = p.progress.hydrateDone.Load()
	failCount = p.progress.hydrateFailed.Load()
	task2 := wholeFileDrain(t, p)
	done2 := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task2)
	wholeFileTickPerMeasure(t, fc, store, wholeFileSettleTicks, wholeFileSettleTicks)
	waitFor(t, func() bool { return len(store.hydrateCalls()) == 2 })
	wholeFileWaitDone(t, done2)

	// Ответ требования не задет: ответов по-прежнему два, счётчики те же.
	if n := len(store.transferCalls()); n != 2 {
		t.Fatalf("ответов TRANSFER_DATA после второй задачи = %d, ожидается 2", n)
	}
	if n := p.progress.hydrateDone.Load(); n != doneCount {
		t.Errorf("progress.hydrateDone = %d, ожидается %d (задача не меняет счётчики)", n, doneCount)
	}
	if n := p.progress.hydrateFailed.Load(); n != failCount {
		t.Errorf("progress.hydrateFailed = %d, ожидается %d (задача не меняет счётчики)", n, failCount)
	}
	// Состояние плейсхолдера и метка «битый» не затронуты.
	store.mu.Lock()
	insync := store.standard[path].InSyncState
	store.mu.Unlock()
	if insync != 0 {
		t.Errorf("InSyncState = %d, ожидается 0 (SetInSyncState не вызывался)", insync)
	}
	if n := p.broken.Len(); n != 0 {
		t.Errorf("меток «битый» = %d, ожидается 0", n)
	}
}

// TestFetchWholeFileTextGolden — дословные тексты записи FETCH_WHOLE_FILE
// (спека «Диагностика FETCH_WHOLE_FILE»): фиксированный порядок ключей,
// waited/dur в миллисекундах, err= в хвосте, drop с reason.
func TestFetchWholeFileTextGolden(t *testing.T) {
	path := `\SyncRoot\docs\cold.bin`
	cases := []struct {
		name string
		got  string
		want string
	}{
		{
			"skip",
			fetchWholeFileText(7, path, 1048576, "skip", 250*time.Millisecond, 0, ""),
			"FETCH_WHOLE_FILE fileID=7 path=" + path + " size=1048576 result=skip waited=250ms dur=0ms",
		},
		{
			"ok",
			fetchWholeFileText(7, path, 1048576, "ok", 1000*time.Millisecond, 48000*time.Millisecond, ""),
			"FETCH_WHOLE_FILE fileID=7 path=" + path + " size=1048576 result=ok waited=1000ms dur=48000ms",
		},
		{
			"err",
			fetchWholeFileText(7, path, 1048576, "err", 1000*time.Millisecond, 12*time.Millisecond, "CfExecute failed: hresult=0x8007018e"),
			"FETCH_WHOLE_FILE fileID=7 path=" + path + " size=1048576 result=err waited=1000ms dur=12ms err=CfExecute failed: hresult=0x8007018e",
		},
		{
			"drop",
			fetchWholeFileDropText(7, path, 1048576, "queue-full"),
			"FETCH_WHOLE_FILE fileID=7 path=" + path + " size=1048576 result=drop reason=queue-full",
		},
		{
			"drop (гидратация отключена тегом)",
			fetchWholeFileDropText(7, path, 1048576, "disabled-by-build-tag"),
			"FETCH_WHOLE_FILE fileID=7 path=" + path + " size=1048576 result=drop reason=disabled-by-build-tag",
		},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, tc.got, tc.want)
		}
	}
}

// TestFetchWholeFileLogBounded — спека «Одна строка на задачу»: десять
// требований, пока задача файла была в работе, и завершение задачи → ровно
// одна запись FETCH_WHOLE_FILE этого файла, ни одной result=drop.
func TestFetchWholeFileLogBounded(t *testing.T) {
	requireWholeFileHydration(t)
	p, _, store, _, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	p.clock = fc
	const size = int64(1 << 20)
	path := filepath.Join(p.root, "bounded.bin")
	wholeFileStoreSet(store, path, 0) // посадки нет — задача дойдёт до ok
	hook := wholeFileLogCapture(t)

	// Задача в работе: постановка → исполнитель в наблюдении.
	if !p.scheduleWholeFileHydration(wholeFileJob(40, size, path)) {
		t.Fatal("задача не поставлена")
	}
	task := wholeFileDrain(t, p)
	done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)
	fc.advance(wholeFileSettlePoll)
	waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= 1 })

	// Десять требований того же файла, пока задача в работе.
	for i := 0; i < 10; i++ {
		if p.scheduleWholeFileHydration(wholeFileJob(40, size, path)) {
			t.Fatalf("дубликат задачи поставлен (требование %d)", i)
		}
	}

	// Завершение задачи: посадки нет — Hydrate, result=ok.
	for i := 0; i < wholeFileSettleTicks-1; i++ {
		fc.advance(wholeFileSettlePoll)
	}
	waitFor(t, func() bool { return len(store.hydrateCalls()) == 1 })
	wholeFileWaitDone(t, done)

	if n := hook.count("FETCH_WHOLE_FILE fileID=40 "); n != 1 {
		t.Errorf("записей FETCH_WHOLE_FILE файла 40 = %d, ожидается 1", n)
	}
	if n := hook.count("result=drop"); n != 0 {
		t.Errorf("записей result=drop = %d, ожидается 0 (дедуп без записей)", n)
	}
	if n := hook.count("result=ok"); n != 1 {
		t.Errorf("записей result=ok = %d, ожидается 1", n)
	}
}

// TestFetchWholeFileRangedReadUnchanged — спека «Требование весь файл не
// меняет прочие пути FETCH»: ranged-джоба, чтение хвоста файла и задание с
// optional-диапазоном → ответ данными, Hydrate не вызывался, очередь пуста.
func TestFetchWholeFileRangedReadUnchanged(t *testing.T) {
	const diskSize = int64(128 << 10) // данные «диска» — 128 КиБ
	data := patternBytes(int(diskSize))
	cases := []struct {
		name          string
		off, len      int64
		optOff, optLn int64
		fileSize      int64
	}{
		{"ranged-чтение головы", 0, 65536, 0, 0, 1 << 30},
		{"чтение хвоста файла", 65536, diskSize - 65536, 0, 0, diskSize},
		{"optional-диапазон", 0, 4096, 4096, 1 << 20, 1 << 20},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, backend, store, idx, _ := newFetchTestProvider(t)
			backend.files["/ranged.bin"] = data
			if err := idx.Put(44, "/ranged.bin"); err != nil {
				t.Fatalf("idx put: %v", err)
			}
			hook := wholeFileLogCapture(t)
			job := wholeFileJob(44, tc.fileSize, filepath.Join(p.root, "ranged.bin"))
			job.RequiredOffset = tc.off
			job.RequiredLength = tc.len
			job.OptionalOffset = tc.optOff
			job.OptionalLength = tc.optLn

			handleFetchData(context.Background(), p, job)

			calls := store.transferCalls()
			if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess {
				t.Fatalf("ответ задания: %+v, ожидается один успешный ответ с данными", calls)
			}
			if len(calls[0].data) == 0 {
				t.Error("ответ без данных")
			}
			if n := len(store.hydrateCalls()); n != 0 {
				t.Errorf("Hydrate вызван %d раз, ожидается 0", n)
			}
			if n := len(p.wholeFileCh); n != 0 {
				t.Errorf("задач в wholeFileCh = %d, ожидается 0 (ranged — не требование)", n)
			}
			if n := hook.count("FETCH_WHOLE_FILE"); n != 0 {
				t.Errorf("записей FETCH_WHOLE_FILE = %d, ожидается 0", n)
			}
		})
	}
}
