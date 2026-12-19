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

// Тесты адресации CANCEL_FETCH_DATA (change fix-cfapi-cancel-key-aliasing,
// группы 1–2): реестр хранит ВСЕ активные задания передачи; отмена
// адресуется по RequestKey либо по равному обязательному диапазону; отмена
// без диапазона, с чужим диапазоном и эхо снятого задания (окно 10 с) не
// применяется ни к одному заданию; один колбэк — не более одного флага;
// диагностическая запись CANCEL_FETCH_DATA несёт диапазон, active и match.
//
// mutate_test_job_number: 60
package cfapi

import (
	"sync"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
)

// testMiB — 8 МиБ (размер диапазона HydrateChunk CLI-гидрации; масштабы
// сценариев — трасса S3 proposal: явные запросы 8 МиБ и 4 КиБ на стыке).
const testMiB = int64(8388608)

// registerFetchJobs — регистрация заданий гидратации в диспетчере (порядок
// регистрации = порядок аргументов; он определяет адресата при равных
// диапазонах).
func registerFetchJobs(t *testing.T, d *Dispatcher, jobs ...*FetchDataJob) {
	t.Helper()
	for _, j := range jobs {
		if err := d.OnFetchData(j); err != nil {
			t.Fatalf("OnFetchData(transfer=%d off=%d len=%d): %v", j.TransferKey, j.RequiredOffset, j.RequiredLength, err)
		}
	}
}

// lateEchoJobs — контекст гейта G-HYD-0 (трасса S3): диапазон 1 [0, 8 МиБ)
// отвечен и снят с учёта; активны парные запросы стыка диапазонов —
// [8 МиБ, +4 КиБ) и [8 МиБ, +8 МиБ) одной передачи 42.
func lateEchoJobs(t *testing.T, d *Dispatcher) (second, third *FetchDataJob) {
	t.Helper()
	first := &FetchDataJob{TransferKey: 42, RequiredOffset: 0, RequiredLength: testMiB}
	second = &FetchDataJob{TransferKey: 42, RequiredOffset: testMiB, RequiredLength: 4096}
	third = &FetchDataJob{TransferKey: 42, RequiredOffset: testMiB, RequiredLength: testMiB}
	registerFetchJobs(t, d, first, second, third)
	d.Complete(first) // диапазон 1 отвечен и снят с учёта
	if d.ActiveFetch() != 2 {
		t.Fatalf("ActiveFetch = %d, ожидается 2 (диапазон 1 снят с учёта)", d.ActiveFetch())
	}
	return second, third
}

// TestDispatcherCancelLateEchoAfterAnswer — сценарий «Поздняя отмена
// отвеченного запроса»: отмена (0, 8 МиБ) приходит после ответа диапазона 1
// — равного диапазона среди активных нет, ни одно задание не отменяется.
func TestDispatcherCancelLateEchoAfterAnswer(t *testing.T) {
	d := NewDispatcher(DefaultQueueOptions())
	second, third := lateEchoJobs(t, d)

	if err := d.OnCancelFetchData(&CancelFetchDataJob{TransferKey: 42, FileOffset: 0, Length: testMiB}); err != nil {
		t.Fatalf("OnCancelFetchData: %v", err)
	}
	if second.Cancel.Load() || third.Cancel.Load() {
		t.Error("поздняя отмена отвеченного запроса поставила флаг активному заданию")
	}
	if d.ActiveFetch() != 2 {
		t.Errorf("ActiveFetch = %d, ожидается 2", d.ActiveFetch())
	}
}

