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
	"sync"
	"testing"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/juicedata/juicefs/pkg/cfapi"
	"github.com/juicedata/juicefs/pkg/meta/pb"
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
	return &cfapi.HRESULTError{Call: "CfExecute", Code: cfapi.HRESULT(-2147478498)} // 0x8000141e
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
// Срок ожидания 0: проверяет откат/порядок линии (change fix-cfapi-whole-file-single-read).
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
// Срок ожидания 0: проверяет откат/порядок линии (change fix-cfapi-whole-file-single-read).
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
// Срок ожидания 0: проверяет откат/порядок линии (change fix-cfapi-whole-file-single-read).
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
// Срок ожидания 0: проверяет откат/порядок линии (change fix-cfapi-whole-file-single-read).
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
// Срок ожидания 0: проверяет откат/порядок линии (change fix-cfapi-whole-file-single-read).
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
// Срок ожидания 0: проверяет откат/порядок линии (change fix-cfapi-whole-file-single-read).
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
// Срок ожидания 0: проверяет откат/порядок линии (change fix-cfapi-whole-file-single-read).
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

// wholeFileResumeAbortHResult — код отмены операции гидратации 0x8007018e
// (change fix-cfapi-whole-file-resume): HRESULT — int32, константой такой
// бит-паттерн не записать (переполнение); переменная — усечение при
// преобразовании uint32→int32 во время исполнения, как в avstall_test.go
// (там hr — runtime-значение из карты).
var wholeFileResumeAbortHResult = uint32(0x8007018e)

// wholeFileResumeAbortErr — ошибка Hydrate с кодом отмены (CfHydratePlaceholder
// 0x8007018e — образец avstall_test.go:461): предикат avScanHydrateAborted
// опознаёт, задача ставит отметку «требование прервано».
func wholeFileResumeAbortErr() error {
	return &cfapi.HRESULTError{Call: "CfHydratePlaceholder", Code: cfapi.HRESULT(wholeFileResumeAbortHResult)}
}

// resumeStore — обёртка *fakeStore для тестов продолжения (change
// fix-cfapi-whole-file-resume): Hydrate сажает заданный OnDiskDataSize пути и
// возвращает заданную ошибку, считает вызовы; failStandard — STANDARD-запрос
// после отказа даёт ошибку (базовый замер отметки не удался). Остальные
// операции — обычная fakeStore.
type resumeStore struct {
	*fakeStore
	mu           sync.Mutex
	onDisk       int64 // OnDiskDataSize, который сажает Hydrate (< 0 — диск не меняет)
	err          error // ответ Hydrate
	failStandard bool  // StandardInfoOf отвечает ошибкой
	hydrateCnt   int   // число вызовов Hydrate
}

func (s *resumeStore) Hydrate(path string) error {
	s.mu.Lock()
	s.hydrateCnt++
	onDisk, hErr := s.onDisk, s.err
	s.mu.Unlock()
	if onDisk >= 0 {
		wholeFileOnDiskSet(s.fakeStore, path, onDisk)
	}
	_ = s.fakeStore.Hydrate(path) // фиксация вызова в журнале fakeStore; ответ переопределён
	return hErr
}

// hydrateCount — число вызовов Hydrate через обёртку.
func (s *resumeStore) hydrateCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hydrateCnt
}

func (s *resumeStore) StandardInfoOf(path string) (*cfapi.CFPlaceholderStandardInfo, bool, error) {
	s.mu.Lock()
	fail := s.failStandard
	s.mu.Unlock()
	if fail {
		return nil, false, errFake("fake: resume measure failed")
	}
	return s.fakeStore.StandardInfoOf(path)
}

// resumeArmMark — отметка «требование прервано» для теста продолжения: диск
// показывает базовый замер base, отметка ставится методом
// armWholeFileInterrupted задачей, эквивалентной прерванной (path/size).
// Возвращает поставленную отметку.
func resumeArmMark(t *testing.T, p *Provider, store *fakeStore, fileID uint64, size int64, path string, base int64) wholeFileInterrupt {
	t.Helper()
	wholeFileStoreSet(store, path, base)
	p.armWholeFileInterrupted(wholeFileTask{fileID: fileID, path: path, size: size})
	m, ok := p.wholeFileInterruptedLive(fileID, size)
	if !ok {
		t.Fatal("отметка «требование прервано» не поставлена")
	}
	return m
}

// resumeRangedJob — неявное ranged-задание продолжения: поддиапазон файла
// (не требование «весь файл»), флаг 0, FileSize = размер отметки.
func resumeRangedJob(fileID uint64, size int64, path string) *cfapi.FetchDataJob {
	job := wholeFileJob(fileID, size, path)
	job.RequiredOffset = 65536
	job.RequiredLength = 65536
	return job
}

// vanishAfterHydrateStore — обёртка resumeStore: после вызова Hydrate
// STANDARD-запрос пути даёт отказ — файл исчез либо перестал быть
// плейсхолдером между последним замером наблюдения и отказом/успехом
// гидратации (сами замеры наблюдения успешны). Отказ замера после отказа
// гидратации — отметки нет (спека «Отметка не ставится»); отказ замера после
// успеха — отметка снята (design.md D28). Счётчик standardFails — прямое
// подтверждение тесту, что замер после гидратации действительно отказал
// (без него тест тихо выродился бы в дубль сценария с состоявшимся замером).
type vanishAfterHydrateStore struct {
	*resumeStore
	mu            sync.Mutex
	standardFails int // число отказавших STANDARD-запросов через обёртку
}

func (s *vanishAfterHydrateStore) Hydrate(path string) error {
	err := s.resumeStore.Hydrate(path)
	s.fakeStore.mu.Lock()
	if s.fakeStore.standardOfErr == nil {
		s.fakeStore.standardOfErr = map[string]error{}
	}
	s.fakeStore.standardOfErr[path] = errFake("fake: query failed after hydrate")
	s.fakeStore.mu.Unlock()
	return err
}

func (s *vanishAfterHydrateStore) StandardInfoOf(path string) (*cfapi.CFPlaceholderStandardInfo, bool, error) {
	info, isPlaceholder, err := s.resumeStore.StandardInfoOf(path)
	if err != nil {
		s.mu.Lock()
		s.standardFails++
		s.mu.Unlock()
	}
	return info, isPlaceholder, err
}

// standardFailCount — число отказавших STANDARD-замеров через обёртку.
func (s *vanishAfterHydrateStore) standardFailCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.standardFails
}

// resumeTickUntilHydrate — тики наблюдения до факта Hydrate с избытком: в
// тестах, где с задачей соседствует цикл наблюдения детектора AV-stall,
// срабатывания фейковых часов делятся с ним (общий канал) и точный
// «тик-на-замер» не гарантирован; избыток тиков покрывает возможную потерю,
// факт Hydrate — оракул (диск без посадки — лишние тики исход не меняют).
func resumeTickUntilHydrate(t *testing.T, fc *fakeClock, store *fakeStore, want int) {
	t.Helper()
	for i := 0; i < 4*wholeFileSettleTicks && len(store.hydrateCalls()) < want; i++ {
		fc.advance(wholeFileSettlePoll)
		time.Sleep(2 * time.Millisecond)
	}
	waitFor(t, func() bool { return len(store.hydrateCalls()) >= want })
}

// TestWholeFileResumeSpecConstants — литералы и золотые строки продолжения
// (спека «Диагностика FETCH_WHOLE_RESUME», design.md D4/D6): срок отметки
// 10 минут; дословные тексты armed/trigger/unarmed; ни одна запись не содержит
// чужих маркеров.
func TestWholeFileResumeSpecConstants(t *testing.T) {
	if wholeFileResumeTTL != 10*time.Minute {
		t.Errorf("wholeFileResumeTTL = %s, ожидается 10m", wholeFileResumeTTL)
	}
	cases := []struct {
		name string
		got  string
		want string
	}{
		{
			"armed",
			fetchWholeFileResumeText(101, 1048576, 65536, "armed"),
			"FETCH_WHOLE_RESUME fileID=101 size=1048576 onDisk=65536 event=armed",
		},
		{
			"trigger",
			fetchWholeFileResumeText(101, 1048576, 65536, "trigger"),
			"FETCH_WHOLE_RESUME fileID=101 size=1048576 onDisk=65536 event=trigger",
		},
		{
			"unarmed",
			fetchWholeFileResumeText(101, 1048576, 0, "unarmed") + " reason=measure-failed",
			"FETCH_WHOLE_RESUME fileID=101 size=1048576 onDisk=0 event=unarmed reason=measure-failed",
		},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, tc.got, tc.want)
		}
		for _, forbidden := range []string{"FETCH_AV_STALL", "[progress]", "fetch-watchdog", "fetch-first-byte"} {
			if strings.Contains(tc.got, forbidden) {
				t.Errorf("%s: запись содержит %q", tc.name, forbidden)
			}
		}
	}
}

// TestWholeFileResumeJob — таблица предиката задания-кандидата продолжения
// (спека «Продолжение не строится», форма задания): ranged-джобы и чтение
// хвоста — истина; требование «весь файл», флаг explicit, нулевой размер и
// нулевой FileID — ложь.
func TestWholeFileResumeJob(t *testing.T) {
	cases := []struct {
		name     string
		fileID   uint64
		off, len int64
		size     int64
		explicit bool
		want     bool
	}{
		{"ranged-джоба продолжения (стенд W5ka)", 7, 53129216, 36347904, 268435456, false, true},
		{"чтение хвоста файла", 7, 65536, 128<<10 - 65536, 128 << 10, false, true},
		{"ranged с нулевым offset", 7, 0, 65536, 1 << 30, false, true},
		{"требование весь файл", 7, 0, 1 << 20, 1 << 20, false, false},
		{"флаг явной гидратации", 7, 0, 65536, 1 << 20, true, false},
		{"нулевой размер файла", 7, 0, 65536, 0, false, false},
		{"нулевой FileID", 0, 0, 65536, 1 << 20, false, false},
	}
	for _, tc := range cases {
		job := fetchJob(tc.fileID, tc.off, tc.len)
		job.FileSize = tc.size
		if tc.explicit {
			job.Flags = cfapi.CallbackFetchDataFlagExplicitHydration
		}
		if got := wholeFileResumeJob(job); got != tc.want {
			t.Errorf("%s: wholeFileResumeJob = %v, ожидается %v", tc.name, got, tc.want)
		}
	}
}

// TestWholeFileResumeLanded — таблица правила первого замера задачи
// продолжения (спеки «Читатель уже посадил данные», «Файл дегидрирован»,
// «Посадки нет»): равенство базе — платформа данные не сажает; любое
// отличие (больше, меньше, весь размер) — посадка.
func TestWholeFileResumeLanded(t *testing.T) {
	const base = int64(65536)
	const size = int64(1 << 20)
	cases := []struct {
		name         string
		onDisk, base int64
		want         bool
	}{
		{"равен базе — платформа данные не сажает", base, base, false},
		{"читатель досадил", base + 65536, base, true},
		{"меньше базы — дегидратирован", base - 1, base, true},
		{"весь размер на диске", size, base, true},
	}
	for _, tc := range cases {
		if got := wholeFileResumeLanded(tc.onDisk, tc.base); got != tc.want {
			t.Errorf("%s: wholeFileResumeLanded(%d, %d) = %v, ожидается %v", tc.name, tc.onDisk, tc.base, got, tc.want)
		}
	}
}

// TestFetchWholeFileInterruptedMarkArmed — спека «Отметка по прерванной
// гидратации»: задача V2, чей Hydrate завершился кодом отмены, снимается с
// учёта и ставит отметку с базовым замером ПОСЛЕ отказа (не последний замер
// наблюдения); порядок записей result=err → av-stall → event=armed.
func TestFetchWholeFileInterruptedMarkArmed(t *testing.T) {
	requireWholeFileHydration(t)
	p, _, store, _, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	p.clock = fc
	const size = int64(1 << 20)
	path := filepath.Join(p.root, "armed.bin")
	wholeFileStoreSet(store, path, 0) // посадки нет — задача дойдёт до Hydrate
	// Наблюдение посадки детектора AV-stall (действующее: монолит поставил бы
	// файл под наблюдение) — без land-записи noteAVScanHydrateFailed не пишет
	// Debug-запись отмены. Цикл наблюдения не запущен — запись сидит в реестре.
	now := time.Now()
	p.avScan.mu.Lock()
	p.avScan.land[101] = &avScanLand{seen: avScanSeen{fsPath: path, fileSize: size, length: size, at: now}, onDisk: -1, lastProgress: now}
	p.avScan.mu.Unlock()
	p.store = &resumeStore{fakeStore: store, onDisk: 262144, err: wholeFileResumeAbortErr()}
	hook := wholeFileLogCapture(t)

	if !p.scheduleWholeFileHydration(wholeFileJob(101, size, path)) {
		t.Fatal("задача V2 не поставлена")
	}
	task := wholeFileDrain(t, p)
	done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)
	wholeFileTickPerMeasure(t, fc, store, 0, wholeFileSettleTicks)
	waitFor(t, func() bool { return p.store.(*resumeStore).hydrateCount() == 1 })
	wholeFileWaitDone(t, done)

	// Отметка поставлена: жива, размер файла задачи и базовый замер 262144
	// (замер ПОСЛЕ отказа Hydrate — диск уже досажен отказавшей гидратацией).
	m, ok := p.wholeFileInterruptedLive(101, size)
	if !ok {
		t.Fatal("отметки «требование прервано» нет после отказа с кодом отмены")
	}
	if m.onDisk != 262144 || m.size != size {
		t.Errorf("отметка = %+v, ожидается {size %d onDisk 262144}", m, size)
	}
	if wholeFileInflightHolds(p, 101) {
		t.Error("задача не снята с учёта после постановки отметки")
	}
	// Записи: result=err (Warn) → av-stall: canceled suppressed (Debug) →
	// event=armed (Debug, ровно одна).
	if n := hook.count("av-stall: whole-file hydration canceled, event suppressed"); n != 1 {
		t.Errorf("записей av-stall: canceled suppressed = %d, ожидается 1", n)
	}
	armed := wholeFileLogRecords(hook, "event=armed")
	if len(armed) != 1 || !strings.Contains(armed[0], "fileID=101") || !strings.Contains(armed[0], "onDisk=262144") {
		t.Fatalf("записей event=armed файла 101 с onDisk=262144 = %d (%v), ожидается 1", len(armed), armed)
	}
	if levels := wholeFileLogLevels(hook, "event=armed"); len(levels) != 1 || levels[0] != logrus.DebugLevel {
		t.Errorf("уровень записи armed = %v, ожидается [Debug]", levels)
	}
	hook.mu.Lock()
	order := make([]int, 0, 3)
	for i, msg := range hook.messages {
		if strings.Contains(msg, "result=err") || strings.Contains(msg, "av-stall: whole-file hydration canceled") || strings.Contains(msg, "event=armed") {
			order = append(order, i)
		}
	}
	hook.mu.Unlock()
	if len(order) != 3 || order[0] >= order[1] || order[1] >= order[2] {
		t.Errorf("порядок записей нарушен: индексы %v, ожидается result=err → av-stall → event=armed", order)
	}
}

