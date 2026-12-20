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

// Тесты итерации 3 детектора AV-stall (change fix-cfapi-av-scan-stall,
// задачи 10.5): классификатор посадки (чистая функция), константы спеки,
// основа B «нет посадки» на живом цикле наблюдения (часы fakeClock — тик
// = fc.advance(AVScanLandPoll) + ожидание замера), основа C «неудачная
// гидратация» с различителем отмены (предикат avScanHydrateAborted),
// дедупликация «одно требование — одно событие», потолок реестра,
// возраст наблюдения, остановка/рестарт цикла и конкурентность. Итерация 4
// (задачи 11.2): предикат «пути файла нет» (avScanPathGone), снятие
// наблюдения по исчезновению файла, событие «нет посадки» только при
// успешном замере решающего тика; помощники landNotFoundErrors/landIdleTicks.
// Итерация 5 (задачи 12.2): классификация файла наблюдения по идентичности
// (D22), хук C со свежей проверкой пути снимка (TestAVScanHydrateFailedFileGone),
// потолок замера STANDARD-запроса (TestAVScanMeasureTimeout, D24); помощники
// landSetIdentity/landBlockingPathStore. Итерация 6 (задачи 13.2): событие
// пары основы A подтверждается наличием файла — реестр avScanWatch.pair и
// Debug-записи пары (TestAVScanPair*, репродукция S12p-2 — файл удалён до
// отвергнутой джобы: события нет); помощник landPairHold, отвергнутая джоба
// с заданным диапазоном landRejectOff и явной сеансной гидратации
// landRejectExplicitSession.
// Харнесс — newFetchTestProvider/fetchJob/fakeStore/wholeFileStoreSet/
// wholeFileOnDiskSet/standardOfCallsSnapshot/logCapture/wholeFileLogCapture
// (Debug-строки цикла видны только через wholeFileLogCapture).
package cfprovider

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"golang.org/x/sys/windows"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// mutate_test_job_number: 62

// hrOf — ошибка HRESULT гидратации: osStore.Hydrate до хука доходит через
// цепочку %w (hydration.go defaultHydrateRange и hydrateRanges) как исходный
// *cfapi.HRESULTError — предикат avScanHydrateAborted разворачивает её
// errors.As. Код задаётся преобразованием переменной: константа
// cfapi.HRESULT(0x800703E3) не компилируется — переполнение int32.
func hrOf(code uint32) error {
	return &cfapi.HRESULTError{Call: "CfHydratePlaceholder(x, 0, 0)", Code: cfapi.HRESULT(int32(code))}
}

// landMono — монолитный кандидат с раскрытым путём и известным размером:
// наблюдение посадки ставится (design.md «Состояние»); probe пропущен —
// размер задан (sizeKnown), I/O в noteAVScan нет.
func landMono(fileID uint64, size int64, path string) avScanCandidate {
	return avScanCandidate{
		fileID:    fileID,
		off:       0,
		leng:      size,
		fileSize:  size,
		sizeKnown: true,
		fsPath:    path,
		status:    cfapi.StatusSuccess,
	}
}

// landExplicit — успешная explicit-джоба (признак прогресса посадки по
// итерации 3: задача V2, clouddrive hydrate, pin).
func landExplicit(fileID uint64) avScanCandidate {
	return avScanCandidate{fileID: fileID, off: 0, leng: 4096, fileSize: -1, explicit: true, status: cfapi.StatusSuccess}
}

// landReject — отвергнутая CfExecute джоба 0x8007018e без CANCEL (вторая
// половина пары, основа A).
func landReject(fileID uint64) avScanCandidate {
	return avScanCandidate{fileID: fileID, off: 65536, leng: 4096, fileSize: -1, hrFail: true, hresult: hresultCancelResponseRejected}
}

// landRejectOff — отвергнутая джоба с заданным диапазоном (итерация 6:
// различение первой и второй пары в тестах замены и повтора).
func landRejectOff(fileID uint64, off, leng int64) avScanCandidate {
	return avScanCandidate{fileID: fileID, off: off, leng: leng, fileSize: -1, hrFail: true, hresult: hresultCancelResponseRejected}
}

// landRejectExplicitSession — отвергнутая джоба явной сеансной гидратации
// (итерация 6, сценарий «Отвергнутая джоба явной гидратации»: ограничение
// по флагу explicit и сеансу действует только для первой половины пары).
func landRejectExplicitSession(fileID uint64) avScanCandidate {
	c := landReject(fileID)
	c.explicit = true
	c.inSession = true
	return c
}

// landInfoHook — хук лога на уровне Info (как avstall_test.go: Warn и
// маркер). Debug-строки цикла (итерация 4) этим хуком не видны — только
// через wholeFileLogCapture. Восстановление — по Cleanup.
func landInfoHook(t *testing.T) *logCapture {
	t.Helper()
	hook := &logCapture{}
	prevHooks, prevLevel := logger.Hooks, logger.Level
	logger.AddHook(hook)
	logger.SetLevel(logrus.InfoLevel)
	t.Cleanup(func() {
		logger.Hooks = prevHooks
		logger.SetLevel(prevLevel)
	})
	return hook
}

// landApplied — число завершённых тиков наблюдения (под mu): применение,
// Debug-записи и эмиссия выполнены.
func landApplied(p *Provider) uint64 {
	p.avScan.mu.Lock()
	defer p.avScan.mu.Unlock()
	return p.avScan.applied
}

// landTicks — прогон n тиков цикла наблюдения: advance по одному + ожидание
// замера И завершения тика (буфер канала срабатываний fakeClock конечен —
// подряд посланные тики теряются; каждый тик цикла даёт один StandardInfoOf
// на файл). Ожидание только замера — гонка: с потолком D24 замер идёт в
// горутине, и «замер дошёл до store» раньше применения вердикта тика.
func landTicks(t *testing.T, p *Provider, fc *fakeClock, store *fakeStore, base, n int) {
	t.Helper()
	a0 := landApplied(p)
	for i := 1; i <= n; i++ {
		fc.advance(AVScanLandPoll)
		want := base + i
		wantA := a0 + uint64(i)
		waitFor(t, func() bool {
			return standardOfCallsSnapshot(store) >= want && landApplied(p) >= wantA
		})
	}
}

// landHold — факты реестра под мьютексом: файл числится в seen/land.
func landHold(p *Provider, fileID uint64) (seen, inLand bool) {
	p.avScan.mu.Lock()
	defer p.avScan.mu.Unlock()
	_, seen = p.avScan.seen[fileID]
	_, inLand = p.avScan.land[fileID]
	return seen, inLand
}

// landPairHold — пара основы A числится в реестре ожидания подтверждения
// под мьютексом (итерация 6, D28: реестр avScanWatch.pair).
func landPairHold(p *Provider, fileID uint64) bool {
	p.avScan.mu.Lock()
	defer p.avScan.mu.Unlock()
	_, ok := p.avScan.pair[fileID]
	return ok
}

// landDrainClock — слив отставших срабатываний таймера fakeClock: буфер
// канала конечен, необработанные тики копятся; после остановки цикла stale
// срабатывания достались бы заново запущенному циклу вне порядка тиков
// теста.
func landDrainClock(fc *fakeClock) {
	for {
		select {
		case <-fc.fireC:
		default:
			return
		}
	}
}

// landBlockingStore — fakeStore, первый STANDARD-запрос которого блокируется
// до release: моделирует тик, застрявший в фазе I/O замеров (между двумя
// захватами mu детектора).
type landBlockingStore struct {
	*fakeStore
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *landBlockingStore) StandardInfoOf(path string) (*cfapi.CFPlaceholderStandardInfo, bool, error) {
	b.once.Do(func() {
		close(b.entered)
		<-b.release
	})
	return b.fakeStore.StandardInfoOf(path)
}

// landSetIdentity — плейсхолдер с заданной идентичностью по пути (итерация 5,
// D22): под store.mu — сохранённая STANDARD-запись снимается, identities
// содержит путь (в newFetchTestProvider карта nil), local помечает
// плейсхолдер; StandardInfoOf отдаёт fakeStdInfoWithIdentity(ino).
func landSetIdentity(store *fakeStore, path string, ino uint64) {
	store.mu.Lock()
	defer store.mu.Unlock()
	delete(store.standard, path)
	store.identities = map[string]uint64{path: ino}
	store.local[path] = true
}

// landBlockingPathStore — fakeStore, STANDARD-запросы которого по ОДНОМУ
// пути блокируются до выпуска, прочие пути отвечают сразу (итерация 5, D24).
// Существующий landBlockingStore не годится: его блокировка через sync.Once
// держит и последующих вызывающих до возврата первой (Do не возвращает,
// пока выполняется f), то есть заблокировала бы и второй файл. entered
// закрывается при первом входе на блокируемый путь; зависший запрос до
// fakeStore не доходит (модель CreateFile в pending-delete, U19) — счётчик
// standardOfCalls растёт только после выпуска. blockAgain снова блокирует
// путь новым затвором (повторное зависание на следующем тике); closeRelease
// закрывает текущий затвор (идемпотентно — годится и для cleanup).
type landBlockingPathStore struct {
	*fakeStore
	path    string
	mu      sync.Mutex
	gate    chan struct{} // текущий затвор: закрыт — ожидающие выпущены
	entered chan struct{} // закрыт при первом входе на блокируемый путь
	once    sync.Once
}

func newLandBlockingPathStore(store *fakeStore, path string) *landBlockingPathStore {
	return &landBlockingPathStore{
		fakeStore: store,
		path:      path,
		gate:      make(chan struct{}),
		entered:   make(chan struct{}),
	}
}

func (b *landBlockingPathStore) StandardInfoOf(path string) (*cfapi.CFPlaceholderStandardInfo, bool, error) {
	if path == b.path {
		b.once.Do(func() { close(b.entered) })
		b.mu.Lock()
		gate := b.gate
		b.mu.Unlock()
		<-gate // модель зависшего CreateFile: запрос ждёт выпуска, store не зовёт
	}
	return b.fakeStore.StandardInfoOf(path)
}

// closeRelease — выпустить ожидающих: закрыть текущий затвор (если ещё
// открыт). Повторный вызов и вызов после blockAgain безопасны.
func (b *landBlockingPathStore) closeRelease() {
	b.mu.Lock()
	defer b.mu.Unlock()
	select {
	case <-b.gate:
	default:
		close(b.gate)
	}
}

// blockAgain — снова блокировать путь (новый открытый затвор): следующий
// STANDARD-запрос по нему зависнет до очередного closeRelease.
func (b *landBlockingPathStore) blockAgain() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.gate = make(chan struct{})
}

// landWGDone — канал, закрытый по возврату p.wg.Wait() (все горутины
// провайдера, включая цикл наблюдения, завершены).
func landWGDone(p *Provider) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()
	return done
}

// landWaitWG — ожидание p.wg с потолком 3s (больше потолка stopWait
// ingestStopWait = 2s); при зависании — аварийный stopLanding и Fail.
func landWaitWG(t *testing.T, p *Provider, what string) {
	t.Helper()
	select {
	case <-landWGDone(p):
	case <-time.After(3 * time.Second):
		p.avScan.stopLanding()
		<-landWGDone(p)
		t.Fatalf("%s: p.wg.Wait() не вернулся за 3s", what)
	}
}

// landAssertSilent — детектор после останова молчит: счётчики 0/0, ни Warn
// FETCH_AV_STALL, ни маркера [progress] av-stall:.
func landAssertSilent(t *testing.T, p *Provider, hook *logCapture, what string) {
	t.Helper()
	if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
		t.Errorf("%s: events=%d files=%d, ожидается 0/0", what, w.Events, w.Files)
	}
	if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
		t.Errorf("%s: Warn FETCH_AV_STALL = %d, ожидается 0", what, n)
	}
	if n := hook.count("[progress] av-stall:"); n != 0 {
		t.Errorf("%s: маркеров = %d, ожидается 0", what, n)
	}
}

// landNotFoundErrors — обе производственные формы ошибки «пути нет»
// (pkg/cfapi/identity.go, StandardInfoOfPath; итерация 4, D17): os.Lstat —
// *fs.PathError с syscall.Errno (Go 1.26.5 для «не найдено» — Op
// "GetFileAttributesEx", src/os/stat_windows.go:38-40), запросный хендл —
// fmt.Errorf("open %s: %w", …) с syscall.Errno (pkg/cfapi/cfapi.go,
// openPlaceholderQueryHandle). Коды — ERROR_FILE_NOT_FOUND и
// ERROR_PATH_NOT_FOUND (файл удалён или удалён каталог вместе с ним).
func landNotFoundErrors(path string) []error {
	return []error{
		&fs.PathError{Op: "GetFileAttributesEx", Path: path, Err: windows.ERROR_FILE_NOT_FOUND},
		&fs.PathError{Op: "GetFileAttributesEx", Path: path, Err: windows.ERROR_PATH_NOT_FOUND},
		fmt.Errorf("open %s: %w", path, windows.ERROR_FILE_NOT_FOUND),
		fmt.Errorf("open %s: %w", path, windows.ERROR_PATH_NOT_FOUND),
	}
}

// landTickDone — один тик и ожидание его завершения (Warn, маркер, снятие —
// выполнены): для тиков, эффект которых проверяется сразу после.
func landTickDone(t *testing.T, p *Provider, fc *fakeClock) {
	t.Helper()
	a := landApplied(p)
	fc.advance(AVScanLandPoll)
	waitFor(t, func() bool { return landApplied(p) >= a+1 })
}

// landIdleTicks — тики без счётчика замеров: после снятия наблюдения реестр
// пуст, замеров нет, ждать standardOfCalls нечего — advance по одному с
// паузой, чтобы цикл успевал потреблять срабатывания таймера (буфер
// fakeClock конечен).
func landIdleTicks(fc *fakeClock, n int) {
	for i := 0; i < n; i++ {
		fc.advance(AVScanLandPoll)
		time.Sleep(2 * time.Millisecond)
	}
}

// TestAVScanLandClassify — чистая функция классификации (design.md «Чистая
// функция классификации», порядок проверок существенен): пути нет → Gone
// прежде любых выводов по возрасту и льготе; не плейсхолдер → Drop; посадка
// завершена → Done (в том числе при истёкшей льготе); возраст >=
// AVScanLandMaxAge при незавершённой посадке → Expired; рост → Progress;
// первый замер без предыдущего → не Progress; льгота не истекла → Wait;
// льгота истекла без роста при УСПЕШНОМ замере → Stall; отказ замера
// (measured=false) — не доказательство «посадки нет» → Wait (итерация 4,
// D18): наблюдение пережидает отказ и снимается по возрасту.
func TestAVScanLandClassify(t *testing.T) {
	const size = int64(1) << 30
	cases := []struct {
		name       string
		size       int64
		prevOnDisk int64
		sample     avScanLandSample
		want       avScanLandClass
	}{
		{"not_placeholder_drop", size, 0,
			avScanLandSample{placeholder: false, measured: false, onDisk: 0, sinceProg: time.Second, age: time.Second},
			avScanLandDrop},
		{"on_disk_ge_size_done", size, -1,
			avScanLandSample{placeholder: true, measured: true, onDisk: size, sinceProg: time.Second, age: time.Second},
			avScanLandDone},
		{"done_even_after_grace", size, 0,
			avScanLandSample{placeholder: true, measured: true, onDisk: size, sinceProg: AVScanLandGrace, age: AVScanLandGrace},
			avScanLandDone},
		{"age_max_expired", size, 0,
			avScanLandSample{placeholder: true, measured: true, onDisk: 1 << 20, sinceProg: time.Second, age: AVScanLandMaxAge},
			avScanLandExpired},
		{"growth_progress", size, 1 << 20,
			avScanLandSample{placeholder: true, measured: true, onDisk: 2 << 20, sinceProg: time.Second, age: 2 * time.Second},
			avScanLandProgress},
		{"first_measure_not_progress", size, -1,
			avScanLandSample{placeholder: true, measured: true, onDisk: 2 << 20, sinceProg: time.Second, age: time.Second},
			avScanLandWait},
		{"grace_not_elapsed_wait", size, 0,
			avScanLandSample{placeholder: true, measured: true, onDisk: 0, sinceProg: AVScanLandGrace - time.Second, age: AVScanLandGrace - time.Second},
			avScanLandWait},
		{"grace_elapsed_no_growth_stall", size, 0,
			avScanLandSample{placeholder: true, measured: true, onDisk: 0, sinceProg: AVScanLandGrace, age: AVScanLandGrace},
			avScanLandStall},
		{"measure_unavailable_grace_elapsed_wait", size, 0,
			avScanLandSample{placeholder: true, measured: false, onDisk: 0, sinceProg: AVScanLandGrace, age: AVScanLandGrace},
			avScanLandWait},
		{"measure_unavailable_no_prev_wait", size, -1,
			avScanLandSample{placeholder: true, measured: false, onDisk: 0, sinceProg: AVScanLandGrace, age: AVScanLandGrace},
			avScanLandWait},
		{"gone_first_tick", size, -1,
			avScanLandSample{placeholder: true, measured: false, gone: true, onDisk: 0, sinceProg: time.Second, age: time.Second},
			avScanLandGone},
		{"gone_grace_elapsed", size, 0,
			avScanLandSample{placeholder: true, measured: false, gone: true, onDisk: 0, sinceProg: AVScanLandGrace, age: AVScanLandGrace},
			avScanLandGone},
		{"gone_age_expired", size, 0,
			avScanLandSample{placeholder: true, measured: false, gone: true, onDisk: 0, sinceProg: time.Second, age: AVScanLandMaxAge},
			avScanLandGone},
		{"gone_before_not_placeholder", size, 0,
			avScanLandSample{placeholder: false, measured: false, gone: true, onDisk: 0, sinceProg: time.Second, age: time.Second},
			avScanLandGone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := avScanLandClassify(tc.size, tc.prevOnDisk, tc.sample); got != tc.want {
				t.Fatalf("avScanLandClassify = %v, ожидается %v", got, tc.want)
			}
		})
	}
}

// TestAVScanPathGone — таблица предиката «пути нет» (итерация 4, D17): обе
// производственные формы ошибки (os.Lstat и запросный хендл) с кодами
// ERROR_FILE_NOT_FOUND и ERROR_PATH_NOT_FOUND распознаются одинаково — голые
// и завёрнутые ещё раз через %w; прочие неуспехи — false: доступ запрещён (в
// том числе delete pending), sharing violation, отказ запроса иного рода,
// HRESULT-форма (CfGetPlaceholderInfo) файлом не признается.
func TestAVScanPathGone(t *testing.T) {
	for _, err := range landNotFoundErrors("gone.bin") {
		if !avScanPathGone(err) {
			t.Errorf("%v: производственная форма «пути нет» не распознана", err)
		}
		wrapped := fmt.Errorf("standard info: %w", err)
		if !avScanPathGone(wrapped) {
			t.Errorf("%v: завёрнутая ещё раз ошибка «пути нет» не распознана", err)
		}
	}
	notGone := []struct {
		name string
		err  error
	}{
		{"nil", nil},
		{"отказ запроса", errFake("fake: query failed")},
		{"access denied (os.Lstat)", &fs.PathError{Op: "GetFileAttributesEx", Path: "gone.bin", Err: windows.ERROR_ACCESS_DENIED}},
		{"access denied (open — delete pending)", fmt.Errorf("open %s: %w", "gone.bin", windows.ERROR_ACCESS_DENIED)},
		{"sharing violation (open)", fmt.Errorf("open %s: %w", "gone.bin", windows.ERROR_SHARING_VIOLATION)},
		// HRESULT-форма (отказ CfGetPlaceholderInfo) — не признак «пути нет»:
		// в цепочке нет syscall.Errno, ошибка — *cfapi.HRESULTError.
		{"HRESULT 0x80070002", hrOf(0x80070002)},
	}
	for _, tc := range notGone {
		if avScanPathGone(tc.err) {
			t.Errorf("%s: ошибка распознана как «пути нет», ожидается наблюдение живёт", tc.name)
		}
	}
}