// TestDispatcherCancelWideRangeIsNotAddress — сценарий «Широкий диапазон не
// является адресом»: implicit «весь файл» (0, 16 МиБ) не равен ни одному
// активному заданию — никому не применяется (пересечение адресом не
// считается, D2).
func TestDispatcherCancelWideRangeIsNotAddress(t *testing.T) {
	d := NewDispatcher(DefaultQueueOptions())
	second, third := lateEchoJobs(t, d)

	if err := d.OnCancelFetchData(&CancelFetchDataJob{TransferKey: 42, FileOffset: 0, Length: 2 * testMiB}); err != nil {
		t.Fatalf("OnCancelFetchData: %v", err)
	}
	if second.Cancel.Load() || third.Cancel.Load() {
		t.Error("широкий диапазон (implicit «весь файл») задел активные задания")
	}
}

// TestDispatcherCancelExactRangeAmongOverlapping — сценарий «Точный диапазон
// среди пересекающихся заданий»: отмена (8 МиБ, 4 КиБ) адресует ровно
// парный запрос 4 КиБ; соседний запрос 8 МиБ (диапазон пересекается, но не
// равен) не тронут.
func TestDispatcherCancelExactRangeAmongOverlapping(t *testing.T) {
	d := NewDispatcher(DefaultQueueOptions())
	second, third := lateEchoJobs(t, d)

	if err := d.OnCancelFetchData(&CancelFetchDataJob{TransferKey: 42, FileOffset: testMiB, Length: 4096}); err != nil {
		t.Fatalf("OnCancelFetchData: %v", err)
	}
	if !second.Cancel.Load() {
		t.Error("отмена точного диапазона не дошла до задания [8 МиБ, +4 КиБ)")
	}
	if third.Cancel.Load() {
		t.Error("отмена диапазона 4 КиБ задела пересекающееся задание [8 МиБ, +8 МиБ)")
	}
}

// TestDispatcherCancelUnaddressedIgnored — сценарий «Отмена без диапазона»:
// Length = 0 при RequestKey по умолчанию не содержит адреса — задание не
// отменяется (D3: «задание существует» не значит «отмена адресована ему»).
func TestDispatcherCancelUnaddressedIgnored(t *testing.T) {
	d := NewDispatcher(DefaultQueueOptions())
	job := &FetchDataJob{TransferKey: 42, RequiredOffset: 0, RequiredLength: 4096}
	registerFetchJobs(t, d, job)

	if err := d.OnCancelFetchData(&CancelFetchDataJob{TransferKey: 42, FileOffset: 0, Length: 0}); err != nil {
		t.Fatalf("OnCancelFetchData: %v", err)
	}
	if job.Cancel.Load() {
		t.Error("отмена без диапазона отменила единственное активное задание")
	}
	if d.ActiveFetch() != 1 {
		t.Errorf("ActiveFetch = %d, ожидается 1", d.ActiveFetch())
	}
}

// TestDispatcherCancelBeforeFetch — сценарий «Отмена раньше задания»:
// могильного камня нет — отмена, пришедшая до регистрации задания с тем же
// диапазоном, не применяется; задание обслуживается без флага.
func TestDispatcherCancelBeforeFetch(t *testing.T) {
	d := NewDispatcher(DefaultQueueOptions())

	if err := d.OnCancelFetchData(&CancelFetchDataJob{TransferKey: 42, FileOffset: 0, Length: 4096}); err != nil {
		t.Fatalf("OnCancelFetchData до регистрации: %v", err)
	}
	if d.Cancelled() != 1 {
		t.Errorf("Cancelled = %d, ожидается 1 (колбэк обработан)", d.Cancelled())
	}

	job := &FetchDataJob{TransferKey: 42, RequiredOffset: 0, RequiredLength: 4096}
	registerFetchJobs(t, d, job)
	if job.Cancel.Load() {
		t.Error("флаг ранней отмены дожил до нового задания (могильный камень)")
	}
	if d.ActiveFetch() != 1 {
		t.Errorf("ActiveFetch = %d, ожидается 1", d.ActiveFetch())
	}
}