// TestFetchWholeFileInterruptedNotArmed — спека «Отметка не ставится»:
// (а) отказ без кода отмены — ни отметки, ни записей FETCH_WHOLE_RESUME,
// в том числе прежде стоявшей (замечание 2 ревью); (б) код отмены, но замер
// базы не удался — отметки нет, одна Debug-запись event=unarmed
// reason=measure-failed; (в) остановка serve во время наблюдения — Hydrate
// не вызван, отметки нет; (г) прежде стоявшая отметка снята неудачным
// замером (design.md D2, правка итерации 2); (д) замеры наблюдения успешны,
// а замер ПОСЛЕ отказа гидратации не удался (файл исчез) — отметки нет,
// без отката базы на последний замер наблюдения; (е) неудачный замер после
// отказа задачи ПРОДОЛЖЕНИЯ снимает прежде стоявшую отметку — путь arm'а
// общий для задач V2 и продолжения (design.md D2/D28).
func TestFetchWholeFileInterruptedNotArmed(t *testing.T) {
	requireWholeFileHydration(t)
	const size = int64(1 << 20)

	t.Run("отказ без кода отмены", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := filepath.Join(p.root, "noarm.bin")
		// Прежняя отметка стоит: отказ без кода отмены снимает и её
		// (design.md D4, замечание 2 ревью).
		resumeArmMark(t, p, store, 101, size, path, 65536)
		p.store = &resumeStore{fakeStore: store, onDisk: 0, err: errFake("fake: backend недоступен")}
		// Хук ПОСЛЕ армирования: проверяются записи отказа, не записи
		// постановки прежней отметки.
		hook := wholeFileLogCapture(t)

		if !p.scheduleWholeFileHydration(wholeFileJob(101, size, path)) {
			t.Fatal("задача V2 не поставлена")
		}
		task := wholeFileDrain(t, p)
		done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)
		wholeFileTickPerMeasure(t, fc, store, 0, wholeFileSettleTicks)
		waitFor(t, func() bool { return p.store.(*resumeStore).hydrateCount() == 1 })
		wholeFileWaitDone(t, done)

		if _, ok := p.wholeFileInterruptedLive(101, size); ok {
			t.Error("отметка поставлена отказом без кода отмены")
		}
		p.wholeFileMu.Lock()
		left := len(p.wholeFileInterrupted)
		p.wholeFileMu.Unlock()
		if left != 0 {
			t.Errorf("записей отметок после отказа без кода отмены = %d, ожидается 0", left)
		}
		if n := hook.count("FETCH_WHOLE_RESUME"); n != 0 {
			t.Errorf("записей FETCH_WHOLE_RESUME = %d, ожидается 0", n)
		}
	})

	t.Run("код отмены без замера", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := filepath.Join(p.root, "unarmed.bin")
		wholeFileStoreSet(store, path, 0)
		p.store = &resumeStore{fakeStore: store, onDisk: 262144, err: wholeFileResumeAbortErr(), failStandard: true}
		hook := wholeFileLogCapture(t)

		if !p.scheduleWholeFileHydration(wholeFileJob(101, size, path)) {
			t.Fatal("задача V2 не поставлена")
		}
		task := wholeFileDrain(t, p)
		done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)
		// Отказ STANDARD-запроса прекращает наблюдение на первом замере.
		fc.advance(wholeFileSettlePoll)
		waitFor(t, func() bool { return p.store.(*resumeStore).hydrateCount() == 1 })
		waitFor(t, func() bool { return hook.count("event=unarmed reason=measure-failed") == 1 })
		wholeFileWaitDone(t, done)

		if _, ok := p.wholeFileInterruptedLive(101, size); ok {
			t.Error("отметка поставлена с несостоявшимся базовым замером")
		}
		if n := hook.count("event=unarmed reason=measure-failed"); n != 1 {
			t.Errorf("записей event=unarmed reason=measure-failed = %d, ожидается 1", n)
		}
		if levels := wholeFileLogLevels(hook, "event=unarmed"); len(levels) != 1 || levels[0] != logrus.DebugLevel {
			t.Errorf("уровень записи unarmed = %v, ожидается [Debug]", levels)
		}
	})

	// (г) Правка итерации 2 (замечание 2 ревью): прежде стоявшая отметка
	// снята неудачным замером новой постановки — состояние файла после
	// отказа замера неизвестно, продолжение по ней не строится.
	t.Run("неудачный замер снимает прежнюю отметку", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := filepath.Join(p.root, "unarmedprev.bin")
		resumeArmMark(t, p, store, 101, size, path, 65536)
		p.store = &resumeStore{fakeStore: store, onDisk: 262144, err: wholeFileResumeAbortErr(), failStandard: true}
		hook := wholeFileLogCapture(t)

		if !p.scheduleWholeFileHydration(wholeFileJob(101, size, path)) {
			t.Fatal("задача V2 не поставлена")
		}
		task := wholeFileDrain(t, p)
		done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)
		// Отказ STANDARD-запроса прекращает наблюдение на первом замере.
		fc.advance(wholeFileSettlePoll)
		waitFor(t, func() bool { return p.store.(*resumeStore).hydrateCount() == 1 })
		waitFor(t, func() bool { return hook.count("event=unarmed reason=measure-failed") == 1 })
		wholeFileWaitDone(t, done)

		if _, ok := p.wholeFileInterruptedLive(101, size); ok {
			t.Error("прежде стоявшая отметка осталась после неудачного замера")
		}
		p.wholeFileMu.Lock()
		left := len(p.wholeFileInterrupted)
		p.wholeFileMu.Unlock()
		if left != 0 {
			t.Errorf("записей отметок после неудачного замера = %d, ожидается 0", left)
		}
		if n := hook.count("event=unarmed reason=measure-failed"); n != 1 {
			t.Errorf("записей event=unarmed reason=measure-failed = %d, ожидается 1", n)
		}
	})

	t.Run("остановка в наблюдении", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := filepath.Join(p.root, "stoparm.bin")
		wholeFileStoreSet(store, path, 0)
		p.store = &resumeStore{fakeStore: store, onDisk: 262144, err: wholeFileResumeAbortErr()}
		hook := wholeFileLogCapture(t)

		if !p.scheduleWholeFileHydration(wholeFileJob(101, size, path)) {
			t.Fatal("задача V2 не поставлена")
		}
		task := wholeFileDrain(t, p)
		stop := make(chan struct{})
		done := wholeFileRunAsync(p, context.Background(), stop, task)
		for i := 1; i <= 2; i++ {
			fc.advance(wholeFileSettlePoll)
			waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= i })
		}
		close(stop)
		wholeFileWaitDone(t, done)

		if n := p.store.(*resumeStore).hydrateCount(); n != 0 {
			t.Errorf("Hydrate вызван после остановки: %d раз", n)
		}
		if _, ok := p.wholeFileInterruptedLive(101, size); ok {
			t.Error("отметка поставлена без Hydrate")
		}
		if n := hook.count("FETCH_WHOLE_RESUME"); n != 0 {
			t.Errorf("записей FETCH_WHOLE_RESUME = %d, ожидается 0", n)
		}
	})

	// (д) Замеры наблюдения успешны, замер ПОСЛЕ отказа гидратации не
	// удался (файл исчез/перестал быть плейсхолдером): состояние файла
	// неизвестно — отметки нет, никакого отката базы на последний замер
	// наблюдения (design.md D2; мутация m8-гибрид).
	t.Run("отказ замера после гидратации", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := filepath.Join(p.root, "unarm-vanish.bin")
		wholeFileStoreSet(store, path, 0)
		p.store = &vanishAfterHydrateStore{resumeStore: &resumeStore{fakeStore: store, onDisk: 262144, err: wholeFileResumeAbortErr()}}
		hook := wholeFileLogCapture(t)

		if !p.scheduleWholeFileHydration(wholeFileJob(130, size, path)) {
			t.Fatal("задача V2 не поставлена")
		}
		task := wholeFileDrain(t, p)
		done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)
		wholeFileTickPerMeasure(t, fc, store, 0, wholeFileSettleTicks)
		waitFor(t, func() bool { return p.store.(*vanishAfterHydrateStore).hydrateCount() == 1 })
		wholeFileWaitDone(t, done)

		// Замеров ровно наблюдение + одна попытка замера после отказа.
		if n := standardOfCallsSnapshot(store); n != wholeFileSettleTicks+1 {
			t.Errorf("STANDARD-запросов = %d, ожидается %d (наблюдение + замер после отказа)", n, wholeFileSettleTicks+1)
		}
		p.wholeFileMu.Lock()
		_, marked := p.wholeFileInterrupted[130]
		p.wholeFileMu.Unlock()
		if marked {
			t.Error("отметка поставлена с откатом базы на последний замер наблюдения при отказавшем замере, ожидается отметки нет")
		}
		if _, ok := p.wholeFileInterruptedLive(130, size); ok {
			t.Error("отметка жива при отказавшем замере после отказа гидратации")
		}
		if n := hook.count("event=unarmed reason=measure-failed"); n != 1 {
			t.Errorf("записей event=unarmed reason=measure-failed = %d, ожидается 1", n)
		}
		if n := hook.count("event=armed"); n != 0 {
			t.Errorf("записей event=armed = %d, ожидается 0", n)
		}
	})

	// (е) Неудачный замер ПОСЛЕ отказа задачи ПРОДОЛЖЕНИЯ снимает прежде
	// стоявшую отметку (спека «Отметка не ставится»: «отметки нет, в том
	// числе поставленной раньше» — про любую задачу; design.md D2/D28:
	// продолжение, прерванное кодом отмены, идёт по тому же arm'у, а
	// неудачный замер снимает и прежнюю отметку). Подтесты (б), (г), (д) —
	// только задачи V2; здесь путь продолжения (мутация «неудачный замер
	// после отказа задачи продолжения не снимает прежнюю отметку»).
	t.Run("неудачный замер после отказа продолжения", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := filepath.Join(p.root, "unarm-resume-vanish.bin")
		// Прежняя отметка + задача продолжения с диапазоном отметки
		// (resumeTaskWithRanges армирует отметку с базой 65536).
		task := resumeTaskWithRanges(t, p, store, 101, size, path, 65536)
		// Продолжение прервано кодом отмены, замер после отказа не удался.
		vs := &vanishAfterHydrateStore{resumeStore: &resumeStore{fakeStore: store, onDisk: 262144, err: wholeFileResumeAbortErr()}}
		p.store = vs
		hook := wholeFileLogCapture(t)

		done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)
		wholeFileTickPerMeasure(t, fc, store, standardOfCallsSnapshot(store), wholeFileSettleTicks)
		waitFor(t, func() bool { return vs.hydrateCount() == 1 })
		wholeFileWaitDone(t, done)

		// Прямое подтверждение сценария: замеры наблюдения успешны (база
		// 65536 на диске), отказал ровно один замер — ПОСЛЕ отказа Hydrate.
		if n := vs.standardFailCount(); n != 1 {
			t.Errorf("отказавших STANDARD-замеров = %d, ожидается 1 (замер после отказа продолжения)", n)
		}
		if _, ok := p.wholeFileInterruptedLive(101, size); ok {
			t.Error("прежде стоявшая отметка осталась после неудачного замера отказа продолжения")
		}
		p.wholeFileMu.Lock()
		left := len(p.wholeFileInterrupted)
		p.wholeFileMu.Unlock()
		if left != 0 {
			t.Errorf("записей отметок после неудачного замера отказа продолжения = %d, ожидается 0", left)
		}
		if n := hook.count("event=unarmed reason=measure-failed"); n != 1 {
			t.Errorf("записей event=unarmed reason=measure-failed = %d, ожидается 1", n)
		}
		if n := hook.count("event=armed"); n != 0 {
			t.Errorf("записей event=armed = %d, ожидается 0", n)
		}
	})
}

// TestFetchWholeFileResumeTriggeredByRangedAnswer — спеки «Продолжение по
// успешному ranged-ответу», «Посадки нет», «Нет синхронного I/O на пути
// ответа»: успешный ответ ranged-задания файла с отметкой ставит одну задачу
// продолжения (без I/O на пути ответа); пять замеров равны базе → Hydrate
// ровно один раз с waited=1000ms; успех с частичной посадкой (замер меньше
// размера) отметку СОХРАНЯЕТ с пересчитанной базой и записью event=partial
// (design.md итерации 3, D28).
func TestFetchWholeFileResumeTriggeredByRangedAnswer(t *testing.T) {
	requireWholeFileHydration(t)
	p, backend, store, idx, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	p.clock = fc
	const size = int64(1 << 20)
	backend.files["/resume.bin"] = patternBytes(int(size))
	if err := idx.Put(102, "/resume.bin"); err != nil {
		t.Fatalf("idx put: %v", err)
	}
	path := filepath.Join(p.root, "resume.bin")
	m := resumeArmMark(t, p, store, 102, size, path, 65536)
	hook := wholeFileLogCapture(t)

	stdBase := standardOfCallsSnapshot(store)
	store.mu.Lock()
	statBase := store.statOfCalls
	store.mu.Unlock()
	hydrateBase := len(store.hydrateCalls())
	job := resumeRangedJob(102, size, path)
	handleFetchData(context.Background(), p, job)

	// Ответ прежними правилами: ровно один успешный ответ с данными.
	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess || len(calls[0].data) == 0 {
		t.Fatalf("ответ ranged-задания: %+v, ожидается один успешный с данными", calls)
	}
	// На пути ответа синхронного I/O нет: счётчик STANDARD-запросов не вырос.
	if n := standardOfCallsSnapshot(store); n != stdBase {
		t.Errorf("StandardInfoOf на пути ответа: %d → %d, ожидается без роста", stdBase, n)
	}
	// Замечание 4d ревью: StatOf и Hydrate тоже не вызываются на пути ответа
	// (спека «Нет синхронного I/O на пути ответа»).
	store.mu.Lock()
	statNow := store.statOfCalls
	store.mu.Unlock()
	if statNow != statBase {
		t.Errorf("StatOf на пути ответа: %d → %d, ожидается без роста", statBase, statNow)
	}
	if n := len(store.hydrateCalls()); n != hydrateBase {
		t.Errorf("Hydrate на пути ответа: %d → %d, ожидается без роста", hydrateBase, n)
	}
	// Задача продолжения поставлена: ровно одна, с базовым замером отметки.
	if n := len(p.wholeFileCh); n != 1 {
		t.Fatalf("задач в wholeFileCh = %d, ожидается 1 (продолжение не распознано)", n)
	}
	task := wholeFileDrain(t, p)
	if !task.resume || task.onDiskBase != m.onDisk || task.size != size || task.fileID != 102 || task.path != path {
		t.Errorf("задача %+v не совпала с продолжением (resume/onDiskBase/size/fileID/path)", task)
	}
	if n := hook.count("event=trigger"); n != 1 {
		t.Errorf("записей event=trigger = %d, ожидается 1", n)
	}
	// Исполнитель: пять замеров равны базе (платформа данные не сажает) —
	// Hydrate на пятом замере (дошёл до потолка наблюдения).
	done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)
	wholeFileTickPerMeasure(t, fc, store, stdBase, wholeFileSettleTicks)
	waitFor(t, func() bool { return len(store.hydrateCalls()) == 1 })
	wholeFileWaitDone(t, done)
	if got := store.hydrateCalls(); len(got) != 1 || got[0] != path {
		t.Errorf("Hydrate вызван %v, ожидается [%s]", got, path)
	}
	okRecords := wholeFileLogRecords(hook, "result=ok")
	// waited= на записях — wall-clock исполнителя; на фейковых часах пять
	// замеров проходят за миллисекунды, потолок наблюдения доказан числом
	// замеров (stdBase+5) — как в существующих тестах V2.
	if len(okRecords) != 1 || !strings.Contains(okRecords[0], "result=ok waited=") {
		t.Fatalf("записей result=ok = %d (%v), ожидается 1", len(okRecords), okRecords)
	}
	if levels := wholeFileLogLevels(hook, "result=ok"); len(levels) != 1 || levels[0] != logrus.InfoLevel {
		t.Errorf("уровень записи ok = %v, ожидается [Info]", levels)
	}
	// Частичная посадка (design.md итерации 3, D28 — правка семантики
	// итерации 2): успех с замером OnDiskDataSize 65536 меньше размера —
	// отметка ОСТАЁТСЯ с пересчитанной базой (момент прежний) и одной
	// Debug-записью event=partial перед result=ok.
	if n := hook.count("event=partial"); n != 1 {
		t.Errorf("записей event=partial = %d, ожидается 1", n)
	}
	m3, live := p.wholeFileInterruptedLive(102, size)
	if !live {
		t.Fatal("отметка снята успехом с частичной посадкой, ожидается сохранена")
	}
	if m3.onDisk != 65536 {
		t.Errorf("база отметки после partial = %d, ожидается 65536 (замер)", m3.onDisk)
	}
	if !m3.at.Equal(m.at) {
		t.Errorf("момент отметки после partial = %v, ожидается прежний %v", m3.at, m.at)
	}
}

// TestFetchWholeFileResumeReaderLandedSkip — спека «Читатель уже посадил
// данные»: данные читателя сели до наблюдения — первый замер отличается от
// базы → skip на первом замере без Hydrate; отметка сохранена, её база
// пересчитана на замер читателя, момент постановки прежний (design.md D3,
// правка итерации 2). Поведение следующего ranged-ответа — тест
// TestFetchWholeFileResumeRebasedThenHydrate.
func TestFetchWholeFileResumeReaderLandedSkip(t *testing.T) {
	requireWholeFileHydration(t)
	p, backend, store, idx, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	p.clock = fc
	const size = int64(1 << 20)
	backend.files["/reader.bin"] = patternBytes(int(size))
	if err := idx.Put(104, "/reader.bin"); err != nil {
		t.Fatalf("idx put: %v", err)
	}
	path := filepath.Join(p.root, "reader.bin")
	m0 := resumeArmMark(t, p, store, 104, size, path, 65536)
	stdBase := standardOfCallsSnapshot(store)
	// Данные читателя сели до ranged-ответа и наблюдения.
	wholeFileOnDiskSet(store, path, 131072)
	hook := wholeFileLogCapture(t)

	job := resumeRangedJob(104, size, path)
	handleFetchData(context.Background(), p, job)
	if n := len(p.wholeFileCh); n != 1 {
		t.Fatalf("задач в wholeFileCh = %d, ожидается 1", n)
	}
	task := wholeFileDrain(t, p)
	done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)
	// Один тик — один замер: отличие от базы — посадка, задача завершена.
	fc.advance(wholeFileSettlePoll)
	waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= stdBase+1 })
	wholeFileWaitDone(t, done)

	if n := len(store.hydrateCalls()); n != 0 {
		t.Errorf("Hydrate вызван %d раз, ожидается 0 (данные сажает читатель)", n)
	}
	if n := standardOfCallsSnapshot(store); n != stdBase+1 {
		t.Errorf("замеров StandardInfoOf = %d, ожидается ровно %d (один замер задачи)", n, stdBase+1)
	}
	skipRecords := wholeFileLogRecords(hook, "result=skip")
	// waited= — wall-clock исполнителя (на фейковых часах — миллисекунды):
	// первый замер доказан одним срабатыванием таймера — как в тестах V2.
	if len(skipRecords) != 1 || !strings.Contains(skipRecords[0], "result=skip waited=") {
		t.Fatalf("записей result=skip = %d (%v), ожидается 1", len(skipRecords), skipRecords)
	}
	if levels := wholeFileLogLevels(hook, "result=skip"); len(levels) != 1 || levels[0] != logrus.DebugLevel {
		t.Errorf("уровень записи skip = %v, ожидается [Debug]", levels)
	}
	// Отметка жива: чужое чтение не израсходовало продолжение; база
	// пересчитана на замер читателя, момент постановки прежний (design.md
	// D3, правка итерации 2).
	m, ok := p.wholeFileInterruptedLive(104, size)
	if !ok {
		t.Fatal("отметка снята задачей skip, ожидается сохранена")
	}
	if m.onDisk != 131072 {
		t.Errorf("база отметки после skip = %d, ожидается 131072 (последний замер задачи)", m.onDisk)
	}
	if !m.at.Equal(m0.at) {
		t.Errorf("момент отметки после пересчёта базы = %v, ожидается прежний %v", m.at, m0.at)
	}
}

// TestFetchWholeFileResumeRebasedThenHydrate — тест ревью итерации 2 (спеки
// «Читатель уже посадил данные», «Пересчёт базы»): читатель досадил до
// ranged-ответа → задача 1 завершается skip с пересчётом базы (момент
// прежний); повторное открытие потребителя — второй ranged-ответ БЕЗ новой
// посадки ставит задачу 2 с пересчитанной базой, и она доходит до Hydrate
// (с замороженной базой итерации 1 задача 2 снова ушла бы в skip).
func TestFetchWholeFileResumeRebasedThenHydrate(t *testing.T) {
	requireWholeFileHydration(t)
	p, backend, store, idx, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	p.clock = fc
	const size = int64(1 << 20)
	backend.files["/rebase.bin"] = patternBytes(int(size))
	if err := idx.Put(104, "/rebase.bin"); err != nil {
		t.Fatalf("idx put: %v", err)
	}
	path := filepath.Join(p.root, "rebase.bin")
	m0 := resumeArmMark(t, p, store, 104, size, path, 65536)
	stdBase := standardOfCallsSnapshot(store)
	// Читатель посадил 131072 до ranged-ответа и наблюдения.
	wholeFileOnDiskSet(store, path, 131072)
	hook := wholeFileLogCapture(t)

	// Задача 1: первый замер 131072 ≠ базе 65536 — skip с пересчётом базы.
	job := resumeRangedJob(104, size, path)
	handleFetchData(context.Background(), p, job)
	if n := len(p.wholeFileCh); n != 1 {
		t.Fatalf("задач в wholeFileCh = %d, ожидается 1", n)
	}
	task := wholeFileDrain(t, p)
	done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)
	fc.advance(wholeFileSettlePoll)
	waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= stdBase+1 })
	wholeFileWaitDone(t, done)
	if n := len(store.hydrateCalls()); n != 0 {
		t.Errorf("Hydrate вызван %d раз, ожидается 0 (посадка читателя)", n)
	}
	m1, ok := p.wholeFileInterruptedLive(104, size)
	if !ok {
		t.Fatal("отметка не жива после skip задачи 1")
	}
	if m1.onDisk != 131072 {
		t.Errorf("база отметки после skip = %d, ожидается 131072", m1.onDisk)
	}
	if !m1.at.Equal(m0.at) {
		t.Errorf("момент отметки после пересчёта = %v, ожидается прежний %v", m1.at, m0.at)
	}

	// Задача 2 (повторное открытие потребителя): ranged-ответ без новой
	// посадки — база задачи равна пересчитанной базе отметки 131072.
	handleFetchData(context.Background(), p, job)
	if n := len(p.wholeFileCh); n != 1 {
		t.Fatalf("задач в wholeFileCh после второго ответа = %d, ожидается 1", n)
	}
	task2 := wholeFileDrain(t, p)
	if !task2.resume || task2.onDiskBase != 131072 {
		t.Errorf("задача 2 %+v не продолжение с базой 131072", task2)
	}
	// Пять замеров на 131072 равны базе — Hydrate на пятом замере.
	done2 := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task2)
	wholeFileTickPerMeasure(t, fc, store, stdBase+1, wholeFileSettleTicks)
	waitFor(t, func() bool { return len(store.hydrateCalls()) == 1 })
	wholeFileWaitDone(t, done2)

	if n := hook.count("event=trigger"); n != 2 {
		t.Errorf("записей event=trigger = %d, ожидается 2", n)
	}
	// Частичная посадка (design.md итерации 3, D28 — правка семантики
	// итерации 2): успех задачи 2 с замером 131072 меньше размера — отметка
	// ОСТАЁТСЯ с пересчитанной базой, одна Debug-запись event=partial.
	if n := hook.count("event=partial"); n != 1 {
		t.Errorf("записей event=partial = %d, ожидается 1", n)
	}
	if n := hook.count("FETCH_WHOLE_RESUME"); n != 3 {
		t.Errorf("записей FETCH_WHOLE_RESUME = %d, ожидается 3 (trigger ×2 + partial)", n)
	}
	triggers := wholeFileLogRecords(hook, "event=trigger")
	if len(triggers) != 2 || !strings.Contains(triggers[1], "onDisk=131072") {
		t.Errorf("вторая запись event=trigger %v не несёт пересчитанную базу onDisk=131072", triggers)
	}
	okRecords := wholeFileLogRecords(hook, "result=ok")
	if len(okRecords) != 1 {
		t.Errorf("записей result=ok = %d, ожидается 1", len(okRecords))
	}
	m2, live := p.wholeFileInterruptedLive(104, size)
	if !live {
		t.Fatal("отметка снята успехом задачи 2 с частичной посадкой, ожидается сохранена")
	}
	if m2.onDisk != 131072 || !m2.at.Equal(m0.at) {
		t.Errorf("отметка после partial = %+v, ожидается база 131072 и прежний момент %v", m2, m0.at)
	}
}