// TestAVScanLandSpecConstants — литералы констант спеки (design.md
// «Льготный период: значения и связь с платформой и V2», D11) и инварианты:
// льгота больше потолка ожидания задачи V2, льгота + тик — меньше половины
// платформенного ожидания (событие в журнале до ошибки потребителя).
func TestAVScanLandSpecConstants(t *testing.T) {
	if AVScanLandPoll != time.Second {
		t.Errorf("AVScanLandPoll = %s, ожидается 1s", AVScanLandPoll)
	}
	if AVScanLandGrace != 30*time.Second {
		t.Errorf("AVScanLandGrace = %s, ожидается 30s", AVScanLandGrace)
	}
	if AVScanLandMaxAge != 10*time.Minute {
		t.Errorf("AVScanLandMaxAge = %s, ожидается 10m", AVScanLandMaxAge)
	}
	if AVScanLandWatchLimit != 256 {
		t.Errorf("AVScanLandWatchLimit = %d, ожидается 256", AVScanLandWatchLimit)
	}
	if AVScanLandGrace <= wholeFileSettleMax {
		t.Errorf("AVScanLandGrace = %s должен быть больше wholeFileSettleMax = %s", AVScanLandGrace, wholeFileSettleMax)
	}
	if AVScanLandGrace+AVScanLandPoll >= 60*time.Second {
		t.Errorf("AVScanLandGrace + AVScanLandPoll = %s должен быть меньше 60s", AVScanLandGrace+AVScanLandPoll)
	}
}

// TestAVScanLandNoLanding — спека «Нет посадки» (движок без V2 — джоба без
// FileSize, задача гидратации не ставится): 29 тиков — событий нет; 30-й —
// Warn с основой B (timeout_off=-1 timeout_len=-1 on_disk=0 elapsed=30s
// events=1 files=1), маркер, seen и land файла пусты; ответ монолита не
// изменился.
func TestAVScanLandNoLanding(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	p.clock = fc
	data := patternBytes(1 << 20)
	backend.files["/file.bin"] = data
	if err := idx.Put(7, "/file.bin"); err != nil {
		t.Fatalf("idx put: %v", err)
	}
	local := localJoin(p.root, "/file.bin")
	store.mu.Lock()
	store.stats = map[string]fakeStat{local: {size: int64(len(data))}}
	store.mu.Unlock()
	wholeFileStoreSet(store, local, 0) // посадки нет (и не будет — V2 не ставится)
	hook := landInfoHook(t)
	t.Cleanup(p.avScan.stopLanding)

	// Монолит с незаданным FileSize — движок без V2: только детектор.
	if err := handleFetchData(context.Background(), p, fetchJob(7, 0, int64(len(data)))); err != nil {
		t.Fatalf("handleFetchData: %v", err)
	}
	if _, inLand := landHold(p, 7); !inLand {
		t.Fatal("после монолита файл не под наблюдением посадки")
	}
	if n := len(store.hydrateCalls()); n != 0 {
		t.Fatalf("задача V2 поставлена на движке без V2: Hydrate вызван %d раз", n)
	}
	if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
		t.Fatalf("до льготного периода Warn FETCH_AV_STALL = %d, ожидается 0", n)
	}

	// 29 тиков — льгота не истекла, событий нет.
	base := standardOfCallsSnapshot(store)
	landTicks(t, p, fc, store, base, int(AVScanLandGrace/AVScanLandPoll)-1)
	if w := p.avScanSnapshotForTest(); w.Events != 0 {
		t.Fatalf("за 29 тиков events=%d, ожидается 0", w.Events)
	}
	if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
		t.Fatalf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
	}

	// 30-й тик — льгота истекла (sinceProg = 30s): основа B. Ждём завершения
	// тика целиком (Warn и маркер записаны): ожидание одного Warn оставляло
	// окно до записи маркера.
	landTickDone(t, p, fc)
	if w := p.avScanSnapshotForTest(); w.Events != 1 || w.Files != 1 {
		t.Fatalf("после 30-го тика events=%d files=%d, ожидается 1/1", w.Events, w.Files)
	}
	if n := hook.countWarn("FETCH_AV_STALL"); n != 1 {
		t.Fatalf("Warn FETCH_AV_STALL = %d, ожидается 1", n)
	}
	if n := hook.countWarn("timeout_off=-1 timeout_len=-1 elapsed=30s on_disk=0 events=1 files=1 basis=whole-file-fetch-answered-no-landing"); n != 1 {
		t.Fatalf("Warn без фактов основы B (on_disk=0 elapsed=30s): %v", hook.snapshotOf("FETCH_AV_STALL"))
	}
	if n := hook.count("[progress] av-stall: events=1 files=1"); n != 1 {
		t.Fatalf("маркеров = %d, ожидается 1", n)
	}
	if seen, inLand := landHold(p, 7); seen || inLand {
		t.Fatalf("после события ожидания файла не сняты: seen=%t land=%t", seen, inLand)
	}
	// Ответ монолита детектором не изменён (инвариант I1).
	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess || calls[0].offset != 0 || calls[0].length != int64(len(data)) {
		t.Fatalf("ответ монолита изменился детектором: %+v", calls)
	}
}

// TestAVScanLandProgressQuiet — спеки «Гидратация идёт» и «Посадка
// завершена»: рост посадки каждый тик в течение 60 тиков — событий нет;
// замер с полным размером — наблюдение снято и замеры прекращены (отказ
// STANDARD-запроса — не событие с итерации 4: TestAVScanLandMeasureUnavailable).
func TestAVScanLandProgressQuiet(t *testing.T) {
	t.Run("рост каждый тик — событий нет", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		const size = int64(1) << 30
		path := localJoin(p.root, "grow.bin")
		wholeFileStoreSet(store, path, 1<<20)
		hook := landInfoHook(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, size, path))

		base := standardOfCallsSnapshot(store)
		for i := 1; i <= 60; i++ {
			wholeFileOnDiskSet(store, path, int64(i+1)*(1<<20)) // рост к следующему замеру
			landTicks(t, p, fc, store, base+i-1, 1)
			if w := p.avScanSnapshotForTest(); w.Events != 0 {
				t.Fatalf("тик %d: events=%d, ожидается 0 (посадка растёт)", i, w.Events)
			}
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Fatalf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
		}
	})

	t.Run("посадка завершена — наблюдение снято", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		const size = int64(1) << 20
		path := localJoin(p.root, "done.bin")
		wholeFileStoreSet(store, path, 0)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, size, path))

		base := standardOfCallsSnapshot(store)
		wholeFileOnDiskSet(store, path, size) // читатель посадил всё
		landTicks(t, p, fc, store, base, 1)
		if _, inLand := landHold(p, 7); inLand {
			t.Fatal("после завершённой посадки наблюдение не снято")
		}
		// Замеров больше нет: реестр пуст, цикл завершился.
		time.Sleep(5 * time.Millisecond)
		if got := standardOfCallsSnapshot(store); got != base+1 {
			t.Errorf("замеров после снятия наблюдения = %d, ожидается %d", got, base+1)
		}
		if w := p.avScanSnapshotForTest(); w.Events != 0 {
			t.Errorf("events=%d, ожидается 0 (посадка завершена — без события)", w.Events)
		}
	})
}

// TestAVScanLandFileGone — итерация 4, D17/D18 (спеки «Файл удалён или
// перемещён», «Запись заменена во время замера», «Файл исчез во время
// наблюдения»): файл, исчезнувший из-под наблюдения посадки (замер
// StandardInfoOf отвечает «пути нет»), снимает наблюдение без события —
// Debug-запись снятия, seen сохранён (парная основа доживает окно), счётчики
// не меняются, замеров по файлу больше нет; вердикт по старому снимку не
// трогает наблюдение, заменённое повторным монолитом во время замера;
// повторный монолит после снятия ставит наблюдение заново (детектор не
// онемел). Каждый подтест — свой файл состояния: события нет, файла
// состояния тоже (os.Stat → fs.ErrNotExist).
func TestAVScanLandFileGone(t *testing.T) {
	t.Run("удалён после роста посадки — события нет (W5k)", func(t *testing.T) {
		// Повтор факта W5k (задача 9.8): правка 256 МиБ с посадкой 250 МиБ,
		// удаление файла вместе с каталогом — обе производственные формы
		// ошибки «пути нет» дают одно и то же поведение детектора.
		for i, goneErr := range landNotFoundErrors("w5k.bin") {
			t.Run(fmt.Sprintf("форма %d", i), func(t *testing.T) {
				p, _, store, _, _ := newFetchTestProvider(t)
				fc := newFakeClock(time.Now())
				p.clock = fc
				const size = int64(256) << 20
				const landing = int64(250) << 20
				path := localJoin(p.root, fmt.Sprintf("w5k%d.bin", i))
				wholeFileStoreSet(store, path, landing)
				p.WithAVScanStateFile(filepath.Join(t.TempDir(), AVScanStateName))
				hook := wholeFileLogCapture(t)
				t.Cleanup(p.avScan.stopLanding)
				p.noteAVScan(landMono(7, size, path))

				base := standardOfCallsSnapshot(store)
				landTicks(t, p, fc, store, base, 1) // один тик: замер посадки 250 МиБ
				store.mu.Lock()
				store.standardOfErr = map[string]error{path: goneErr} // файл удалён вместе с каталогом
				delete(store.standard, path)
				store.mu.Unlock()
				landTicks(t, p, fc, store, base+1, 1) // тик снятия
				if _, inLand := landHold(p, 7); inLand {
					t.Fatalf("после «пути нет» (%v) наблюдение не снято", goneErr)
				}
				// Реестр пуст: тики без замеров — событий нет.
				landIdleTicks(fc, 35)
				if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
					t.Errorf("events=%d files=%d, ожидается 0/0 (файл исчез — без события)", w.Events, w.Files)
				}
				if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
					t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
				}
				if n := hook.count("[progress] av-stall:"); n != 0 {
					t.Errorf("маркеров = %d, ожидается 0", n)
				}
				if seen, _ := landHold(p, 7); !seen {
					t.Errorf("seen файла не сохранён (парная основа доживает окно)")
				}
				if n := hook.count("av-stall: landing watch dropped, file gone fileID=7"); n != 1 {
					t.Errorf("Debug-записей снятия = %d, ожидается 1", n)
				}
				if n := hook.count("av-stall: landing watch measure failed"); n != 0 {
					t.Errorf("Debug-записей отказа замера = %d, ожидается 0", n)
				}
				if _, err := os.Stat(p.avScan.stateFile); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("файла состояния быть не должно (событий нет), os.Stat = %v", err)
				}
			})
		}
	})

	t.Run("исчез к истечению льготы — события нет", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		const size = int64(1) << 20
		path := localJoin(p.root, "gone-grace.bin")
		wholeFileStoreSet(store, path, 0)
		p.WithAVScanStateFile(filepath.Join(t.TempDir(), AVScanStateName))
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, size, path))

		base := standardOfCallsSnapshot(store)
		landTicks(t, p, fc, store, base, int(AVScanLandGrace/AVScanLandPoll)-1) // 29 тиков без роста
		store.mu.Lock()
		store.standardOfErr = map[string]error{path: landNotFoundErrors(path)[0]} // файл удалён
		delete(store.standard, path)
		store.mu.Unlock()
		landTicks(t, p, fc, store, base+29, 1) // 30-й тик: снятие, не Stall
		if _, inLand := landHold(p, 7); inLand {
			t.Fatal("на тике истечения льготы наблюдение не снято")
		}
		landIdleTicks(fc, 35)
		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Errorf("events=%d files=%d, ожидается 0/0 (файл исчез — без события)", w.Events, w.Files)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
		}
		if n := hook.count("[progress] av-stall:"); n != 0 {
			t.Errorf("маркеров = %d, ожидается 0", n)
		}
		if seen, _ := landHold(p, 7); !seen {
			t.Errorf("seen файла не сохранён (парная основа доживает окно)")
		}
		if n := hook.count("av-stall: landing watch dropped, file gone fileID=7"); n != 1 {
			t.Errorf("Debug-записей снятия = %d, ожидается 1", n)
		}
		if n := hook.count("av-stall: landing watch measure failed"); n != 0 {
			t.Errorf("Debug-записей отказа замера = %d, ожидается 0", n)
		}
		if _, err := os.Stat(p.avScan.stateFile); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("файла состояния быть не должно (событий нет), os.Stat = %v", err)
		}
	})

	t.Run("перемещён — по новому пути не наблюдается", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		const size = int64(1) << 20
		oldPath := localJoin(p.root, "moved-old.bin")
		newPath := localJoin(p.root, "moved-new.bin")
		wholeFileStoreSet(store, oldPath, 0)
		p.WithAVScanStateFile(filepath.Join(t.TempDir(), AVScanStateName))
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, size, oldPath))

		base := standardOfCallsSnapshot(store)
		landTicks(t, p, fc, store, base, 1) // первый замер по старому пути (посадка 0 — Wait)
		// Файл перемещён: старый путь — «пути нет», по новому пути плейсхолдер
		// с посадкой 0 (наблюдать его детектор не имеет права: путь — из
		// снимка монолита, инвариант I3).
		store.mu.Lock()
		store.standardOfErr = map[string]error{oldPath: landNotFoundErrors(oldPath)[0]}
		delete(store.standard, oldPath)
		store.mu.Unlock()
		wholeFileStoreSet(store, newPath, 0)
		landTicks(t, p, fc, store, base+1, 1) // тик снятия
		if _, inLand := landHold(p, 7); inLand {
			t.Fatal("после «пути нет» наблюдение не снято")
		}
		landIdleTicks(fc, 35) // по новому пути замеров и событий нет
		if got := standardOfCallsSnapshot(store); got != base+2 {
			t.Errorf("замеров = %d, ожидается %d (первый замер + тик снятия)", got, base+2)
		}
		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Errorf("events=%d files=%d, ожидается 0/0", w.Events, w.Files)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
		}
		if n := hook.count("av-stall: landing watch dropped, file gone fileID=7"); n != 1 {
			t.Errorf("Debug-записей снятия = %d, ожидается 1", n)
		}
	})

	t.Run("запись заменена во время замера", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		gonePath := localJoin(p.root, "repl-gone.bin")
		livePath := localJoin(p.root, "repl-live.bin")
		wholeFileStoreSet(store, gonePath, 0)
		store.mu.Lock()
		store.standardOfErr = map[string]error{gonePath: landNotFoundErrors(gonePath)[0]}
		store.mu.Unlock()
		wholeFileStoreSet(store, livePath, 0)
		bs := &landBlockingStore{fakeStore: store, entered: make(chan struct{}), release: make(chan struct{})}
		p.store = bs
		p.WithAVScanStateFile(filepath.Join(t.TempDir(), AVScanStateName))
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, gonePath))

		base := standardOfCallsSnapshot(store)
		fc.advance(AVScanLandPoll) // тик входит в StandardInfoOf и блокируется
		<-bs.entered
		p.noteAVScan(landMono(7, 1<<20, livePath)) // повторный монолит заменяет запись
		close(bs.release)                          // замер завершается: вердикт по старому снимку
		waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= base+1 })
		// второй замер возможен только после применения первого тика: проверки ниже
		// относятся к применённому вердикту, а не к моменту между замером и применением
		fc.advance(AVScanLandPoll)
		waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= base+2 })
		if _, inLand := landHold(p, 7); !inLand {
			t.Fatal("заменённое наблюдение снято вердиктом по старому снимку")
		}
		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Errorf("events=%d files=%d, ожидается 0/0", w.Events, w.Files)
		}
		if n := hook.count("av-stall: landing watch dropped, file gone"); n != 0 {
			t.Errorf("Debug-записей снятия = %d, ожидается 0 (запись заменена)", n)
		}
	})

	// Итерация 5, D22: «файл наблюдения на месте» — по идентичности. По пути
	// наблюдения другой плейсхолдер (переименование заняло имя) — мерить
	// чужую запись детектор не имеет права: наблюдение снимается без события
	// (отдельная Debug-запись «file replaced»), seen сохранён.
	t.Run("по пути другой плейсхолдер — наблюдение снято", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		const size = int64(1) << 20
		path := localJoin(p.root, "repl-id.bin")
		landSetIdentity(store, path, 7) // плейсхолдер с identity этого FileID
		p.WithAVScanStateFile(filepath.Join(t.TempDir(), AVScanStateName))
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, size, path))

		base := standardOfCallsSnapshot(store)
		landTicks(t, p, fc, store, base, 1) // тик 1: замер того же плейсхолдера — Wait
		if _, inLand := landHold(p, 7); !inLand {
			t.Fatal("тик 1: наблюдение плейсхолдера того же FileID снято")
		}
		landSetIdentity(store, path, 8)       // по пути теперь плейсхолдер с иной identity
		landTicks(t, p, fc, store, base+1, 1) // тик 2: снятие без события
		if _, inLand := landHold(p, 7); inLand {
			t.Fatal("тик 2: наблюдение по чужому плейсхолдеру не снято")
		}
		landIdleTicks(fc, 35)
		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Errorf("events=%d files=%d, ожидается 0/0", w.Events, w.Files)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
		}
		if n := hook.count("[progress] av-stall:"); n != 0 {
			t.Errorf("маркеров = %d, ожидается 0", n)
		}
		if seen, _ := landHold(p, 7); !seen {
			t.Errorf("seen файла не сохранён (парная основа доживает окно)")
		}
		if n := hook.count("av-stall: landing watch dropped, file replaced fileID=7"); n != 1 {
			t.Errorf("Debug-записей «file replaced» = %d, ожидается 1 (%v)", n, hook.snapshotOf("landing watch"))
		}
		if n := hook.count("av-stall: landing watch dropped, file gone fileID=7"); n != 0 {
			t.Errorf("Debug-записей «file gone» = %d, ожидается 0 (замена, не исчезновение)", n)
		}
	})

	// Контроль того же правила (зелёный до и после итерации 5): плейсхолдер
	// с identity этого FileID по пути — наблюдение живо, снятий нет.
	t.Run("тот же плейсхолдер — наблюдение живо", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		const size = int64(1) << 20
		path := localJoin(p.root, "same-id-tick.bin")
		landSetIdentity(store, path, 7)
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, size, path))

		base := standardOfCallsSnapshot(store)
		landTicks(t, p, fc, store, base, 3)
		if _, inLand := landHold(p, 7); !inLand {
			t.Fatal("наблюдение плейсхолдера того же FileID снято")
		}
		if n := hook.count("av-stall: landing watch dropped"); n != 0 {
			t.Errorf("Debug-записей снятия = %d, ожидается 0", n)
		}
		if w := p.avScanSnapshotForTest(); w.Events != 0 {
			t.Errorf("events=%d, ожидается 0", w.Events)
		}
	})

	t.Run("файл появился снова — наблюдение ставится заново", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		const size = int64(1) << 20
		path := localJoin(p.root, "back.bin")
		wholeFileStoreSet(store, path, 0)
		store.mu.Lock()
		store.standardOfErr = map[string]error{path: landNotFoundErrors(path)[0]}
		delete(store.standard, path)
		store.mu.Unlock()
		p.WithAVScanStateFile(filepath.Join(t.TempDir(), AVScanStateName))
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, size, path))

		base := standardOfCallsSnapshot(store)
		landTicks(t, p, fc, store, base, 1) // снятие по «пути нет»
		// Файл появился снова: повторный монолит того же FileID ставит
		// наблюдение заново — отсутствие посадки фиксируется событием, как
		// прежде (детектор не онемел).
		store.mu.Lock()
		delete(store.standardOfErr, path)
		store.mu.Unlock()
		wholeFileStoreSet(store, path, 0)
		p.noteAVScan(landMono(7, size, path))
		if _, inLand := landHold(p, 7); !inLand {
			t.Fatal("повторный монолит не поставил наблюдение заново")
		}
		landTicks(t, p, fc, store, base+1, int(AVScanLandGrace/AVScanLandPoll)) // 30 тиков
		waitFor(t, func() bool { return hook.countWarn("FETCH_AV_STALL") == 1 })
		if n := hook.countWarn("timeout_off=-1 timeout_len=-1 elapsed=30s on_disk=0 events=1 files=1 basis=whole-file-fetch-answered-no-landing"); n != 1 {
			t.Fatalf("Warn без фактов основы B: %v", hook.snapshotOf("FETCH_AV_STALL"))
		}
	})
}