// TestDispatcherCancelOneJobPerCallback — сценарий «Один колбэк — одно
// задание»: при двух активных заданиях с равными диапазонами флаг получает
// первое зарегистрированное (D4); остальные не задеваются.
func TestDispatcherCancelOneJobPerCallback(t *testing.T) {
	d := NewDispatcher(DefaultQueueOptions())
	first := &FetchDataJob{TransferKey: 42, RequiredOffset: 0, RequiredLength: 4096}
	second := &FetchDataJob{TransferKey: 42, RequiredOffset: 0, RequiredLength: 4096}
	registerFetchJobs(t, d, first, second)

	if err := d.OnCancelFetchData(&CancelFetchDataJob{TransferKey: 42, FileOffset: 0, Length: 4096}); err != nil {
		t.Fatalf("OnCancelFetchData: %v", err)
	}
	if !first.Cancel.Load() {
		t.Error("отмена не дошла до первого зарегистрированного задания")
	}
	if second.Cancel.Load() {
		t.Error("один колбэк отменил второе задание с равным диапазоном")
	}
}

// TestDispatcherCancelSameRangeEcho — сценарий «Повтор диапазона — эхо
// ответа»: задание снято с учёта в t0, новое задание с тем же диапазоном
// зарегистрировано; отмена в t0+1 с — эхо (не применяется), в t0+11 с —
// за пределами окна — применяется (D5; часы d.now подменены).
func TestDispatcherCancelSameRangeEcho(t *testing.T) {
	base := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	now := base
	d := NewDispatcher(DefaultQueueOptions())
	d.now = func() time.Time { return now }

	first := &FetchDataJob{TransferKey: 42, RequiredOffset: 0, RequiredLength: 4096}
	registerFetchJobs(t, d, first)
	d.Complete(first) // снятие с учёта в t0 — запись эха диапазона [0,4 КиБ)

	second := &FetchDataJob{TransferKey: 42, RequiredOffset: 0, RequiredLength: 4096}
	registerFetchJobs(t, d, second)

	now = base.Add(time.Second)
	if err := d.OnCancelFetchData(&CancelFetchDataJob{TransferKey: 42, FileOffset: 0, Length: 4096}); err != nil {
		t.Fatalf("OnCancelFetchData в окне эха: %v", err)
	}
	if second.Cancel.Load() {
		t.Error("отмена в пределах окна эха поставила флаг новому заданию")
	}

	now = base.Add(11 * time.Second)
	if err := d.OnCancelFetchData(&CancelFetchDataJob{TransferKey: 42, FileOffset: 0, Length: 4096}); err != nil {
		t.Fatalf("OnCancelFetchData за пределами окна: %v", err)
	}
	if !second.Cancel.Load() {
		t.Error("отмена за пределами окна эха не дошла до задания")
	}
}

// TestDispatcherCancelOtherTransfer — сценарий «Чужая передача»: отмена
// передачи 43 не задевает активное задание передачи 42.
func TestDispatcherCancelOtherTransfer(t *testing.T) {
	d := NewDispatcher(DefaultQueueOptions())
	job := &FetchDataJob{TransferKey: 42, RequiredOffset: 0, RequiredLength: 4096}
	registerFetchJobs(t, d, job)

	if err := d.OnCancelFetchData(&CancelFetchDataJob{TransferKey: 43, FileOffset: 0, Length: 4096}); err != nil {
		t.Fatalf("OnCancelFetchData: %v", err)
	}
	if job.Cancel.Load() {
		t.Error("отмена чужой передачи поставила флаг заданию")
	}
	if d.ActiveFetch() != 1 {
		t.Errorf("ActiveFetch = %d, ожидается 1", d.ActiveFetch())
	}
}