// TestFetchWholeFileResumeDehydratedSkip — спека «Файл дегидрирован»: первый
// замер меньше базы — посадка (состояние менял кто-то другой), skip на первом
// замере без Hydrate.
func TestFetchWholeFileResumeDehydratedSkip(t *testing.T) {
	requireWholeFileHydration(t)
	p, backend, store, idx, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	p.clock = fc
	const size = int64(1 << 20)
	backend.files["/dehydr.bin"] = patternBytes(int(size))
	if err := idx.Put(105, "/dehydr.bin"); err != nil {
		t.Fatalf("idx put: %v", err)
	}
	path := filepath.Join(p.root, "dehydr.bin")
	resumeArmMark(t, p, store, 105, size, path, 65536)
	stdBase := standardOfCallsSnapshot(store)
	// Файл дегидратирован: OnDiskDataSize 0 (запись снимка заменяется целиком).
	wholeFileOnDiskSet(store, path, 0)

	job := resumeRangedJob(105, size, path)
	handleFetchData(context.Background(), p, job)
	if n := len(p.wholeFileCh); n != 1 {
		t.Fatalf("задач в wholeFileCh = %d, ожидается 1", n)
	}
	task := wholeFileDrain(t, p)
	done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)
	fc.advance(wholeFileSettlePoll)
	waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= stdBase+1 })
	wholeFileWaitDone(t, done)

	if n := len(store.hydrateCalls()); n != 0 {
		t.Errorf("Hydrate вызван %d раз, ожидается 0 (файл дегидратирован — skip)", n)
	}
	if n := standardOfCallsSnapshot(store); n != stdBase+1 {
		t.Errorf("замеров StandardInfoOf = %d, ожидается ровно %d (skip на первом замере)", n, stdBase+1)
	}
	// База отметки пересчитана на замер задачи (0): без этой проверки мутация
	// «пересчёт только при росте базы» неотличима (ревью итерации 2, minor 1).
	if m, ok := p.wholeFileInterruptedLive(105, size); !ok || m.onDisk != 0 {
		t.Errorf("отметка после skip = %+v (живая %t), ожидается живая отметка с базой 0", m, ok)
	}
}

// TestFetchWholeFileResumeGrowthSkip — спеки «Рост между замерами»,
// «Пересчёт базы»: первый замер равен базе (платформа данные не сажает),
// читатель досаживает между замерами — второй замер больше первого, посадка
// по правилу V2, skip на втором замере без Hydrate; база отметки
// пересчитана на последний замер задачи (design.md D3, правка итерации 2).
func TestFetchWholeFileResumeGrowthSkip(t *testing.T) {
	requireWholeFileHydration(t)
	p, backend, store, idx, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	p.clock = fc
	const size = int64(1 << 20)
	backend.files["/growth.bin"] = patternBytes(int(size))
	if err := idx.Put(106, "/growth.bin"); err != nil {
		t.Fatalf("idx put: %v", err)
	}
	path := filepath.Join(p.root, "growth.bin")
	resumeArmMark(t, p, store, 106, size, path, 65536)
	stdBase := standardOfCallsSnapshot(store)
	hook := wholeFileLogCapture(t)

	job := resumeRangedJob(106, size, path)
	handleFetchData(context.Background(), p, job)
	if n := len(p.wholeFileCh); n != 1 {
		t.Fatalf("задач в wholeFileCh = %d, ожидается 1", n)
	}
	task := wholeFileDrain(t, p)
	done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)
	// Тик 1: замер 65536 равен базе — платформа данные не сажает.
	fc.advance(wholeFileSettlePoll)
	waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= stdBase+1 })
	// Читатель досаживает между замерами.
	wholeFileOnDiskSet(store, path, 131072)
	// Тик 2: рост между замерами — посадка, skip на втором замере.
	fc.advance(wholeFileSettlePoll)
	waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= stdBase+2 })
	wholeFileWaitDone(t, done)

	if n := len(store.hydrateCalls()); n != 0 {
		t.Errorf("Hydrate вызван %d раз, ожидается 0 (посадка между замерами)", n)
	}
	if n := standardOfCallsSnapshot(store); n != stdBase+2 {
		t.Errorf("замеров StandardInfoOf = %d, ожидается ровно %d (skip на втором замере)", n, stdBase+2)
	}
	if n := hook.count("result=skip"); n != 1 {
		t.Errorf("записей result=skip = %d, ожидается 1", n)
	}
	// База отметки пересчитана на второй (последний) замер задачи.
	m, ok := p.wholeFileInterruptedLive(106, size)
	if !ok {
		t.Fatal("отметка не жива после skip задачи")
	}
	if m.onDisk != 131072 {
		t.Errorf("база отметки после skip = %d, ожидается 131072 (последний замер)", m.onDisk)
	}
}

// TestFetchWholeFileResumeRebaseGuards — спека «Пересчёт базы» (правка
// итерации 2, design.md D3/I11): прямые вызовы rebaseWholeFileInterrupted —
// (а) отметки нет: false и запись не создана; (б) размер иной: false, база
// прежняя; (в) тот же размер: true, база новая, момент прежний; (г) отметка
// снята между триггером и замером: skip задачи запись не восстанавливает;
// (д) задача V2 (resume == false), завершившаяся skip при живой отметке:
// база прежняя.
func TestFetchWholeFileResumeRebaseGuards(t *testing.T) {
	requireWholeFileHydration(t)
	const size = int64(1 << 20)
	markLen := func(p *Provider) int {
		p.wholeFileMu.Lock()
		defer p.wholeFileMu.Unlock()
		return len(p.wholeFileInterrupted)
	}

	t.Run("отметки нет", func(t *testing.T) {
		p, _, _, _, _ := newFetchTestProvider(t)
		if p.rebaseWholeFileInterrupted(107, size, 131072) {
			t.Error("пересчёт без отметки вернул true")
		}
		if n := markLen(p); n != 0 {
			t.Errorf("записей отметок после пересчёта = %d, ожидается 0 (запись не создана)", n)
		}
	})

	t.Run("иной размер", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := filepath.Join(p.root, "rgsize.bin")
		m0 := resumeArmMark(t, p, store, 107, size, path, 65536)
		// Фейковые часы идут вперёд ДО пересчёта: разрешение реальных часов
		// не различает соседние Now() — ход времени делает проверку момента
		// чувствительной к переносу at (мутация m20).
		fc.advance(time.Second)
		if p.rebaseWholeFileInterrupted(107, size+4096, 131072) {
			t.Error("пересчёт с чужим размером вернул true")
		}
		m, ok := p.wholeFileInterruptedLive(107, size)
		if !ok {
			t.Fatal("отметка снята пересчётом с чужим размером")
		}
		if m.onDisk != 65536 || !m.at.Equal(m0.at) {
			t.Errorf("отметка = %+v, ожидается база 65536 и прежний момент %v", m, m0.at)
		}
	})

	t.Run("тот же размер", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := filepath.Join(p.root, "rgsame.bin")
		m0 := resumeArmMark(t, p, store, 107, size, path, 65536)
		// Ход времени до пересчёта (см. «иной размер»).
		fc.advance(time.Second)
		if !p.rebaseWholeFileInterrupted(107, size, 131072) {
			t.Fatal("пересчёт живой отметки того же размера вернул false")
		}
		m, ok := p.wholeFileInterruptedLive(107, size)
		if !ok {
			t.Fatal("отметка не жива после пересчёта")
		}
		if m.onDisk != 131072 {
			t.Errorf("база после пересчёта = %d, ожидается 131072", m.onDisk)
		}
		if !m.at.Equal(m0.at) {
			t.Errorf("момент после пересчёта = %v, ожидается прежний %v", m.at, m0.at)
		}
	})

	t.Run("отметка снята между триггером и замером", func(t *testing.T) {
		p, backend, store, idx, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		backend.files["/rgclear.bin"] = patternBytes(int(size))
		if err := idx.Put(107, "/rgclear.bin"); err != nil {
			t.Fatalf("idx put: %v", err)
		}
		path := filepath.Join(p.root, "rgclear.bin")
		resumeArmMark(t, p, store, 107, size, path, 65536)
		stdBase := standardOfCallsSnapshot(store)
		// Читатель посадил до ответа — задача завершится skip.
		wholeFileOnDiskSet(store, path, 131072)
		job := resumeRangedJob(107, size, path)
		handleFetchData(context.Background(), p, job)
		if n := len(p.wholeFileCh); n != 1 {
			t.Fatalf("задач в wholeFileCh = %d, ожидается 1", n)
		}
		task := wholeFileDrain(t, p)
		// Отметка снята (событием) между триггером и замером задачи.
		p.clearWholeFileInterrupted(107)
		done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)
		fc.advance(wholeFileSettlePoll)
		waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= stdBase+1 })
		wholeFileWaitDone(t, done)
		if n := len(store.hydrateCalls()); n != 0 {
			t.Errorf("Hydrate вызван %d раз, ожидается 0", n)
		}
		// skip задачи запись отметки не восстановил.
		if n := markLen(p); n != 0 {
			t.Errorf("записей отметок после skip снятой отметки = %d, ожидается 0", n)
		}
	})

	t.Run("задача V2 базу не трогает", func(t *testing.T) {
		p, backend, store, idx, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		backend.files["/rgv2.bin"] = patternBytes(int(size))
		if err := idx.Put(107, "/rgv2.bin"); err != nil {
			t.Fatalf("idx put: %v", err)
		}
		path := filepath.Join(p.root, "rgv2.bin")
		resumeArmMark(t, p, store, 107, size, path, 65536)
		stdBase := standardOfCallsSnapshot(store)
		hook := wholeFileLogCapture(t)

		// Задача V2 (требование «весь файл», resume == false) при живой
		// отметке: посадка между замерами — skip, база отметки прежняя.
		if !p.scheduleWholeFileHydration(wholeFileJob(107, size, path)) {
			t.Fatal("задача V2 не поставлена")
		}
		task := wholeFileDrain(t, p)
		if task.resume {
			t.Fatalf("требование поставлено как продолжение: %+v", task)
		}
		done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)
		// Тик 1: замер 65536 — без посадки (prevOnDisk ещё -1).
		fc.advance(wholeFileSettlePoll)
		waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= stdBase+1 })
		// Посадка между замерами: рост — skip на втором замере.
		wholeFileOnDiskSet(store, path, 131072)
		fc.advance(wholeFileSettlePoll)
		waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= stdBase+2 })
		wholeFileWaitDone(t, done)
		if n := len(store.hydrateCalls()); n != 0 {
			t.Errorf("Hydrate вызван %d раз, ожидается 0", n)
		}
		if n := hook.count("event=trigger"); n != 0 {
			t.Errorf("записей event=trigger = %d, ожидается 0 (задача V2)", n)
		}
		m, ok := p.wholeFileInterruptedLive(107, size)
		if !ok {
			t.Fatal("отметка не жива после skip задачи V2")
		}
		if m.onDisk != 65536 {
			t.Errorf("база отметки после skip задачи V2 = %d, ожидается прежняя 65536", m.onDisk)
		}
	})
}

// TestFetchWholeFileResumeNotTriggered — спеки «Продолжение не строится»,
// «Размер файла изменился», «Срок отметки»: живая отметка, но гвард/форма/срок
// не прошли — задач 0 и записей event=trigger нет (включая активную сессию
// явной гидратации и полную очередь — гварды ветки V2, замечания 4a/4b ревью);
// требование «весь файл» при живой отметке идёт по ветке V2 — одна задача
// без базы.
func TestFetchWholeFileResumeNotTriggered(t *testing.T) {
	const size = int64(1 << 20)
	cases := []struct {
		name   string
		wiring func(t *testing.T, p *Provider, job *cfapi.FetchDataJob, fc *fakeClock)
	}{
		{"флаг explicit", func(t *testing.T, p *Provider, job *cfapi.FetchDataJob, fc *fakeClock) {
			job.Flags = cfapi.CallbackFetchDataFlagExplicitHydration
		}},
		{"ответ отвергнут CfExecute", func(t *testing.T, p *Provider, job *cfapi.FetchDataJob, fc *fakeClock) {
			p.store = &transferFailStore{fakeStore: p.store.(*fakeStore)}
		}},
		{"отменённое задание", func(t *testing.T, p *Provider, job *cfapi.FetchDataJob, fc *fakeClock) {
			job.Cancel.Store(true)
		}},
		{"метка битый", func(t *testing.T, p *Provider, job *cfapi.FetchDataJob, fc *fakeClock) {
			mark := BrokenMark{Ino: job.FileID, Path: job.Path, Reason: "missing", Since: time.Now()}
			if _, err := p.broken.Mark(mark); err != nil {
				t.Fatalf("broken mark: %v", err)
			}
		}},
		{"иной размер файла", func(t *testing.T, p *Provider, job *cfapi.FetchDataJob, fc *fakeClock) {
			job.FileSize = size + 4096
		}},
		{"истёкший срок отметки", func(t *testing.T, p *Provider, job *cfapi.FetchDataJob, fc *fakeClock) {
			fc.advance(wholeFileResumeTTL)
		}},
		{"без отметки", func(t *testing.T, p *Provider, job *cfapi.FetchDataJob, fc *fakeClock) {
			p.clearWholeFileInterrupted(job.FileID)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, backend, store, idx, _ := newFetchTestProvider(t)
			fc := newFakeClock(time.Now())
			p.clock = fc
			backend.files["/notrig.bin"] = patternBytes(int(size))
			if err := idx.Put(106, "/notrig.bin"); err != nil {
				t.Fatalf("idx put: %v", err)
			}
			path := filepath.Join(p.root, "notrig.bin")
			resumeArmMark(t, p, store, 106, size, path, 65536)
			hook := wholeFileLogCapture(t)
			job := resumeRangedJob(106, size, path)
			tc.wiring(t, p, job, fc)

			handleFetchData(context.Background(), p, job)

			if n := len(p.wholeFileCh); n != 0 {
				t.Errorf("задач в wholeFileCh = %d, ожидается 0", n)
			}
			if n := hook.count("event=trigger"); n != 0 {
				t.Errorf("записей event=trigger = %d, ожидается 0", n)
			}
			if n := len(store.hydrateCalls()); n != 0 {
				t.Errorf("Hydrate вызван: %d", n)
			}
		})
	}
	// Иной размер файла снимает отметку (спека «Размер файла изменился»).
	t.Run("иной размер снимает отметку", func(t *testing.T) {
		p, backend, store, idx, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		backend.files["/resize.bin"] = patternBytes(int(size))
		if err := idx.Put(106, "/resize.bin"); err != nil {
			t.Fatalf("idx put: %v", err)
		}
		path := filepath.Join(p.root, "resize.bin")
		resumeArmMark(t, p, store, 106, size, path, 65536)

		job := resumeRangedJob(106, size+4096, path)
		handleFetchData(context.Background(), p, job)
		if _, live := p.wholeFileInterruptedLive(106, size+4096); live {
			t.Error("отметка с чужим размером жива")
		}
		// Снимок карты под wholeFileMu: запись отметки снята гвардом размера.
		p.wholeFileMu.Lock()
		left := len(p.wholeFileInterrupted)
		p.wholeFileMu.Unlock()
		if left != 0 {
			t.Errorf("записей отметок после задания чужого размера = %d, ожидается 0", left)
		}
	})

	// Активная сессия явной гидратации (замечание 4a ревью, образец
	// TestFetchWholeFileNotScheduledOutsideScope): сессия файла исключает
	// продолжение, как и задачу V2. Ответ задания не проверяется — сессия
	// меняет путь ответа (widening), предмет теста — постановка.
	t.Run("активная сессия явной гидратации", func(t *testing.T) {
		p, backend, store, idx, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		backend.files["/sess.bin"] = patternBytes(int(size))
		if err := idx.Put(106, "/sess.bin"); err != nil {
			t.Fatalf("idx put: %v", err)
		}
		path := filepath.Join(p.root, "sess.bin")
		resumeArmMark(t, p, store, 106, size, path, 65536)
		hook := wholeFileLogCapture(t)
		job := resumeRangedJob(106, size, path)
		job.FileKey = 555
		p.hydration.add(job.FileKey, 0, size, hydrationBlock)

		handleFetchData(context.Background(), p, job)

		if n := len(p.wholeFileCh); n != 0 {
			t.Errorf("задач в wholeFileCh = %d, ожидается 0", n)
		}
		if n := hook.count("event=trigger"); n != 0 {
			t.Errorf("записей event=trigger = %d, ожидается 0", n)
		}
		if n := len(store.hydrateCalls()); n != 0 {
			t.Errorf("Hydrate вызван: %d", n)
		}
	})

	// Очередь полна (замечание 4b ревью, образец TestFetchWholeFileQueueFullDrops):
	// продолжение отброшено той же Debug-записью queue-full, inflight файла
	// свободен; ответ задания данными — постановка на ответ не влияет.
	// Гвард включённой гидратации: в сборке nowholefile заполнение очереди
	// через scheduleWholeFileHydration невозможно (запись drop по тегу) —
	// как у теста-образца.
	t.Run("очередь полна", func(t *testing.T) {
		requireWholeFileHydration(t)
		p, backend, store, idx, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		hook := wholeFileLogCapture(t)
		for i := 0; i < wholeFileQueueCap; i++ {
			path := filepath.Join(p.root, fmt.Sprintf("f%d.bin", i))
			if !p.scheduleWholeFileHydration(wholeFileJob(uint64(1000+i), 1<<20, path)) {
				t.Fatalf("постановка %d отклонена на пустом канале", i)
			}
		}
		backend.files["/qfull.bin"] = patternBytes(int(size))
		if err := idx.Put(106, "/qfull.bin"); err != nil {
			t.Fatalf("idx put: %v", err)
		}
		path := filepath.Join(p.root, "qfull.bin")
		resumeArmMark(t, p, store, 106, size, path, 65536)

		handleFetchData(context.Background(), p, resumeRangedJob(106, size, path))

		calls := store.transferCalls()
		if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess || len(calls[0].data) == 0 {
			t.Fatalf("ответ ranged-задания при полной очереди: %+v, ожидается один успешный с данными", calls)
		}
		if n := len(p.wholeFileCh); n != wholeFileQueueCap {
			t.Errorf("длина очереди = %d, ожидается %d (продолжение не поставлено)", n, wholeFileQueueCap)
		}
		if wholeFileInflightHolds(p, 106) {
			t.Error("файл числится в работе — отказ постановки должен был оставить inflight свободным")
		}
		if n := hook.count("result=drop reason=queue-full"); n != 1 {
			t.Errorf("записей result=drop reason=queue-full = %d, ожидается 1", n)
		}
		if n := hook.count("event=trigger"); n != 0 {
			t.Errorf("записей event=trigger = %d, ожидается 0", n)
		}
		if n := len(store.hydrateCalls()); n != 0 {
			t.Errorf("Hydrate вызван: %d", n)
		}
	})

	// Срок истёк — отметка снята (спека «Срок отметки»).
	t.Run("срок снимает отметку", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := filepath.Join(p.root, "ttlmark.bin")
		resumeArmMark(t, p, store, 106, size, path, 65536)
		fc.advance(wholeFileResumeTTL)
		if _, live := p.wholeFileInterruptedLive(106, size); live {
			t.Error("отметка жива по истечении срока")
		}
		p.wholeFileMu.Lock()
		left := len(p.wholeFileInterrupted)
		p.wholeFileMu.Unlock()
		if left != 0 {
			t.Errorf("записей отметок после срока = %d, ожидается 0", left)
		}
	})

	// Требование «весь файл» при живой отметке — ветка V2: одна задача без
	// базы (спека «Продолжение не строится», AND WHEN задание — требование).
	t.Run("требование идёт по ветке V2", func(t *testing.T) {
		requireWholeFileHydration(t)
		p, backend, store, idx, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		backend.files["/v2req.bin"] = patternBytes(int(size))
		if err := idx.Put(106, "/v2req.bin"); err != nil {
			t.Fatalf("idx put: %v", err)
		}
		path := filepath.Join(p.root, "v2req.bin")
		resumeArmMark(t, p, store, 106, size, path, 65536)
		hook := wholeFileLogCapture(t)

		handleFetchData(context.Background(), p, wholeFileJob(106, size, path))
		if n := len(p.wholeFileCh); n != 1 {
			t.Fatalf("задач в wholeFileCh = %d, ожидается 1", n)
		}
		task := wholeFileDrain(t, p)
		if task.resume || task.onDiskBase != 0 {
			t.Errorf("требование поставлено как продолжение: %+v, ожидается задача V2", task)
		}
		if n := hook.count("event=trigger"); n != 0 {
			t.Errorf("записей event=trigger = %d, ожидается 0", n)
		}
	})
}