// TestAVScanLandMeasureUnavailable — итерация 4, D18 (спеки «Замер
// недоступен», «Отказ замера в тике решения», «Замер восстановился с
// ростом»): отказ замера иного рода не доказывает «посадки нет» — событие B
// фиксируется только по успешному замеру тика решения; наблюдение пережидает
// отказы (Wait), снимается по возрасту без события; восстановление с ростом —
// прогресс, льгота начинается заново. Прочие ошибки — errFake (не «пути
// нет»): снятия нет, Debug-запись отказа — одна на наблюдение.
func TestAVScanLandMeasureUnavailable(t *testing.T) {
	t.Run("отказ на всех замерах — событий нет, снято по возрасту", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "errall.bin")
		store.mu.Lock()
		store.standardOfErr = map[string]error{path: errFake("fake: query failed")}
		store.mu.Unlock()
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))

		base := standardOfCallsSnapshot(store)
		landTicks(t, p, fc, store, base, 31)
		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("events=%d files=%d, ожидается 0/0 (замер недоступен — события нет)", w.Events, w.Files)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Fatalf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
		}
		if n := hook.count("[progress] av-stall:"); n != 0 {
			t.Fatalf("маркеров = %d, ожидается 0", n)
		}
		if _, inLand := landHold(p, 7); !inLand {
			t.Fatal("наблюдение снято при недоступном замере до потолка возраста")
		}
		if n := hook.count("av-stall: landing watch measure failed fileID=7"); n != 1 {
			t.Errorf("Debug-записей отказа замера = %d, ожидается 1 (первая на наблюдение)", n)
		}
		if n := hook.count("av-stall: landing watch dropped, file gone"); n != 0 {
			t.Errorf("Debug-записей снятия = %d, ожидается 0", n)
		}
		// Потолок возраста снимает запись без события (600 тиков от монолита).
		ticks := int(AVScanLandMaxAge / AVScanLandPoll)
		landTicks(t, p, fc, store, base+31, ticks-31)
		if _, inLand := landHold(p, 7); inLand {
			t.Fatal("наблюдение не снято по возрасту")
		}
		if w := p.avScanSnapshotForTest(); w.Events != 0 {
			t.Errorf("events=%d, ожидается 0 (снято без события)", w.Events)
		}
		if n := hook.count("av-stall: landing watch measure failed fileID=7"); n != 1 {
			t.Errorf("Debug-записей отказа замера = %d, ожидается 1 (по-прежнему первая)", n)
		}
	})

	t.Run("устаревший замер не доказательство", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		const size = int64(256) << 20
		const landing = int64(250) << 20
		path := localJoin(p.root, "stale.bin")
		wholeFileStoreSet(store, path, landing)
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, size, path))

		base := standardOfCallsSnapshot(store)
		landTicks(t, p, fc, store, base, 1) // тик 1: замер 250 МиБ (Wait — замер первый)
		wholeFileOnDiskSet(store, path, int64(255)<<20)
		landTicks(t, p, fc, store, base+1, 1) // тик 2: рост — Progress, льгота с этого тика
		store.mu.Lock()
		store.standardOfErr = map[string]error{path: errFake("fake: query failed")}
		store.mu.Unlock()
		landTicks(t, p, fc, store, base+2, 31) // тики 3–33: отказ замера — Wait
		if w := p.avScanSnapshotForTest(); w.Events != 0 {
			t.Fatalf("events=%d, ожидается 0 (отказ замера — не доказательство «посадки нет»)", w.Events)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Fatalf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
		}
		if _, inLand := landHold(p, 7); !inLand {
			t.Fatal("наблюдение снято при отказах замера")
		}
		if n := hook.count("av-stall: landing watch measure failed fileID=7"); n != 1 {
			t.Errorf("Debug-записей отказа замера = %d, ожидается 1", n)
		}
		// Ошибка убрана, посадка та же 255 МиБ: тик решения (34-й) — событие
		// по успешному замеру (последний рост — тик 2, elapsed=34s).
		store.mu.Lock()
		delete(store.standardOfErr, path)
		store.mu.Unlock()
		wholeFileOnDiskSet(store, path, int64(255)<<20)
		landTicks(t, p, fc, store, base+33, 1)
		waitFor(t, func() bool { return hook.countWarn("FETCH_AV_STALL") == 1 })
		if n := hook.countWarn("timeout_off=-1 timeout_len=-1 elapsed=34s on_disk=267386880 events=1 files=1 basis=whole-file-fetch-answered-no-landing"); n != 1 {
			t.Fatalf("Warn без фактов тика решения: %v", hook.snapshotOf("FETCH_AV_STALL"))
		}
		if seen, inLand := landHold(p, 7); seen || inLand {
			t.Errorf("после события ожидания файла не сняты: seen=%t land=%t", seen, inLand)
		}
	})

	t.Run("отказ в тике решения, восстановление с ростом — прогресс", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		// Размер больше позднейшей посадки: on_disk == size снимало бы
		// наблюдение по Done раньше события.
		const size = int64(4) << 20
		path := localJoin(p.root, "recover.bin")
		wholeFileStoreSet(store, path, 0)
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, size, path))

		base := standardOfCallsSnapshot(store)
		landTicks(t, p, fc, store, base, int(AVScanLandGrace/AVScanLandPoll)-1) // 29 тиков без роста
		store.mu.Lock()
		store.standardOfErr = map[string]error{path: errFake("fake: query failed")}
		store.mu.Unlock()
		landTicks(t, p, fc, store, base+29, 1) // 30-й тик: отказ в тике решения — Wait
		if w := p.avScanSnapshotForTest(); w.Events != 0 {
			t.Fatalf("events=%d, ожидается 0 (отказ в тике решения — не событие)", w.Events)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Fatalf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
		}
		if _, inLand := landHold(p, 7); !inLand {
			t.Fatal("наблюдение снято при отказе замера")
		}
		// Ошибка убрана, посадка 1 МиБ: 31-й тик — рост, льгота с этого тика.
		store.mu.Lock()
		delete(store.standardOfErr, path)
		store.mu.Unlock()
		wholeFileOnDiskSet(store, path, 1<<20)
		landTicks(t, p, fc, store, base+30, 1)  // 31-й тик — Progress
		landTicks(t, p, fc, store, base+31, 30) // тики 32–61: без роста
		waitFor(t, func() bool { return hook.countWarn("FETCH_AV_STALL") == 1 })
		if n := hook.countWarn("timeout_off=-1 timeout_len=-1 elapsed=61s on_disk=1048576 events=1 files=1 basis=whole-file-fetch-answered-no-landing"); n != 1 {
			t.Fatalf("Warn без фактов (отсчёт льготы начат заново): %v", hook.snapshotOf("FETCH_AV_STALL"))
		}
	})
}

// TestAVScanLandExplicitJobProgress — спека «Гидратация идёт» (прогресс —
// и explicit-джоба): посадка не растёт, успешная explicit-джоба того же
// файла каждые 10 тиков продлевает льготу — 60 тиков без событий; после
// прекращения explicit-джоб событие через 30 тиков; неуспешная explicit-
// джоба того же файла и успешная explicit-джоба другого файла прогрессом
// не считаются.
func TestAVScanLandExplicitJobProgress(t *testing.T) {
	t.Run("explicit каждые 10 тиков — событий нет", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "exp.bin")
		wholeFileStoreSet(store, path, 0)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))

		base := standardOfCallsSnapshot(store)
		for i := 1; i <= 60; i++ {
			landTicks(t, p, fc, store, base+i-1, 1)
			if i%10 == 0 {
				p.noteAVScan(landExplicit(7))
			}
			if w := p.avScanSnapshotForTest(); w.Events != 0 {
				t.Fatalf("тик %d: events=%d, ожидается 0 (explicit продлевает льготу)", i, w.Events)
			}
		}
	})

	t.Run("после прекращения explicit — событие через 30 тиков", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "exp2.bin")
		wholeFileStoreSet(store, path, 0)
		hook := landInfoHook(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))

		// 60 тиков с explicit-джобой каждые 10 тиков.
		base := standardOfCallsSnapshot(store)
		for i := 1; i <= 60; i++ {
			landTicks(t, p, fc, store, base+i-1, 1)
			if i%10 == 0 {
				p.noteAVScan(landExplicit(7))
			}
		}
		// 29 тиков без explicit — льгота (30 с от последнего прогресса
		// на 60-м тике) не истекла.
		for i := 61; i <= 89; i++ {
			landTicks(t, p, fc, store, base+i-1, 1)
			if w := p.avScanSnapshotForTest(); w.Events != 0 {
				t.Fatalf("тик %d: events=%d, ожидается 0", i, w.Events)
			}
		}
		landTickDone(t, p, fc)
		if n := hook.countWarn("basis=whole-file-fetch-answered-no-landing"); n != 1 {
			t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 1", n)
		}
	})

	t.Run("неуспешная explicit и чужая explicit — не прогресс", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "exp3.bin")
		wholeFileStoreSet(store, path, 0)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))

		failed := landExplicit(7)
		failed.status = cfapi.StatusIODeviceError // неуспешная explicit — не признак
		other := landExplicit(8)                  // explicit другого файла — не признак
		base := standardOfCallsSnapshot(store)
		for i := 1; i <= 29; i++ {
			landTicks(t, p, fc, store, base+i-1, 1)
			if i == 10 {
				p.noteAVScan(failed)
			}
			if i == 15 {
				p.noteAVScan(other)
			}
			if w := p.avScanSnapshotForTest(); w.Events != 0 && i < 30 {
				t.Fatalf("тик %d: events=%d раньше срока", i, w.Events)
			}
		}
		landTickDone(t, p, fc) // тик завершён (Warn и маркер записаны)
		// elapsed=30s: последний прогресс — ответ монолита (explicit-джобы
		// льготу не продлили).
		if w := p.avScanSnapshotForTest(); w.Events != 1 || w.Files != 1 {
			t.Fatalf("events=%d files=%d, ожидается 1/1", w.Events, w.Files)
		}
	})
}

// TestAVScanHydrateAborted — таблица-тест чистого предиката (design.md
// «Отмена гидратации — не событие»): коды отмены — Win32- и NT-формы,
// каждая ошибка голая и завёрнутая дважды через %w (как hydration.go:513
// и :439); не отмена — nil, ошибки без HRESULT, sharing violation,
// access denied, таймаут фильтра 426, неизвестный код.
func TestAVScanHydrateAborted(t *testing.T) {
	win32 := func(code uint32) uint32 { return 0x80070000 | code }
	nt := func(status uint32) uint32 { return status | 0x10000000 }
	abort := []struct {
		name string
		code uint32
	}{
		{"ERROR_CLOUD_FILE_REQUEST_CANCELED 398", win32(398)},
		{"ERROR_CLOUD_FILE_REQUEST_ABORTED 393", win32(393)},
		{"ERROR_OPERATION_ABORTED 995", win32(995)},
		{"ERROR_REQUEST_ABORTED 1235", win32(1235)},
		{"NTSTATUS STATUS_CANCELLED", nt(uint32(cfapi.StatusCancelled))},
		{"NTSTATUS STATUS_CLOUD_FILE_REQUEST_ABORTED", nt(uint32(cfapi.StatusCloudFileRequestAborted))},
		{"NTSTATUS STATUS_CLOUD_FILE_REQUEST_CANCELED", nt(uint32(cfapi.StatusCloudFileRequestCanceled))},
	}
	for _, tc := range abort {
		bare := hrOf(tc.code)
		wrapped := fmt.Errorf("hydrate ranges: %w", fmt.Errorf("CfHydratePlaceholder: %w", bare))
		if !avScanHydrateAborted(bare) {
			t.Errorf("%s: голая ошибка не распознана как отмена (hresult=%#x)", tc.name, avScanHResultOf(bare))
		}
		if !avScanHydrateAborted(wrapped) {
			t.Errorf("%s: завёрнутая дважды ошибка не распознана как отмена", tc.name)
		}
	}
	notAbort := []struct {
		name string
		err  error
	}{
		{"nil", nil},
		{"backend голая", errFake("fake: backend недоступен")},
		{"backend завёрнутая", fmt.Errorf("hydrate: %w", fmt.Errorf("store: %w", errFake("fake: backend недоступен")))},
		{"sharing violation", hrOf(0x80070020)},
		{"access denied", hrOf(0x80070005)},
		{"request timeout 426", hrOf(win32(426))},
		{"неизвестный код", hrOf(0x80070001)},
	}
	for _, tc := range notAbort {
		wrapped := fmt.Errorf("hydrate ranges: %w", fmt.Errorf("CfHydratePlaceholder: %w", tc.err))
		if avScanHydrateAborted(tc.err) {
			t.Errorf("%s: ошибка распознана как отмена, ожидается событие", tc.name)
		}
		if avScanHydrateAborted(wrapped) {
			t.Errorf("%s: завёрнутая ошибка распознана как отмена", tc.name)
		}
	}
	if got := avScanHResultOf(nil); got != 0 {
		t.Errorf("avScanHResultOf(nil) = %#x, ожидается 0", got)
	}
	if len(avScanHydrateAbortCodes) != 7 {
		t.Errorf("len(avScanHydrateAbortCodes) = %d, ожидается 7", len(avScanHydrateAbortCodes))
	}
	if uint32(hresultCancelResponseRejected) != 0x8007018e {
		t.Errorf("hresultCancelResponseRejected = %#x, ожидается 0x8007018e", uint32(hresultCancelResponseRejected))
	}
}

// TestAVScanLandHydrateFailed — спека «Неудачная гидратация требования»:
// событие C сразу, без тиков (basis=whole-file-hydration-failed,
// timeout_off=-1 timeout_len=-1, seen и land пусты); без наблюдения —
// no-op; отмена гидратации при живом наблюдении — события и счётчиков нет,
// одна Debug-запись подавления, повторный монолит ставит наблюдение заново.
func TestAVScanLandHydrateFailed(t *testing.T) {
	t.Run("живое наблюдение — событие сразу", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "fail.bin")
		wholeFileStoreSet(store, path, 0)
		hook := wholeFileLogCapture(t) // Debug: видны и Warn, и маркер
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))

		p.noteAVScanHydrateFailed(7, errFake("fake: backend недоступен"))

		if w := p.avScanSnapshotForTest(); w.Events != 1 || w.Files != 1 {
			t.Fatalf("events=%d files=%d, ожидается 1/1 (событие без тиков)", w.Events, w.Files)
		}
		if n := hook.countWarn("timeout_off=-1 timeout_len=-1 elapsed=0s on_disk=-1 events=1 files=1 basis=whole-file-hydration-failed"); n != 1 {
			t.Fatalf("Warn без фактов основы C: %v", hook.snapshotOf("FETCH_AV_STALL"))
		}
		if n := hook.count("[progress] av-stall: events=1 files=1"); n != 1 {
			t.Fatalf("маркеров = %d, ожидается 1", n)
		}
		if seen, inLand := landHold(p, 7); seen || inLand {
			t.Fatalf("после события ожидания файла не сняты: seen=%t land=%t", seen, inLand)
		}
	})

	t.Run("без наблюдения — no-op", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		hook := wholeFileLogCapture(t)
		p.noteAVScanHydrateFailed(11, errFake("fake: backend недоступен"))
		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("без наблюдения events=%d files=%d, ожидается 0/0", w.Events, w.Files)
		}
		if n := hook.count("FETCH_AV_STALL"); n != 0 {
			t.Errorf("записей FETCH_AV_STALL = %d, ожидается 0", n)
		}
		_ = store
	})

	t.Run("отмена — событие подавлено", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "cancel.bin")
		wholeFileStoreSet(store, path, 0)
		hook := wholeFileLogCapture(t) // Debug: запись подавления
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(9, 1<<20, path))

		p.noteAVScanHydrateFailed(9, hrOf(0x800703E3))

		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("после отмены events=%d files=%d, ожидается 0/0", w.Events, w.Files)
		}
		if seen, inLand := landHold(p, 9); seen || inLand {
			t.Fatalf("после отмены ожидания файла не сняты: seen=%t land=%t", seen, inLand)
		}
		if n := hook.count("av-stall: whole-file hydration canceled, event suppressed fileID=9 hresult=0x800703e3"); n != 1 {
			t.Fatalf("Debug-записей подавления = %d, ожидается 1", n)
		}
		if n := hook.count("FETCH_AV_STALL"); n != 0 {
			t.Errorf("записей FETCH_AV_STALL = %d, ожидается 0 (отмена — не событие)", n)
		}
		// Повторный монолит того же файла — новое требование: наблюдение
		// ставится заново.
		p.noteAVScan(landMono(9, 1<<20, path))
		if _, inLand := landHold(p, 9); !inLand {
			t.Fatal("повторный монолит после отмены не поставлен под наблюдение")
		}
	})
}