// TestDispatcherActiveFetchCountsAllJobsOfTransfer — сценарий «Реестр хранит
// все задания передачи»: два задания передачи 42 с RequestKey 0 и разными
// диапазонами считаются обоими; после снятия первого второе остаётся
// адресуемым своим диапазоном.
func TestDispatcherActiveFetchCountsAllJobsOfTransfer(t *testing.T) {
	d := NewDispatcher(DefaultQueueOptions())
	first := &FetchDataJob{TransferKey: 42, RequiredOffset: 0, RequiredLength: 4096}
	second := &FetchDataJob{TransferKey: 42, RequiredOffset: 4096, RequiredLength: 4096}
	registerFetchJobs(t, d, first, second)
	if d.ActiveFetch() != 2 {
		t.Fatalf("ActiveFetch = %d, ожидается 2 (реестр хранит оба задания)", d.ActiveFetch())
	}

	d.Complete(first)
	if d.ActiveFetch() != 1 {
		t.Fatalf("ActiveFetch после Complete = %d, ожидается 1", d.ActiveFetch())
	}

	if err := d.OnCancelFetchData(&CancelFetchDataJob{TransferKey: 42, FileOffset: 4096, Length: 4096}); err != nil {
		t.Fatalf("OnCancelFetchData: %v", err)
	}
	if !second.Cancel.Load() {
		t.Error("отмена по диапазону второго задания не дошла до него")
	}
	if first.Cancel.Load() {
		t.Error("флаг поставлен снятому с учёта заданию")
	}
}

// cancelLogCapture — хук dispatcherLogger: снимок сообщений для проверки
// дословной записи CANCEL_FETCH_DATA.
type cancelLogCapture struct {
	mu       sync.Mutex
	messages []string
}

func (h *cancelLogCapture) Fire(e *logrus.Entry) error {
	h.mu.Lock()
	h.messages = append(h.messages, e.Message)
	h.mu.Unlock()
	return nil
}

func (h *cancelLogCapture) Levels() []logrus.Level { return logrus.AllLevels }

func (h *cancelLogCapture) snapshot() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.messages...)
}

// TestDispatcherCancelLogFields — требование «Запись CANCEL_FETCH_DATA несёт
// диапазон и класс исхода»: дословный формат с off/len/active/match —
// применённая мимо отмена = stale, отмена без активных заданий = none.
func TestDispatcherCancelLogFields(t *testing.T) {
	hook := &cancelLogCapture{}
	prevHooks, prevLevel := dispatcherLogger.Hooks, dispatcherLogger.Level
	dispatcherLogger.AddHook(hook)
	dispatcherLogger.SetLevel(logrus.DebugLevel)
	t.Cleanup(func() {
		dispatcherLogger.Hooks = prevHooks
		dispatcherLogger.SetLevel(prevLevel)
	})

	d := NewDispatcher(DefaultQueueOptions())
	first := &FetchDataJob{TransferKey: 42, RequiredOffset: 0, RequiredLength: 4096}
	second := &FetchDataJob{TransferKey: 42, RequiredOffset: testMiB, RequiredLength: testMiB}
	registerFetchJobs(t, d, first, second)

	if err := d.OnCancelFetchData(&CancelFetchDataJob{TransferKey: 42, FileOffset: 0, Length: testMiB, Flags: CallbackCancelFlagIOAborted}); err != nil {
		t.Fatalf("OnCancelFetchData: %v", err)
	}
	want := "CANCEL_FETCH_DATA: transferKey=42 requestKey=0 off=0 len=8388608 flags=0x2 class=canceled active=2 match=stale"
	found := false
	for _, m := range hook.snapshot() {
		if m == want {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("запись %q не найдена в журнале: %v", want, hook.snapshot())
	}

	// Отмена без активных заданий передачи — active=0 match=none.
	if err := d.OnCancelFetchData(&CancelFetchDataJob{TransferKey: 43, FileOffset: 0, Length: 4096}); err != nil {
		t.Fatalf("OnCancelFetchData без активных: %v", err)
	}
	wantNone := "CANCEL_FETCH_DATA: transferKey=43 requestKey=0 off=0 len=4096 flags=0x0 class=canceled active=0 match=none"
	found = false
	for _, m := range hook.snapshot() {
		if m == wantNone {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("запись %q не найдена в журнале: %v", wantNone, hook.snapshot())
	}
}

// cancelObserverCapture — запись вызовов наблюдателя отмены (change
// fix-cfapi-backoff-after-interrupted-hydration): все вызовы с владельцами
// и колбэками. Наблюдатель зовут на стеке колбэка, конкурентный подтест —
// из горутин: блокировка под mu.
type cancelObserverCapture struct {
	mu      sync.Mutex
	hits    []*FetchDataJob
	cancels []*CancelFetchDataJob
}

func (c *cancelObserverCapture) observe(hit *FetchDataJob, cancel *CancelFetchDataJob) {
	// Чтение момента постановки владельца — контракт D9: задание-владелец
	// выбрано под d.mu, QueuedAt присвоен под тем же замком.
	_ = hit.QueuedAt
	c.mu.Lock()
	c.hits = append(c.hits, hit)
	c.cancels = append(c.cancels, cancel)
	c.mu.Unlock()
}

func (c *cancelObserverCapture) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.hits)
}