// TestFetchWholeFileResumeSingleFlight — спека «Дедупликация продолжения»:
// три ranged-ответа, пока задача продолжения в работе, — новых задач нет и
// event=trigger по-прежнему одна; после завершения задачи (skip, база
// пересчитана) следующий ответ ставит новую с пересчитанной базой, и она
// снова skip на первом замере при дальнейшей посадке читателя.
func TestFetchWholeFileResumeSingleFlight(t *testing.T) {
	requireWholeFileHydration(t)
	p, backend, store, idx, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	p.clock = fc
	const size = int64(1 << 20)
	backend.files["/single.bin"] = patternBytes(int(size))
	if err := idx.Put(107, "/single.bin"); err != nil {
		t.Fatalf("idx put: %v", err)
	}
	path := filepath.Join(p.root, "single.bin")
	resumeArmMark(t, p, store, 107, size, path, 65536)
	hook := wholeFileLogCapture(t)

	job := resumeRangedJob(107, size, path)
	handleFetchData(context.Background(), p, job)
	if n := len(p.wholeFileCh); n != 1 {
		t.Fatalf("задач в wholeFileCh = %d, ожидается 1", n)
	}
	task := wholeFileDrain(t, p)
	done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)

	// Три ответа, пока задача в работе: дедуп по FileID — задач в очереди нет.
	for i := 0; i < 3; i++ {
		handleFetchData(context.Background(), p, job)
	}
	if n := len(p.wholeFileCh); n != 0 {
		t.Errorf("задач в wholeFileCh во время работы = %d, ожидается 0 (дедуп)", n)
	}
	if n := hook.count("event=trigger"); n != 1 {
		t.Errorf("записей event=trigger = %d, ожидается 1", n)
	}

	// Завершение задачи: читатель досадил — skip (первый замер отличается),
	// база отметки пересчитана в 131072 (design.md D3, правка итерации 2).
	wholeFileOnDiskSet(store, path, 131072)
	fc.advance(wholeFileSettlePoll)
	waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= 1 })
	wholeFileWaitDone(t, done)
	if n := hook.count("result=skip"); n != 1 {
		t.Fatalf("записей result=skip = %d, ожидается 1", n)
	}

	// После завершения: ranged-ответ ставит новую задачу с ПЕРЕСЧИТАННОЙ
	// базой 131072. Читатель сажает дальше (196608) — новая задача снова
	// skip на первом замере (иначе до Hydrate пятого тика
	// wholeFileWaitDone не дождётся).
	wholeFileOnDiskSet(store, path, 196608)
	handleFetchData(context.Background(), p, job)
	if n := len(p.wholeFileCh); n != 1 {
		t.Fatalf("после skip задач в wholeFileCh = %d, ожидается 1", n)
	}
	task2 := wholeFileDrain(t, p)
	if !task2.resume || task2.onDiskBase != 131072 {
		t.Errorf("повторная задача %+v не продолжение с пересчитанной базой 131072", task2)
	}
	done3 := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task2)
	fc.advance(wholeFileSettlePoll)
	waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= 2 })
	wholeFileWaitDone(t, done3)
	if n := hook.count("result=skip"); n != 2 {
		t.Errorf("записей result=skip = %d, ожидается 2 (вторая задача — skip на первом замере)", n)
	}
	if _, live := p.wholeFileInterruptedLive(107, size); !live {
		t.Fatal("отметка не жива после второй задачи")
	}
	p.wholeFileMu.Lock()
	m := p.wholeFileInterrupted[107]
	p.wholeFileMu.Unlock()
	if m.onDisk != 196608 {
		t.Errorf("база отметки после второй задачи = %d, ожидается 196608", m.onDisk)
	}
}

// TestFetchWholeFileResumeOutcomeRearmed — спека «Исход продолжения»:
// отказ Hydrate кодом отмены ставит отметку заново с новой базой (замер
// после отказа); отказ без кода отмены — Warn result=err, отметка снята,
// новых event=armed нет.
func TestFetchWholeFileResumeOutcomeRearmed(t *testing.T) {
	requireWholeFileHydration(t)
	p, _, store, _, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	p.clock = fc
	const size = int64(1 << 20)
	path := filepath.Join(p.root, "rearm.bin")
	// Хук ДО армирования: обе записи event=armed (исходная и перевставленная)
	// в журнале теста.
	hook := wholeFileLogCapture(t)
	resumeArmMark(t, p, store, 108, size, path, 65536)
	job := wholeFileJob(108, size, path)

	// Первое продолжение: Hydrate сажает 327680 и завершается отменой —
	// отметка перевставлена с базой 327680.
	p.store = &resumeStore{fakeStore: store, onDisk: 327680, err: wholeFileResumeAbortErr()}
	m1, ok := p.wholeFileInterruptedLive(108, size)
	if !ok {
		t.Fatal("отметки нет перед продолжением")
	}
	if !p.scheduleWholeFileResume(job, m1) {
		t.Fatal("задача продолжения не поставлена")
	}
	task := wholeFileDrain(t, p)
	done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)
	wholeFileTickPerMeasure(t, fc, store, standardOfCallsSnapshot(store), wholeFileSettleTicks)
	waitFor(t, func() bool { return len(store.hydrateCalls()) == 1 })
	wholeFileWaitDone(t, done)

	m2, ok := p.wholeFileInterruptedLive(108, size)
	if !ok {
		t.Fatal("отметка не перевставлена отказом продолжения с кодом отмены")
	}
	if m2.onDisk != 327680 || m2.size != size {
		t.Errorf("перевставленная отметка = %+v, ожидается {size %d onDisk 327680}", m2, size)
	}
	if n := hook.count("event=armed"); n != 2 {
		t.Errorf("записей event=armed = %d, ожидается 2 (исходная + перевставленная)", n)
	}

	// Второе продолжение: Hydrate с отказом без кода отмены — Warn result=err,
	// отметка снята, новых event=armed нет.
	p.store = &resumeStore{fakeStore: store, onDisk: 327680, err: errFake("fake: backend недоступен")}
	m3, ok := p.wholeFileInterruptedLive(108, size)
	if !ok {
		t.Fatal("отметки нет перед вторым продолжением")
	}
	if !p.scheduleWholeFileResume(job, m3) {
		t.Fatal("вторая задача продолжения не поставлена")
	}
	task2 := wholeFileDrain(t, p)
	done2 := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task2)
	wholeFileTickPerMeasure(t, fc, store, standardOfCallsSnapshot(store), wholeFileSettleTicks)
	waitFor(t, func() bool { return len(store.hydrateCalls()) == 2 })
	wholeFileWaitDone(t, done2)

	if _, live := p.wholeFileInterruptedLive(108, size); live {
		t.Error("отметка не снята отказом без кода отмены")
	}
	if n := hook.count("event=armed"); n != 2 {
		t.Errorf("записей event=armed = %d, ожидается по-прежнему 2", n)
	}
	// Warn result=err две: первый отказ — код отмены, второй — без него
	// (обе задачи доведены до Hydrate).
	if n := hook.count("result=err"); n != 2 {
		t.Errorf("записей result=err = %d, ожидается 2", n)
	}
	if n := hook.count("err=fake: backend недоступен"); n != 1 {
		t.Errorf("записей отказа без кода отмены = %d, ожидается 1", n)
	}
	if levels := wholeFileLogLevels(hook, "result=err"); len(levels) != 2 || levels[0] != logrus.WarnLevel || levels[1] != logrus.WarnLevel {
		t.Errorf("уровни записей err = %v, ожидается [Warn Warn]", levels)
	}
}

// TestFetchWholeFileV2SuccessClearsInterruptedMark — спека «Исход
// продолжения» и требование «Отметку SHALL снимать успех задачи без
// event=partial» для задач V2: живая отметка + успешная задача V2
// (требование «весь файл», не продолжение) → отметка снята. «Полная посадка»
// — гидратация сажает данные целиком, продолжение не нужно; «частичная
// посадка» — Hydrate сажает меньше размера, но задача V2 минует ветвь замера
// успеха (замер и event=partial — только у задач продолжения, design.md
// D28) и снимает отметку без замера (design.md D4; мутация m11 и сосед
// «успех V2 идёт через замер/partial»).
func TestFetchWholeFileV2SuccessClearsInterruptedMark(t *testing.T) {
	requireWholeFileHydration(t)
	const size = int64(1 << 20)

	t.Run("полная посадка — отметка снята", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := filepath.Join(p.root, "v2ok.bin")
		resumeArmMark(t, p, store, 131, size, path, 65536)
		p.store = &resumeStore{fakeStore: store, onDisk: size}
		hook := wholeFileLogCapture(t)

		if !p.scheduleWholeFileHydration(wholeFileJob(131, size, path)) {
			t.Fatal("задача V2 не поставлена")
		}
		task := wholeFileDrain(t, p)
		if task.resume {
			t.Fatal("требование поставлено как продолжение")
		}
		done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)
		wholeFileTickPerMeasure(t, fc, store, standardOfCallsSnapshot(store), wholeFileSettleTicks)
		waitFor(t, func() bool { return p.store.(*resumeStore).hydrateCount() == 1 })
		wholeFileWaitDone(t, done)

		if n := hook.count("result=ok"); n != 1 {
			t.Fatalf("записей result=ok = %d, ожидается 1", n)
		}
		if _, live := p.wholeFileInterruptedLive(131, size); live {
			t.Error("отметка пережила успех задачи V2 (гидратация всего файла), ожидается снята")
		}
		p.wholeFileMu.Lock()
		left := len(p.wholeFileInterrupted)
		p.wholeFileMu.Unlock()
		if left != 0 {
			t.Errorf("записей отметок после успеха задачи V2 = %d, ожидается 0", left)
		}
	})

	// Частичная посадка на диске (Hydrate сажает 131072 < size): успех
	// задачи V2 снимает отметку БЕЗ замера — ветвь замера успеха и
	// event=partial принадлежат только задачам продолжения; у V2 замера
	// после успеха нет вовсе (мутация «V2 тоже идёт через замер/partial»).
	t.Run("частичная посадка — отметка снята без замера", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := filepath.Join(p.root, "v2ok-partial.bin")
		resumeArmMark(t, p, store, 131, size, path, 65536)
		p.store = &resumeStore{fakeStore: store, onDisk: 131072}
		hook := wholeFileLogCapture(t)

		if !p.scheduleWholeFileHydration(wholeFileJob(131, size, path)) {
			t.Fatal("задача V2 не поставлена")
		}
		task := wholeFileDrain(t, p)
		if task.resume {
			t.Fatal("требование поставлено как продолжение")
		}
		done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)
		base := standardOfCallsSnapshot(store)
		wholeFileTickPerMeasure(t, fc, store, standardOfCallsSnapshot(store), wholeFileSettleTicks)
		waitFor(t, func() bool { return p.store.(*resumeStore).hydrateCount() == 1 })
		wholeFileWaitDone(t, done)

		// Замера ПОСЛЕ успеха у задачи V2 нет (design.md D4): счётчик
		// StandardInfoOf останавливается на тиках наблюдения — успех V2 не
		// измеряет посадку (мутация m11 «успех V2 идёт через замер»).
		if n := standardOfCallsSnapshot(store); n != base+wholeFileSettleTicks {
			t.Errorf("замеров StandardInfoOf после успеха задачи V2 = %d, ожидается ровно %d (base=%d + тики наблюдения, замера после успеха нет)", n, base+wholeFileSettleTicks, base)
		}
		if n := hook.count("result=ok"); n != 1 {
			t.Fatalf("записей result=ok = %d, ожидается 1", n)
		}
		if n := hook.count("event=partial"); n != 0 {
			t.Errorf("записей event=partial = %d, ожидается 0 (замер успеха — только у задач продолжения)", n)
		}
		if _, live := p.wholeFileInterruptedLive(131, size); live {
			t.Error("отметка пережила успех задачи V2 при частичной посадке на диске, ожидается снята без замера")
		}
		p.wholeFileMu.Lock()
		left := len(p.wholeFileInterrupted)
		p.wholeFileMu.Unlock()
		if left != 0 {
			t.Errorf("записей отметок после успеха задачи V2 = %d, ожидается 0", left)
		}
	})
}

// TestFetchWholeFileResumeSuccessMeasureFailedClearsMark — спека «Задача
// продолжения гидрирует диапазоны продолжения» (сценарий «Частичная
// посадка», design.md D28): задача продолжения завершилась успешно, но
// замер OnDiskDataSize после успеха не удался — состояние файла неизвестно,
// отметка снята, event=partial нет (мутация m11).
func TestFetchWholeFileResumeSuccessMeasureFailedClearsMark(t *testing.T) {
	requireWholeFileHydration(t)
	p, _, store, _, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	p.clock = fc
	const size = int64(1 << 20)
	path := filepath.Join(p.root, "resumeok-vanish.bin")
	wholeFileStoreSet(store, path, 0)
	task := resumeTaskWithRanges(t, p, store, 132, size, path, 65536)
	p.store = &vanishAfterHydrateStore{resumeStore: &resumeStore{fakeStore: store, onDisk: size}}
	hook := wholeFileLogCapture(t)

	done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)
	wholeFileTickPerMeasure(t, fc, store, standardOfCallsSnapshot(store), wholeFileSettleTicks)
	waitFor(t, func() bool { return p.store.(*vanishAfterHydrateStore).hydrateCount() == 1 })
	wholeFileWaitDone(t, done)

	if n := hook.count("result=ok"); n != 1 {
		t.Fatalf("записей result=ok = %d, ожидается 1", n)
	}
	// Прямое подтверждение сценария: замеры наблюдения успешны, отказал
	// именно замер ПОСЛЕ успеха гидратации — ровно один отказавший
	// STANDARD-замер.
	if n := p.store.(*vanishAfterHydrateStore).standardFailCount(); n != 1 {
		t.Errorf("отказавших STANDARD-замеров = %d, ожидается 1 (замер после успеха)", n)
	}
	if n := hook.count("event=partial"); n != 0 {
		t.Errorf("записей event=partial = %d, ожидается 0 (замер после успеха не удался)", n)
	}
	if _, live := p.wholeFileInterruptedLive(132, size); live {
		t.Error("отметка пережила успех продолжения с отказавшим замером, ожидается снята")
	}
	p.wholeFileMu.Lock()
	left := len(p.wholeFileInterrupted)
	p.wholeFileMu.Unlock()
	if left != 0 {
		t.Errorf("записей отметок после успеха с отказавшим замером = %d, ожидается 0", left)
	}
}