// TestAVScanHydrateFailedFileGone — итерация 5, D20–D22 (детерминированная
// репродукция S12p, спеки «Файл удалён во время гидратации», «По пути другая
// запись», «Проверка пути не дала ответа», «Отложенный отказ фиксируется
// наблюдением», «Наблюдение снято во время проверки»): хук C перед событием
// свежей проверкой пути снимка монолита (вне мьютекса, с потолком) убеждается,
// что файл наблюдения на месте: «пути нет» или по пути другая запись (обычная
// либо плейсхолдер с иной identity) — события нет, наблюдение снято, seen
// сохранён, Debug-запись подавления; файл на месте (identity того же FileID) —
// истинное событие C без изменений; проверка не дала ответа (access denied,
// delete pending) — событие отложено за циклом наблюдения; наблюдение, снятое
// или заменённое во время проверки, вердиктом по старому снимку не трогается.
func TestAVScanHydrateFailedFileGone(t *testing.T) {
	t.Run("файл удалён во время гидратации — события нет (S12p)", func(t *testing.T) {
		for i, goneErr := range landNotFoundErrors("s12p.bin") {
			t.Run(fmt.Sprintf("форма %d", i), func(t *testing.T) {
				p, _, store, _, _ := newFetchTestProvider(t)
				fc := newFakeClock(time.Now())
				p.clock = fc
				path := localJoin(p.root, "s12p.bin")
				wholeFileStoreSet(store, path, 0) // посадка 0
				p.WithAVScanStateFile(filepath.Join(t.TempDir(), AVScanStateName))
				hook := wholeFileLogCapture(t)
				t.Cleanup(p.avScan.stopLanding)
				p.noteAVScan(landMono(7, 1<<20, path))

				base := standardOfCallsSnapshot(store)
				landTicks(t, p, fc, store, base, 1) // один тик: замер посадки 0
				store.mu.Lock()
				store.standardOfErr = map[string]error{path: goneErr} // файл удалён во время гидратации
				delete(store.standard, path)
				store.mu.Unlock()
				p.noteAVScanHydrateFailed(7, hrOf(0x80070185))

				if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
					t.Fatalf("events=%d files=%d, ожидается 0/0 (файл удалён — события нет)", w.Events, w.Files)
				}
				if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
					t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
				}
				if n := hook.count("[progress] av-stall:"); n != 0 {
					t.Errorf("маркеров = %d, ожидается 0", n)
				}
				seen, inLand := landHold(p, 7)
				if !seen || inLand {
					t.Errorf("ожидания файла: seen=%t land=%t, ожидается true/false (seen сохранён, наблюдение снято)", seen, inLand)
				}
				if n := hook.count("av-stall: whole-file hydration failed, event suppressed fileID=7 reason=path-gone hresult=0x80070185"); n != 1 {
					t.Errorf("Debug-записей подавления (path-gone) = %d, ожидается 1 (%v)", n, hook.snapshotOf("event suppressed"))
				}
				if n := hook.count("event deferred"); n != 0 {
					t.Errorf("Debug-записей отложения = %d, ожидается 0", n)
				}
				if n := hook.count("av-stall: landing watch dropped"); n != 0 {
					t.Errorf("Debug-записей снятия тиком = %d, ожидается 0", n)
				}
				if _, err := os.Stat(p.avScan.stateFile); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("файла состояния быть не должно (событий нет), os.Stat = %v", err)
				}
			})
		}
	})

	t.Run("по пути обычная запись", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "repl-real.bin")
		wholeFileStoreSet(store, path, 0)
		p.WithAVScanStateFile(filepath.Join(t.TempDir(), AVScanStateName))
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))

		base := standardOfCallsSnapshot(store)
		landTicks(t, p, fc, store, base, 1) // один тик: замер посадки 0
		store.mu.Lock()
		store.localReal[path] = true // по пути теперь обычная запись
		delete(store.standard, path)
		store.mu.Unlock()
		p.noteAVScanHydrateFailed(7, hrOf(0x80070185))

		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("events=%d files=%d, ожидается 0/0 (по пути другая запись — события нет)", w.Events, w.Files)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
		}
		if n := hook.count("[progress] av-stall:"); n != 0 {
			t.Errorf("маркеров = %d, ожидается 0", n)
		}
		seen, inLand := landHold(p, 7)
		if !seen || inLand {
			t.Errorf("ожидания файла: seen=%t land=%t, ожидается true/false", seen, inLand)
		}
		if n := hook.count("av-stall: whole-file hydration failed, event suppressed fileID=7 reason=file-replaced hresult=0x80070185"); n != 1 {
			t.Errorf("Debug-записей подавления (file-replaced) = %d, ожидается 1 (%v)", n, hook.snapshotOf("event suppressed"))
		}
		if n := hook.count("event deferred"); n != 0 {
			t.Errorf("Debug-записей отложения = %d, ожидается 0", n)
		}
		if n := hook.count("av-stall: landing watch dropped"); n != 0 {
			t.Errorf("Debug-записей снятия тиком = %d, ожидается 0", n)
		}
		if _, err := os.Stat(p.avScan.stateFile); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("файла состояния быть не должно (событий нет), os.Stat = %v", err)
		}
	})

	t.Run("по пути другой плейсхолдер", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "repl-ph.bin")
		wholeFileStoreSet(store, path, 0)
		p.WithAVScanStateFile(filepath.Join(t.TempDir(), AVScanStateName))
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))

		base := standardOfCallsSnapshot(store)
		landTicks(t, p, fc, store, base, 1) // один тик: замер посадки 0
		landSetIdentity(store, path, 8)     // по пути плейсхолдер с иной identity
		p.noteAVScanHydrateFailed(7, hrOf(0x80070185))

		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("events=%d files=%d, ожидается 0/0 (по пути другой плейсхолдер — события нет)", w.Events, w.Files)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
		}
		if n := hook.count("[progress] av-stall:"); n != 0 {
			t.Errorf("маркеров = %d, ожидается 0", n)
		}
		seen, inLand := landHold(p, 7)
		if !seen || inLand {
			t.Errorf("ожидания файла: seen=%t land=%t, ожидается true/false", seen, inLand)
		}
		if n := hook.count("av-stall: whole-file hydration failed, event suppressed fileID=7 reason=file-replaced hresult=0x80070185"); n != 1 {
			t.Errorf("Debug-записей подавления (file-replaced) = %d, ожидается 1 (%v)", n, hook.snapshotOf("event suppressed"))
		}
		if n := hook.count("event deferred"); n != 0 {
			t.Errorf("Debug-записей отложения = %d, ожидается 0", n)
		}
		if n := hook.count("av-stall: landing watch dropped"); n != 0 {
			t.Errorf("Debug-записей снятия тиком = %d, ожидается 0", n)
		}
		if _, err := os.Stat(p.avScan.stateFile); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("файла состояния быть не должно (событий нет), os.Stat = %v", err)
		}
	})

	// Контроль (зелёный до и после итерации 5): файл наблюдения на месте —
	// плейсхолдер с identity того же FileID — истинное событие C сразу,
	// дословный текст прежний (on_disk=-1 — замеров тика не было).
	t.Run("по пути тот же плейсхолдер", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "same-id-hook.bin")
		wholeFileStoreSet(store, path, 0)
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))

		landSetIdentity(store, path, 7) // по пути плейсхолдер с той же identity
		p.noteAVScanHydrateFailed(7, hrOf(0x80070185))

		if w := p.avScanSnapshotForTest(); w.Events != 1 || w.Files != 1 {
			t.Fatalf("events=%d files=%d, ожидается 1/1 (файл на месте — истинное событие C)", w.Events, w.Files)
		}
		if n := hook.countWarn("timeout_off=-1 timeout_len=-1 elapsed=0s on_disk=-1 events=1 files=1 basis=whole-file-hydration-failed"); n != 1 {
			t.Fatalf("Warn без фактов основы C: %v", hook.snapshotOf("FETCH_AV_STALL"))
		}
		if n := hook.count("[progress] av-stall: events=1 files=1"); n != 1 {
			t.Errorf("маркеров = %d, ожидается 1", n)
		}
		if seen, inLand := landHold(p, 7); seen || inLand {
			t.Errorf("после события ожидания файла не сняты: seen=%t land=%t", seen, inLand)
		}
		if n := hook.count("event suppressed"); n != 0 {
			t.Errorf("Debug-записей подавления = %d, ожидается 0", n)
		}
		if n := hook.count("event deferred"); n != 0 {
			t.Errorf("Debug-записей отложения = %d, ожидается 0", n)
		}
	})

	// deferredSetup — общее начало продолжений «отложено»: проверка пути хука
	// отвечает access denied (delete pending) — событие отложено, наблюдение
	// живёт, решение за циклом наблюдения (D21).
	deferredSetup := func(t *testing.T) (*Provider, *fakeStore, *logCapture, string, *fakeClock) {
		t.Helper()
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "deferred.bin")
		wholeFileStoreSet(store, path, 0)
		store.mu.Lock()
		store.standardOfErr = map[string]error{path: fmt.Errorf("open %s: %w", path, windows.ERROR_ACCESS_DENIED)}
		store.mu.Unlock()
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))
		p.noteAVScanHydrateFailed(7, hrOf(0x80070185))
		if n := hook.count("av-stall: whole-file hydration failed, event deferred fileID=7"); n != 1 {
			t.Fatalf("начало: Debug-записей отложения = %d, ожидается 1 (%v)", n, hook.snapshotOf("event deferred"))
		}
		if _, inLand := landHold(p, 7); !inLand {
			t.Fatal("начало: наблюдение снято (проверка не дала ответа — наблюдение живёт)")
		}
		return p, store, hook, path, fc
	}

	t.Run("проверка не дала ответа — событие отложено", func(t *testing.T) {
		p, _, hook, _, _ := deferredSetup(t)
		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("events=%d files=%d, ожидается 0/0 (событие сразу не фиксируется)", w.Events, w.Files)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
		}
		if n := hook.count("[progress] av-stall:"); n != 0 {
			t.Errorf("маркеров = %d, ожидается 0", n)
		}
		if n := hook.count("av-stall: whole-file hydration failed, event deferred fileID=7 hresult=0x80070185"); n != 1 {
			t.Errorf("Debug-записей отложения = %d, ожидается 1 (%v)", n, hook.snapshotOf("event deferred"))
		}
		if n := hook.count("event suppressed"); n != 0 {
			t.Errorf("Debug-записей подавления = %d, ожидается 0", n)
		}
	})

	t.Run("отложено: путь исчез — тик снимает без события", func(t *testing.T) {
		p, store, hook, path, fc := deferredSetup(t)
		store.mu.Lock()
		store.standardOfErr = map[string]error{path: landNotFoundErrors(path)[0]}
		delete(store.standard, path)
		store.mu.Unlock()
		base := standardOfCallsSnapshot(store)
		landTicks(t, p, fc, store, base, 1) // один тик: снятие по «пути нет»
		if _, inLand := landHold(p, 7); inLand {
			t.Fatal("наблюдение по пути «пути нет» не снято")
		}
		if n := hook.count("av-stall: landing watch dropped, file gone fileID=7"); n != 1 {
			t.Errorf("Debug-записей снятия = %d, ожидается 1", n)
		}
		landIdleTicks(fc, 35)
		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Errorf("events=%d files=%d, ожидается 0/0", w.Events, w.Files)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
		}
	})

	t.Run("отложено: замер восстановился — основа B на 30-м тике", func(t *testing.T) {
		p, store, hook, path, fc := deferredSetup(t)
		// Отложенный отказ не теряется: наблюдение продолжает мерить, и по
		// успешному замеру тика решения фиксируется основа B (симметрия D18).
		store.mu.Lock()
		delete(store.standardOfErr, path)
		store.mu.Unlock()
		wholeFileStoreSet(store, path, 0) // посадки нет
		base := standardOfCallsSnapshot(store)
		landTicks(t, p, fc, store, base, int(AVScanLandGrace/AVScanLandPoll)) // 30 тиков
		waitFor(t, func() bool { return hook.countWarn("FETCH_AV_STALL") == 1 })
		if n := hook.countWarn("timeout_off=-1 timeout_len=-1 elapsed=30s on_disk=0 events=1 files=1 basis=whole-file-fetch-answered-no-landing"); n != 1 {
			t.Fatalf("Warn без фактов основы B (отложенный отказ не потерян): %v", hook.snapshotOf("FETCH_AV_STALL"))
		}
	})

	t.Run("наблюдение снято во время проверки", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "stop-probe.bin")
		wholeFileStoreSet(store, path, 0)
		bs := &landBlockingStore{fakeStore: store, entered: make(chan struct{}), release: make(chan struct{})}
		p.store = bs
		p.WithAVScanStateFile(filepath.Join(t.TempDir(), AVScanStateName))
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))

		done := make(chan struct{})
		go func() {
			p.noteAVScanHydrateFailed(7, hrOf(0x80070185))
			close(done)
		}()
		select {
		case <-bs.entered: // проверка вошла в STANDARD-запрос и блокируется
		case <-time.After(3 * time.Second):
			t.Fatal("проверка пути не вошла в STANDARD-запрос за 3s")
		}
		p.avScan.stopLanding() // наблюдение снято во время проверки
		close(bs.release)      // замер завершается
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("хук C не вернулся за 3s")
		}
		landWaitWG(t, p, "наблюдение снято во время проверки")
		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Errorf("events=%d files=%d, ожидается 0/0 (наблюдение снято — вердикт не применяется)", w.Events, w.Files)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
		}
		if n := hook.count("av-stall: whole-file hydration failed, event suppressed"); n != 0 {
			t.Errorf("Debug-записей подавления = %d, ожидается 0", n)
		}
		if n := hook.count("av-stall: whole-file hydration failed, event deferred"); n != 0 {
			t.Errorf("Debug-записей отложения = %d, ожидается 0", n)
		}
	})

	t.Run("запись заменена во время проверки", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		gonePath := localJoin(p.root, "repl-probe-gone.bin")
		livePath := localJoin(p.root, "repl-probe-live.bin")
		wholeFileStoreSet(store, gonePath, 0)
		wholeFileStoreSet(store, livePath, 0)
		bs := &landBlockingStore{fakeStore: store, entered: make(chan struct{}), release: make(chan struct{})}
		p.store = bs
		p.WithAVScanStateFile(filepath.Join(t.TempDir(), AVScanStateName))
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, gonePath))

		done := make(chan struct{})
		go func() {
			p.noteAVScanHydrateFailed(7, hrOf(0x80070185))
			close(done)
		}()
		select {
		case <-bs.entered: // проверка вошла в STANDARD-запрос по прежнему пути
		case <-time.After(3 * time.Second):
			t.Fatal("проверка пути не вошла в STANDARD-запрос за 3s")
		}
		p.noteAVScan(landMono(7, 1<<20, livePath)) // повторный монолит заменяет запись во время проверки
		close(bs.release)                          // замер завершается
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("хук C не вернулся за 3s")
		}
		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Errorf("events=%d files=%d, ожидается 0/0 (вердикт по старому снимку новое наблюдение не трогает)", w.Events, w.Files)
		}
		if n := hook.count("av-stall: whole-file hydration failed"); n != 0 {
			t.Errorf("Debug-записей хука = %d, ожидается 0", n)
		}
		seen, inLand := landHold(p, 7)
		if !inLand || !seen {
			t.Errorf("новое наблюдение: seen=%t land=%t, ожидается true/true", seen, inLand)
		}
		p.avScan.stopLanding()
		landWaitWG(t, p, "запись заменена во время проверки")
	})
}

// TestAVScanMeasureTimeout — итерация 5, D24 (спека «Замер посадки ограничен
// по времени»): STANDARD-запрос по записи в pending-delete блокируется в
// CreateFile (U19) — замер посадки тика и проверка пути хука C ограничены
// потолком p.stateQueryTimeout (50 мс, как ingest_test.go): зависший замер не
// держит цикл наблюдения (одна горутина на все наблюдения — остальные файлы
// меряются) и исполнителя гидратации. Останов между замерами — выход без
// применения: остальные файлы не меряются, Stop не ждёт зависших замеров.
// Истечение потолка — errStateQueryTimeout:
// для тика это «замер иного рода» (Wait и первая Debug-запись measure failed,
// D19 — одна на наблюдение), для хука C — avScanFileUnknown (событие
// отложено). Поздний результат зависшего запроса отбрасывается.
func TestAVScanMeasureTimeout(t *testing.T) {
	t.Run("тик: замер завис — наблюдение живо, остальные файлы меряются", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		p.stateQueryTimeout = 50 * time.Millisecond
		pathA := localJoin(p.root, "stuck-a.bin")
		pathB := localJoin(p.root, "next-b.bin")
		wholeFileStoreSet(store, pathA, 0) // посадка 0 по обоим путям
		wholeFileStoreSet(store, pathB, 0)
		bs := newLandBlockingPathStore(store, pathA) // путь A — блокируется
		p.store = bs
		hook := wholeFileLogCapture(t)
		t.Cleanup(func() {
			bs.closeRelease()
			p.avScan.stopLanding()
		})
		p.noteAVScan(landMono(7, 1<<20, pathA))
		p.noteAVScan(landMono(8, 1<<20, pathB))

		// Один тик: замер пути A зависает, пути B проходит — цикл не стоит.
		fc.advance(AVScanLandPoll)
		select {
		case <-bs.entered:
		case <-time.After(3 * time.Second):
			t.Fatal("тик не вошёл в STANDARD-запрос зависшего пути за 3s")
		}
		waitFor(t, func() bool {
			return hook.count("av-stall: landing watch measure failed fileID=7 err=cfprovider: state query timed out") == 1
		})
		if n := hook.count("av-stall: landing watch measure failed"); n != 1 {
			t.Fatalf("Debug-записей отказа замера = %d, ожидается 1", n)
		}
		if w := p.avScanSnapshotForTest(); w.Events != 0 {
			t.Fatalf("events=%d, ожидается 0 (истечение потолка — не событие)", w.Events)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
		}
		if _, inLand := landHold(p, 7); !inLand {
			t.Error("наблюдение зависшего файла снято")
		}
		if _, inLand := landHold(p, 8); !inLand {
			t.Error("наблюдение второго файла снято")
		}
		p.avScan.mu.Lock()
		onDisk7 := p.avScan.land[7].onDisk
		onDisk8 := p.avScan.land[8].onDisk
		p.avScan.mu.Unlock()
		if onDisk7 != -1 {
			t.Errorf("land[7].onDisk = %d, ожидается -1 (замера не было)", onDisk7)
		}
		if onDisk8 != 0 {
			t.Errorf("land[8].onDisk = %d, ожидается 0 (замер второго файла прошёл — зависший не остановил цикл)", onDisk8)
		}
		if got := standardOfCallsSnapshot(store); got != 1 {
			t.Errorf("замеров дошло до store = %d, ожидается 1 (зависший запрос до store не дошёл)", got)
		}

		// Выпуск: поздний запрос доходит до store — результат отброшен
		// (канал с буфером 1: avScanMeasureOf уже вернул таймаут).
		bs.closeRelease()
		waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= 2 })
		time.Sleep(20 * time.Millisecond)
		p.avScan.mu.Lock()
		onDisk7 = p.avScan.land[7].onDisk
		p.avScan.mu.Unlock()
		if onDisk7 != -1 {
			t.Errorf("поздний результат применён: land[7].onDisk = %d, ожидается -1", onDisk7)
		}
		if n := hook.count("av-stall: landing watch measure failed"); n != 1 {
			t.Errorf("Debug-записей отказа замера = %d, ожидается 1", n)
		}

		// Следующий тик: путь A блокируется снова — таймаут БЕЗ новой
		// Debug-записи (failNoted: первая на наблюдение), путь B замерен.
		bs.blockAgain()
		fc.advance(AVScanLandPoll)
		waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= 3 })
		time.Sleep(100 * time.Millisecond)
		if n := hook.count("av-stall: landing watch measure failed"); n != 1 {
			t.Errorf("Debug-записей отказа замера = %d, ожидается 1 (failNoted — одна на наблюдение)", n)
		}
		p.avScan.mu.Lock()
		onDisk8 = p.avScan.land[8].onDisk
		p.avScan.mu.Unlock()
		if onDisk8 != 0 {
			t.Errorf("land[8].onDisk = %d, ожидается 0 (путь B замерен)", onDisk8)
		}
		if _, inLand := landHold(p, 7); !inLand {
			t.Error("наблюдение файла 7 снято")
		}
		if _, inLand := landHold(p, 8); !inLand {
			t.Error("наблюдение файла 8 снято")
		}
		if w := p.avScanSnapshotForTest(); w.Events != 0 {
			t.Errorf("events=%d, ожидается 0", w.Events)
		}
	})

	t.Run("тик: останов между замерами — остальные файлы не меряются", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now()) // часы фиктивные: собственный тик цикла (через 1 с) не мешает
		p.clock = fc
		pathA := localJoin(p.root, "stop-a.bin")
		pathB := localJoin(p.root, "stop-b.bin")
		wholeFileStoreSet(store, pathA, 0) // посадка 0 по обоим путям
		wholeFileStoreSet(store, pathB, 0)
		bs := &landBlockingStore{fakeStore: store, entered: make(chan struct{}), release: make(chan struct{})}
		p.store = bs
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, pathA))
		p.noteAVScan(landMono(8, 1<<20, pathB))

		// Один тик по каналу останова: первый замер зависает, затем — Stop и
		// выпуск зависшего. Порядок проб из карты случайный, поэтому проверка
		// по счётчику: до store должен дойти ровно один замер (зависший) —
		// второй файл после останова не меряется.
		stop := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			p.avScanLandTick(stop)
		}()
		select {
		case <-bs.entered:
		case <-time.After(3 * time.Second):
			t.Fatal("тик не вошёл в STANDARD-запрос зависшего пути за 3s")
		}
		close(stop)
		close(bs.release)
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("тик не завершился за 3s после останова")
		}
		time.Sleep(50 * time.Millisecond)
		if got := standardOfCallsSnapshot(store); got != 1 {
			t.Errorf("замеров дошло до store = %d, ожидается 1 (после останова тик не меряет остальные файлы)", got)
		}
		if n := hook.count("av-stall:"); n != 0 {
			t.Errorf("Debug-записей av-stall = %d, ожидается 0 (тик не применялся)", n)
		}
		if w := p.avScanSnapshotForTest(); w.Events != 0 {
			t.Errorf("events=%d, ожидается 0", w.Events)
		}
	})

	t.Run("хук C: проверка зависла — событие отложено", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		p.stateQueryTimeout = 50 * time.Millisecond
		path := localJoin(p.root, "stuck-hook.bin")
		wholeFileStoreSet(store, path, 0) // посадка 0
		bs := newLandBlockingPathStore(store, path)
		p.store = bs
		hook := wholeFileLogCapture(t)
		t.Cleanup(func() {
			bs.closeRelease()
			p.avScan.stopLanding()
		})
		p.noteAVScan(landMono(7, 1<<20, path)) // монолит; тика нет

		// Проверка пути хука зависает в STANDARD-запросе: хук вернулся не
		// раньше потолка (50 мс) и не позже 3 с.
		start := time.Now()
		p.noteAVScanHydrateFailed(7, hrOf(0x80070185))
		dur := time.Since(start)
		if dur < 50*time.Millisecond {
			t.Errorf("хук вернулся через %s, ожидается не раньше потолка 50ms", dur)
		}
		if dur > 3*time.Second {
			t.Errorf("хук вернулся через %s, ожидается не позже 3s (потолок 50ms)", dur)
		}
		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("events=%d files=%d, ожидается 0/0 (проверка не дала ответа — событие отложено)", w.Events, w.Files)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
		}
		if n := hook.count("[progress] av-stall:"); n != 0 {
			t.Errorf("маркеров = %d, ожидается 0", n)
		}
		if _, inLand := landHold(p, 7); !inLand {
			t.Fatal("наблюдение снято (проверка не дала ответа — наблюдение живёт)")
		}
		if n := hook.count("av-stall: whole-file hydration failed, event deferred fileID=7 hresult=0x80070185 err=cfprovider: state query timed out"); n != 1 {
			t.Fatalf("Debug-записей отложения = %d, ожидается 1 (%v)", n, hook.snapshotOf("event deferred"))
		}
		if n := hook.count("event suppressed"); n != 0 {
			t.Errorf("Debug-записей подавления = %d, ожидается 0", n)
		}

		// Выпуск зависшего запроса; затем путь исчезает — тик снимает
		// наблюдение без события (отложенный отказ не потерян).
		bs.closeRelease()
		waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= 1 }) // поздний запрос дошёл до store
		store.mu.Lock()
		store.standardOfErr = map[string]error{path: landNotFoundErrors(path)[0]}
		delete(store.standard, path)
		store.mu.Unlock()
		base := standardOfCallsSnapshot(store)
		landTicks(t, p, fc, store, base, 1)
		if n := hook.count("av-stall: landing watch dropped, file gone fileID=7"); n != 1 {
			t.Errorf("Debug-записей снятия = %d, ожидается 1", n)
		}
		if w := p.avScanSnapshotForTest(); w.Events != 0 {
			t.Errorf("events=%d, ожидается 0", w.Events)
		}
	})
}