func (c *cancelObserverCapture) lastOwner() *FetchDataJob {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.hits) == 0 {
		return nil
	}
	return c.hits[len(c.hits)-1]
}

// TestContainFetchCancel — чистая функция атрибуции остатка (сценарий
// «Остаток порционной доставки», «Отмена без задания отметки не даёт»):
// вложенный и равный диапазон — задание; охват двух заданий, отмена без
// диапазона, отрицательный offset, пустой список — nil; из двух содержащих —
// первое по регистрации.
func TestContainFetchCancel(t *testing.T) {
	first := &FetchDataJob{TransferKey: 42, RequiredOffset: 0, RequiredLength: testMiB}
	second := &FetchDataJob{TransferKey: 42, RequiredOffset: testMiB, RequiredLength: testMiB}
	sameAsFirst := &FetchDataJob{TransferKey: 42, RequiredOffset: 0, RequiredLength: testMiB}
	// negative — кандидат с диапазоном, начатым до нуля: арифметика вложенности
	// для отмены [-4096, 0) сходится, владельца даёт только защитный guard
	// containFetchCancel против отрицательного FileOffset.
	negative := &FetchDataJob{TransferKey: 42, RequiredOffset: -8192, RequiredLength: 16384}
	cases := []struct {
		name       string
		candidates []*FetchDataJob
		job        *CancelFetchDataJob
		want       *FetchDataJob
	}{
		{"строго внутри задания", []*FetchDataJob{first}, &CancelFetchDataJob{TransferKey: 42, FileOffset: testMiB / 2, Length: testMiB / 4}, first},
		{"равен диапазону задания", []*FetchDataJob{first}, &CancelFetchDataJob{TransferKey: 42, FileOffset: 0, Length: testMiB}, first},
		{"охватывает два задания", []*FetchDataJob{first, second}, &CancelFetchDataJob{TransferKey: 42, FileOffset: 0, Length: 2 * testMiB}, nil},
		{"отмена без диапазона", []*FetchDataJob{first}, &CancelFetchDataJob{TransferKey: 42, FileOffset: 0, Length: 0}, nil},
		{"отрицательный FileOffset отмены при содержащем кандидате", []*FetchDataJob{negative}, &CancelFetchDataJob{TransferKey: 42, FileOffset: -4096, Length: 4096}, nil},
		{"пустой список заданий", nil, &CancelFetchDataJob{TransferKey: 42, FileOffset: 0, Length: 4096}, nil},
		{"из двух содержащих — первое по регистрации", []*FetchDataJob{first, sameAsFirst}, &CancelFetchDataJob{TransferKey: 42, FileOffset: 4096, Length: 4096}, first},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := containFetchCancel(tc.candidates, tc.job); got != tc.want {
				t.Fatalf("containFetchCancel = %v, ожидается %v", got, tc.want)
			}
		})
	}
}