// TestFetchWholeFileResumeMarkTTL — спека «Срок отметки»: пересчёт базы
// задачей продолжения момент постановки не меняет — срок истекает в момент
// постановки + wholeFileResumeTTL; ровно в срок запись удалена;
// ranged-ответ задачи не ставит.
func TestFetchWholeFileResumeMarkTTL(t *testing.T) {
	requireWholeFileHydration(t)
	p, backend, store, idx, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	p.clock = fc
	const size = int64(1 << 20)
	backend.files["/ttl.bin"] = patternBytes(int(size))
	if err := idx.Put(109, "/ttl.bin"); err != nil {
		t.Fatalf("idx put: %v", err)
	}
	path := filepath.Join(p.root, "ttl.bin")
	// Отметка через прерванную задачу: Hydrate сажает 65536 и завершается
	// кодом отмены — база равна замеру после отказа.
	wholeFileStoreSet(store, path, 0)
	p.store = &resumeStore{fakeStore: store, onDisk: 65536, err: wholeFileResumeAbortErr()}
	if !p.scheduleWholeFileHydration(wholeFileJob(109, size, path)) {
		t.Fatal("задача V2 не поставлена")
	}
	task := wholeFileDrain(t, p)
	done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)
	wholeFileTickPerMeasure(t, fc, store, 0, wholeFileSettleTicks)
	waitFor(t, func() bool { return p.store.(*resumeStore).hydrateCount() == 1 })
	wholeFileWaitDone(t, done)
	m, ok := p.wholeFileInterruptedLive(109, size)
	if !ok {
		t.Fatal("отметка не поставлена прерванной задачей")
	}

	// Продолжение с посадкой читателя: skip на первом замере — база
	// пересчитана, момент постановки прежний (design.md D3, правка
	// итерации 2: пересчёт базы срок не продлевает). Журнал Hydrate уже
	// несёт вызов прерванной задачи — сверка с снимком до продолжения.
	wholeFileOnDiskSet(store, path, 131072)
	stdBase := standardOfCallsSnapshot(store)
	armHydrates := len(store.hydrateCalls())
	handleFetchData(context.Background(), p, resumeRangedJob(109, size, path))
	if n := len(p.wholeFileCh); n != 1 {
		t.Fatalf("задач в wholeFileCh = %d, ожидается 1", n)
	}
	task2 := wholeFileDrain(t, p)
	if !task2.resume || task2.onDiskBase != 65536 {
		t.Fatalf("задача %+v не продолжение с базой 65536", task2)
	}
	done2 := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task2)
	fc.advance(wholeFileSettlePoll)
	waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= stdBase+1 })
	wholeFileWaitDone(t, done2)
	if n := len(store.hydrateCalls()); n != armHydrates {
		t.Fatalf("Hydrate вызван %d раз после продолжения, ожидается %d (посадка читателя)", n, armHydrates)
	}
	m2, ok := p.wholeFileInterruptedLive(109, size)
	if !ok {
		t.Fatal("отметка не жива после skip задачи продолжения")
	}
	if m2.onDisk != 131072 {
		t.Errorf("база отметки после skip = %d, ожидается 131072", m2.onDisk)
	}
	if !m2.at.Equal(m.at) {
		t.Errorf("момент отметки после пересчёта базы = %v, ожидается прежний %v", m2.at, m.at)
	}

	// За наносекунду до срока — жива. Наблюдение задачи продолжения
	// израсходовало один тик wholeFileSettlePoll; момент отметки не
	// пересчитывался, поэтому срок истекает в t0 + wholeFileResumeTTL.
	fc.advance(wholeFileResumeTTL - wholeFileSettlePoll - time.Nanosecond)
	if m3, live := p.wholeFileInterruptedLive(109, size); !live || !m3.at.Equal(m.at) {
		t.Errorf("отметка за 1нс до срока: live=%v m=%+v, ожидается жива с прежним моментом", live, m3)
	}
	// Ровно в срок («10 минут и более») — запись удалена.
	fc.advance(time.Nanosecond)
	if _, live := p.wholeFileInterruptedLive(109, size); live {
		t.Error("отметка жива ровно в момент истечения срока")
	}
	p.wholeFileMu.Lock()
	left := len(p.wholeFileInterrupted)
	p.wholeFileMu.Unlock()
	if left != 0 {
		t.Errorf("записей отметок после срока = %d, ожидается 0", left)
	}
	// Ranged-ответ по истечении срока — задач 0.
	hook := wholeFileLogCapture(t)
	handleFetchData(context.Background(), p, resumeRangedJob(109, size, path))
	if n := len(p.wholeFileCh); n != 0 {
		t.Errorf("задач в wholeFileCh = %d, ожидается 0 (срок истёк)", n)
	}
	if n := hook.count("event=trigger"); n != 0 {
		t.Errorf("записей event=trigger = %d, ожидается 0", n)
	}
}

// TestFetchWholeFileResumeForgetOnEvent — спека «Удаление и замена файла»
// (правка итерации 2, замечание 4e ревью): событие применяется ПРИМЕНИТЕЛЕМ
// (applyWatchEvent — те же точки clearWholeFileInterrupted, что в проде):
// FILE_WRITTEN своего inode (размер события отличен от локального — мимо
// noop-проверки) снимает отметку, FILE_DELETED своего inode — applied и
// снимает, FILE_DELETED чужого inode — skipped и отметка цела; отметка
// другого FileID не затронута. StandardInfoOf фикстуры отдаёт плейсхолдер
// (seedPlaceholder кладёт стандарт-запись) — отметка ставится
// armWholeFileInterrupted.
func TestFetchWholeFileResumeForgetOnEvent(t *testing.T) {
	p, e, _, fstore, _, _ := newApplyEvents(t, nil)
	const size = int64(1 << 20)
	const ino = uint64(880)
	const otherID = uint64(881)
	local := seedPlaceholder(t, p, fstore, "/ev.bin", ino, 3, baseTime(), true, false)
	p.armWholeFileInterrupted(wholeFileTask{fileID: ino, path: local, size: size})
	p.armWholeFileInterrupted(wholeFileTask{fileID: otherID, path: local, size: size})
	if _, live := p.wholeFileInterruptedLive(ino, size); !live {
		t.Fatal("отметка файла не поставлена")
	}
	if _, live := p.wholeFileInterruptedLive(otherID, size); !live {
		t.Fatal("отметка другого FileID не поставлена")
	}

	// FILE_WRITTEN своего inode: точка замены содержания записи (рядом с
	// resetByIno) снимает отметку; чужая отметка цела.
	evWritten := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN, "/ev.bin", ino, 9, baseTime().Add(time.Hour).UnixNano())
	_ = applyOne(e, evWritten)
	if _, live := p.wholeFileInterruptedLive(ino, size); live {
		t.Error("FILE_WRITTEN своего inode не снял отметку")
	}
	if _, live := p.wholeFileInterruptedLive(otherID, size); !live {
		t.Error("отметка другого FileID затронута FILE_WRITTEN чужой записи")
	}

	// FILE_DELETED своего inode: verdict applied, точка удаления снимает
	// отметку. Пересев фикстуры: собственные мутации предыдущих событий
	// меняют запись/файл.
	seedPlaceholder(t, p, fstore, "/ev.bin", ino, 3, baseTime(), true, false)
	p.armWholeFileInterrupted(wholeFileTask{fileID: ino, path: local, size: size})
	evDel := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, "/ev.bin", ino, 0, 0)
	if v := applyOne(e, evDel); v != verdictApplied {
		t.Fatalf("verdict FILE_DELETED своего inode = %v, ожидается applied", v)
	}
	if _, live := p.wholeFileInterruptedLive(ino, size); live {
		t.Error("FILE_DELETED своего inode не снял отметку")
	}
	if _, live := p.wholeFileInterruptedLive(otherID, size); !live {
		t.Error("отметка другого FileID затронута удалением файла")
	}

	// FILE_DELETED чужого inode: identity-гвард применителя — skipped ДО
	// точки сброса, отметка цела. Пересев: own-DELETED снял запись индекса
	// и локальный файл (образец TestFetchAggEventsResetByIno).
	seedPlaceholder(t, p, fstore, "/ev.bin", ino, 3, baseTime(), true, false)
	p.armWholeFileInterrupted(wholeFileTask{fileID: ino, path: local, size: size})
	evDelForeign := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, "/ev.bin", 555, 0, 0)
	if v := applyOne(e, evDelForeign); v != verdictSkipped {
		t.Fatalf("verdict FILE_DELETED чужого inode = %v, ожидается skipped", v)
	}
	if _, live := p.wholeFileInterruptedLive(ino, size); !live {
		t.Error("чужой inode FILE_DELETED снял отметку файла")
	}
	if _, live := p.wholeFileInterruptedLive(otherID, size); !live {
		t.Error("отметка другого FileID затронута чужим удалением")
	}
}

// TestFetchWholeFileStopClearsResumeMarks — спека «Остановка serve»: Stop
// очищает отметки (по образцу TestFetchWholeFileStopDrainsQueue).
func TestFetchWholeFileStopClearsResumeMarks(t *testing.T) {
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

	const size = int64(1 << 20)
	path := filepath.Join(p.root, "stopmarks.bin")
	resumeArmMark(t, p, store, 101, size, path, 65536)

	if err := p.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	p.wholeFileMu.Lock()
	marks := p.wholeFileInterrupted
	p.wholeFileMu.Unlock()
	if marks != nil {
		t.Errorf("после Stop отметки = %v, ожидается nil", marks)
	}
}

// TestFetchWholeFileResumeNoAVScanEvent — спека «Нет события AV-stall по
// продолжению»: монолит поставил seen/land, задача V2 прервана отменой
// (наблюдение снято — действующее), продолжение с отказом без кода отмены —
// Warn result=err, FETCH_AV_STALL нет, счётчик событий не вырос.
func TestFetchWholeFileResumeNoAVScanEvent(t *testing.T) {
	requireWholeFileHydration(t)
	p, backend, store, idx, _ := newFetchTestProvider(t)
	t.Cleanup(p.avScan.stopLanding)
	fc := newFakeClock(time.Now())
	p.clock = fc
	const size = int64(256 << 10) // монолит: не меньше AVScanMonolithFloor
	data := patternBytes(int(size))
	backend.files["/avfile.bin"] = data
	if err := idx.Put(103, "/avfile.bin"); err != nil {
		t.Fatalf("idx put: %v", err)
	}
	path := filepath.Join(p.root, "avfile.bin")
	wholeFileStoreSet(store, path, 65536)
	store.mu.Lock()
	store.stats = map[string]fakeStat{path: {size: size}}
	store.mu.Unlock()
	hook := wholeFileLogCapture(t)

	// Монолит через handleFetchData: снимок в seen, наблюдение в land.
	handleFetchData(context.Background(), p, wholeFileJob(103, size, path))
	if n := len(p.wholeFileCh); n != 1 {
		t.Fatalf("задач в wholeFileCh = %d, ожидается 1", n)
	}
	if seen, inLand := landHold(p, 103); !seen || !inLand {
		t.Fatalf("монолит не запомнен: seen=%t land=%t", seen, inLand)
	}
	// Цикл наблюдения посадки детектора остановлен: он делит с наблюдением
	// задачи срабатывания фейковых часов (канал один) и свои STANDARD-замеры
	// с тем же счётчиком — синхронизация тиков задачи потеряла бы смысл.
	// stopLanding идемпотентен; seen/land для проверок отмены ниже сидят в
	// реестре до удаления ветвью отмены.
	p.avScan.stopLanding()

	// Задача V2 прервана кодом отмены: seen/land сняты (действующее правило),
	// отметка поставлена с базой — замером после отказа (65536).
	p.store = &resumeStore{fakeStore: store, onDisk: 65536, err: wholeFileResumeAbortErr()}
	task := wholeFileDrain(t, p)
	done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)
	resumeTickUntilHydrate(t, fc, store, 1)
	wholeFileWaitDone(t, done)
	if seen, inLand := landHold(p, 103); seen || inLand {
		t.Fatalf("наблюдение файла не снято отменой: seen=%t land=%t", seen, inLand)
	}
	m, ok := p.wholeFileInterruptedLive(103, size)
	if !ok {
		t.Fatal("отметки нет после прерванной задачи V2")
	}

	// Продолжение по ranged-ответу: задача с базой отметки; Hydrate с отказом
	// без кода отмены — Warn result=err, события нет (наблюдение снято
	// прерыванием, отказ — не код отмены).
	p.store = &resumeStore{fakeStore: store, onDisk: 65536, err: errFake("fake: backend недоступен")}
	job := resumeRangedJob(103, size, path)
	handleFetchData(context.Background(), p, job)
	if n := len(p.wholeFileCh); n != 1 {
		t.Fatalf("задач продолжения в wholeFileCh = %d, ожидается 1", n)
	}
	task2 := wholeFileDrain(t, p)
	if !task2.resume || task2.onDiskBase != m.onDisk {
		t.Fatalf("задача %+v не продолжение с базой %d", task2, m.onDisk)
	}
	done2 := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task2)
	resumeTickUntilHydrate(t, fc, store, 2)
	wholeFileWaitDone(t, done2)

	if n := hook.count("FETCH_AV_STALL"); n != 0 {
		t.Errorf("записей FETCH_AV_STALL = %d, ожидается 0", n)
	}
	if w := p.avScanSnapshotForTest(); w.Events != 0 {
		t.Errorf("событий детектора = %d, ожидается 0", w.Events)
	}
	// Warn result=err две (прерванная задача V2 с кодом отмены и продолжение
	// с errFake), события детектора нет ни по одной.
	if n := hook.count("result=err"); n != 2 {
		t.Errorf("записей result=err = %d, ожидается 2", n)
	}
}

// TestFetchWholeFileResumeKeepsLaneBackoff — спека «Пауза файла не
// обходится» (правка итерации 2, замечание 3 ревью — реальная
// последовательность): планировщик полос опубликован ДО ranged-ответа;
// пауза, стоявшая у файла к триггеру, снята терминалом completed самого
// ranged-задания (действующее «успех снимает паузу»), постановка
// продолжения запись паузы не читает и не пишет; пауза, возникшая ПОСЛЕ
// триггера, удерживает явную джобу файла в полосе до конца паузы.
func TestFetchWholeFileResumeKeepsLaneBackoff(t *testing.T) {
	requireWholeFileHydration(t)
	p, backend, store, idx, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	p.clock = fc
	const size = int64(1 << 20)
	backend.files["/lane.bin"] = patternBytes(int(size))
	if err := idx.Put(102, "/lane.bin"); err != nil {
		t.Fatalf("idx put: %v", err)
	}
	path := filepath.Join(p.root, "lane.bin")
	resumeArmMark(t, p, store, 102, size, path, 65536)
	hook := wholeFileLogCapture(t)

	// Планировщик полос с фейковыми часами, опубликован ДО ranged-ответа.
	p.WithFetchLanes(true, "")
	lanes, laneClock := newTestLanes(t, 2, nil)
	p.fetchLanesPtr.Store(lanes)

	// Пауза файла ДО триггера: два abandon — attempts=2.
	lanes.noteOutcome(102, fetchOutcomeAbandoned)
	lanes.noteOutcome(102, fetchOutcomeAbandoned)
	lanes.mu.Lock()
	b0, held := lanes.backoff[102]
	lanes.mu.Unlock()
	if !held || b0.attempts != 2 {
		t.Fatalf("запись backoff после двух abandon: held=%t b=%+v, ожидается attempts=2", held, b0)
	}

	// Ranged-ответ с отметкой: терминал completed ranged-джобы снимает паузу
	// (действующий путь noteFetchOutcome → OK), задача продолжения ставится.
	job := resumeRangedJob(102, size, path)
	handleFetchData(context.Background(), p, job)
	if n := len(p.wholeFileCh); n != 1 {
		t.Fatalf("задач в wholeFileCh = %d, ожидается 1 (продолжение не распознано)", n)
	}
	if n := hook.count("event=trigger"); n != 1 {
		t.Errorf("записей event=trigger = %d, ожидается 1", n)
	}
	wholeFileDrain(t, p)

	// Запись backoff снята терминалом completed ranged-джобы; постановка
	// продолжения её не восстанавливает и не пишет.
	lanes.mu.Lock()
	_, heldAfter := lanes.backoff[102]
	lanes.mu.Unlock()
	if heldAfter {
		t.Error("запись backoff жива после успешного ranged-ответа, ожидается снята терминалом completed")
	}

	// Пауза, возникшая ПОСЛЕ триггера: два abandon — новая серия attempts=2.
	lanes.noteOutcome(102, fetchOutcomeAbandoned)
	lanes.noteOutcome(102, fetchOutcomeAbandoned)
	lanes.mu.Lock()
	b1, held := lanes.backoff[102]
	lanes.mu.Unlock()
	if !held || b1.attempts != 2 {
		t.Fatalf("запись backoff после двух abandon: held=%t b=%+v, ожидается attempts=2", held, b1)
	}

	// Явная джоба файла удерживается в полосе до until, берётся после —
	// постановка продолжения паузу не снимает (защита 17.12).
	explicit := fetchJob(102, 131072, 65536)
	lanes.admit(explicit, 65536, true, false, true)
	waiter := acquireAsync(lanes, false)
	laneClock.set(lanes, b1.until.Add(-time.Second))
	lanes.tick(laneClock.now)
	assertBlockedAcquire(t, waiter, 100*time.Millisecond)
	laneClock.set(lanes, b1.until.Add(time.Second))
	lanes.tick(laneClock.now)
	select {
	case r := <-waiter:
		if !r.ok || r.lj.job.FileID != 102 {
			t.Fatalf("после паузы получено %+v, ожидается джоба fileID=102", r)
		}
		lanes.done(r.lj)
	case <-time.After(3 * time.Second):
		t.Fatal("явная джоба не взята после истечения паузы")
	}
}

// --- Итерация 3 (change fix-cfapi-whole-file-resume, design.md I3.5) ---
// V1 — удержание отмены явной гидратации требования (D20-D23); V2 —
// диапазоны продолжения и гидратация только их (D25-D29).

// TestWholeFileCancelHold — таблица чистого предиката удержания отмены
// (спека «Предел возраста», «Отмена не удерживается»): явная и молодая —
// true, включая возраст 0; неявная, возраст = предел, больше предела и
// отрицательный — false. Заодно литерал предела: таймаут фильтра минус 10 с.
func TestWholeFileCancelHold(t *testing.T) {
	if wholeFileCancelHoldMax != fetchFilterIOTimeout-10*time.Second {
		t.Errorf("wholeFileCancelHoldMax = %s, ожидается %s", wholeFileCancelHoldMax, fetchFilterIOTimeout-10*time.Second)
	}
	cases := []struct {
		name     string
		explicit bool
		age      time.Duration
		want     bool
	}{
		{"явная молодая", true, 3 * time.Second, true},
		{"явная в момент постановки", true, 0, true},
		{"неявная", false, 3 * time.Second, false},
		{"возраст равен пределу", true, wholeFileCancelHoldMax, false},
		{"возраст больше предела", true, wholeFileCancelHoldMax + time.Millisecond, false},
		{"отрицательный возраст", true, -time.Second, false},
	}
	for _, tc := range cases {
		if got := wholeFileCancelHold(tc.explicit, tc.age); got != tc.want {
			t.Errorf("%s: wholeFileCancelHold(%v, %s) = %v, ожидается %v", tc.name, tc.explicit, tc.age, got, tc.want)
		}
	}
}

// TestWholeFileResumeHoldText — дословный формат записи удержания отмены
// (спека «Диагностика FETCH_WHOLE_RESUME», event=cancel-held).
func TestWholeFileResumeHoldText(t *testing.T) {
	got := fetchWholeResumeHoldText(101, 1048576, 53129216, 36347904, 8388608)
	want := "FETCH_WHOLE_RESUME fileID=101 size=1048576 event=cancel-held off=53129216 len=36347904 delivered=8388608"
	if got != want {
		t.Errorf("запись удержания:\n got %q\nwant %q", got, want)
	}
	for _, forbidden := range []string{"FETCH_AV_STALL", "[progress]", "fetch-watchdog", "fetch-first-byte"} {
		if strings.Contains(got, forbidden) {
			t.Errorf("запись удержания содержит %q", forbidden)
		}
	}
}