// TestRunWholeFileHydrateErrNotifiesAVScan — хук исхода гидратации
// (задача 10.4, спека «Неудачная гидратация требования»): result=err с
// кодом вне таблицы — Warn FETCH_WHOLE_FILE предшествует Warn
// FETCH_AV_STALL основы C; result=err с каждым кодом отмены
// avScanHydrateAbortCodes — Warn result=err записан уровнем Warn,
// Debug-запись подавления есть, FETCH_AV_STALL и маркера нет, счётчики
// нулевые; result=ok и посадка — FETCH_AV_STALL нет. Тест через очередь
// задач: в тест-сборке с тегом nowholefile постановка отключена — скип;
// сам хук и различитель отмены под тегом остаются покрыты прямыми тестами
// TestAVScanLandHydrateFailed и TestAVScanHydrateAborted (без постановки
// задачи).
func TestRunWholeFileHydrateErrNotifiesAVScan(t *testing.T) {
	requireWholeFileHydration(t)
	const size = int64(1 << 20)

	runTask := func(t *testing.T, hydrateErr error) (*Provider, *fakeStore, *logCapture) {
		t.Helper()
		p, backend, store, idx, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		data := patternBytes(int(size))
		backend.files["/hook.bin"] = data
		if err := idx.Put(33, "/hook.bin"); err != nil {
			t.Fatalf("idx put: %v", err)
		}
		path := localJoin(p.root, "hook.bin")
		store.mu.Lock()
		store.stats = map[string]fakeStat{path: {size: size}}
		store.mu.Unlock()
		wholeFileStoreSet(store, path, 0) // посадки нет — задача дойдёт до Hydrate
		if hydrateErr != nil {
			store.mu.Lock()
			store.hydrateErrs = map[string]error{path: hydrateErr}
			store.mu.Unlock()
		}
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)

		handleFetchData(context.Background(), p, wholeFileJob(33, size, path))
		task := wholeFileDrain(t, p)
		done := wholeFileRunAsync(p, context.Background(), make(chan struct{}), task)
		// Тики на общих часах: каждый тик потребляет ровно один из двух
		// таймеров (наблюдение посадки или задача) — ровно один замер.
		base := standardOfCallsSnapshot(store)
		for i := 0; i < 40 && len(store.hydrateCalls()) == 0; i++ {
			fc.advance(wholeFileSettlePoll)
			want := base + i + 1
			waitFor(t, func() bool { return standardOfCallsSnapshot(store) >= want })
		}
		waitFor(t, func() bool { return len(store.hydrateCalls()) == 1 })
		wholeFileWaitDone(t, done)
		return p, store, hook
	}

	t.Run("err — событие за записью result=err", func(t *testing.T) {
		p, _, hook := runTask(t, errFake("fake: backend недоступен"))
		// "result=err waited=" — только запись FETCH_WHOLE_FILE: note= записи
		// FETCH_AV_STALL тоже содержит "result=err" (ссылка на предыдущую).
		if levels := wholeFileLogLevels(hook, "result=err waited="); len(levels) != 1 || levels[0] != logrus.WarnLevel {
			t.Fatalf("уровень записи result=err = %v, ожидается [Warn]", levels)
		}
		// Порядок: Warn result=err предшествует Warn FETCH_AV_STALL (ссылка
		// note= на «предшествующую запись»).
		hook.mu.Lock()
		idxErr, idxStall := -1, -1
		for i, m := range hook.messages {
			if idxErr < 0 && strings.Contains(m, "FETCH_WHOLE_FILE") && strings.Contains(m, "result=err") {
				idxErr = i
			}
			if idxStall < 0 && strings.Contains(m, "FETCH_AV_STALL") {
				idxStall = i
			}
		}
		hook.mu.Unlock()
		if idxErr < 0 || idxStall < 0 || idxErr > idxStall {
			t.Fatalf("порядок записей нарушен: result=err@%d, FETCH_AV_STALL@%d", idxErr, idxStall)
		}
		if n := hook.countWarn("basis=whole-file-hydration-failed"); n != 1 {
			t.Fatalf("Warn FETCH_AV_STALL основы C = %d, ожидается 1", n)
		}
		if w := p.avScanSnapshotForTest(); w.Events != 1 || w.Files != 1 {
			t.Fatalf("events=%d files=%d, ожидается 1/1", w.Events, w.Files)
		}
	})

	codes := make([]uint32, 0, len(avScanHydrateAbortCodes))
	for code := range avScanHydrateAbortCodes {
		codes = append(codes, code)
	}
	for _, code := range codes {
		t.Run(fmt.Sprintf("cancel %#x", code), func(t *testing.T) {
			p, _, hook := runTask(t, hrOf(code))
			if levels := wholeFileLogLevels(hook, "result=err waited="); len(levels) != 1 || levels[0] != logrus.WarnLevel {
				t.Fatalf("уровень записи result=err = %v, ожидается [Warn]", levels)
			}
			if n := hook.count("av-stall: whole-file hydration canceled, event suppressed fileID=33"); n != 1 {
				t.Fatalf("Debug-записей подавления = %d, ожидается 1", n)
			}
			if n := hook.count("FETCH_AV_STALL"); n != 0 {
				t.Errorf("записей FETCH_AV_STALL = %d, ожидается 0 (отмена — не событие)", n)
			}
			if n := hook.count("[progress] av-stall:"); n != 0 {
				t.Errorf("маркеров = %d, ожидается 0", n)
			}
			if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
				t.Errorf("events=%d files=%d, ожидается 0/0", w.Events, w.Files)
			}
		})
	}

	t.Run("ok и посадка — события нет", func(t *testing.T) {
		p, store, hook := runTask(t, nil)
		if n := hook.count("result=ok"); n != 1 {
			t.Fatalf("записей result=ok = %d, ожидается 1", n)
		}
		// Посадка: следующий тик наблюдения снимает файл без события.
		path := localJoin(p.root, "hook.bin")
		wholeFileOnDiskSet(store, path, size)
		fc := p.clock.(*fakeClock)
		for i := 0; i < 5; i++ {
			fc.advance(AVScanLandPoll)
			time.Sleep(2 * time.Millisecond)
			if _, inLand := landHold(p, 33); !inLand {
				break
			}
		}
		if _, inLand := landHold(p, 33); inLand {
			t.Fatal("посадка не сняла наблюдение")
		}
		if n := hook.count("FETCH_AV_STALL"); n != 0 {
			t.Errorf("записей FETCH_AV_STALL = %d, ожидается 0", n)
		}
		if w := p.avScanSnapshotForTest(); w.Events != 0 {
			t.Errorf("events=%d, ожидается 0", w.Events)
		}
	})
}

// TestAVScanLandOneRequirementOneEvent — инвариант I2 «одно требование —
// одно событие»: событие по отсутствию посадки → отвергнутая джоба
// 0x8007018e того же файла второго события не даёт; событие по паре →
// наблюдение снято, тики за AVScanLandGrace второго события не дают.
func TestAVScanLandOneRequirementOneEvent(t *testing.T) {
	t.Run("нет посадки, затем отвергнутая джоба", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "one.bin")
		wholeFileStoreSet(store, path, 0)
		hook := landInfoHook(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))

		base := standardOfCallsSnapshot(store)
		landTicks(t, p, fc, store, base, int(AVScanLandGrace/AVScanLandPoll))
		waitFor(t, func() bool { return hook.countWarn("FETCH_AV_STALL") == 1 })
		if w := p.avScanSnapshotForTest(); w.Events != 1 {
			t.Fatalf("после 30 тиков events=%d, ожидается 1", w.Events)
		}
		// Отвергнутая джоба того же файла: seen снят событием B — пара
		// невозможна, второго события нет.
		p.noteAVScan(landReject(7))
		if w := p.avScanSnapshotForTest(); w.Events != 1 {
			t.Fatalf("после отвергнутой джобы events=%d, ожидается 1", w.Events)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 1 {
			t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 1", n)
		}
	})

	t.Run("пара, затем тики без события", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "pair.bin")
		wholeFileStoreSet(store, path, 0)
		hook := landInfoHook(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))
		p.noteAVScan(landReject(7))
		// Итерация 6: пара ставится в реестр подтверждения — событие
		// фиксирует тик цикла наблюдения, не воркер FETCH.
		if w := p.avScanSnapshotForTest(); w.Events != 0 {
			t.Fatalf("после пары events=%d, ожидается 0 (событие фиксирует тик)", w.Events)
		}
		if _, inLand := landHold(p, 7); inLand {
			t.Fatal("после пары наблюдение посадки не снято")
		}
		landTickDone(t, p, fc)
		if w := p.avScanSnapshotForTest(); w.Events != 1 {
			t.Fatalf("после тика events=%d, ожидается 1", w.Events)
		}
		// Тики за льготный период: файла в реестре нет — замеров и событий нет.
		landIdleTicks(fc, int(AVScanLandGrace/AVScanLandPoll)+2)
		if w := p.avScanSnapshotForTest(); w.Events != 1 {
			t.Fatalf("после тиков events=%d, ожидается 1 (второго события нет)", w.Events)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 1 {
			t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 1", n)
		}
	})
}

// TestAVScanLandWatchLimit — спека «Потолок числа файлов»: 256 файлов под
// наблюдением, монолит 257-го не ставится (len(land) == 256), парная
// основа для него сохраняется — отвергнутая джоба даёт событие основы A
// (итерация 6: тиком подтверждения пары — путь 257-го файла замеряется).
func TestAVScanLandWatchLimit(t *testing.T) {
	p, _, store, _, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	p.clock = fc
	const size = int64(1 << 20)
	// Пути 256 файлов не регистрируются (замеры тика отвечают отказом —
	// наблюдения пережидают его в Wait), реестр — только постановкой.
	for i := uint64(1); i <= AVScanLandWatchLimit; i++ {
		p.noteAVScan(landMono(i, size, localJoin(p.root, fmt.Sprintf("lim%d.bin", i))))
	}
	p.avScan.mu.Lock()
	got := len(p.avScan.land)
	p.avScan.mu.Unlock()
	if got != int(AVScanLandWatchLimit) {
		t.Fatalf("len(land) = %d, ожидается %d", got, AVScanLandWatchLimit)
	}
	// 257-й монолит: сверх потолка наблюдение не ставится.
	overPath := localJoin(p.root, "lim-over.bin")
	wholeFileStoreSet(store, overPath, 0) // путь замера пары 257-го файла
	p.noteAVScan(landMono(1000, size, overPath))
	p.avScan.mu.Lock()
	got = len(p.avScan.land)
	_, seenOver := p.avScan.seen[1000]
	_, landOver := p.avScan.land[1000]
	p.avScan.mu.Unlock()
	if got != int(AVScanLandWatchLimit) || landOver {
		t.Fatalf("после 257-го монолита len(land) = %d (файл 1000: land=%t), ожидается %d/false", got, landOver, AVScanLandWatchLimit)
	}
	if !seenOver {
		t.Fatal("монолит 257-го файла не запомнен — парная основа потеряна")
	}
	// Парная основа для 257-го жива: отвергнутая джоба ставит пару, событие
	// фиксирует тик подтверждения (итерация 6).
	hook := landInfoHook(t)
	t.Cleanup(p.avScan.stopLanding)
	p.noteAVScan(landReject(1000))
	if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
		t.Fatalf("после отвергнутой джобы events=%d files=%d, ожидается 0/0 (событие фиксирует тик)", w.Events, w.Files)
	}
	landTickDone(t, p, fc)
	if w := p.avScanSnapshotForTest(); w.Events != 1 || w.Files != 1 {
		t.Fatalf("после тика events=%d files=%d, ожидается 1/1 (пара 257-го файла)", w.Events, w.Files)
	}
	if n := hook.countWarn("basis=whole-file-fetch-answered-then-request-timeout"); n != 1 {
		t.Errorf("Warn основы A = %d, ожидается 1", n)
	}
}

// TestAVScanLandMaxAgeAndNotPlaceholder — спеки «Возраст наблюдения» и
// «Запись перестала быть плейсхолдером»: рост каждый тик в течение
// AVScanLandMaxAge + 1 тик — снято без события (потолок снимает запись даже
// при росте); путь стал обычным файлом — снято без события.
func TestAVScanLandMaxAgeAndNotPlaceholder(t *testing.T) {
	t.Run("возраст достиг потолка", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		const size = int64(1) << 30
		path := localJoin(p.root, "old.bin")
		wholeFileStoreSet(store, path, 1<<20)
		hook := landInfoHook(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, size, path))

		base := standardOfCallsSnapshot(store)
		ticks := int(AVScanLandMaxAge / AVScanLandPoll) // 600
		for i := 1; i <= ticks; i++ {
			wholeFileOnDiskSet(store, path, int64(i)*(1<<20)) // рост, но меньше размера
			landTicks(t, p, fc, store, base+i-1, 1)
			if w := p.avScanSnapshotForTest(); w.Events != 0 {
				t.Fatalf("тик %d: events=%d, ожидается 0", i, w.Events)
			}
			if i == ticks {
				// Возраст достиг потолка: снято без события, несмотря на рост.
				if _, inLand := landHold(p, 7); inLand {
					t.Fatalf("тик %d: наблюдение не снято по возрасту", i)
				}
			}
		}
		// Тик по пустому реестру: замеров больше нет, цикл завершается.
		fc.advance(AVScanLandPoll)
		waitFor(t, func() bool {
			p.avScan.mu.Lock()
			defer p.avScan.mu.Unlock()
			return p.avScan.landStop == nil
		})
		if got := standardOfCallsSnapshot(store); got != base+ticks {
			t.Errorf("замеров = %d, ожидается %d (после снятия замеров нет)", got, base+ticks)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 0 (снято без события)", n)
		}
	})

	t.Run("запись перестала быть плейсхолдером", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "real.bin")
		store.mu.Lock()
		store.localReal = map[string]bool{path: true}
		store.mu.Unlock()
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))

		base := standardOfCallsSnapshot(store)
		landTicks(t, p, fc, store, base, 1)
		if _, inLand := landHold(p, 7); inLand {
			t.Fatal("наблюдение не снято: запись не плейсхолдер")
		}
		if w := p.avScanSnapshotForTest(); w.Events != 0 {
			t.Errorf("events=%d, ожидается 0 (снято без события)", w.Events)
		}
	})
}

// TestAVScanLandStallTextGolden — дословные тексты Warn-записи основ B и C
// (design.md «Формат записи», золотые строки).
func TestAVScanLandStallTextGolden(t *testing.T) {
	root := `C:\Users\u\AgioDrive`
	remedy := `remedy="the engine must hydrate whole-file requirements itself (FETCH_WHOLE_FILE in the serve log); if the events persist, add a Defender exclusion for C:\Users\u\AgioDrive"`
	gotB := avScanStallText(avScanStallRecord{fileID: 7, fsPath: root + `\doc.bin`,
		size: 1 << 20, monolithLen: 1 << 20, timeoutOff: -1, timeoutLen: -1, onDisk: 0,
		elapsed: 30 * time.Second, events: 1, files: 1,
		basis: avScanBasisNoLanding, note: avScanNoteNoLanding, root: root})
	wantB := `FETCH_AV_STALL fileID=7 path=C:\Users\u\AgioDrive\doc.bin size=1048576 monolith_off=0 monolith_len=1048576 timeout_off=-1 timeout_len=-1 elapsed=30s on_disk=0 events=1 files=1 basis=whole-file-fetch-answered-no-landing note="the engine sees the kernel request range and the on-disk data size only; a whole-file request answered with no new on-disk data also comes from opening a cold file for write, from section mapping after FILE_FLAG_SEQUENTIAL_SCAN, from real-time antivirus scans and from streaming a whole file with a single read on engine builds without whole-file hydration" ` + remedy
	if gotB != wantB {
		t.Fatalf("текст основы B расходится:\n got  %s\n want %s", gotB, wantB)
	}
	gotC := avScanStallText(avScanStallRecord{fileID: 7, fsPath: root + `\doc.bin`,
		size: 1 << 20, monolithLen: 1 << 20, timeoutOff: -1, timeoutLen: -1, onDisk: 0,
		elapsed: 3 * time.Second, events: 1, files: 1,
		basis: avScanBasisHydrateFailed, note: avScanNoteHydrateFailed, root: root})
	wantC := `FETCH_AV_STALL fileID=7 path=C:\Users\u\AgioDrive\doc.bin size=1048576 monolith_off=0 monolith_len=1048576 timeout_off=-1 timeout_len=-1 elapsed=3s on_disk=0 events=1 files=1 basis=whole-file-hydration-failed note="the engine's own hydration of the whole-file request failed; the error is in the preceding FETCH_WHOLE_FILE result=err record" ` + remedy
	if gotC != wantC {
		t.Fatalf("текст основы C расходится:\n got  %s\n want %s", gotC, wantC)
	}
}

// TestAVScanLandLoopStopsAndRestarts — спека «Остановка serve» и lifecycle
// цикла: stopLanding завершает горутину (p.wg.Wait) без событий; новая
// постановка запускает цикл заново; пустой реестр — цикл вышел, landStop
// сброшен.
func TestAVScanLandLoopStopsAndRestarts(t *testing.T) {
	p, _, store, _, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	p.clock = fc
	path := localJoin(p.root, "loop.bin")
	wholeFileStoreSet(store, path, 0)
	hook := landInfoHook(t)

	// Постановка запускает цикл.
	p.noteAVScan(landMono(7, 1<<20, path))
	p.avScan.mu.Lock()
	running := p.avScan.landStop != nil
	p.avScan.mu.Unlock()
	if !running {
		t.Fatal("после постановки цикл наблюдения не запущен")
	}

	// Остановка: горутина завершена, событий нет.
	p.avScan.stopLanding()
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
	for i := 0; i < 5; i++ {
		fc.advance(AVScanLandPoll)
	}
	time.Sleep(5 * time.Millisecond)
	if w := p.avScanSnapshotForTest(); w.Events != 0 {
		t.Errorf("после остановки events=%d, ожидается 0 (события не фиксируются)", w.Events)
	}
	p.avScan.mu.Lock()
	stopped := p.avScan.landStop == nil
	p.avScan.mu.Unlock()
	if !stopped {
		t.Error("после stopLanding landStop не сброшен")
	}
	// Слив отставших срабатываний таймера: 5 advance выше послали тики в
	// буфер fakeClock без потребителя — без слива их достал бы новый цикл.
	landDrainClock(fc)
	// Новая постановка — как после нового Start: реестр очищен (design.md
	// «Состояние»: оставшиеся записи очищает reset() в Start), наблюдение
	// файла 7 прошлого запуска не переживает рестарт.
	p.avScan.reset()

	// Новая постановка запускает цикл заново: замеры идут.
	path2 := localJoin(p.root, "loop2.bin")
	wholeFileStoreSet(store, path2, 0)
	p.noteAVScan(landMono(8, 1<<20, path2))
	p.avScan.mu.Lock()
	running = p.avScan.landStop != nil
	p.avScan.mu.Unlock()
	if !running {
		t.Fatal("новая постановка не запустила цикл наблюдения")
	}
	base := standardOfCallsSnapshot(store)
	landTicks(t, p, fc, store, base, 2)

	// Пустой реестр — цикл вышел, landStop сброшен: посадка завершена на
	// следующем тике, затем тик по пустому реестру завершает горутину.
	wholeFileOnDiskSet(store, path2, 1<<20)
	landTicks(t, p, fc, store, base+2, 1) // Done — реестр пуст, тик вернул true
	fc.advance(AVScanLandPoll)            // тик по пустому реестру
	waitFor(t, func() bool {
		p.avScan.mu.Lock()
		defer p.avScan.mu.Unlock()
		return p.avScan.landStop == nil
	})
	if w := p.avScanSnapshotForTest(); w.Events != 0 {
		t.Errorf("events=%d, ожидается 0", w.Events)
	}
	if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
		t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
	}
}