// TestDispatcherFetchCancelObserver — контракт наблюдателя отмены
// (change fix-cfapi-backoff-after-interrupted-hydration, design.md D2/D6):
// владелец — адресованное задание (match=range/request-key) либо задание,
// чей диапазон содержит диапазон отмены остатка (match=stale); не
// отнесённые отмены (none, unaddressed, echo, stale вне диапазонов) и
// отсутствие наблюдателя владельца не дают; конкурентный подтест — гонка
// постановки и отмены при наблюдателе, читающем QueuedAt (под -race).
func TestDispatcherFetchCancelObserver(t *testing.T) {
	d := NewDispatcher(DefaultQueueOptions())
	obs := &cancelObserverCapture{}
	d.SetOnFetchCancel(obs.observe)

	rangeJob := &FetchDataJob{TransferKey: 42, RequiredOffset: 0, RequiredLength: testMiB}
	keyJob := &FetchDataJob{TransferKey: 43, RequiredOffset: 0, RequiredLength: 4096, RequestKey: RequestKey(777)}
	restJob := &FetchDataJob{TransferKey: 44, RequiredOffset: 0, RequiredLength: 64 << 10}
	registerFetchJobs(t, d, rangeJob, keyJob, restJob)

	// match=range: владелец — адресованное задание, флаг уже поставлен.
	if err := d.OnCancelFetchData(&CancelFetchDataJob{TransferKey: 42, FileOffset: 0, Length: testMiB}); err != nil {
		t.Fatalf("OnCancelFetchData(range): %v", err)
	}
	if n := obs.count(); n != 1 {
		t.Fatalf("вызовов наблюдателя = %d, ожидается 1 (match=range)", n)
	}
	if owner := obs.lastOwner(); owner != rangeJob {
		t.Fatalf("владелец при match=range — %v, ожидается само адресованное задание", owner)
	}
	if !rangeJob.Cancel.Load() {
		t.Fatal("флаг Cancel адресованному заданию не поставлен до вызова наблюдателя")
	}

	// match=request-key: владелец — задание с совпавшим ключом.
	if err := d.OnCancelFetchData(&CancelFetchDataJob{TransferKey: 43, RequestKey: RequestKey(777), FileOffset: 0, Length: 4096}); err != nil {
		t.Fatalf("OnCancelFetchData(request-key): %v", err)
	}
	if n := obs.count(); n != 2 {
		t.Fatalf("вызовов наблюдателя = %d, ожидается 2 (match=request-key)", n)
	}
	if owner := obs.lastOwner(); owner != keyJob {
		t.Fatalf("владелец при match=request-key — %v, ожидается задание с ключом", owner)
	}
	if !keyJob.Cancel.Load() {
		t.Fatal("флаг Cancel заданию по RequestKey не поставлен")
	}

	// match=stale с вложенным диапазоном: владелец — задание, чей диапазон
	// содержит диапазон отмены; флаг не ставится.
	if err := d.OnCancelFetchData(&CancelFetchDataJob{TransferKey: 44, FileOffset: 8 << 10, Length: 56 << 10}); err != nil {
		t.Fatalf("OnCancelFetchData(stale остаток): %v", err)
	}
	if n := obs.count(); n != 3 {
		t.Fatalf("вызовов наблюдателя = %d, ожидается 3 (stale остаток)", n)
	}
	if owner := obs.lastOwner(); owner != restJob {
		t.Fatalf("владелец остатка — %v, ожидается задание с содержащим диапазоном", owner)
	}
	if restJob.Cancel.Load() {
		t.Fatal("вложенный диапазон остатка поставил флаг Cancel")
	}

	// Не отнесённые отмены — наблюдателя нет: none (чужая передача),
	// unaddressed (без диапазона), echo (повтор диапазона снятого задания),
	// stale вне диапазонов заданий.
	if err := d.OnCancelFetchData(&CancelFetchDataJob{TransferKey: 99, FileOffset: 0, Length: 4096}); err != nil {
		t.Fatalf("OnCancelFetchData(none): %v", err)
	}
	if err := d.OnCancelFetchData(&CancelFetchDataJob{TransferKey: 42, FileOffset: 0, Length: 0}); err != nil {
		t.Fatalf("OnCancelFetchData(unaddressed): %v", err)
	}
	echoBase := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	now := echoBase
	d.now = func() time.Time { return now }
	echoFirst := &FetchDataJob{TransferKey: 45, RequiredOffset: 0, RequiredLength: 4096}
	echoSecond := &FetchDataJob{TransferKey: 45, RequiredOffset: 0, RequiredLength: 4096}
	registerFetchJobs(t, d, echoFirst, echoSecond)
	d.Complete(echoFirst) // снятие с учёта — запись эха диапазона [0,4096)
	now = echoBase.Add(time.Second)
	if err := d.OnCancelFetchData(&CancelFetchDataJob{TransferKey: 45, FileOffset: 0, Length: 4096}); err != nil {
		t.Fatalf("OnCancelFetchData(echo): %v", err)
	}
	if err := d.OnCancelFetchData(&CancelFetchDataJob{TransferKey: 44, FileOffset: testMiB, Length: testMiB}); err != nil {
		t.Fatalf("OnCancelFetchData(stale вне диапазонов): %v", err)
	}
	if n := obs.count(); n != 3 {
		t.Fatalf("не отнесённые отмены вызвали наблюдателя: вызовов = %d, ожидается 3", n)
	}

	// Снятый наблюдатель — вызова нет; без наблюдателя — без паники.
	d.SetOnFetchCancel(nil)
	if err := d.OnCancelFetchData(&CancelFetchDataJob{TransferKey: 44, FileOffset: 8 << 10, Length: 56 << 10}); err != nil {
		t.Fatalf("OnCancelFetchData без наблюдателя: %v", err)
	}
	if n := obs.count(); n != 3 {
		t.Fatalf("nil-наблюдатель вызван: вызовов = %d, ожидается 3", n)
	}
	d2 := NewDispatcher(DefaultQueueOptions())
	registerFetchJobs(t, d2, &FetchDataJob{TransferKey: 46, RequiredOffset: 0, RequiredLength: 4096})
	if err := d2.OnCancelFetchData(&CancelFetchDataJob{TransferKey: 46, FileOffset: 1024, Length: 2048}); err != nil {
		t.Fatalf("OnCancelFetchData без наблюдателя (новый диспетчер): %v", err)
	}

	// Гонка постановки и отмены (под -race): наблюдатель читает QueuedAt
	// владельца, выбранного под d.mu, — happens-before даёт блокировка
	// диспетчера (design.md D9).
	t.Run("гонка постановки и отмены", func(t *testing.T) {
		d := NewDispatcher(DefaultQueueOptions())
		obs := &cancelObserverCapture{}
		d.SetOnFetchCancel(obs.observe)
		const n = 300
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			for i := 0; i < n; i++ {
				_ = d.OnFetchData(&FetchDataJob{TransferKey: 7, FileID: uint64(i%4 + 1), RequiredOffset: int64(i) * 4096, RequiredLength: 4096})
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < n; i++ {
				_ = d.OnCancelFetchData(&CancelFetchDataJob{TransferKey: 7, FileOffset: int64(i) * 4096, Length: 4096, Flags: CallbackCancelFlagNone})
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < n; i++ {
				_ = d.OnCancelFetchData(&CancelFetchDataJob{TransferKey: 7, FileOffset: int64(i)*4096 + 1024, Length: 2048, Flags: CallbackCancelFlagNone})
			}
		}()
		wg.Wait()
		if n := obs.count(); n == 0 {
			t.Fatal("наблюдатель не вызван ни разу за гонку постановки и отмены")
		}
	})
}