// TestWholeFileResumeRanges — чистая addResumeRange (спека «Слияние и
// ёмкость»): слияние пересекающихся и смежных, порядок по началу, ёмкость
// wholeFileResumeRangesMax (17-й далёкий не записан), пустой список;
// слияние в полный список возможно (ёмкость ограничивает только новые).
func TestWholeFileResumeRanges(t *testing.T) {
	if wholeFileResumeRangesMax != 16 {
		t.Errorf("wholeFileResumeRangesMax = %d, ожидается 16", wholeFileResumeRangesMax)
	}
	// Пустой список.
	if got := addResumeRange(nil, 100, 200); len(got) != 1 || got[0] != [2]int64{100, 200} {
		t.Errorf("addResumeRange(nil) = %v, ожидается [[100,200)]", got)
	}
	// Пересекающиеся слиты в один.
	got := addResumeRange([][2]int64{{0, 10}, {20, 30}}, 25, 40)
	if len(got) != 2 || got[0] != [2]int64{0, 10} || got[1] != [2]int64{20, 40} {
		t.Errorf("пересечение: got %v, ожидается [[0,10) [20,40)]", got)
	}
	// Смежные слиты в один.
	got = addResumeRange([][2]int64{{0, 10}}, 10, 20)
	if len(got) != 1 || got[0] != [2]int64{0, 20} {
		t.Errorf("смежные: got %v, ожидается [[0,20)]", got)
	}
	// Смежные с другой стороны.
	got = addResumeRange([][2]int64{{10, 20}}, 0, 10)
	if len(got) != 1 || got[0] != [2]int64{0, 20} {
		t.Errorf("смежные слева: got %v, ожидается [[0,20)]", got)
	}
	// Порядок по началу.
	got = addResumeRange([][2]int64{{100, 200}}, 0, 50)
	if len(got) != 2 || got[0] != [2]int64{0, 50} || got[1] != [2]int64{100, 200} {
		t.Errorf("порядок: got %v, ожидается [[0,50) [100,200)]", got)
	}
	// Ёмкость: 16 далёких диапазонов, 17-й далёкий не записан.
	var full [][2]int64
	for i := 0; i < wholeFileResumeRangesMax; i++ {
		full = addResumeRange(full, int64(i*100), int64(i*100+10))
	}
	if len(full) != wholeFileResumeRangesMax {
		t.Fatalf("после %d записей len = %d, ожидается %d", wholeFileResumeRangesMax, len(full), wholeFileResumeRangesMax)
	}
	got = addResumeRange(full, 100000, 100010)
	if len(got) != wholeFileResumeRangesMax || !slicesEqualRanges(got, full) {
		t.Errorf("17-й далёкий: len = %d, ожидается без изменений (%d): %v → %v", len(got), wholeFileResumeRangesMax, full, got)
	}
	// Слияние в полный список возможно: касание [5,15) и [96,200) сливает
	// соседей, число записей не растёт сверх ёмкости.
	got = addResumeRange(full, 5, 15)
	if len(got) != wholeFileResumeRangesMax || got[0] != [2]int64{0, 15} {
		t.Errorf("слияние в полный список: got %v, ожидается %d записей с первой [0,15)", got, wholeFileResumeRangesMax)
	}
	// Вырожденный диапазон (end <= off) покрытия не несёт — список не меняется.
	got = addResumeRange([][2]int64{{0, 10}}, 20, 20)
	if len(got) != 1 || got[0] != [2]int64{0, 10} {
		t.Errorf("вырожденный [20,20): got %v, ожидается без изменений [[0,10)]", got)
	}
	if got := addResumeRange(nil, 5, 5); len(got) != 0 {
		t.Errorf("вырожденный [5,5) в пустом списке: got %v, ожидается пусто", got)
	}
}

// slicesEqualRanges — поэлементное сравнение списков диапазонов.
func slicesEqualRanges(a, b [][2]int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// cancelHoldJob — джоба задачи «весь файл» (24 МиБ — порции 8+8+8 МиБ) с
// файлом в backend и индексе, моментом постановки и флагом explicit по
// заданию; флаг отмены выставляется после первого чтения backend. path —
// ЛОКАЛЬНЫЙ путь плейсхолдера, rel — путь в backend.
func cancelHoldJob(t *testing.T, p *Provider, backend *fakeFetchBackend, idx *Index, fileID uint64, size int64, path, rel string, queuedAt time.Time, explicit bool) *cfapi.FetchDataJob {
	t.Helper()
	backend.files[rel] = patternBytes(int(size))
	if err := idx.Put(fileID, rel); err != nil {
		t.Fatalf("idx put: %v", err)
	}
	job := fetchJob(fileID, 0, size)
	job.FileSize = size
	job.Path = path
	if explicit {
		job.Flags = cfapi.CallbackFetchDataFlagExplicitHydration
	}
	job.QueuedAt = queuedAt
	backend.mu.Lock()
	backend.fileHook = func(f *fakeFetchFile) {
		f.onRead = func(call int, off int64) {
			if call == 1 {
				// Отмена приходит во время первой порции: проверка между
				// порциями увидит флаг на границе после порции 1.
				job.Cancel.Store(true)
			}
		}
	}
	backend.mu.Unlock()
	return job
}

// TestFetchWholeFileCancelHeldForWholeFileTask — спека «Отмена удержана»:
// у файла задача «весь файл» в работе, явной джобе возраста 3 с выставлен
// флаг отмены после первой порции — джоба доставлена до конца (три порции
// 8 МиБ, ответа отмены нет), терминал как у неотменённой джобы; одна
// Debug-запись event=cancel-held с delivered=8388608, записи FETCH_CANCEL нет.
// Удержание не маскирует отказ чтения backend: джоба, удержанная на границе
// и упёршаяся в ошибку чтения, отвечает отказом с терминалом failed БЕЗ
// признака filter-cancel (design.md D21 — diag.cancel не взводится).
func TestFetchWholeFileCancelHeldForWholeFileTask(t *testing.T) {
	requireWholeFileHydration(t)
	const size = int64(24 << 20) // три порции hydrationPortion

	t.Run("удержана до конца", func(t *testing.T) {
		p, backend, store, idx, _ := newFetchTestProvider(t)
		path := filepath.Join(p.root, "held.bin")
		// Задача «весь файл» в работе: постановка регистрирует файл в inflight.
		if !p.scheduleWholeFileHydration(wholeFileJob(110, size, path)) {
			t.Fatal("задача «весь файл» не поставлена")
		}
		hook := wholeFileLogCapture(t)
		job := cancelHoldJob(t, p, backend, idx, 110, size, path, "/held.bin", time.Now().Add(-3*time.Second), true)

		handleFetchData(context.Background(), p, job)

		// Доставлена до конца: три успешные порции, ответа отмены нет.
		calls := store.transferCalls()
		if len(calls) != 3 {
			t.Fatalf("ответов TRANSFER_DATA = %d, ожидается 3 (порции 8+8+8 МиБ, удержание довело джобу)", len(calls))
		}
		for i, c := range calls {
			if c.status != cfapi.StatusSuccess {
				t.Errorf("порция %d: status = %#x, ожидается SUCCESS (ответа отмены нет)", i, uint32(c.status))
			}
			if c.offset != int64(i)*hydrationPortion || c.length != hydrationPortion {
				t.Errorf("порция %d: [%d,+%d), ожидается [%d,+%d)", i, c.offset, c.length, int64(i)*hydrationPortion, hydrationPortion)
			}
		}
		// Одна Debug-запись удержания с дословными полями.
		held := wholeFileLogRecords(hook, "event=cancel-held")
		if len(held) != 1 {
			t.Fatalf("записей event=cancel-held = %d (%v), ожидается 1", len(held), held)
		}
		want := "FETCH_WHOLE_RESUME fileID=110 size=25165824 event=cancel-held off=0 len=25165824 delivered=8388608"
		if held[0] != want {
			t.Errorf("запись удержания:\n got %q\nwant %q", held[0], want)
		}
		if levels := wholeFileLogLevels(hook, "event=cancel-held"); len(levels) != 1 || levels[0] != logrus.DebugLevel {
			t.Errorf("уровень записи удержания = %v, ожидается [Debug]", levels)
		}
		// Записи FETCH_CANCEL нет (ветка отмены не взята).
		if n := hook.count("FETCH_CANCEL"); n != 0 {
			t.Errorf("записей FETCH_CANCEL = %d, ожидается 0", n)
		}
		// Отменной диагностики нет вовсе (design.md D21): ни строки «canceled
		// after», ни признака filter-cancel в терминальной записи — удержанная
		// джоба неотличима от неотменённой.
		if n := hook.count("canceled after"); n != 0 {
			t.Errorf("записей canceled after = %d, ожидается 0", n)
		}
		if n := hook.count("cause=filter-cancel"); n != 0 {
			t.Errorf("записей cause=filter-cancel = %d, ожидается 0", n)
		}
		// Терминал как у неотменённой джобы: FETCH_JOB phase=completed.
		if n := hook.count("phase=completed"); n < 1 {
			t.Errorf("записей FETCH_JOB phase=completed = %d, ожидается не меньше 1", n)
		}
		if n := hook.count("phase=canceled"); n != 0 {
			t.Errorf("записей phase=canceled = %d, ожидается 0", n)
		}
	})

	// Ошибка чтения backend после удержания (design.md D20/D21): удержанная
	// джоба не обязана доставлять любой ценой — отказ чтения отвечает
	// действующим правилом, терминал failed, diag.cancel не взведён (признак
	// filter-cancel на failed-записи отличил бы отказ чтения от отмены).
	t.Run("удержана, затем ошибка чтения", func(t *testing.T) {
		p, backend, store, idx, _ := newFetchTestProvider(t)
		path := filepath.Join(p.root, "held-err.bin")
		if !p.scheduleWholeFileHydration(wholeFileJob(110, size, path)) {
			t.Fatal("задача «весь файл» не поставлена")
		}
		hook := wholeFileLogCapture(t)
		job := fetchJob(110, 0, size)
		job.FileSize = size
		job.Path = path
		job.Flags = cfapi.CallbackFetchDataFlagExplicitHydration
		job.QueuedAt = time.Now().Add(-3 * time.Second)
		backend.files["/held-err.bin"] = patternBytes(int(size))
		if err := idx.Put(110, "/held-err.bin"); err != nil {
			t.Fatalf("idx put: %v", err)
		}
		backend.mu.Lock()
		backend.fileHook = func(f *fakeFetchFile) {
			f.onRead = func(call int, off int64) {
				if call == 1 {
					// Отмена во время первой порции: граница после порции 1
					// удерживает (возраст моложе предела).
					job.Cancel.Store(true)
				}
				if call == 2 {
					// Порция 2 упирается в отказ backend — действующий путь
					// ошибки чтения (design.md D20, поток B).
					f.readErr = errFake("fake: read error")
				}
			}
		}
		backend.mu.Unlock()

		handleFetchData(context.Background(), p, job)

		// Порция 1 доставлена, остаток покрыт ответом отказа (не отмены).
		calls := store.transferCalls()
		if len(calls) != 2 {
			t.Fatalf("ответов TRANSFER_DATA = %d, ожидается 2 (порция 1 + ответ отказа на остаток)", len(calls))
		}
		if calls[0].status != cfapi.StatusSuccess || calls[0].offset != 0 || calls[0].length != hydrationPortion {
			t.Errorf("порция 1: status=%#x [%d,+%d)", uint32(calls[0].status), calls[0].offset, calls[0].length)
		}
		if calls[1].status == cfapi.StatusSuccess || calls[1].status == cfapi.StatusCloudFileRequestCanceled {
			t.Errorf("ответ отказа: status=%#x, ожидается отказ чтения (не SUCCESS и не CANCELED)", uint32(calls[1].status))
		}
		if calls[1].offset != hydrationPortion || calls[1].length != size-hydrationPortion {
			t.Errorf("ответ отказа: [%d,+%d), ожидается остаток [%d,+%d)", calls[1].offset, calls[1].length, hydrationPortion, size-hydrationPortion)
		}
		// Удержание на первой границе зафиксировано.
		if n := hook.count("event=cancel-held"); n != 1 {
			t.Errorf("записей event=cancel-held = %d, ожидается 1", n)
		}
		// Отказ чтения дошёл до джобы, ветка отмены не взята.
		if n := hook.count("read error after"); n < 1 {
			t.Errorf("записей read error after = %d, ожидается не меньше 1", n)
		}
		if n := hook.count("canceled after"); n != 0 {
			t.Errorf("записей canceled after = %d, ожидается 0 (ветка отмены не взята)", n)
		}
		if n := hook.count("FETCH_CANCEL"); n != 0 {
			t.Errorf("записей FETCH_CANCEL = %d, ожидается 0", n)
		}
		// Терминал failed без признака отмены: diag.cancel не взведён
		// (иначе cause=filter-cancel появился бы на failed-записи).
		if n := hook.count("phase=failed"); n < 1 {
			t.Errorf("записей phase=failed = %d, ожидается не меньше 1", n)
		}
		if n := hook.count("cause=filter-cancel"); n != 0 {
			t.Errorf("записей cause=filter-cancel = %d, ожидается 0 (diag.cancel не взведён, design.md D21)", n)
		}
	})
}

// TestFetchWholeFileCancelHeldDeadline — спека «Предел возраста»: возраст
// джобы достиг предела удержания — отмена отвечается
// StatusCloudFileRequestCanceled на остаток по действующему правилу, записи
// event=cancel-held нет; джоба, удержанная на одной границе порций, отвечает
// отменой на следующей границе после истечения предела (design.md D20).
func TestFetchWholeFileCancelHeldDeadline(t *testing.T) {
	requireWholeFileHydration(t)
	const size = int64(24 << 20)

	t.Run("возраст за пределом — отмена немедленно", func(t *testing.T) {
		p, backend, store, idx, _ := newFetchTestProvider(t)
		path := filepath.Join(p.root, "held-late.bin")
		if !p.scheduleWholeFileHydration(wholeFileJob(111, size, path)) {
			t.Fatal("задача «весь файл» не поставлена")
		}
		hook := wholeFileLogCapture(t)
		job := cancelHoldJob(t, p, backend, idx, 111, size, path, "/held-late.bin", time.Now().Add(-wholeFileCancelHoldMax-time.Second), true)

		handleFetchData(context.Background(), p, job)

		// Порция 1 доставлена, остаток покрыт ответом отмены (действующее правило).
		calls := store.transferCalls()
		if len(calls) != 2 {
			t.Fatalf("ответов TRANSFER_DATA = %d, ожидается 2 (порция 1 + ответ отмены на остаток)", len(calls))
		}
		if calls[0].status != cfapi.StatusSuccess || calls[0].offset != 0 || calls[0].length != hydrationPortion {
			t.Errorf("порция 1: status=%#x [%d,+%d)", uint32(calls[0].status), calls[0].offset, calls[0].length)
		}
		if calls[1].status != cfapi.StatusCloudFileRequestCanceled {
			t.Errorf("status = %#x, ожидается CLOUD_FILE_REQUEST_CANCELED", uint32(calls[1].status))
		}
		if calls[1].offset != hydrationPortion || calls[1].length != size-hydrationPortion || len(calls[1].data) != 0 {
			t.Errorf("ответ отмены: [%d,+%d) data=%d, ожидается остаток [%d,+%d) без данных",
				calls[1].offset, calls[1].length, len(calls[1].data), hydrationPortion, size-hydrationPortion)
		}
		if n := hook.count("event=cancel-held"); n != 0 {
			t.Errorf("записей event=cancel-held = %d, ожидается 0 (возраст за пределом)", n)
		}
	})

	// Переход удержания в отмену (design.md D20): джоба моложе предела на
	// 500 мс — на границе после порции 1 отмена удерживается; чтение порции
	// 2 длится 700 мс — к следующей границе возраст переходит предел, и
	// отмена отвечается на остаток. Читатели диагностических записей видят
	// обе фазы: cancel-held ×1 и терминал canceled. Запасы широкие, чтобы
	// паузы загруженного хоста не переходили стенку до удержания.
	t.Run("удержана на границе — отменена на следующей", func(t *testing.T) {
		p, backend, store, idx, _ := newFetchTestProvider(t)
		path := filepath.Join(p.root, "held-transition.bin")
		if !p.scheduleWholeFileHydration(wholeFileJob(121, size, path)) {
			t.Fatal("задача «весь файл» не поставлена")
		}
		hook := wholeFileLogCapture(t)
		backend.files["/held-transition.bin"] = patternBytes(int(size))
		if err := idx.Put(121, "/held-transition.bin"); err != nil {
			t.Fatalf("idx put: %v", err)
		}
		job := fetchJob(121, 0, size)
		job.FileSize = size
		job.Path = path
		job.Flags = cfapi.CallbackFetchDataFlagExplicitHydration
		job.QueuedAt = time.Now().Add(-(wholeFileCancelHoldMax - 500*time.Millisecond))
		backend.mu.Lock()
		backend.fileHook = func(f *fakeFetchFile) {
			f.onRead = func(call int, off int64) {
				if call == 1 {
					// Отмена приходит во время первой порции: первая граница
					// видит флаг при возрасте моложе предела — удержание.
					job.Cancel.Store(true)
				}
				if call == 2 {
					// Порция 2 читается 700 мс: ко второй границе возраст
					// переходит предел — удержание больше не даётся.
					time.Sleep(700 * time.Millisecond)
				}
			}
		}
		backend.mu.Unlock()

		handleFetchData(context.Background(), p, job)

		// Две порции доставлены, остаток покрыт ответом отмены.
		calls := store.transferCalls()
		if len(calls) != 3 {
			t.Fatalf("ответов TRANSFER_DATA = %d, ожидается 3 (порции 1-2 + ответ отмены на остаток)", len(calls))
		}
		if calls[0].status != cfapi.StatusSuccess || calls[1].status != cfapi.StatusSuccess {
			t.Errorf("порции 1-2: status %#x/%#x, ожидается SUCCESS", uint32(calls[0].status), uint32(calls[1].status))
		}
		if calls[2].status != cfapi.StatusCloudFileRequestCanceled ||
			calls[2].offset != 2*hydrationPortion || calls[2].length != size-2*hydrationPortion || len(calls[2].data) != 0 {
			t.Errorf("ответ отмены: status=%#x [%d,+%d) data=%d, ожидается остаток [%d,+%d) без данных",
				uint32(calls[2].status), calls[2].offset, calls[2].length, len(calls[2].data), 2*hydrationPortion, size-2*hydrationPortion)
		}
		// Удержание зафиксировано один раз — на первой границе.
		if n := hook.count("event=cancel-held"); n != 1 {
			t.Errorf("записей event=cancel-held = %d, ожидается 1", n)
		}
		// Терминал canceled по действующему правилу.
		if n := hook.count("phase=canceled"); n < 1 {
			t.Errorf("записей phase=canceled = %d, ожидается не меньше 1", n)
		}
	})
}

// TestFetchWholeFileCancelNotHeldWithoutTask — спека «Отмена не
// удерживается»: без задачи «весь файл», для неявной джобы с задачей, при
// нулевом FileID и нулевом моменте постановки отмена отвечается немедленно,
// записей event=cancel-held нет.
func TestFetchWholeFileCancelNotHeldWithoutTask(t *testing.T) {
	requireWholeFileHydration(t)
	const size = int64(24 << 20)

	t.Run("без задачи файла", func(t *testing.T) {
		p, backend, store, idx, _ := newFetchTestProvider(t)
		path := filepath.Join(p.root, "held-none.bin")
		hook := wholeFileLogCapture(t)
		job := cancelHoldJob(t, p, backend, idx, 112, size, path, "/held-none.bin", time.Now().Add(-3*time.Second), true)

		handleFetchData(context.Background(), p, job)

		calls := store.transferCalls()
		if len(calls) != 2 || calls[1].status != cfapi.StatusCloudFileRequestCanceled {
			t.Fatalf("ответы %+v, ожидается порция 1 + ответ отмены", calls)
		}
		if n := hook.count("event=cancel-held"); n != 0 {
			t.Errorf("записей event=cancel-held = %d, ожидается 0", n)
		}
	})

	t.Run("неявная джоба с задачей", func(t *testing.T) {
		p, backend, store, idx, _ := newFetchTestProvider(t)
		path := filepath.Join(p.root, "held-implicit.bin")
		if !p.scheduleWholeFileHydration(wholeFileJob(113, size, path)) {
			t.Fatal("задача «весь файл» не поставлена")
		}
		hook := wholeFileLogCapture(t)
		job := cancelHoldJob(t, p, backend, idx, 113, size, path, "/held-implicit.bin", time.Now().Add(-3*time.Second), false)

		handleFetchData(context.Background(), p, job)

		calls := store.transferCalls()
		if len(calls) != 2 || calls[1].status != cfapi.StatusCloudFileRequestCanceled {
			t.Fatalf("ответы %+v, ожидается порция 1 + ответ отмены", calls)
		}
		if n := hook.count("event=cancel-held"); n != 0 {
			t.Errorf("записей event=cancel-held = %d, ожидается 0 (джоба неявная)", n)
		}
	})

	t.Run("нулевой FileID", func(t *testing.T) {
		p, backend, store, idx, _ := newFetchTestProvider(t)
		path := filepath.Join(p.root, "held-noid.bin")
		hook := wholeFileLogCapture(t)
		job := cancelHoldJob(t, p, backend, idx, 0, size, path, "/held-noid.bin", time.Now().Add(-3*time.Second), true)

		handleFetchData(context.Background(), p, job)

		calls := store.transferCalls()
		if len(calls) != 2 || calls[1].status != cfapi.StatusCloudFileRequestCanceled {
			t.Fatalf("ответы %+v, ожидается порция 1 + ответ отмены", calls)
		}
		if n := hook.count("event=cancel-held"); n != 0 {
			t.Errorf("записей event=cancel-held = %d, ожидается 0 (FileID 0)", n)
		}
	})

	t.Run("нулевой момент постановки", func(t *testing.T) {
		p, backend, store, idx, _ := newFetchTestProvider(t)
		path := filepath.Join(p.root, "held-noq.bin")
		if !p.scheduleWholeFileHydration(wholeFileJob(114, size, path)) {
			t.Fatal("задача «весь файл» не поставлена")
		}
		hook := wholeFileLogCapture(t)
		job := cancelHoldJob(t, p, backend, idx, 114, size, path, "/held-noq.bin", time.Time{}, true)

		handleFetchData(context.Background(), p, job)

		calls := store.transferCalls()
		if len(calls) != 2 || calls[1].status != cfapi.StatusCloudFileRequestCanceled {
			t.Fatalf("ответы %+v, ожидается порция 1 + ответ отмены", calls)
		}
		if n := hook.count("event=cancel-held"); n != 0 {
			t.Errorf("записей event=cancel-held = %d, ожидается 0 (QueuedAt нулевой)", n)
		}
	})
}

// TestFetchWholeFileResumeRangeRecordedAtJobStart — спека «Диапазон
// записывается на старте задания»: на старте ranged-задания файла с живой
// отметкой диапазон дописан в отметку — в том числе при отвергнутом ответе
// (запись на старте, не по ответу); без отметки, с истёкшим сроком и с чужим
// размером диапазон не записан; на пути ответа счётчики StandardInfoOf,
// StatOf и Hydrate не выросли; подтесты-гварды «требование не записывается»
// и «explicit не записывается» — задания-не-продолжения диапазон не
// записывают (соседи мутации m18).
func TestFetchWholeFileResumeRangeRecordedAtJobStart(t *testing.T) {
	requireWholeFileHydration(t)
	const size = int64(1 << 20)

	t.Run("успешный ответ — диапазон записан", func(t *testing.T) {
		p, backend, store, idx, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		backend.files["/rr.bin"] = patternBytes(int(size))
		if err := idx.Put(115, "/rr.bin"); err != nil {
			t.Fatalf("idx put: %v", err)
		}
		path := filepath.Join(p.root, "rr.bin")
		resumeArmMark(t, p, store, 115, size, path, 65536)
		stdBase := standardOfCallsSnapshot(store)
		store.mu.Lock()
		statBase := store.statOfCalls
		store.mu.Unlock()
		hydrateBase := len(store.hydrateCalls())

		handleFetchData(context.Background(), p, resumeRangedJob(115, size, path))

		// Диапазон задания в отметке.
		p.wholeFileMu.Lock()
		m := p.wholeFileInterrupted[115]
		p.wholeFileMu.Unlock()
		if len(m.ranges) != 1 || m.ranges[0] != [2]int64{65536, 131072} {
			t.Fatalf("диапазоны отметки = %v, ожидается [[65536,131072)]", m.ranges)
		}
		// Задача продолжения поставлена — счётчики I/O на пути ответа не выросли.
		if n := len(p.wholeFileCh); n != 1 {
			t.Fatalf("задач в wholeFileCh = %d, ожидается 1", n)
		}
		wholeFileDrain(t, p)
		if n := standardOfCallsSnapshot(store); n != stdBase {
			t.Errorf("StandardInfoOf на пути ответа: %d → %d, ожидается без роста", stdBase, n)
		}
		store.mu.Lock()
		statNow := store.statOfCalls
		store.mu.Unlock()
		if statNow != statBase {
			t.Errorf("StatOf на пути ответа: %d → %d, ожидается без роста", statBase, statNow)
		}
		if n := len(store.hydrateCalls()); n != hydrateBase {
			t.Errorf("Hydrate на пути ответа: %d → %d, ожидается без роста", hydrateBase, n)
		}
	})

	t.Run("отвергнутый ответ — диапазон записан на старте", func(t *testing.T) {
		p, backend, store, idx, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		backend.files["/rrfail.bin"] = patternBytes(int(size))
		if err := idx.Put(115, "/rrfail.bin"); err != nil {
			t.Fatalf("idx put: %v", err)
		}
		path := filepath.Join(p.root, "rrfail.bin")
		resumeArmMark(t, p, store, 115, size, path, 65536)
		hook := wholeFileLogCapture(t)

		p.store = &transferFailStore{fakeStore: store}
		handleFetchData(context.Background(), p, resumeRangedJob(115, size, path))

		// Ответ отвергнут — задачи продолжения нет, но диапазон записан
		// на старте задания.
		if n := len(p.wholeFileCh); n != 0 {
			t.Errorf("задач в wholeFileCh = %d, ожидается 0 (ответ отвергнут)", n)
		}
		if n := hook.count("event=trigger"); n != 0 {
			t.Errorf("записей event=trigger = %d, ожидается 0", n)
		}
		p.wholeFileMu.Lock()
		m := p.wholeFileInterrupted[115]
		p.wholeFileMu.Unlock()
		if len(m.ranges) != 1 || m.ranges[0] != [2]int64{65536, 131072} {
			t.Fatalf("диапазоны отметки = %v, ожидается [[65536,131072)] (запись на старте)", m.ranges)
		}
	})

	t.Run("без отметки", func(t *testing.T) {
		p, backend, _, idx, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		backend.files["/rrnone.bin"] = patternBytes(int(size))
		if err := idx.Put(116, "/rrnone.bin"); err != nil {
			t.Fatalf("idx put: %v", err)
		}
		path := filepath.Join(p.root, "rrnone.bin")

		handleFetchData(context.Background(), p, resumeRangedJob(116, size, path))

		p.wholeFileMu.Lock()
		left := len(p.wholeFileInterrupted)
		p.wholeFileMu.Unlock()
		if left != 0 {
			t.Errorf("записей отметок = %d, ожидается 0 (диапазон не записан)", left)
		}
	})

	t.Run("срок истёк", func(t *testing.T) {
		p, backend, store, idx, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		backend.files["/rrttl.bin"] = patternBytes(int(size))
		if err := idx.Put(116, "/rrttl.bin"); err != nil {
			t.Fatalf("idx put: %v", err)
		}
		path := filepath.Join(p.root, "rrttl.bin")
		resumeArmMark(t, p, store, 116, size, path, 65536)
		fc.advance(wholeFileResumeTTL)
		// Ответ отвергнут CfExecute: триггера нет и отметка НЕ снимается
		// пост-ответом — проверка срока ведётся по списку диапазонов записи
		// (иначе удаление отметки успешным ответом маскирует мутацию
		// проверки срока в recordWholeFileResumeRange).
		p.store = &transferFailStore{fakeStore: store}

		handleFetchData(context.Background(), p, resumeRangedJob(116, size, path))

		if n := len(p.wholeFileCh); n != 0 {
			t.Errorf("задач в wholeFileCh = %d, ожидается 0 (ответ отвергнут)", n)
		}
		p.wholeFileMu.Lock()
		m, ok := p.wholeFileInterrupted[116]
		p.wholeFileMu.Unlock()
		if !ok {
			t.Fatal("отметка исчезла — ответ обязан быть отвергнут (transferFailStore)")
		}
		if len(m.ranges) != 0 {
			t.Errorf("диапазоны отметки = %v, ожидается пусто (срок истёк, диапазон не записан)", m.ranges)
		}
	})

	t.Run("размер иной", func(t *testing.T) {
		p, backend, store, idx, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		backend.files["/rrsize.bin"] = patternBytes(int(size))
		if err := idx.Put(116, "/rrsize.bin"); err != nil {
			t.Fatalf("idx put: %v", err)
		}
		path := filepath.Join(p.root, "rrsize.bin")
		resumeArmMark(t, p, store, 116, size, path, 65536)
		// Отвергнутый ответ — как в «срок истёк»: запись отметки жива,
		// проверка размера — по пустому списку диапазонов.
		p.store = &transferFailStore{fakeStore: store}

		job := resumeRangedJob(116, size, path)
		job.FileSize = size + 4096
		handleFetchData(context.Background(), p, job)

		if n := len(p.wholeFileCh); n != 0 {
			t.Errorf("задач в wholeFileCh = %d, ожидается 0 (ответ отвергнут)", n)
		}
		p.wholeFileMu.Lock()
		m, ok := p.wholeFileInterrupted[116]
		p.wholeFileMu.Unlock()
		if !ok {
			t.Fatal("отметка исчезла — ответ обязан быть отвергнут (transferFailStore)")
		}
		if len(m.ranges) != 0 {
			t.Errorf("диапазоны отметки = %v, ожидается пусто (чужой размер, диапазон не записан)", m.ranges)
		}
	})

	// Задания-не-продолжения диапазон не записывают (спека «Диапазон
	// записывается на старте задания»: только неявное ranged-задание файла
	// с отметкой; сосед мутации m18 «требование — не продолжение»).
	t.Run("требование не записывается", func(t *testing.T) {
		p, backend, store, idx, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		backend.files["/rrreq.bin"] = patternBytes(int(size))
		if err := idx.Put(134, "/rrreq.bin"); err != nil {
			t.Fatalf("idx put: %v", err)
		}
		path := filepath.Join(p.root, "rrreq.bin")
		resumeArmMark(t, p, store, 134, size, path, 65536)

		handleFetchData(context.Background(), p, wholeFileJob(134, size, path))

		p.wholeFileMu.Lock()
		m := p.wholeFileInterrupted[134]
		p.wholeFileMu.Unlock()
		if len(m.ranges) != 0 {
			t.Errorf("в отметку записан диапазон требования «весь файл»: %v, ожидается пусто", m.ranges)
		}
	})

	t.Run("explicit не записывается", func(t *testing.T) {
		p, backend, store, idx, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		backend.files["/rrexp.bin"] = patternBytes(int(size))
		if err := idx.Put(134, "/rrexp.bin"); err != nil {
			t.Fatalf("idx put: %v", err)
		}
		path := filepath.Join(p.root, "rrexp.bin")
		resumeArmMark(t, p, store, 134, size, path, 65536)
		job := resumeRangedJob(134, size, path)
		job.Flags = cfapi.CallbackFetchDataFlagExplicitHydration

		handleFetchData(context.Background(), p, job)

		p.wholeFileMu.Lock()
		m := p.wholeFileInterrupted[134]
		p.wholeFileMu.Unlock()
		if len(m.ranges) != 0 {
			t.Errorf("в отметку записан диапазон explicit-джобы: %v, ожидается пусто", m.ranges)
		}
	})
}

// rangesStore — обёртка resumeStore с возможностью HydrateRanges (итерация 3,
// design.md D26/D27): хранилище с методом — задача продолжения зовёт его
// вместо веера; записывает полученные диапазоны, сажает заданный
// OnDiskDataSize и возвращает заданную ошибку. Hydrate считает вызовы через
// resumeStore — проверка «веер не вызван».
type rangesStore struct {
	*resumeStore
	mu        sync.Mutex
	rngCalls  [][2]int64 // полученные диапазоны (копия аргумента)
	rngCnt    int        // число вызовов HydrateRanges
	rngErr    error      // ответ HydrateRanges
	rngOnDisk int64      // OnDiskDataSize, который сажает HydrateRanges (< 0 — не меняет)
}

func (s *rangesStore) HydrateRanges(path string, rngs [][2]int64) error {
	s.mu.Lock()
	s.rngCnt++
	calls := append([][2]int64(nil), rngs...)
	onDisk, hErr := s.rngOnDisk, s.rngErr
	s.mu.Unlock()
	if onDisk >= 0 {
		wholeFileOnDiskSet(s.fakeStore, path, onDisk)
	}
	s.mu.Lock()
	s.rngCalls = calls
	s.mu.Unlock()
	return hErr
}

// rangeCallsSnapshot — снимок диапазонов последнего вызова HydrateRanges.
func (s *rangesStore) rangeCallsSnapshot() [][2]int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][2]int64(nil), s.rngCalls...)
}