// TestAVScanLandLateMonolithAfterStop — гонка остановки цикла наблюдения
// (ревью итерации 3): Provider.Stop вызывает stopLanding до awaitWorkers,
// воркер дорабатывает in-flight whole-file джобу и после этого зовёт
// noteAVScan (fetch.go: ответ уже передан, Complete снят). Поздний монолит
// не имеет права перезапускать цикл: постановки после останова запрещены
// (landHalt до reset() в Start), p.wg не растёт — awaitWorkers не ждёт
// утечённую горутину весь stopWait; замеров, событий и маркера после
// останова нет (спека «Остановка serve»).
func TestAVScanLandLateMonolithAfterStop(t *testing.T) {
	p, _, store, _, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	p.clock = fc
	path := localJoin(p.root, "late.bin")
	wholeFileStoreSet(store, path, 0)
	hook := landInfoHook(t)
	t.Cleanup(p.avScan.stopLanding)

	// Остановка serve (provider.go Stop): stopLanding до awaitWorkers.
	p.avScan.stopLanding()
	// Поздний монолит от воркера, дорабатывающего in-flight джобу после
	// stopLanding (noteAVScan классифицирует его как monolith).
	p.noteAVScan(landMono(7, 1<<20, path))
	p.avScan.mu.Lock()
	landStop := p.avScan.landStop
	p.avScan.mu.Unlock()
	if landStop != nil {
		t.Fatal("поздний монолит после stopLanding перезапустил цикл (landStop != nil)")
	}
	wgDone := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(wgDone)
	}()
	select {
	case <-wgDone:
	case <-time.After(3 * time.Second): // больше потолка stopWait (ingestStopWait = 2s)
		p.avScan.stopLanding()
		<-wgDone
		t.Fatal("p.wg.Wait() не вернулся за 3s: поздний монолит нарастил wg после останова")
	}
	// Тики за льготный период на остановленном детекторе: замеров нет,
	// событий и маркера нет.
	for i := 0; i < int(AVScanLandGrace/AVScanLandPoll)+1; i++ {
		fc.advance(AVScanLandPoll)
	}
	time.Sleep(10 * time.Millisecond)
	if got := standardOfCallsSnapshot(store); got != 0 {
		t.Errorf("замеров посадки после останова = %d, ожидается 0", got)
	}
	if w := p.avScanSnapshotForTest(); w.Events != 0 {
		t.Errorf("после останова events=%d, ожидается 0", w.Events)
	}
	if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
		t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 0 (события после останова)", n)
	}
	if n := hook.count("[progress] av-stall:"); n != 0 {
		t.Errorf("маркеров = %d, ожидается 0", n)
	}
	// Слив отставших срабатываний таймера: advance по незапущенному циклу
	// копит буфер — без слива их достал бы цикл нового запуска.
	landDrainClock(fc)
	// Перезапуск serve на том же Provider: reset() снимает останов — новая
	// постановка снова запускает цикл (замеры идут).
	p.avScan.reset()
	path2 := localJoin(p.root, "late2.bin")
	wholeFileStoreSet(store, path2, 0)
	p.noteAVScan(landMono(8, 1<<20, path2))
	p.avScan.mu.Lock()
	running := p.avScan.landStop != nil
	p.avScan.mu.Unlock()
	if !running {
		t.Fatal("после reset() новая постановка не запустила цикл наблюдения")
	}
	base := standardOfCallsSnapshot(store)
	landTicks(t, p, fc, store, base, 1)
}

// TestAVScanLandConcurrent — конкурентность: 16 горутин noteAVScan
// (монолиты, explicit-джобы и отвергнутые джобы разных файлов) параллельно
// с тиками цикла наблюдения и остановкой; каждая отвергнутая джоба застает
// seen своего монолита — событие по паре, подтверждаемое тиками цикла
// (итерация 6: доводка тиками подтверждает пары), по событию на файл;
// паник и взаимоблокировок нет.
func TestAVScanLandConcurrent(t *testing.T) {
	p, _, store, _, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	p.clock = fc
	const files = 16
	const size = int64(1 << 20)
	for i := 0; i < files; i++ {
		wholeFileStoreSet(store, localJoin(p.root, fmt.Sprintf("race%d.bin", i)), 0)
	}
	landInfoHook(t)

	var wg sync.WaitGroup
	for i := 0; i < files; i++ {
		wg.Add(1)
		go func(id uint64, path string) {
			defer wg.Done()
			p.noteAVScan(landMono(id, size, path))
			p.noteAVScan(landExplicit(id))
			p.noteAVScan(landReject(id))
		}(uint64(100+i), localJoin(p.root, fmt.Sprintf("race%d.bin", i)))
	}
	// 40 тиков параллельно с горутинами (часть тиков теряется в буфере
	// fakeClock — неважно: событие фиксирует любой тик при fake-времени
	// за льготным периодом).
	for i := 0; i < 40; i++ {
		fc.advance(AVScanLandPoll)
		time.Sleep(time.Millisecond)
	}
	wg.Wait()
	// Доводка: обработать отставшие тики — файлы, оставшиеся под
	// наблюдением (отвергнутая джоба не застала seen), фиксируют основу B.
	for i := 0; i < 40 && p.avScanSnapshotForTest().Events < files; i++ {
		fc.advance(AVScanLandPoll)
		time.Sleep(2 * time.Millisecond)
	}
	p.avScan.stopLanding()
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
	if w := p.avScanSnapshotForTest(); w.Events != files || w.Files != files {
		t.Fatalf("events=%d files=%d, ожидается %d/%d (по событию на файл)", w.Events, w.Files, files, files)
	}
	if seen, inLand := landHold(p, 100); seen || inLand {
		t.Errorf("после событий ожидания файла 100 не сняты: seen=%t land=%t", seen, inLand)
	}
}

// TestAVScanLandLatePairAfterStopNoEvent — ревью итерации 3, поздняя ПАРА
// (монолит + отвергнутая джоба) после stopLanding: с итерации 6 основа A
// тоже завязана на цикл наблюдения, поэтому без раннего выхода в noteAVScan
// поздняя пара воркеров, дорабатывающих in-flight джобы после Stop,
// ставилась бы в реестр пар и перезапускала цикл с p.wg.Add — awaitWorkers
// ждал бы горутину весь stopWait (ложный Warn о срыве потолка), а
// подтверждение и событие (events=1, Warn FETCH_AV_STALL, маркер) шли бы
// уже после останова serve. Ранний выход по landHalt: детектор после
// останова не фиксирует ничего ни по одной основе; reset() при следующем
// Start снимает останов — обычная пара снова даёт событие (детектор жив).
func TestAVScanLandLatePairAfterStopNoEvent(t *testing.T) {
	p, _, store, _, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	p.clock = fc
	path := localJoin(p.root, "pair-late.bin")
	hook := landInfoHook(t)
	t.Cleanup(p.avScan.stopLanding)

	// Остановка serve (provider.go Stop: stopLanding до awaitWorkers);
	// воркеры дорабатывают in-flight джобы и зовут noteAVScan после ответа.
	p.avScan.stopLanding()
	p.noteAVScan(landMono(7, 1<<20, path)) // поздний монолит
	p.noteAVScan(landReject(7))            // поздняя отвергнутая джоба того же файла
	if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
		t.Fatalf("пара после stopLanding: events=%d files=%d, ожидается 0/0", w.Events, w.Files)
	}
	if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
		t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 0 (события после останова)", n)
	}
	if n := hook.count("[progress] av-stall:"); n != 0 {
		t.Errorf("маркеров = %d, ожидается 0", n)
	}
	if seen, inLand := landHold(p, 7); seen || inLand {
		t.Errorf("после останова ожидания файла не пусты: seen=%t land=%t", seen, inLand)
	}
	if landPairHold(p, 7) {
		t.Errorf("после останова пара не снята с реестра ожидания подтверждения")
	}
	p.avScan.mu.Lock()
	stopped := p.avScan.landStop == nil
	p.avScan.mu.Unlock()
	if !stopped {
		t.Error("поздний монолит после stopLanding перезапустил цикл (landStop != nil)")
	}

	// Рестарт serve на том же Provider: reset() снимает останов — обычная
	// пара снова даёт основу A (событие — тиком подтверждения, итерация 6).
	p.avScan.reset()
	restartPath := localJoin(p.root, "pair-restart.bin")
	wholeFileStoreSet(store, restartPath, 0)
	p.noteAVScan(landMono(8, 1<<20, restartPath))
	p.noteAVScan(landReject(8))
	fc.advance(AVScanLandPoll)
	waitFor(t, func() bool { return hook.countWarn("basis=whole-file-fetch-answered-then-request-timeout") == 1 })
	if w := p.avScanSnapshotForTest(); w.Events != 1 || w.Files != 1 {
		t.Fatalf("пара после reset(): events=%d files=%d, ожидается 1/1 (детектор жив)", w.Events, w.Files)
	}
	if n := hook.countWarn("basis=whole-file-fetch-answered-then-request-timeout"); n != 1 {
		t.Errorf("Warn основы A = %d, ожидается 1", n)
	}
}

// TestAVScanLandStopInflightTickNoEmission — тик в фазе I/O замера во время
// stopLanding (льгота уже истекла): без очистки seen/land в stopLanding
// применение тика увидело бы неснятую запись и зафиксировало бы основу B
// после останова. Очистка — применение видит снятые записи, событий и
// эмиссии нет, горутина цикла завершена (p.wg), landStop сброшен.
func TestAVScanLandStopInflightTickNoEmission(t *testing.T) {
	p, _, store, _, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	p.clock = fc
	path := localJoin(p.root, "inflight.bin")
	wholeFileStoreSet(store, path, 0)
	bs := &landBlockingStore{fakeStore: store, entered: make(chan struct{}), release: make(chan struct{})}
	p.store = bs
	hook := landInfoHook(t)
	t.Cleanup(p.avScan.stopLanding)
	p.noteAVScan(landMono(7, 1<<20, path))
	fc.advance(AVScanLandGrace + AVScanLandPoll) // один тик на T0+31s: sinceProg >= Grace
	<-bs.entered                                 // тик внутри StandardInfoOf, снимок уже взят
	p.avScan.stopLanding()                       // Stop в фазе I/O тика
	close(bs.release)
	landWaitWG(t, p, "in-flight tick")
	landDrainClock(fc)
	time.Sleep(10 * time.Millisecond)
	landAssertSilent(t, p, hook, "in-flight tick")
	p.avScan.mu.Lock()
	stopped := p.avScan.landStop == nil
	p.avScan.mu.Unlock()
	if !stopped {
		t.Error("in-flight tick: landStop != nil после stopLanding")
	}
}

// TestAVScanLandStopHookCAfterStopNoEmission — хук C (неудачная гидратация)
// после stopLanding: без очистки seen/land хук нашёл бы наблюдение и дал бы
// событие C после останова; очистка — наблюдения нет, no-op.
func TestAVScanLandStopHookCAfterStopNoEmission(t *testing.T) {
	p, _, store, _, _ := newFetchTestProvider(t)
	p.clock = newFakeClock(time.Now())
	path := localJoin(p.root, "hookc.bin")
	wholeFileStoreSet(store, path, 0)
	hook := landInfoHook(t)
	t.Cleanup(p.avScan.stopLanding)
	p.noteAVScan(landMono(7, 1<<20, path))
	p.avScan.stopLanding()
	p.noteAVScanHydrateFailed(7, errFake("fake: backend недоступен"))
	landWaitWG(t, p, "hook C after stop")
	landAssertSilent(t, p, hook, "hook C after stop")
}

// TestAVScanLandStopControlsEmitWithoutStop — контроль тех же сценариев БЕЗ
// stopLanding: тик с истёкшей льготой фиксирует основу B, хук C при живом
// наблюдении фиксирует основу C (тесты останова не «немые» из-за ошибки
// харнесса).
func TestAVScanLandStopControlsEmitWithoutStop(t *testing.T) {
	t.Run("inflight_tick_control", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "ctl-inflight.bin")
		wholeFileStoreSet(store, path, 0)
		bs := &landBlockingStore{fakeStore: store, entered: make(chan struct{}), release: make(chan struct{})}
		p.store = bs
		hook := landInfoHook(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))
		fc.advance(AVScanLandGrace + AVScanLandPoll)
		<-bs.entered
		close(bs.release)
		deadline := time.Now().Add(3 * time.Second)
		for hook.countWarn("basis=whole-file-fetch-answered-no-landing") == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if n := hook.countWarn("basis=whole-file-fetch-answered-no-landing"); n != 1 {
			t.Fatalf("контроль: Warn основы B = %d, ожидается 1", n)
		}
		// Тик завершён (маркер записан): очистка хука не спорит с циклом
		// наблюдения, дописывающим записи после Warn.
		waitFor(t, func() bool { return landApplied(p) >= 1 })
	})
	t.Run("hook_c_control", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		p.clock = newFakeClock(time.Now())
		path := localJoin(p.root, "ctl-hookc.bin")
		wholeFileStoreSet(store, path, 0)
		hook := landInfoHook(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))
		p.noteAVScanHydrateFailed(7, errFake("fake: backend недоступен"))
		if n := hook.countWarn("basis=whole-file-hydration-failed"); n != 1 {
			t.Fatalf("контроль: Warn основы C = %d, ожидается 1", n)
		}
	})
}

// TestAVScanPairFileGone — итерация 6, D27–D29 (новое требование спеки
// «Событие пары подтверждается наличием файла», репродукция S12p-2):
// классификация пары не фиксирует событие сразу — пара ставится в реестр
// ожидания подтверждения (avScanWatch.pair, D28), и тик цикла наблюдения
// фиксирует основу A только когда плейсхолдер файла на месте по пути из
// снимка монолита. Файл удалён или заменён — пара снята без события
// (Debug-запись подавления); проверка не дала определённого ответа — пара
// ждёт следующего тика (Debug «deferred» один раз на пару) и снимается без
// события по истечении AVScanPairWindow (Debug «dropped»); снимок монолита
// без пути — событие без подтверждения (защитная ветка D27); наблюдение,
// снятое тиком до отвергнутой джобы, не мешает — классификация пары
// перезапускает цикл (D30); повторный монолит не снимает пару, повторная
// пара заменяет ожидающую.
func TestAVScanPairFileGone(t *testing.T) {
	t.Run("файл удалён до отвергнутой джобы — события нет (S12p-2)", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "pair-gone.bin")
		wholeFileStoreSet(store, path, 0)
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))

		// Файл удалён из хранилища между ответом монолита и отвергнутой
		// джобой (репродукция S12p-2: ACK_DELETE до старта явных джоб).
		store.mu.Lock()
		store.standardOfErr = map[string]error{path: landNotFoundErrors(path)[0]}
		delete(store.standard, path)
		store.mu.Unlock()
		p.noteAVScan(landReject(7))

		// Сразу: событий нет, наблюдение посадки снято, пара в реестре.
		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("после отвергнутой джобы events=%d files=%d, ожидается 0/0 (событие фиксирует тик)", w.Events, w.Files)
		}
		if _, inLand := landHold(p, 7); inLand {
			t.Fatal("после отвергнутой джобы наблюдение посадки не снято")
		}
		if !landPairHold(p, 7) {
			t.Fatal("пара не в реестре ожидания подтверждения")
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Fatalf("до тика Warn FETCH_AV_STALL = %d, ожидается 0", n)
		}

		// Один тик: файла по пути снимка нет — событие подавлено.
		landTickDone(t, p, fc)
		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("после тика events=%d files=%d, ожидается 0/0 (файл удалён — события нет)", w.Events, w.Files)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
		}
		if n := hook.count("[progress] av-stall:"); n != 0 {
			t.Errorf("маркеров = %d, ожидается 0", n)
		}
		if n := hook.count("av-stall: request timeout pair, event suppressed fileID=7 reason=path-gone timeout_off=65536 timeout_len=4096"); n != 1 {
			t.Errorf("Debug-записей подавления пары = %d, ожидается 1 (%v)", n, hook.snapshotOf("request timeout pair"))
		}
		if landPairHold(p, 7) {
			t.Errorf("после подавления пара не снята с реестра")
		}
	})

	t.Run("по пути другой плейсхолдер — подавление", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "pair-repl.bin")
		wholeFileStoreSet(store, path, 0)
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))

		landSetIdentity(store, path, 8) // по пути плейсхолдер с иной FileIdentity
		p.noteAVScan(landReject(7))
		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("после отвергнутой джобы events=%d files=%d, ожидается 0/0", w.Events, w.Files)
		}
		landTickDone(t, p, fc)
		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("после тика events=%d files=%d, ожидается 0/0 (по пути другая запись — события нет)", w.Events, w.Files)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
		}
		if n := hook.count("[progress] av-stall:"); n != 0 {
			t.Errorf("маркеров = %d, ожидается 0", n)
		}
		if n := hook.count("av-stall: request timeout pair, event suppressed fileID=7 reason=file-replaced timeout_off=65536 timeout_len=4096"); n != 1 {
			t.Errorf("Debug-записей подавления (file-replaced) = %d, ожидается 1 (%v)", n, hook.snapshotOf("request timeout pair"))
		}
		if n := hook.count("reason=path-gone"); n != 0 {
			t.Errorf("Debug-записей «path-gone» = %d, ожидается 0 (замена, не исчезновение)", n)
		}
		if landPairHold(p, 7) {
			t.Errorf("после подавления пара не снята с реестра")
		}
	})

	t.Run("файл на месте — событие тиком (контроль)", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "pair-live.bin")
		wholeFileStoreSet(store, path, 0)
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))

		fc.advance(2 * time.Second) // часы +2 с между монолитом и джобой
		p.noteAVScan(landReject(7))
		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("до тика events=%d files=%d, ожидается 0/0 (событие фиксирует тик)", w.Events, w.Files)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Fatalf("до тика Warn FETCH_AV_STALL = %d, ожидается 0", n)
		}

		landTickDone(t, p, fc)
		if w := p.avScanSnapshotForTest(); w.Events != 1 || w.Files != 1 {
			t.Fatalf("после тика events=%d files=%d, ожидается 1/1 (файл на месте)", w.Events, w.Files)
		}
		if n := hook.countWarn("timeout_off=65536 timeout_len=4096 elapsed=2s on_disk=-1 events=1 files=1 basis=whole-file-fetch-answered-then-request-timeout"); n != 1 {
			t.Fatalf("Warn без фактов основы A: %v", hook.snapshotOf("FETCH_AV_STALL"))
		}
		if n := hook.count("[progress] av-stall: events=1 files=1"); n != 1 {
			t.Fatalf("маркеров = %d, ожидается 1", n)
		}
		if seen, inLand := landHold(p, 7); seen || inLand {
			t.Errorf("после события ожидания файла не сняты: seen=%t land=%t", seen, inLand)
		}
		if landPairHold(p, 7) {
			t.Errorf("после события пара не снята с реестра")
		}
	})

	t.Run("проверка не дала ответа — пара ждёт, событие после восстановления", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "pair-unkn.bin")
		wholeFileStoreSet(store, path, 0)
		store.mu.Lock()
		store.standardOfErr = map[string]error{path: errFake("fake: query failed")}
		store.mu.Unlock()
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))
		p.noteAVScan(landReject(7))

		// До тика: событий нет (событие фиксирует тик, не воркер FETCH).
		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("до тика events=%d files=%d, ожидается 0/0 (событие фиксирует тик)", w.Events, w.Files)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Fatalf("до тика Warn FETCH_AV_STALL = %d, ожидается 0", n)
		}

		// Тик 1: проверка не дала определённого ответа — пара живёт, одна
		// Debug-запись отложения, событий нет.
		landTickDone(t, p, fc)
		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("после тика events=%d files=%d, ожидается 0/0 (проверка не дала ответа)", w.Events, w.Files)
		}
		if n := hook.count("av-stall: request timeout pair, event deferred fileID=7 timeout_off=65536 timeout_len=4096"); n != 1 {
			t.Fatalf("Debug-записей отложения = %d, ожидается 1 (%v)", n, hook.snapshotOf("request timeout pair"))
		}
		if !landPairHold(p, 7) {
			t.Fatal("пара снята при неопределённой проверке")
		}

		// Тик 2: повторной записи отложения нет (одна на пару).
		landTickDone(t, p, fc)
		if n := hook.count("av-stall: request timeout pair, event deferred fileID=7 timeout_off=65536 timeout_len=4096"); n != 1 {
			t.Errorf("Debug-записей отложения = %d, ожидается 1 (одна на пару)", n)
		}
		if w := p.avScanSnapshotForTest(); w.Events != 0 {
			t.Errorf("после второго тика events=%d, ожидается 0", w.Events)
		}

		// Путь восстановлен: тик подтверждает пару — событие A одно.
		store.mu.Lock()
		delete(store.standardOfErr, path)
		store.mu.Unlock()
		wholeFileStoreSet(store, path, 0)
		landTickDone(t, p, fc)
		if w := p.avScanSnapshotForTest(); w.Events != 1 || w.Files != 1 {
			t.Fatalf("после восстановления пути events=%d files=%d, ожидается 1/1", w.Events, w.Files)
		}
		if n := hook.countWarn("timeout_off=65536 timeout_len=4096 elapsed=0s on_disk=-1 events=1 files=1 basis=whole-file-fetch-answered-then-request-timeout"); n != 1 {
			t.Fatalf("Warn без фактов основы A: %v", hook.snapshotOf("FETCH_AV_STALL"))
		}
		if landPairHold(p, 7) {
			t.Errorf("после события пара не снята с реестра")
		}
	})

	t.Run("проверка упёрлась в потолок — deferred по таймауту", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		p.stateQueryTimeout = 50 * time.Millisecond
		path := localJoin(p.root, "pair-stuck.bin")
		wholeFileStoreSet(store, path, 0)
		bs := newLandBlockingPathStore(store, path) // STANDARD-запрос пути пары зависает
		p.store = bs
		hook := wholeFileLogCapture(t)
		t.Cleanup(func() {
			bs.closeRelease()
			p.avScan.stopLanding()
		})
		p.noteAVScan(landMono(7, 1<<20, path))
		p.noteAVScan(landReject(7))

		// До тика: событий нет (событие фиксирует тик, не воркер FETCH).
		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("до тика events=%d files=%d, ожидается 0/0 (событие фиксирует тик)", w.Events, w.Files)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Fatalf("до тика Warn FETCH_AV_STALL = %d, ожидается 0", n)
		}

		landTickDone(t, p, fc)
		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("после тика events=%d files=%d, ожидается 0/0 (потолок — не ответ «пути нет»)", w.Events, w.Files)
		}
		if n := hook.count("av-stall: request timeout pair, event deferred fileID=7 timeout_off=65536 timeout_len=4096 err=cfprovider: state query timed out"); n != 1 {
			t.Fatalf("Debug-записей отложения = %d, ожидается 1 (%v)", n, hook.snapshotOf("request timeout pair"))
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
		}
		if !landPairHold(p, 7) {
			t.Errorf("пара снята при зависшем замере")
		}
	})

	t.Run("окно пары истекло в ожидании — снята без события", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "pair-window.bin")
		wholeFileStoreSet(store, path, 0)
		store.mu.Lock()
		store.standardOfErr = map[string]error{path: errFake("fake: query failed")}
		store.mu.Unlock()
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))
		p.noteAVScan(landReject(7))

		// До тика: событий нет (событие фиксирует тик, не воркер FETCH).
		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("до тика events=%d files=%d, ожидается 0/0 (событие фиксирует тик)", w.Events, w.Files)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Fatalf("до тика Warn FETCH_AV_STALL = %d, ожидается 0", n)
		}

		// Часы за окно пары при неопределённой проверке: тик снимает пару
		// без события (Debug dropped), событий нет.
		fc.advance(AVScanPairWindow + AVScanLandPoll)
		landTickDone(t, p, fc)
		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("после тика events=%d files=%d, ожидается 0/0 (окно истекло — снято без события)", w.Events, w.Files)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
		}
		if n := hook.count("[progress] av-stall:"); n != 0 {
			t.Errorf("маркеров = %d, ожидается 0", n)
		}
		if n := hook.count("av-stall: request timeout pair, event dropped fileID=7 reason=unconfirmed timeout_off=65536 timeout_len=4096"); n != 1 {
			t.Errorf("Debug-записей снятия (unconfirmed) = %d, ожидается 1 (%v)", n, hook.snapshotOf("request timeout pair"))
		}
		if n := hook.count("event deferred"); n != 0 {
			t.Errorf("Debug-записей отложения = %d, ожидается 0 (окно истекло к первому тику)", n)
		}
		if landPairHold(p, 7) {
			t.Errorf("пара не снята по истечении окна")
		}
	})

	t.Run("явная сеансная джоба — вторая половина пары", func(t *testing.T) {
		t.Run("файл удалён — подавление", func(t *testing.T) {
			p, _, store, _, _ := newFetchTestProvider(t)
			fc := newFakeClock(time.Now())
			p.clock = fc
			path := localJoin(p.root, "pair-expl-gone.bin")
			wholeFileStoreSet(store, path, 0)
			hook := wholeFileLogCapture(t)
			t.Cleanup(p.avScan.stopLanding)
			p.noteAVScan(landMono(7, 1<<20, path))
			store.mu.Lock()
			store.standardOfErr = map[string]error{path: landNotFoundErrors(path)[0]}
			delete(store.standard, path)
			store.mu.Unlock()
			p.noteAVScan(landRejectExplicitSession(7))
			if !landPairHold(p, 7) {
				t.Fatal("отвергнутая сеансная джоба не образовала пару")
			}
			landTickDone(t, p, fc)
			if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
				t.Fatalf("после тика events=%d files=%d, ожидается 0/0 (файл удалён — события нет)", w.Events, w.Files)
			}
			if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
				t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
			}
			if n := hook.count("av-stall: request timeout pair, event suppressed fileID=7 reason=path-gone timeout_off=65536 timeout_len=4096"); n != 1 {
				t.Errorf("Debug-записей подавления пары = %d, ожидается 1 (%v)", n, hook.snapshotOf("request timeout pair"))
			}
		})

		t.Run("файл на месте — событие", func(t *testing.T) {
			p, _, store, _, _ := newFetchTestProvider(t)
			fc := newFakeClock(time.Now())
			p.clock = fc
			path := localJoin(p.root, "pair-expl-live.bin")
			wholeFileStoreSet(store, path, 0)
			hook := wholeFileLogCapture(t)
			t.Cleanup(p.avScan.stopLanding)
			p.noteAVScan(landMono(7, 1<<20, path))
			p.noteAVScan(landRejectExplicitSession(7))
			// Итог — одно событие A с параметрами отвергнутой сеансной джобы
			// (тик подтверждения; контроль зелёный до и после итерации 6).
			fc.advance(AVScanLandPoll)
			waitFor(t, func() bool { return hook.countWarn("basis=whole-file-fetch-answered-then-request-timeout") == 1 })
			if w := p.avScanSnapshotForTest(); w.Events != 1 || w.Files != 1 {
				t.Fatalf("events=%d files=%d, ожидается 1/1", w.Events, w.Files)
			}
			if n := hook.countWarn("timeout_off=65536 timeout_len=4096 elapsed=0s on_disk=-1 events=1 files=1 basis=whole-file-fetch-answered-then-request-timeout"); n != 1 {
				t.Fatalf("Warn без фактов основы A: %v", hook.snapshotOf("FETCH_AV_STALL"))
			}
		})
	})

	t.Run("снимок без пути — событие сразу", func(t *testing.T) {
		p, _, _, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		// Снимок монолита без пути готовится напрямую под mu (защитная
		// ветка, D27: монолитным классифицируется только кандидат с путём).
		p.avScan.mu.Lock()
		p.avScan.seen[7] = avScanSeen{at: fc.Now(), length: 1 << 20, fsPath: "", fileSize: 1 << 20}
		p.avScan.mu.Unlock()
		// Раунд ревью 2026-12-20: заранее положенная под mu пара того же
		// FileID (остаток прежнего требования) — событие защитной ветки
		// снимает и её (инвариант I2); без delete(w.pair) устаревшая пара
		// осталась бы в реестре до подтверждения тиком (второе событие).
		p.avScan.mu.Lock()
		p.avScan.pair[7] = &avScanPair{rec: avScanStallRecord{fileID: 7, basis: avScanBasisPair}, seenAt: fc.Now()}
		p.avScan.mu.Unlock()
		p.noteAVScan(landReject(7))

		if w := p.avScanSnapshotForTest(); w.Events != 1 || w.Files != 1 {
			t.Fatalf("снимок без пути: events=%d files=%d, ожидается 1/1 (событие без подтверждения)", w.Events, w.Files)
		}
		if n := hook.countWarn("basis=whole-file-fetch-answered-then-request-timeout"); n != 1 {
			t.Errorf("Warn основы A = %d, ожидается 1", n)
		}
		if landPairHold(p, 7) {
			t.Errorf("пара (заранее положенная и добавленная веткой) не снята с реестра ожидания подтверждения")
		}
	})

	t.Run("наблюдение снято тиком до джобы — цикл перезапущен", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "pair-restart2.bin")
		wholeFileStoreSet(store, path, 0)
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))

		// Тик по исчезнувшему пути: наблюдение посадки снято (seen сохранён),
		// Debug-запись снятия посадки.
		store.mu.Lock()
		store.standardOfErr = map[string]error{path: landNotFoundErrors(path)[0]}
		delete(store.standard, path)
		store.mu.Unlock()
		base := standardOfCallsSnapshot(store)
		landTicks(t, p, fc, store, base, 1)
		if n := hook.count("av-stall: landing watch dropped, file gone fileID=7"); n != 1 {
			t.Fatalf("Debug-записей снятия посадки = %d, ожидается 1", n)
		}
		if seen, _ := landHold(p, 7); !seen {
			t.Fatal("seen файла снят тиком (парная основа потеряна)")
		}
		// Тик по пустому реестру: цикл вышел (landStop сброшен).
		landIdleTicks(fc, 1)
		waitFor(t, func() bool {
			p.avScan.mu.Lock()
			defer p.avScan.mu.Unlock()
			return p.avScan.landStop == nil
		})

		// Отвергнутая джоба: пара ставится в реестр и перезапускает цикл
		// (D30) — без этого подтверждения пары не наступило бы никогда.
		p.noteAVScan(landReject(7))
		if !landPairHold(p, 7) {
			t.Fatal("пара не в реестре ожидания подтверждения")
		}
		p.avScan.mu.Lock()
		running := p.avScan.landStop != nil
		p.avScan.mu.Unlock()
		if !running {
			t.Fatal("классификация пары не перезапустила цикл наблюдения (D30)")
		}
		landTickDone(t, p, fc)
		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("после тика events=%d files=%d, ожидается 0/0 (файл удалён — события нет)", w.Events, w.Files)
		}
		if n := hook.count("av-stall: request timeout pair, event suppressed fileID=7 reason=path-gone timeout_off=65536 timeout_len=4096"); n != 1 {
			t.Errorf("Debug-записей подавления пары = %d, ожидается 1 (%v)", n, hook.snapshotOf("request timeout pair"))
		}
	})

	t.Run("повторный монолит до подтверждения — одно событие (контроль)", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "pair-remono.bin")
		wholeFileStoreSet(store, path, 0)
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))
		p.noteAVScan(landReject(7))
		// Повторный монолит до подтверждения: seen и land поставлены заново,
		// пара доживает (её заменяет только повторная пара, D28).
		p.noteAVScan(landMono(7, 1<<20, path))
		if _, inLand := landHold(p, 7); !inLand {
			t.Fatal("повторный монолит не поставил наблюдение посадки заново")
		}
		if !landPairHold(p, 7) {
			t.Fatal("повторный монолит снял ожидающую пару")
		}

		// Тик подтверждения: одно событие; ожидания того же файла сняты и
		// те, что поставлены повторным монолитом (I2).
		landTickDone(t, p, fc)
		if w := p.avScanSnapshotForTest(); w.Events != 1 || w.Files != 1 {
			t.Fatalf("после тика events=%d files=%d, ожидается 1/1 (одно требование — одно событие)", w.Events, w.Files)
		}
		if n := hook.countWarn("basis=whole-file-fetch-answered-then-request-timeout"); n != 1 {
			t.Errorf("Warn основы A = %d, ожидается 1", n)
		}
		if seen, inLand := landHold(p, 7); seen || inLand {
			t.Errorf("после подтверждения пары ожидания файла не сняты: seen=%t land=%t", seen, inLand)
		}
		if landPairHold(p, 7) {
			t.Errorf("после события пара не снята с реестра")
		}
	})

	t.Run("повторная пара заменяет ожидающую", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "pair-twice.bin")
		wholeFileStoreSet(store, path, 0)
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))
		p.noteAVScan(landRejectOff(7, 65536, 4096))
		// Повторный монолит — новое требование; вторая отвергнутая джоба
		// образует новую пару: она заменяет ожидающую (D28).
		p.noteAVScan(landMono(7, 1<<20, path))
		p.noteAVScan(landRejectOff(7, 131072, 4096))
		if !landPairHold(p, 7) {
			t.Fatal("вторая пара не в реестре ожидания подтверждения")
		}
		landTickDone(t, p, fc)
		if w := p.avScanSnapshotForTest(); w.Events != 1 || w.Files != 1 {
			t.Fatalf("после тика events=%d files=%d, ожидается 1/1 (заменившая пара даёт одно событие)", w.Events, w.Files)
		}
		if n := hook.countWarn("timeout_off=131072 timeout_len=4096"); n != 1 {
			t.Fatalf("Warn без параметров новой пары: %v", hook.snapshotOf("FETCH_AV_STALL"))
		}
		if n := hook.countWarn("timeout_off=65536"); n != 0 {
			t.Errorf("Warn первой (заменённой) пары = %d, ожидается 0", n)
		}
	})
}

// TestAVScanPairOneRequirementOneEvent — инвариант I2 для пары (итерация 6):
// хук C не спорит с парой — после классификации пары он наблюдения не
// находит и события не фиксирует (итог один — по правилу наличия файла);
// событие C на живом файле снимает seen — отвергнутая джоба пары не
// образует; хук C, подавивший событие C на исчезнувшем файле (seen сохранён,
// D17), оставляет решение за парой — отвергнутая джоба ставит пару, тик
// снимает её без события; пара, заменённая во время замера, не даёт события
// по устаревшей пробе — одно событие по новой паре; событие другой основы
// (C или B) до подтверждения пары — при повторном монолите, снова поставившем
// seen/land — снимает и ожидающую пару: одно событие, второго (основы A)
// нет.
func TestAVScanPairOneRequirementOneEvent(t *testing.T) {
	t.Run("хук C после классификации пары (контроль)", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "pair-hookc-after.bin")
		wholeFileStoreSet(store, path, 0)
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))
		p.noteAVScan(landReject(7))
		before := p.avScanSnapshotForTest().Events

		// Хук C после классификации пары: наблюдения нет (снято
		// классификацией) — запись result=err события не фиксирует и
		// Debug-записей не выводит.
		p.noteAVScanHydrateFailed(7, errFake("fake: backend недоступен"))
		if w := p.avScanSnapshotForTest(); w.Events != before {
			t.Fatalf("хук C после классификации пары изменил счётчик: было %d, стало %d", before, w.Events)
		}
		if n := hook.count("av-stall: whole-file hydration"); n != 0 {
			t.Errorf("Debug-записей хука C = %d, ожидается 0", n)
		}

		// Итог один — по правилу наличия файла: тик подтверждает пару.
		fc.advance(AVScanLandPoll)
		waitFor(t, func() bool { return hook.countWarn("basis=whole-file-fetch-answered-then-request-timeout") == 1 })
		if w := p.avScanSnapshotForTest(); w.Events != 1 || w.Files != 1 {
			t.Fatalf("после тика events=%d files=%d, ожидается 1/1", w.Events, w.Files)
		}
		waitFor(t, func() bool { return hook.count("[progress] av-stall:") == 1 })
	})

	t.Run("хук C до отвергнутой джобы (контроль)", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "pair-hookc-before.bin")
		wholeFileStoreSet(store, path, 0)
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))

		// Событие C на живом файле: seen и land сняты.
		p.noteAVScanHydrateFailed(7, errFake("fake: backend недоступен"))
		if w := p.avScanSnapshotForTest(); w.Events != 1 || w.Files != 1 {
			t.Fatalf("событие C: events=%d files=%d, ожидается 1/1", w.Events, w.Files)
		}
		if n := hook.countWarn("basis=whole-file-hydration-failed"); n != 1 {
			t.Fatalf("Warn основы C = %d, ожидается 1", n)
		}

		// Отвергнутая джоба того же файла пары не образует: seen снят
		// событием C — вторая половина пары не с чем сопоставить.
		p.noteAVScan(landReject(7))
		if w := p.avScanSnapshotForTest(); w.Events != 1 || w.Files != 1 {
			t.Fatalf("после отвергнутой джобы events=%d files=%d, ожидается 1/1 (второго события нет)", w.Events, w.Files)
		}
		if n := hook.countWarn("basis=whole-file-fetch-answered-then-request-timeout"); n != 0 {
			t.Errorf("Warn основы A = %d, ожидается 0", n)
		}
	})

	t.Run("хук C: пути нет, затем отвергнутая джоба", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "pair-hookc-gone.bin")
		wholeFileStoreSet(store, path, 0)
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))

		// Файл удалён во время гидратации: хук C подавляет событие C
		// (наблюдение снято, seen сохранён — D17).
		store.mu.Lock()
		store.standardOfErr = map[string]error{path: landNotFoundErrors(path)[0]}
		delete(store.standard, path)
		store.mu.Unlock()
		p.noteAVScanHydrateFailed(7, hrOf(0x80070185))
		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("после хука C events=%d files=%d, ожидается 0/0", w.Events, w.Files)
		}
		if n := hook.count("av-stall: whole-file hydration failed, event suppressed fileID=7 reason=path-gone hresult=0x80070185"); n != 1 {
			t.Fatalf("Debug-записей подавления хука C = %d, ожидается 1 (%v)", n, hook.snapshotOf("event suppressed"))
		}
		seen, inLand := landHold(p, 7)
		if !seen || inLand {
			t.Fatalf("ожидания файла: seen=%t land=%t, ожидается true/false (D17)", seen, inLand)
		}

		// Затем джоба отвергнута: пара ставится в реестр, тик снимает её
		// без события (файла нет) — по событию тишина.
		p.noteAVScan(landReject(7))
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Fatalf("Warn FETCH_AV_STALL после отвергнутой джобы = %d, ожидается 0 (событие фиксирует тик)", n)
		}
		if !landPairHold(p, 7) {
			t.Fatal("пара не в реестре ожидания подтверждения")
		}
		landTickDone(t, p, fc)
		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("после тика events=%d files=%d, ожидается 0/0 (файл удалён — события нет)", w.Events, w.Files)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
		}
		if n := hook.count("[progress] av-stall:"); n != 0 {
			t.Errorf("маркеров = %d, ожидается 0", n)
		}
		if n := hook.count("av-stall: request timeout pair, event suppressed fileID=7 reason=path-gone timeout_off=65536 timeout_len=4096"); n != 1 {
			t.Errorf("Debug-записей подавления пары = %d, ожидается 1 (%v)", n, hook.snapshotOf("request timeout pair"))
		}
		if n := hook.count("event suppressed"); n != 2 {
			t.Errorf("Debug-записей подавления всего = %d, ожидается 2 (хук C + пара)", n)
		}
	})

	t.Run("запись заменена во время замера пары", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "pair-swap.bin")
		wholeFileStoreSet(store, path, 0)
		bs := &landBlockingStore{fakeStore: store, entered: make(chan struct{}), release: make(chan struct{})}
		p.store = bs
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))
		p.noteAVScan(landRejectOff(7, 65536, 4096))

		// Тик входит в замер пары и блокируется в STANDARD-запросе.
		stop := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			p.avScanLandTick(stop)
		}()
		select {
		case <-bs.entered:
		case <-time.After(3 * time.Second):
			t.Fatal("тик не вошёл в замер пары за 3s")
		}

		// Во время замера: повторный монолит и вторая отвергнутая джоба —
		// новая пара заменяет ожидающую.
		p.noteAVScan(landMono(7, 1<<20, path))
		p.noteAVScan(landRejectOff(7, 131072, 4096))
		close(bs.release) // замер завершается: устаревшая проба пропускается
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("тик не завершился за 3s после выпуска")
		}

		// Событие — по новой паре на следующем тике, одно.
		landTickDone(t, p, fc)
		if w := p.avScanSnapshotForTest(); w.Events != 1 || w.Files != 1 {
			t.Fatalf("после тика events=%d files=%d, ожидается 1/1 (событие по новой паре)", w.Events, w.Files)
		}
		if n := hook.countWarn("timeout_off=131072 timeout_len=4096"); n != 1 {
			t.Fatalf("Warn без параметров новой пары: %v", hook.snapshotOf("FETCH_AV_STALL"))
		}
		if n := hook.countWarn("timeout_off=65536"); n != 0 {
			t.Errorf("Warn устаревшей пары = %d, ожидается 0", n)
		}
	})

	// Порядки из ревью итерации 6 (инвариант I2 в полном виде): повторный
	// монолит того же FileID после классификации пары и до её подтверждения
	// снова ставит seen/land, и событие другой основы (C или B) фиксируется
	// раньше подтверждения пары. Событие по любой основе снимает ВСЕ
	// ожидания того же FileID — включая ожидающую пару: второго события A
	// нет (events=1 files=1).
	t.Run("событие C до подтверждения пары", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "pair-eventc-first.bin")
		wholeFileStoreSet(store, path, 0)
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))
		p.noteAVScan(landReject(7))
		if !landPairHold(p, 7) {
			t.Fatal("пара не в реестре ожидания подтверждения")
		}

		// Повторный монолит до подтверждения: seen и land поставлены заново —
		// хук C находит наблюдение. Тик до хука не доходит (его не звали):
		// пара всё ещё в реестре.
		p.noteAVScan(landMono(7, 1<<20, path))
		p.noteAVScanHydrateFailed(7, errFake("fake: backend недоступен"))
		if w := p.avScanSnapshotForTest(); w.Events != 1 || w.Files != 1 {
			t.Fatalf("событие C: events=%d files=%d, ожидается 1/1", w.Events, w.Files)
		}
		if n := hook.countWarn("basis=whole-file-hydration-failed"); n != 1 {
			t.Fatalf("Warn основы C = %d, ожидается 1", n)
		}

		// Тики: событие C сняло и ожидающую пару — подтверждать нечего, цикл
		// завершается на первом тике по пустым реестрам (p.wg свободен);
		// второго события A нет (одно требование — одно событие).
		fc.advance(AVScanLandPoll)
		fc.advance(AVScanLandPoll)
		landWaitWG(t, p, "событие C до подтверждения пары")
		if w := p.avScanSnapshotForTest(); w.Events != 1 || w.Files != 1 {
			t.Fatalf("после тика events=%d files=%d, ожидается 1/1 (второго события A нет)", w.Events, w.Files)
		}
		if n := hook.countWarn("basis=whole-file-fetch-answered-then-request-timeout"); n != 0 {
			t.Errorf("Warn основы A = %d, ожидается 0", n)
		}
		if seen, inLand := landHold(p, 7); seen || inLand {
			t.Errorf("после события C ожидания файла: seen=%t land=%t, ожидается false/false", seen, inLand)
		}
		if landPairHold(p, 7) {
			t.Errorf("после события C ожидающая пара не снята")
		}
	})

	t.Run("основы B и пары за один тик", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "pair-landb-same-tick.bin")
		wholeFileStoreSet(store, path, 0)
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))
		p.noteAVScan(landReject(7))
		if !landPairHold(p, 7) {
			t.Fatal("пара не в реестре ожидания подтверждения")
		}

		// Повторный монолит до подтверждения: seen и land поставлены заново
		// (льгота — с момента монолита). Проверки пары 30 с не дают
		// определённого ответа (отказ замера иного рода — Unknown, пара
		// ждёт), замеры посадки тем же путём отвечают тем же отказом — Wait.
		p.noteAVScan(landMono(7, 1<<20, path))
		store.mu.Lock()
		store.standardOfErr = map[string]error{path: errFake("fake: query failed")}
		store.mu.Unlock()
		landTickDone(t, p, fc)
		landTickDone(t, p, fc)
		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("на отказах замера events=%d files=%d, ожидается 0/0", w.Events, w.Files)
		}
		if n := hook.count("av-stall: request timeout pair, event deferred fileID=7"); n != 1 {
			t.Fatalf("Debug-записей event deferred = %d, ожидается 1 (пара ждёт)", n)
		}

		// Отказ снят, часы за льготный период: в одном тике замер посадки
		// успешен (прогресса нет дольше AVScanLandGrace — событие B) и
		// проверка пары успешна (Present). Событие B снимает и ожидающую
		// пару — подтверждения пары в том же тике нет.
		store.mu.Lock()
		store.standardOfErr = nil
		store.mu.Unlock()
		fc.advance(AVScanLandGrace)
		landTickDone(t, p, fc)
		landIdleTicks(fc, 2)
		if w := p.avScanSnapshotForTest(); w.Events != 1 || w.Files != 1 {
			t.Fatalf("после тика events=%d files=%d, ожидается 1/1 (одно событие — основа B)", w.Events, w.Files)
		}
		if n := hook.countWarn("basis=whole-file-fetch-answered-no-landing"); n != 1 {
			t.Fatalf("Warn основы B = %d, ожидается 1", n)
		}
		if n := hook.countWarn("basis=whole-file-fetch-answered-then-request-timeout"); n != 0 {
			t.Errorf("Warn основы A = %d, ожидается 0", n)
		}
		if seen, inLand := landHold(p, 7); seen || inLand {
			t.Errorf("после события B ожидания файла: seen=%t land=%t, ожидается false/false", seen, inLand)
		}
		if landPairHold(p, 7) {
			t.Errorf("после события B ожидающая пара не снята")
		}
	})
}