// rangeCount — число вызовов HydrateRanges.
func (s *rangesStore) rangeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rngCnt
}

// resumeTaskWithRanges — задача продолжения с диапазонами отметки: отметка
// файла ставится с базой, диапазон ranged-задания записан
// recordWholeFileResumeRange, задача поставлена scheduleWholeFileResume
// (копия диапазонов отметки). Возвращает поставленную задачу.
func resumeTaskWithRanges(t *testing.T, p *Provider, store *fakeStore, fileID uint64, size int64, path string, base int64) wholeFileTask {
	t.Helper()
	resumeArmMark(t, p, store, fileID, size, path, base)
	job := resumeRangedJob(fileID, size, path)
	p.recordWholeFileResumeRange(job)
	p.wholeFileMu.Lock()
	m := p.wholeFileInterrupted[fileID]
	p.wholeFileMu.Unlock()
	if !p.scheduleWholeFileResume(job, m) {
		t.Fatal("задача продолжения не поставлена")
	}
	return wholeFileDrain(t, p)
}

// TestFetchWholeFileResumeHydratesContinuationRangesOnly — спека
// «Гидратация только диапазонов продолжения»: задача продолжения с
// записанными диапазонами зовёт HydrateRanges ровно с ними, веер Hydrate
// всего файла не вызван; хранилище без метода — прежний Hydrate(path).
func TestFetchWholeFileResumeHydratesContinuationRangesOnly(t *testing.T) {
	requireWholeFileHydration(t)
	const size = int64(1 << 20)

	t.Run("хранилище с HydrateRanges", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := filepath.Join(p.root, "ranges.bin")
		wholeFileStoreSet(store, path, 0) // посадки нет — задача дойдёт до гидратации
		task := resumeTaskWithRanges(t, p, store, 117, size, path, 65536)
		if !task.resume || len(task.ranges) != 1 || task.ranges[0] != [2]int64{65536, 131072} {
			t.Fatalf("задача %+v без диапазонов продолжения", task)
		}
		rs := &rangesStore{resumeStore: &resumeStore{fakeStore: store}, rngOnDisk: size}
		p.store = rs
		hook := wholeFileLogCapture(t)

		done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)
		wholeFileTickPerMeasure(t, fc, store, 0, wholeFileSettleTicks)
		waitFor(t, func() bool { return rs.rangeCount() == 1 })
		wholeFileWaitDone(t, done)

		if got := rs.rangeCallsSnapshot(); len(got) != 1 || got[0] != [2]int64{65536, 131072} {
			t.Errorf("HydrateRanges получил %v, ожидается [[65536,131072)]", got)
		}
		if n := rs.hydrateCount(); n != 0 {
			t.Errorf("Hydrate вызван %d раз, ожидается 0 (только диапазоны)", n)
		}
		if n := hook.count("result=ok"); n != 1 {
			t.Errorf("записей result=ok = %d, ожидается 1", n)
		}
	})

	t.Run("хранилище без HydrateRanges", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := filepath.Join(p.root, "ranges-fb.bin")
		wholeFileStoreSet(store, path, 0)
		task := resumeTaskWithRanges(t, p, store, 118, size, path, 65536)
		rs := &resumeStore{fakeStore: store, onDisk: size}
		p.store = rs

		done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)
		wholeFileTickPerMeasure(t, fc, store, 0, wholeFileSettleTicks)
		waitFor(t, func() bool { return rs.hydrateCount() == 1 })
		wholeFileWaitDone(t, done)

		if got := rs.hydrateCalls(); len(got) != 1 || got[0] != path {
			t.Errorf("Hydrate вызван %v, ожидается [%s] (откат на веер)", got, path)
		}
	})
}