// TestAVScanPairStopNoEmission — спека «Остановка serve во время
// подтверждения» (итерация 6): stopLanding снимает ожидающую пару — после
// останова ни тиков с замерами, ни событий, ни Warn, ни маркера; тик,
// застрявший в замере пары во время останова, не применяет устаревший
// вердикт; reset() при следующем Start сбрасывает реестр пар — событий по
// паре прошлого запуска нет.
func TestAVScanPairStopNoEmission(t *testing.T) {
	t.Run("останов при ожидающей паре", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "pair-stop.bin")
		wholeFileStoreSet(store, path, 0)
		hook := wholeFileLogCapture(t)
		p.noteAVScan(landMono(7, 1<<20, path))
		p.noteAVScan(landReject(7))
		if !landPairHold(p, 7) {
			t.Fatal("пара не в реестре ожидания подтверждения")
		}

		// Остановка serve: пара снята, цикл завершён.
		p.avScan.stopLanding()
		landWaitWG(t, p, "останов при ожидающей паре")
		if landPairHold(p, 7) {
			t.Fatalf("после останова пара не снята с реестра")
		}

		// Тики после останова: замеров нет, событий, Warn и маркера нет.
		base := standardOfCallsSnapshot(store)
		landIdleTicks(fc, 3)
		if got := standardOfCallsSnapshot(store); got != base {
			t.Errorf("замеров после останова = %d, ожидается %d", got, base)
		}
		landAssertSilent(t, p, hook, "останов при ожидающей паре")

		// Подтекст reset: счётчики и реестры сброшены стартом serve при
		// ожидающей паре — событий по той паре нет.
		t.Run("reset", func(t *testing.T) {
			p2, _, store2, _, _ := newFetchTestProvider(t)
			fc2 := newFakeClock(time.Now())
			p2.clock = fc2
			path2 := localJoin(p2.root, "pair-reset.bin")
			wholeFileStoreSet(store2, path2, 0)
			hook2 := wholeFileLogCapture(t)
			t.Cleanup(p2.avScan.stopLanding)
			p2.noteAVScan(landMono(9, 1<<20, path2))
			p2.noteAVScan(landReject(9))
			if !landPairHold(p2, 9) {
				t.Fatal("пара не в реестре ожидания подтверждения")
			}
			p2.avScan.reset()
			// Тик по пустым реестрам: цикл вышел, замеров и событий нет.
			fc2.advance(AVScanLandPoll)
			waitFor(t, func() bool {
				p2.avScan.mu.Lock()
				defer p2.avScan.mu.Unlock()
				return p2.avScan.landStop == nil
			})
			time.Sleep(5 * time.Millisecond)
			if got := standardOfCallsSnapshot(store2); got != 0 {
				t.Errorf("замеров после reset = %d, ожидается 0", got)
			}
			if w := p2.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
				t.Errorf("после reset events=%d files=%d, ожидается 0/0 (события по сброшенной паре нет)", w.Events, w.Files)
			}
			if n := hook2.countWarn("FETCH_AV_STALL"); n != 0 {
				t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
			}
			if n := hook2.count("[progress] av-stall:"); n != 0 {
				t.Errorf("маркеров = %d, ожидается 0", n)
			}
		})
	})

	t.Run("останов во время замера пары", func(t *testing.T) {
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "pair-stop-io.bin")
		wholeFileStoreSet(store, path, 0)
		bs := &landBlockingStore{fakeStore: store, entered: make(chan struct{}), release: make(chan struct{})}
		p.store = bs
		hook := wholeFileLogCapture(t)
		p.noteAVScan(landMono(7, 1<<20, path))
		p.noteAVScan(landReject(7))

		// Тик входит в замер пары и блокируется; останов во время замера —
		// применение тика видит снятые записи (стоп не ждёт зависших замеров).
		stop := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			p.avScanLandTick(stop)
		}()
		select {
		case <-bs.entered:
		case <-time.After(3 * time.Second):
			t.Fatal("тик не вошёл в замер пары за 3s")
		}
		p.avScan.stopLanding()
		close(bs.release)
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("тик не завершился за 3s после останова")
		}
		landWaitWG(t, p, "останов во время замера пары")
		landAssertSilent(t, p, hook, "останов во время замера пары")
		if landPairHold(p, 7) {
			t.Errorf("после останова пара не снята с реестра")
		}
	})
}

// TestAVScanPairNoSyncIOOnAnswerPath — спека «Проверка вне пути ответа»
// (итерация 6, инвариант I1): между монолитом и отвергнутой джобой
// STANDARD-запросов нет (noteAVScan без I/O — проверка пути пары только
// тиком цикла наблюдения, вне пула FETCH); один тик даёт ровно один
// STANDARD-запрос и фиксирует событие.
func TestAVScanPairNoSyncIOOnAnswerPath(t *testing.T) {
	p, _, store, _, _ := newFetchTestProvider(t)
	fc := newFakeClock(time.Now())
	p.clock = fc
	path := localJoin(p.root, "pair-noio.bin")
	wholeFileStoreSet(store, path, 0)
	t.Cleanup(p.avScan.stopLanding)
	p.noteAVScan(landMono(7, 1<<20, path))
	base := standardOfCallsSnapshot(store)

	p.noteAVScan(landReject(7))
	if got := standardOfCallsSnapshot(store); got != base {
		t.Fatalf("STANDARD-запросов на пути ответа (монолит → отвергнутая джоба) = %d, ожидается %d", got, base)
	}
	if !landPairHold(p, 7) {
		t.Fatal("пара не в реестре ожидания подтверждения")
	}

	landTickDone(t, p, fc)
	if got := standardOfCallsSnapshot(store); got != base+1 {
		t.Errorf("STANDARD-запросов после тика = %d, ожидается %d (запрос пути — только тик)", got, base+1)
	}
	if w := p.avScanSnapshotForTest(); w.Events != 1 || w.Files != 1 {
		t.Fatalf("после тика events=%d files=%d, ожидается 1/1", w.Events, w.Files)
	}
}

// TestAVScanPairHeldSuppressedText — золотая строка Debug-записи подавления
// пары удержанной отменой (change fix-cfapi-avstall-reject-after-hold,
// сценарий «Диагностика»): дословный текст с возрастом отметки до
// миллисекунды; подстрок FETCH_AV_STALL, [progress], fetch-watchdog,
// fetch-first-byte нет — их ищут гейты стенда.
func TestAVScanPairHeldSuppressedText(t *testing.T) {
	got := avScanPairHeldSuppressedText(7, 65536, 4096, 1500*time.Millisecond)
	want := "av-stall: request timeout pair, event suppressed fileID=7 reason=cancel-held timeout_off=65536 timeout_len=4096 held=1.5s"
	if got != want {
		t.Fatalf("текст подавления:\n got %q\nwant %q", got, want)
	}
	for _, banned := range []string{"FETCH_AV_STALL", "[progress]", "fetch-watchdog", "fetch-first-byte"} {
		if strings.Contains(got, banned) {
			t.Errorf("текст подавления содержит запрещённую подстроку %q: %q", banned, got)
		}
	}
}

// TestAVScanPairRejectedAfterHeldCancel — сценарии «Повторный запрос после
// удержанной отмены», «Отвергнутая удержанная джоба», «Отметка истекла до
// отвергнутой джобы», «Отмена удержана, но джоба получила CANCEL_FETCH_DATA»,
// «Подавление по отметке вне пути ответа» (change
// fix-cfapi-avstall-reject-after-hold): при живой отметке «отмена удержана»
// отвергнутая джоба того же файла — в том числе явной сеансной гидратации и
// сама удержанная джоба — пару не ставит и события не фиксирует; одна
// Debug-запись подавления reason=cancel-held на джобу, seen и land не сняты,
// STANDARD-запросов на пути подавления нет, файл состояния не писан;
// истекшая отметка и дошедший CANCEL_FETCH_DATA — действующие правила.
func TestAVScanPairRejectedAfterHeldCancel(t *testing.T) {
	// heldState — состояние «монолит отвечен, отметка удержания жива».
	heldState := func(t *testing.T, onDisk int64) (*Provider, *fakeStore, *fakeClock, string, *logCapture, int) {
		t.Helper()
		p, _, store, _, _ := newFetchTestProvider(t)
		fc := newFakeClock(time.Now())
		p.clock = fc
		path := localJoin(p.root, "held-pair.bin")
		wholeFileStoreSet(store, path, onDisk)
		hook := wholeFileLogCapture(t)
		t.Cleanup(p.avScan.stopLanding)
		p.noteAVScan(landMono(7, 1<<20, path))
		p.noteWholeFileCancelHeld(7)
		return p, store, fc, path, hook, standardOfCallsSnapshot(store)
	}

	t.Run("повторный запрос подавлен, seen и land не сняты", func(t *testing.T) {
		p, store, fc, _, hook, base := heldState(t, 0)

		p.noteAVScan(landReject(7))

		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("после отвергнутой джобы events=%d files=%d, ожидается 0/0 (события нет)", w.Events, w.Files)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Fatalf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
		}
		if n := hook.count("[progress] av-stall:"); n != 0 {
			t.Errorf("маркеров = %d, ожидается 0", n)
		}
		sup := wholeFileLogRecords(hook, "reason=cancel-held")
		if len(sup) != 1 {
			t.Fatalf("записей подавления reason=cancel-held = %d (%v), ожидается 1", len(sup), sup)
		}
		want := "av-stall: request timeout pair, event suppressed fileID=7 reason=cancel-held timeout_off=65536 timeout_len=4096 held=0s"
		if sup[0] != want {
			t.Errorf("запись подавления:\n got %q\nwant %q", sup[0], want)
		}
		if levels := wholeFileLogLevels(hook, "reason=cancel-held"); len(levels) != 1 || levels[0] != logrus.DebugLevel {
			t.Errorf("уровень записи подавления = %v, ожидается [Debug]", levels)
		}
		if seen, inLand := landHold(p, 7); !seen || !inLand {
			t.Fatalf("подавление сняло ожидания: seen=%t land=%t, ожидается оба истинны", seen, inLand)
		}
		if landPairHold(p, 7) {
			t.Fatal("подавленная джоба поставила пару")
		}
		if got := standardOfCallsSnapshot(store); got != base {
			t.Errorf("STANDARD-запросов на пути подавления = %d → %d, ожидается без роста", base, got)
		}
		landTickDone(t, p, fc)
		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Errorf("после тика events=%d files=%d, ожидается 0/0 (пары нет — тик не фиксирует)", w.Events, w.Files)
		}
	})

	t.Run("отвергнутая джоба явной сеансной гидратации подавлена", func(t *testing.T) {
		p, _, _, _, hook, _ := heldState(t, 0)

		p.noteAVScan(landRejectExplicitSession(7))

		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("после отвергнутой джобы events=%d files=%d, ожидается 0/0 (события нет)", w.Events, w.Files)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
		}
		if n := hook.count("[progress] av-stall:"); n != 0 {
			t.Errorf("маркеров = %d, ожидается 0", n)
		}
		if n := hook.count("reason=cancel-held"); n != 1 {
			t.Errorf("записей подавления reason=cancel-held = %d, ожидается 1", n)
		}
		if seen, inLand := landHold(p, 7); !seen || !inLand {
			t.Fatalf("подавление сняло ожидания: seen=%t land=%t, ожидается оба истинны", seen, inLand)
		}
		if landPairHold(p, 7) {
			t.Fatal("подавленная джоба поставила пару")
		}
	})

	t.Run("ещё две отвергнутые джобы — по строке каждая, событий нет", func(t *testing.T) {
		p, _, _, _, hook, _ := heldState(t, 0)
		p.noteAVScan(landReject(7)) // первая строка — сценарий «Повторный запрос после удержанной отмены»

		p.noteAVScan(landRejectOff(7, 131072, 4096))
		p.noteAVScan(landRejectOff(7, 262144, 4096))

		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("после трёх отвергнутых джоб events=%d files=%d, ожидается 0/0", w.Events, w.Files)
		}
		if n := hook.count("reason=cancel-held"); n != 3 {
			t.Errorf("записей подавления reason=cancel-held = %d, ожидается 3 (по одной на джобу)", n)
		}
		if seen, inLand := landHold(p, 7); !seen || !inLand {
			t.Fatalf("подавления сняли ожидания: seen=%t land=%t, ожидается оба истинны", seen, inLand)
		}
	})

	t.Run("отвергнутая удержанная джоба подавлена", func(t *testing.T) {
		p, _, _, _, hook, _ := heldState(t, 0)
		// Сама удержанная джоба: кандидат explicit, hrFail 0x8007018e, отмены
		// до неё не дошло (диагноз D4 — без различия флагов и моментов).
		held := landReject(7)
		held.explicit = true

		p.noteAVScan(held)

		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("после отвергнутой удержанной джобы events=%d files=%d, ожидается 0/0", w.Events, w.Files)
		}
		if n := hook.count("reason=cancel-held"); n != 1 {
			t.Errorf("записей подавления reason=cancel-held = %d, ожидается 1", n)
		}
		if landPairHold(p, 7) {
			t.Fatal("подавленная удержанная джоба поставила пару")
		}
	})

	t.Run("отметка истекла — пара по действующим правилам", func(t *testing.T) {
		// Файл посажен (OnDiskDataSize = размер): основа «нет посадки» не
		// участвует — один тик подтверждает пару событием.
		p, _, fc, _, hook, _ := heldState(t, 1<<20)

		fc.advance(wholeFileCancelHeldTTL) // 2 минуты и более — отметка мертва
		p.noteAVScan(landReject(7))
		if !landPairHold(p, 7) {
			t.Fatal("после истечения отметки пара не в реестре ожидания подтверждения")
		}

		landTickDone(t, p, fc)
		if w := p.avScanSnapshotForTest(); w.Events != 1 || w.Files != 1 {
			t.Fatalf("после тика events=%d files=%d, ожидается 1/1", w.Events, w.Files)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 1 {
			t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 1", n)
		}
		if n := hook.countWarn("basis=whole-file-fetch-answered-then-request-timeout"); n != 1 {
			t.Errorf("Warn без basis пары = %d, ожидается 1", n)
		}
		if n := hook.count("reason=cancel-held"); n != 0 {
			t.Errorf("записей подавления reason=cancel-held = %d, ожидается 0 (отметка истекла)", n)
		}
	})

	t.Run("отмена дошла до джобы — действующее правило отмены", func(t *testing.T) {
		p, _, _, _, hook, _ := heldState(t, 0)
		cancelled := landReject(7)
		cancelled.cancelled = true

		p.noteAVScan(cancelled)

		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("events=%d files=%d, ожидается 0/0 (джоба отменена запросчиком)", w.Events, w.Files)
		}
		if n := hook.count("reason=cancel-held"); n != 0 {
			t.Errorf("записей подавления reason=cancel-held = %d, ожидается 0", n)
		}
		if landPairHold(p, 7) {
			t.Fatal("отменённая запросчиком джоба поставила пару")
		}
	})

	t.Run("файл состояния не писан при подавлении", func(t *testing.T) {
		statePath := filepath.Join(t.TempDir(), "av-stall.txt")
		p, _, _, _, _, _ := heldState(t, 0)
		p.WithAVScanStateFile(statePath)

		p.noteAVScan(landReject(7))

		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("events=%d files=%d, ожидается 0/0", w.Events, w.Files)
		}
		if _, err := os.Stat(statePath); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("файл состояния %s существует (err=%v), ожидается не написан", statePath, err)
		}
	})

	t.Run("снимок монолита без пути — событие не сразу", func(t *testing.T) {
		p, _, _, _, hook, _ := heldState(t, 0)
		// Повторный монолит без пути: снимок пути пуст — действующее правило
		// зафиксировало бы событие сразу; живая отметка удержания сильнее.
		p.noteAVScan(landMono(7, 1<<20, ""))
		p.noteAVScan(landReject(7))

		if w := p.avScanSnapshotForTest(); w.Events != 0 || w.Files != 0 {
			t.Fatalf("events=%d files=%d, ожидается 0/0 (событие без отметки было бы сразу)", w.Events, w.Files)
		}
		if n := hook.countWarn("FETCH_AV_STALL"); n != 0 {
			t.Errorf("Warn FETCH_AV_STALL = %d, ожидается 0", n)
		}
		if n := hook.count("reason=cancel-held"); n != 1 {
			t.Errorf("записей подавления reason=cancel-held = %d, ожидается 1", n)
		}
	})
}