// TestFetchWholeFileResumePartialKeepsMark — спека «Частичная посадка»
// (design.md итерации 3, D28): успех задачи продолжения с замером меньше
// размера — отметка ОСТАЁТСЯ с пересчитанной базой (момент прежний), одна
// Debug-запись event=partial перед result=ok; замер не меньше размера —
// отметка снята, записи partial нет.
func TestFetchWholeFileResumePartialKeepsMark(t *testing.T) {
	requireWholeFileHydration(t)
	const size = int64(1 << 20)

	t.Run("частичная посадка — отметка остаётся", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := filepath.Join(p.root, "partial.bin")
		wholeFileStoreSet(store, path, 0)
		task := resumeTaskWithRanges(t, p, store, 119, size, path, 65536)
		m0 := p.wholeFileInterrupted[119]
		// Hydrate сажает 131072 — меньше размера: частичная посадка.
		rs := &resumeStore{fakeStore: store, onDisk: 131072}
		p.store = rs
		hook := wholeFileLogCapture(t)

		done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)
		wholeFileTickPerMeasure(t, fc, store, 0, wholeFileSettleTicks)
		waitFor(t, func() bool { return rs.hydrateCount() == 1 })
		wholeFileWaitDone(t, done)

		m, ok := p.wholeFileInterruptedLive(119, size)
		if !ok {
			t.Fatal("отметка снята успехом с частичной посадкой, ожидается сохранена")
		}
		if m.onDisk != 131072 {
			t.Errorf("база отметки после partial = %d, ожидается 131072 (замер после гидратации)", m.onDisk)
		}
		if !m.at.Equal(m0.at) {
			t.Errorf("момент отметки после partial = %v, ожидается прежний %v", m.at, m0.at)
		}
		partial := wholeFileLogRecords(hook, "event=partial")
		if len(partial) != 1 {
			t.Fatalf("записей event=partial = %d (%v), ожидается 1", len(partial), partial)
		}
		want := "FETCH_WHOLE_RESUME fileID=119 size=1048576 onDisk=131072 event=partial"
		if partial[0] != want {
			t.Errorf("запись partial:\n got %q\nwant %q", partial[0], want)
		}
		if levels := wholeFileLogLevels(hook, "event=partial"); len(levels) != 1 || levels[0] != logrus.DebugLevel {
			t.Errorf("уровень записи partial = %v, ожидается [Debug]", levels)
		}
		// partial перед result=ok (спека «Частичная посадка»).
		hook.mu.Lock()
		iPartial, iOk := -1, -1
		for i, msg := range hook.messages {
			if strings.Contains(msg, "event=partial") && iPartial < 0 {
				iPartial = i
			}
			if strings.Contains(msg, "result=ok") && iOk < 0 {
				iOk = i
			}
		}
		hook.mu.Unlock()
		if iPartial < 0 || iOk < 0 || iPartial >= iOk {
			t.Errorf("порядок записей нарушен: partial=%d ok=%d, ожидается partial раньше", iPartial, iOk)
		}
		if n := hook.count("result=ok"); n != 1 {
			t.Errorf("записей result=ok = %d, ожидается 1", n)
		}
	})

	t.Run("полная посадка — отметка снята", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := filepath.Join(p.root, "partial-full.bin")
		wholeFileStoreSet(store, path, 0)
		task := resumeTaskWithRanges(t, p, store, 120, size, path, 65536)
		// Hydrate сажает весь размер — замер не меньше размера.
		rs := &resumeStore{fakeStore: store, onDisk: size}
		p.store = rs
		hook := wholeFileLogCapture(t)

		done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)
		wholeFileTickPerMeasure(t, fc, store, 0, wholeFileSettleTicks)
		waitFor(t, func() bool { return rs.hydrateCount() == 1 })
		wholeFileWaitDone(t, done)

		if _, live := p.wholeFileInterruptedLive(120, size); live {
			t.Error("отметка жива после полной посадки, ожидается снята")
		}
		if n := hook.count("event=partial"); n != 0 {
			t.Errorf("записей event=partial = %d, ожидается 0", n)
		}
		if n := hook.count("result=ok"); n != 1 {
			t.Errorf("записей result=ok = %d, ожидается 1", n)
		}
	})
}

// TestWholeFileCancelHeldMark — сценарии «Отметка ставится удержанием»
// (прямая постановка), «Срок отметки», «Новая задача снимает отметку»
// (change fix-cfapi-avstall-reject-after-hold): отметка жива до срока —
// 2 минуты от последней постановки/продления, ровно в момент срока мертва и
// удалена лениво; нулевой FileID отметки не ставит; новая задача «весь файл»
// снимает отметку, отклонённая дедупом повторная постановка (задача файла в
// работе) — сохраняет.
func TestWholeFileCancelHeldMark(t *testing.T) {
	if wholeFileCancelHeldTTL != 2*time.Minute {
		t.Fatalf("wholeFileCancelHeldTTL = %s, ожидается 2 минуты", wholeFileCancelHeldTTL)
	}
	if wholeFileCancelHeldTTL != fetchConsumerGoneTTL {
		t.Fatalf("wholeFileCancelHeldTTL = %s, ожидается fetchConsumerGoneTTL (%s)", wholeFileCancelHeldTTL, fetchConsumerGoneTTL)
	}
	p, _, _, _, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	p.clock = fc

	p.noteWholeFileCancelHeld(116)
	if age, live := p.wholeFileCancelHeldLive(116); !live || age != 0 {
		t.Fatalf("после постановки отметки: age=%s live=%t, ожидается 0/true", age, live)
	}
	// Повторная постановка переносит момент: возраст снова нулевой.
	fc.advance(10 * time.Second)
	p.noteWholeFileCancelHeld(116)
	if age, live := p.wholeFileCancelHeldLive(116); !live || age != 0 {
		t.Fatalf("после продления отметки: age=%s live=%t, ожидается 0/true", age, live)
	}
	// Срок «2 минуты и более»: за 1 нс до срока отметка жива, в момент
	// срока (at+TTL) — мертва ровно в момент срока и удалена.
	fc.advance(wholeFileCancelHeldTTL - time.Nanosecond)
	if _, live := p.wholeFileCancelHeldLive(116); !live {
		t.Fatal("за 1 нс до срока отметка мертва, ожидается жива")
	}
	fc.advance(time.Nanosecond)
	if _, live := p.wholeFileCancelHeldLive(116); live {
		t.Fatal("в момент срока отметка жива, ожидается мертва (2 минуты и более)")
	}
	p.wholeFileMu.Lock()
	left := len(p.wholeFileCancelHeld)
	p.wholeFileMu.Unlock()
	if left != 0 {
		t.Errorf("записей отметок после истечения срока = %d, ожидается 0 (ленивое удаление)", left)
	}
	// Нулевой FileID — ничего не делает; отметка другого файла не затронута.
	p.noteWholeFileCancelHeld(115)
	p.noteWholeFileCancelHeld(0)
	if _, live := p.wholeFileCancelHeldLive(0); live {
		t.Fatal("нулевой FileID поставил отметку")
	}
	if _, live := p.wholeFileCancelHeldLive(115); !live {
		t.Fatal("отметка другого FileID затронута вызовом с нулевым FileID")
	}

	// Новая задача «весь файл» снимает живую отметку; отклонённая дедупом
	// повторная постановка (задача файла в работе) — сохраняет (якорь).
	requireWholeFileHydration(t)
	path := filepath.Join(p.root, "cancel-held-mark.bin")
	p.noteWholeFileCancelHeld(116)
	if !p.scheduleWholeFileHydration(wholeFileJob(116, 1<<20, path)) {
		t.Fatal("задача «весь файл» не поставлена")
	}
	if _, live := p.wholeFileCancelHeldLive(116); live {
		t.Error("постановка новой задачи «весь файл» не сняла отметку (сценарий «Новая задача снимает отметку»)")
	}
	p.noteWholeFileCancelHeld(116)
	if p.scheduleWholeFileHydration(wholeFileJob(116, 1<<20, path)) {
		t.Fatal("повторная задача того же файла поставлена (дедуп не сработал)")
	}
	if _, live := p.wholeFileCancelHeldLive(116); !live {
		t.Error("отметка снята отклонённой дедупом повторной постановкой (задача файла в работе)")
	}
}

// TestFetchWholeFileQueueFullKeepsCancelHeldMark — снятие отметки «отмена
// удержана» (change fix-cfapi-avstall-reject-after-hold, design.md D2) —
// только при УСПЕШНОЙ постановке задачи «весь файл» (сценарий «Новая задача
// снимает отметку», WHEN «поставлена»): очередь полна — постановка
// отклонена (result=drop reason=queue-full), отметка живого эпизода
// сохранена до срока; после освобождения слота успешная постановка её
// снимает.
func TestFetchWholeFileQueueFullKeepsCancelHeldMark(t *testing.T) {
	requireWholeFileHydration(t)
	p, _, _, _, _ := newFetchTestProvider(t)
	path := filepath.Join(p.root, "queue-full-held.bin")
	hook := wholeFileLogCapture(t)

	// Заполнить очередь wholeFileQueueCap задачами разных файлов (воркеров
	// нет — ни одна не исполняется).
	for i := 0; i < wholeFileQueueCap; i++ {
		if !p.scheduleWholeFileHydration(wholeFileJob(uint64(200+i), 1<<20, path)) {
			t.Fatalf("задача %d не поставлена при заполнении очереди", i)
		}
	}

	p.noteWholeFileCancelHeld(117)
	if p.scheduleWholeFileHydration(wholeFileJob(117, 1<<20, path)) {
		t.Fatal("задача поставлена в полную очередь")
	}
	if n := hook.count("result=drop reason=queue-full"); n != 1 {
		t.Fatalf("записей result=drop reason=queue-full = %d, ожидается 1", n)
	}
	if _, live := p.wholeFileCancelHeldLive(117); !live {
		t.Error("отметка снята отклонённой queue-full постановкой (сценарий — снятие поставленной задачей)")
	}

	// Освободить один слот: успешная постановка снимает отметку.
	wholeFileDrain(t, p)
	if !p.scheduleWholeFileHydration(wholeFileJob(117, 1<<20, path)) {
		t.Fatal("задача не поставлена после освобождения слота очереди")
	}
	if _, live := p.wholeFileCancelHeldLive(117); live {
		t.Error("успешная постановка задачи «весь файл» не сняла отметку")
	}
}

// TestFetchWholeFileStopClearsCancelHeldMarks — сценарий «Остановка serve»:
// Stop очищает отметки «отмена удержана» (по образцу
// TestFetchWholeFileStopClearsResumeMarks).
func TestFetchWholeFileStopClearsCancelHeldMarks(t *testing.T) {
	p, _, _, _, _ := newFetchTestProvider(t)
	// Провайдер в состоянии «как после Start».
	p.stopMu.Lock()
	p.stop = make(chan struct{})
	p.stopCtx, p.stopCancel = context.WithCancel(context.Background())
	p.stopMu.Unlock()
	p.conn = &cfapi.Connection{SyncRootPath: p.root, Key: cfapi.ConnectionKey{Internal: 1}}
	p.running = true
	p.startWholeFileHydrators(context.Background(), p.stopChan())

	p.noteWholeFileCancelHeld(101)

	if err := p.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	p.wholeFileMu.Lock()
	marks := p.wholeFileCancelHeld
	p.wholeFileMu.Unlock()
	if marks != nil {
		t.Errorf("после Stop отметки «отмена удержана» = %v, ожидается nil", marks)
	}
}

// TestFetchWholeFileCancelHeldRejectIsNotEvent — сквозной путь по сценариям
// «Отметка ставится удержанием», «Повторный запрос после удержанной отмены»,
// «Повторный запрос не строит паузу», «Подавление по отметке вне пути
// ответа» и контроль «Срок отметки» (change
// fix-cfapi-avstall-reject-after-hold): реальное удержание отмены явной
// джобы задачи «весь файл» ставит отметку; отвергнутый повторный запрос
// платформы не фиксирует событие AV-stall и не начинает серию паузы — по
// одной Debug-записи подавления и нейтрализации; после срока отметки
// действуют обычные правила.
func TestFetchWholeFileCancelHeldRejectIsNotEvent(t *testing.T) {
	requireWholeFileHydration(t)

	t.Run("отвергнутый повторный запрос — не событие и не пауза", func(t *testing.T) {
		p, backend, store, idx, _ := newFetchTestProvider(t)
		t.Cleanup(p.avScan.stopLanding)
		fc := newFakeClock(time.Now())
		p.clock = fc
		const size = int64(24 << 20) // три порции hydrationPortion — cancelHoldJob
		path := filepath.Join(p.root, "held-reject.bin")
		p.WithFetchLanes(true, "")
		lanes := p.newFetchLanesIfEnabled()
		p.fetchLanesPtr.Store(lanes)
		p.store = &avRejectStore{fakeStore: store, rejects: map[int64]uint32{65536: hresultCancelResponseRejected}}
		wholeFileStoreSet(store, path, size) // файл посажен — форма S1
		hook := wholeFileLogCapture(t)

		// Требование платформы «весь файл»: задача поставлена, монолит отвечен.
		if !p.scheduleWholeFileHydration(wholeFileJob(115, size, path)) {
			t.Fatal("задача «весь файл» не поставлена")
		}
		p.noteAVScan(landMono(115, size, path))

		// Отмена явной джобы удержана: джоба доставлена до конца, отметка жива.
		job := cancelHoldJob(t, p, backend, idx, 115, size, path, "/held-reject.bin", time.Now().Add(-3*time.Second), true)
		if err := handleFetchData(context.Background(), p, job); err != nil {
			t.Fatalf("handleFetchData(удержанная джоба): %v", err)
		}
		if _, live := p.wholeFileCancelHeldLive(115); !live {
			t.Fatal("после удержания отмены отметки «отмена удержана» нет")
		}

		// Повторный запрос платформы: часть диапазона удержанной джобы,
		// отвергнутая CfExecute 0x8007018e без отмены (разрыв transferKey).
		store.mu.Lock()
		statBase := store.statOfCalls
		store.mu.Unlock()
		hydrateBase := len(store.hydrateCalls())
		jobRe := fetchJob(115, 65536, 4096)
		jobRe.FileSize = size
		jobRe.Path = path
		jobRe.QueuedAt = time.Now()
		if err := handleFetchData(context.Background(), p, jobRe); err != nil {
			t.Fatalf("handleFetchData(повторный запрос): %v", err)
		}

		// Терминал отвергнут: одна Warn FETCH_JOB с кодом 0x8007018e.
		rejWarns := warnLines(hook, "FETCH_JOB fileID=115")
		if len(rejWarns) != 1 {
			t.Fatalf("Warn-записей FETCH_JOB fileID=115 = %d, ожидается 1", len(rejWarns))
		}
		if !strings.Contains(rejWarns[0], "phase=completed") || !strings.Contains(rejWarns[0], "hresult=0x8007018e") {
			t.Fatalf("терминал повторного запроса не содержит phase=completed и hresult=0x8007018e: %q", rejWarns[0])
		}
		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("после повторного запроса events=%d files=%d, ожидается 0/0 (события нет)", w.Events, w.Files)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
		}
		if n := hook.count("[progress] av-stall:"); n != 0 {
			t.Errorf("маркеров = %d, ожидается 0", n)
		}
		sup := wholeFileLogRecords(hook, "av-stall: request timeout pair, event suppressed fileID=115")
		if len(sup) != 1 {
			t.Fatalf("записей подавления = %d (%v), ожидается 1", len(sup), sup)
		}
		want := "av-stall: request timeout pair, event suppressed fileID=115 reason=cancel-held timeout_off=65536 timeout_len=4096 held=0s"
		if sup[0] != want {
			t.Errorf("запись подавления:\n got %q\nwant %q", sup[0], want)
		}
		// Серия паузы не начата, одна Debug-запись нейтрализации.
		if _, held := backoffOf(lanes, 115); held {
			t.Fatal("отвергнутый повторный запрос начал серию паузы")
		}
		if n := hook.count("FETCH_BACKOFF fileID=115: rejected outcome neutralized (cancel held 0s ago)"); n != 1 {
			t.Fatalf("записей нейтрализации = %d, ожидается 1", n)
		}
		// seen и land не сняты: подавленная джоба — не вторая половина пары.
		if seen, inLand := landHold(p, 115); !seen || !inLand {
			t.Fatalf("ожидания файла сняты: seen=%t land=%t, ожидается оба истинны", seen, inLand)
		}
		// Синхронного I/O на пути ответа нет: StatOf и Hydrate не выросли
		// (как в TestFetchWholeFileResumeTriggeredByRangedAnswer).
		store.mu.Lock()
		statNow := store.statOfCalls
		store.mu.Unlock()
		if statNow != statBase {
			t.Errorf("StatOf на пути повторного запроса: %d → %d, ожидается без роста", statBase, statNow)
		}
		if n := len(store.hydrateCalls()); n != hydrateBase {
			t.Errorf("Hydrate на пути повторного запроса: %d → %d, ожидается без роста", hydrateBase, n)
		}
		// Дождаться финальных записей FETCH-проб обеих джоб (проба —
		// fire-and-forget горутина; хук восстанавливается Cleanup'ом позже).
		waitFor(t, func() bool {
			return hook.count("fetch-phase=probe-ok")+hook.count("fetch-phase=probe-fail")+hook.count("fetch-phase=probe-skip") >= 2
		})
	})

	t.Run("отметка истекла — действующие правила (контроль)", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		t.Cleanup(p.avScan.stopLanding)
		fc := newFakeClock(time.Now())
		p.clock = fc
		const size = int64(1 << 20)
		path := filepath.Join(p.root, "held-expired.bin")
		p.WithFetchLanes(true, "")
		lanes := p.newFetchLanesIfEnabled()
		p.fetchLanesPtr.Store(lanes)
		p.store = &avRejectStore{fakeStore: store, rejects: map[int64]uint32{65536: hresultCancelResponseRejected}}
		wholeFileStoreSet(store, path, size) // файл посажен — пара подтверждается тиком
		hook := wholeFileLogCapture(t)

		if !p.scheduleWholeFileHydration(wholeFileJob(115, size, path)) {
			t.Fatal("задача «весь файл» не поставлена")
		}
		p.noteAVScan(landMono(115, size, path))
		p.noteWholeFileCancelHeld(115)
		fc.advance(wholeFileCancelHeldTTL) // 2 минуты и более — отметка мертва

		jobRe := fetchJob(115, 65536, 4096)
		jobRe.FileSize = size
		jobRe.Path = path
		jobRe.QueuedAt = time.Now()
		if err := handleFetchData(context.Background(), p, jobRe); err != nil {
			t.Fatalf("handleFetchData(повторный запрос): %v", err)
		}
		if !landPairHold(p, 115) {
			t.Fatal("после истечения отметки пара не в реестре ожидания подтверждения")
		}
		landTickDone(t, p, fc)
		if w := p.avScanSnapshotForTest(); w.Events != 1 || w.Files != 1 {
			t.Fatalf("после тика events=%d files=%d, ожидается 1/1", w.Events, w.Files)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 1 {
			t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 1", n)
		}
		if n := hook.count("reason=cancel-held"); n != 0 {
			t.Errorf("записей reason=cancel-held = %d, ожидается 0 (отметка истекла)", n)
		}
		if n := hook.count("cancel held"); n != 0 {
			t.Errorf("записей cancel held = %d, ожидается 0 (отметка истекла)", n)
		}
		b, held := backoffOf(lanes, 115)
		if !held {
			t.Fatal("запись паузы не создана после истечения отметки")
		}
		if b.attempts != 1 || b.until.Sub(b.lastFailure) != fetchBackoffBase {
			t.Errorf("серия паузы attempts=%d пауза=%s, ожидается 1/%s", b.attempts, b.until.Sub(b.lastFailure), fetchBackoffBase)
		}
		waitFor(t, func() bool {
			return hook.count("fetch-phase=probe-ok")+hook.count("fetch-phase=probe-fail")+hook.count("fetch-phase=probe-skip") >= 1
		})
	})
}
