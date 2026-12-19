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

package cfapi

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/juicedata/juicefs/pkg/utils"
)

// dispatcherLogger — след постановки NOTIFY-заданий в очереди (трассировка
// U19: средний хоп между thunk'ом и движком; только счётчики и лог, I/O нет).
var dispatcherLogger = utils.GetLogger("cfapi")

// CallbackDispatcher — интерфейс-разделитель между cfapi (thunk'и) и движком
// провайдера (pkg/cfprovider). Движок либо потребляет очереди Dispatcher,
// либо реализует интерфейс сам (подменная реализация в тестах — без
// cldapi.dll, спека «Движок проверяется без Cloud Files API»).
//
// Одиннадцать методов — по таблице callback'ов design.md D5. Методы вызываются
// на стеке callback'а: implementations must not block on I/O — только
// постановка в очередь; переполнение — ошибка без блокировки (U13).
type CallbackDispatcher interface {
	OnFetchData(job *FetchDataJob) error
	OnCancelFetchData(job *CancelFetchDataJob) error
	OnFetchPlaceholders(job *FetchPlaceholdersJob) error
	OnCancelFetchPlaceholders(job *CancelFetchPlaceholdersJob) error
	OnNotifyFileCloseCompletion(job *NotifyFileCloseCompletionJob) error
	OnNotifyFileRenamed(job *NotifyFileRenamedJob) error
	OnNotifyFileDeleted(job *NotifyFileDeletedJob) error
	OnNotifyDehydrate(job *NotifyDehydrateJob) error
	OnNotifyDirectoryCreated(job *NotifyDirectoryCreatedJob) error
	OnNotifyDirectoryRenamed(job *NotifyDirectoryRenamedJob) error
	OnNotifyDirectoryDeleted(job *NotifyDirectoryDeletedJob) error
}

// ErrQueueFull — очередь заданий переполнена: задание не поставлено,
// callback вернулся не блокируя (спека «Переполненная очередь»).
var ErrQueueFull = errors.New("cfapi: очередь заданий переполнена")

// QueueOptions — ёмкости очередей диспетчера.
type QueueOptions struct {
	FetchData         int // FETCH_DATA (гидратация)
	FetchPlaceholders int // FETCH_PLACEHOLDERS (наполнение)
	CloseCompletion   int // NOTIFY_FILE_CLOSE_COMPLETION (выгрузка)
	FileRenamed       int
	FileDeleted       int
	Dehydrate         int // NOTIFY_DEHYDRATE (blocked-style — ack обязателен, fix-cfapi-followups 29.11)
	DirectoryCreated  int // без OS-callback'а; источник — запасной механизм U9
	DirectoryRenamed  int
	DirectoryDeleted  int
	// FetchDataOverflow — канал заданий FETCH_DATA, отброшенных при
	// переполнении основной очереди (U13): движок отвечает на каждое
	// StatusCloudFileRequestCanceled из воркера (не из thunk'а).
	FetchDataOverflow int
}

// DefaultQueueOptions — ёмкости по умолчанию. Гидратация и уведомления —
// с запасом: постановка из callback'а обязана быть ненаказуемо быстрой
// (спека «Очередь без воркеров»: 1000 событий < 1 c).
func DefaultQueueOptions() QueueOptions {
	return QueueOptions{
		FetchData:         4096,
		FetchPlaceholders: 1024,
		CloseCompletion:   4096,
		FileRenamed:       1024,
		FileDeleted:       1024,
		Dehydrate:         1024,
		DirectoryCreated:  256,
		DirectoryRenamed:  512,
		DirectoryDeleted:  512,
		FetchDataOverflow: 256,
	}
}

// fetchEcho — запись кольца эха: задание передачи, снятое с учёта в момент at
// (change fix-cfapi-cancel-key-aliasing, D5). Отмена, диапазон которой равен
// диапазону задания, снятого с учёта менее cancelEchoWindow назад, — эхо
// ответа платформы, а не адрес живому запросу: на платформе RequestKey у всех
// запросов равен CF_REQUEST_KEY_DEFAULT, и единственный адрес в колбэке
// отмены — диапазон.
type fetchEcho struct {
	transfer TransferKey
	off, len int64
	at       time.Time
}

// cancelMatch — класс исхода адресации CANCEL_FETCH_DATA (поле match=
// записи CANCEL_FETCH_DATA; change fix-cfapi-cancel-key-aliasing).
type cancelMatch string

const (
	cancelMatchNone        cancelMatch = "none"        // активных заданий передачи нет
	cancelMatchUnaddressed cancelMatch = "unaddressed" // нет ни диапазона, ни RequestKey — адресата не угадываем (D3)
	cancelMatchEcho        cancelMatch = "echo"        // диапазон равен диапазону задания, снятого с учёта в пределах окна (D5)
	cancelMatchStale       cancelMatch = "stale"       // среди активных заданий передачи нет равного диапазона (D2)
	cancelMatchRequestKey  cancelMatch = "request-key" // RequestKey совпал ровно с одним заданием (D7)
	cancelMatchRange       cancelMatch = "range"       // равный обязательный диапазон (D2)

	cancelEchoWindow = 10 * time.Second // срок, в котором отмена снятого задания — эхо ответа (D5)
	cancelEchoRing   = 256              // число последних снятых заданий в кольце эха (D5)
)

// Dispatcher — реализация CallbackDispatcher на буферизованных очередях:
// thunk'и ставят задания, воркеры движка разбирают по каналам-геттерам.
// Отмена: реестр хранит ВСЕ активные задания передачи в порядке регистрации
// (change fix-cfapi-cancel-key-aliasing) — CANCEL_* адресуется по RequestKey
// либо по равенству обязательного диапазона и ставит флаг Cancel не более
// чем одному заданию, воркер проверяет флаг между порциями. I/O (hub, диск,
// CfExecute) в Dispatcher отсутствует — только очереди и счётчики.
type Dispatcher struct {
	fetchData         chan *FetchDataJob
	fetchDataOverflow chan *FetchDataJob
	fetchPlaceholders chan *FetchPlaceholdersJob
	closeCompletion   chan *NotifyFileCloseCompletionJob
	fileRenamed       chan *NotifyFileRenamedJob
	fileDeleted       chan *NotifyFileDeletedJob
	dehydrate         chan *NotifyDehydrateJob
	directoryCreated  chan *NotifyDirectoryCreatedJob
	directoryRenamed  chan *NotifyDirectoryRenamedJob
	directoryDeleted  chan *NotifyDirectoryDeletedJob

	mu               sync.Mutex
	activeFetch      map[TransferKey][]*FetchDataJob       // активные задания передачи, в порядке регистрации
	activeFetchCount int                                   // всего активных заданий гидратации (по всем передачам)
	activePopulation map[TransferKey]*FetchPlaceholdersJob // ключ — TransferKey
	echoes           [cancelEchoRing]fetchEcho             // кольцо последних снятых заданий (эхо-гвард D5)
	echoNext         int                                   // следующий слот кольца echoes
	now              func() time.Time                      // часы адресации отмены (дефолт time.Now; тесты подменяют)
	// onFetchCancel — наблюдатель отмены, отнесённой к заданию (change
	// fix-cfapi-backoff-after-interrupted-hydration): вызывается вне d.mu с
	// заданием-владельцем отмены — адресованным (hit != nil) либо найденным
	// по вложенности диапазона отмены (containFetchCancel, отмена остатка
	// порционной доставки). Только уведомление: политик и I/O здесь нет —
	// решение, означает ли отмена «потребитель ушёл», принимает владелец
	// наблюдателя (pkg/cfprovider). nil — наблюдателя нет. Чтение и запись —
	// под d.mu: поле публикуется при старте пула, когда колбэки фильтра уже
	// приходят.
	onFetchCancel func(hit *FetchDataJob, cancel *CancelFetchDataJob)

	enqueued  atomic.Int64 // принятых заданий
	dropped   atomic.Int64 // отброшено при переполнении очередей
	cancelled atomic.Int64 // обработанных CANCEL_*
}

// NewDispatcher создаёт диспетчер с очередями заданных ёмкостей
// (обрезать до 1 при неадекватных значениях).
func NewDispatcher(opts QueueOptions) *Dispatcher {
	minCap := func(n int) int {
		if n < 1 {
			return 1
		}
		return n
	}
	return &Dispatcher{
		fetchData:         make(chan *FetchDataJob, minCap(opts.FetchData)),
		fetchDataOverflow: make(chan *FetchDataJob, minCap(opts.FetchDataOverflow)),
		fetchPlaceholders: make(chan *FetchPlaceholdersJob, minCap(opts.FetchPlaceholders)),
		closeCompletion:   make(chan *NotifyFileCloseCompletionJob, minCap(opts.CloseCompletion)),
		fileRenamed:       make(chan *NotifyFileRenamedJob, minCap(opts.FileRenamed)),
		fileDeleted:       make(chan *NotifyFileDeletedJob, minCap(opts.FileDeleted)),
		dehydrate:         make(chan *NotifyDehydrateJob, minCap(opts.Dehydrate)),
		directoryCreated:  make(chan *NotifyDirectoryCreatedJob, minCap(opts.DirectoryCreated)),
		directoryRenamed:  make(chan *NotifyDirectoryRenamedJob, minCap(opts.DirectoryRenamed)),
		directoryDeleted:  make(chan *NotifyDirectoryDeletedJob, minCap(opts.DirectoryDeleted)),
		activeFetch:       make(map[TransferKey][]*FetchDataJob),
		activePopulation:  make(map[TransferKey]*FetchPlaceholdersJob),
		now:               time.Now,
	}
}

// addActiveLocked — регистрация задания гидратации в реестре активных
// (вызывается под d.mu). Реестр хранит ВСЕ задания передачи — поздняя отмена
// на уже отвеченный запрос не должна находить в слоте чужое задание
// (change fix-cfapi-cancel-key-aliasing, root cause).
func (d *Dispatcher) addActiveLocked(job *FetchDataJob) {
	d.activeFetch[job.TransferKey] = append(d.activeFetch[job.TransferKey], job)
	d.activeFetchCount++
}

// removeActiveLocked снимает с учёта именно это задание (идентичность
// указателя; вызывается под d.mu); false — задания в реестре уже нет.
func (d *Dispatcher) removeActiveLocked(job *FetchDataJob) bool {
	jobs := d.activeFetch[job.TransferKey]
	for i, j := range jobs {
		if j != job {
			continue
		}
		jobs = append(jobs[:i], jobs[i+1:]...)
		if len(jobs) == 0 {
			delete(d.activeFetch, job.TransferKey)
		} else {
			d.activeFetch[job.TransferKey] = jobs
		}
		d.activeFetchCount--
		return true
	}
	return false
}

// Геттеры очередей — воркеры движка читают из них.

// FetchData — очередь заданий гидратации.
func (d *Dispatcher) FetchData() <-chan *FetchDataJob { return d.fetchData }

// FetchDataOverflow — очередь отброшенных заданий гидратации (переполнение
// FetchData, U13): воркер движка отвечает на каждое задание
// STATUS_CLOUD_FILE_REQUEST_CANCELED через CfExecute — сам Dispatcher,
// как и thunk, I/O не выполняет.
func (d *Dispatcher) FetchDataOverflow() <-chan *FetchDataJob { return d.fetchDataOverflow }

// FetchPlaceholders — очередь наполнения каталогов.
func (d *Dispatcher) FetchPlaceholders() <-chan *FetchPlaceholdersJob { return d.fetchPlaceholders }

// CloseCompletion — очередь уведомлений о закрытии файла (выгрузка).
func (d *Dispatcher) CloseCompletion() <-chan *NotifyFileCloseCompletionJob { return d.closeCompletion }

// FileRenamed — очередь переименований файлов.
func (d *Dispatcher) FileRenamed() <-chan *NotifyFileRenamedJob { return d.fileRenamed }

// FileDeleted — очередь удалений файлов.
func (d *Dispatcher) FileDeleted() <-chan *NotifyFileDeletedJob { return d.fileDeleted }

// Dehydrate — очередь уведомлений о дегидратации (NOTIFY_DEHYDRATE,
// blocked-style: провайдер обязан ответить ACK_DEHYDRATE на каждое задание —
// fix-cfapi-followups 29.11).
func (d *Dispatcher) Dehydrate() <-chan *NotifyDehydrateJob { return d.dehydrate }

// DirectoryCreated — очередь создания каталогов (наполняется запасным
// механизмом U9, OS-callback отсутствует).
func (d *Dispatcher) DirectoryCreated() <-chan *NotifyDirectoryCreatedJob { return d.directoryCreated }

// DirectoryRenamed — очередь переименований каталогов.
func (d *Dispatcher) DirectoryRenamed() <-chan *NotifyDirectoryRenamedJob { return d.directoryRenamed }

// DirectoryDeleted — очередь удалений каталогов.
func (d *Dispatcher) DirectoryDeleted() <-chan *NotifyDirectoryDeletedJob { return d.directoryDeleted }

// SetOnFetchCancel — зарегистрировать наблюдатель отмены (change
// fix-cfapi-backoff-after-interrupted-hydration); nil — снять. Наблюдатель
// вызывается на стеке колбэка вне d.mu и не должен блокироваться на I/O.
func (d *Dispatcher) SetOnFetchCancel(fn func(hit *FetchDataJob, cancel *CancelFetchDataJob)) {
	d.mu.Lock()
	d.onFetchCancel = fn
	d.mu.Unlock()
}

// OnFetchData ставит задание гидратации в очередь; при переполнении
// возвращает ErrQueueFull, не блокируя (дизайн D7, проба U13), а задание
// переносится в очередь переполнения: воркер движка ответит на него
// STATUS_CLOUD_FILE_REQUEST_CANCELED через CfExecute (из воркера, не из
// thunk'а). Если и она переполнена, задание теряется окончательно — фильтр
// завершит запрос по собственному таймауту.
func (d *Dispatcher) OnFetchData(job *FetchDataJob) error {
	d.mu.Lock()
	d.addActiveLocked(job) // регистрация до постановки: отмена возможна сразу
	// Точка отсчёта ожидания очереди (change cfapi-filter-timeout-diagnostics,
	// задача 1.2): воркер логирует время от постановки в канал до взятия —
	// под d.mu: задание уже видно адресации отмены, и возраст задания
	// наблюдатель отмены читает под тем же замком (change
	// fix-cfapi-backoff-after-interrupted-hydration, design.md D9).
	job.QueuedAt = time.Now()
	d.mu.Unlock()
	select {
	case d.fetchData <- job:
		d.enqueued.Add(1)
		return nil
	default:
		d.mu.Lock()
		d.removeActiveLocked(job) // отброшенное снято с учёта: отмены его не адресуют
		d.mu.Unlock()
		select {
		case d.fetchDataOverflow <- job:
		default:
		}
		d.dropped.Add(1)
		return ErrQueueFull
	}
}

// matchCancelFetchData — чистая функция адресации CANCEL_FETCH_DATA: выбирает
// не более одного активного задания передачи (change
// fix-cfapi-cancel-key-aliasing, D2–D7). candidates — активные задания
// передачи в порядке регистрации, echoes — кольцо последних снятых заданий.
// Адрес — непустой RequestKey (уникальное совпадение) либо равный
// обязательный диапазон; отмена без диапазона (Length <= 0), с диапазоном,
// которого нет среди активных заданий, и эхо снятого задания не применяется
// ни к одному заданию; пересечение диапазоном адресом не считается. nil —
// флаг не ставится никому.
func matchCancelFetchData(candidates []*FetchDataJob, echoes []fetchEcho, job *CancelFetchDataJob, now time.Time) (*FetchDataJob, cancelMatch) {
	if len(candidates) == 0 {
		return nil, cancelMatchNone
	}
	if job.RequestKey != RequestKey(RequestKeyDefault) {
		var byKey []*FetchDataJob
		for _, j := range candidates {
			if j.RequestKey == job.RequestKey {
				byKey = append(byKey, j)
			}
		}
		if len(byKey) == 1 {
			return byKey[0], cancelMatchRequestKey
		}
		if len(byKey) > 1 {
			candidates = byKey // сузить круг; диапазон — среди совпавших по ключу
		}
	}
	if job.Length <= 0 {
		return nil, cancelMatchUnaddressed
	}
	var hit *FetchDataJob
	for _, j := range candidates {
		if j.RequiredOffset == job.FileOffset && j.RequiredLength == job.Length {
			hit = j // первое зарегистрированное (D4: один колбэк — один флаг)
			break
		}
	}
	if hit == nil {
		return nil, cancelMatchStale
	}
	for i := range echoes {
		e := &echoes[i]
		if e.transfer == job.TransferKey && e.off == job.FileOffset && e.len == job.Length && now.Sub(e.at) < cancelEchoWindow {
			return nil, cancelMatchEcho
		}
	}
	return hit, cancelMatchRange
}

// containFetchCancel — первое (в порядке регистрации) активное задание
// передачи, чей обязательный диапазон содержит диапазон отмены
// [FileOffset, FileOffset+Length) (change fix-cfapi-backoff-after-
// interrupted-hydration, design.md D6): так платформа отменяет недоставленный
// остаток порционной доставки — диапазоном, не равным диапазону задания,
// поэтому адресом для флага Cancel он не является (match=stale). Для отметки
// файла вложенность достаточна: она не останавливает чужое задание. Отмена
// без диапазона (Length <= 0) владельца не имеет. Вызывается под d.mu.
func containFetchCancel(candidates []*FetchDataJob, job *CancelFetchDataJob) *FetchDataJob {
	if job.Length <= 0 || job.FileOffset < 0 {
		return nil
	}
	end := job.FileOffset + job.Length
	for _, j := range candidates {
		if j.RequiredOffset <= job.FileOffset && end <= j.RequiredOffset+j.RequiredLength {
			return j
		}
	}
	return nil
}

// OnCancelFetchData адресует отмену одному активному заданию передачи
// (change fix-cfapi-cancel-key-aliasing): по RequestKey (непустой,
// уникальное совпадение) либо по равенству обязательного диапазона задания
// диапазону отмены. Отмена без диапазона, с чужим диапазоном и эхо
// снятого задания (менее cancelEchoWindow назад) не применяется ни к одному
// заданию — платформа вправе прислать отмену после ответа поставщика
// (закрытие последнего protected-хендла рвёт внутренний запрос), и такая
// отмена обязана быть проигнорирована. Один колбэк — не более одного флага;
// могильного камня нет: задание, зарегистрированное после отмены, флага не
// получает. Задание с незнакомым TransferKey (завершено или не было) — не
// ошибка.
func (d *Dispatcher) OnCancelFetchData(job *CancelFetchDataJob) error {
	d.mu.Lock()
	candidates := d.activeFetch[job.TransferKey]
	active := len(candidates)
	hit, match := matchCancelFetchData(candidates, d.echoes[:], job, d.now())
	if hit != nil {
		hit.Cancel.Store(true)
	}
	// Задание-владелец для наблюдателя (change fix-cfapi-backoff-after-
	// interrupted-hydration, design.md D2/D6): адресованное задание либо —
	// для отмены с диапазоном, не совпавшей ни с одним заданием, — задание,
	// чей диапазон содержит диапазон отмены. Флаг отмены ставится только
	// строгому совпадению (hit); эхо, отмена без диапазона и передача без
	// активных заданий владельца не получают.
	owner := hit
	if owner == nil && match == cancelMatchStale {
		owner = containFetchCancel(candidates, job)
	}
	observe := d.onFetchCancel
	d.mu.Unlock()
	d.cancelled.Add(1)
	// След отмены гидрации с классом (change cfapi-filter-timeout-diagnostics,
	// задачи 1.1/1.2): единственная точка, где видны cancel-флаги (IOTimeout —
	// таймаут фильтра, IOAborted — отмена читающего процесса) — воркеру
	// провайдера доходит только булев флаг job.Cancel. Вне mu: форматирование
	// записи не держит реестр. I/O нет — только лог.
	dispatcherLogger.Debugf("CANCEL_FETCH_DATA: transferKey=%d requestKey=%d off=%d len=%d flags=%#x class=%s active=%d match=%s",
		job.TransferKey, job.RequestKey, job.FileOffset, job.Length, job.Flags, ClassifyCancelFlags(job.Flags), active, match)
	// Вне d.mu (design.md D2, инварианты I8/I9): наблюдатель берёт mu
	// планировщика полос, а из-под него вызывается d.Complete
	// (fetchLanesOnDrop) — вложение d.mu → mu планировщика запрещено; порядок
	// l.mu → d.mu уже есть через fetchLanesOnDrop, обратное вложение не
	// возникает.
	if owner != nil && observe != nil {
		observe(owner, job)
	}
	return nil
}

// OnFetchPlaceholders ставит задание наполнения в очередь.
func (d *Dispatcher) OnFetchPlaceholders(job *FetchPlaceholdersJob) error {
	d.mu.Lock()
	d.activePopulation[job.TransferKey] = job
	d.mu.Unlock()
	select {
	case d.fetchPlaceholders <- job:
		d.enqueued.Add(1)
		return nil
	default:
		d.mu.Lock()
		delete(d.activePopulation, job.TransferKey)
		d.mu.Unlock()
		d.dropped.Add(1)
		return ErrQueueFull
	}
}

// OnCancelFetchPlaceholders ставит флаг отмены заданию наполнения.
func (d *Dispatcher) OnCancelFetchPlaceholders(job *CancelFetchPlaceholdersJob) error {
	d.mu.Lock()
	if active, ok := d.activePopulation[job.TransferKey]; ok {
		active.Cancel.Store(true)
	}
	d.mu.Unlock()
	d.cancelled.Add(1)
	return nil
}

// OnNotifyFileCloseCompletion ставит уведомление о закрытии файла в очередь
// выгрузки (design.md D8: классификация файла — в движке).
func (d *Dispatcher) OnNotifyFileCloseCompletion(job *NotifyFileCloseCompletionJob) error {
	select {
	case d.closeCompletion <- job:
		d.enqueued.Add(1)
		return nil
	default:
		d.dropped.Add(1)
		return ErrQueueFull
	}
}

// OnNotifyFileRenamed ставит переименование файла в очередь.
func (d *Dispatcher) OnNotifyFileRenamed(job *NotifyFileRenamedJob) error {
	dispatcherLogger.Debugf("NOTIFY_FILE_RENAMED queued: %q -> %q", job.SourcePath, job.TargetPath)
	select {
	case d.fileRenamed <- job:
		d.enqueued.Add(1)
		return nil
	default:
		d.dropped.Add(1)
		return ErrQueueFull
	}
}

// OnNotifyFileDeleted ставит удаление файла в очередь.
func (d *Dispatcher) OnNotifyFileDeleted(job *NotifyFileDeletedJob) error {
	dispatcherLogger.Debugf("NOTIFY_FILE_DELETED queued: path=%q fileID=%d", job.Path, job.FileID)
	select {
	case d.fileDeleted <- job:
		d.enqueued.Add(1)
		return nil
	default:
		d.dropped.Add(1)
		return ErrQueueFull
	}
}

// OnNotifyDehydrate ставит уведомление о дегидратации в очередь
// (fix-cfapi-followups 29.11): дегидратация blocked-style — вызывающий
// процесс CfDehydratePlaceholder ждёт ACK_DEHYDRATE; потеря задания при
// переполнении подвешивает дегидратацию до отмены пользователем (поток
// уведомлений редкий — ёмкость как у прочих NOTIFY-очередей).
func (d *Dispatcher) OnNotifyDehydrate(job *NotifyDehydrateJob) error {
	dispatcherLogger.Debugf("NOTIFY_DEHYDRATE queued: path=%q fileID=%d flags=%#x reason=%d", job.Path, job.FileID, job.Flags, job.Reason)
	select {
	case d.dehydrate <- job:
		d.enqueued.Add(1)
		return nil
	default:
		d.dropped.Add(1)
		return ErrQueueFull
	}
}

// OnNotifyDirectoryCreated ставит создание каталога в очередь (источник —
// запасной механизм U9; OS-callback для этого типа отсутствует).
func (d *Dispatcher) OnNotifyDirectoryCreated(job *NotifyDirectoryCreatedJob) error {
	select {
	case d.directoryCreated <- job:
		d.enqueued.Add(1)
		return nil
	default:
		d.dropped.Add(1)
		return ErrQueueFull
	}
}

// OnNotifyDirectoryRenamed ставит переименование каталога в очередь.
func (d *Dispatcher) OnNotifyDirectoryRenamed(job *NotifyDirectoryRenamedJob) error {
	dispatcherLogger.Debugf("NOTIFY_DIRECTORY_RENAMED queued: %q -> %q", job.SourcePath, job.TargetPath)
	select {
	case d.directoryRenamed <- job:
		d.enqueued.Add(1)
		return nil
	default:
		d.dropped.Add(1)
		return ErrQueueFull
	}
}

// OnNotifyDirectoryDeleted ставит удаление каталога в очередь.
func (d *Dispatcher) OnNotifyDirectoryDeleted(job *NotifyDirectoryDeletedJob) error {
	dispatcherLogger.Debugf("NOTIFY_DIRECTORY_DELETED queued: path=%q", job.Path)
	select {
	case d.directoryDeleted <- job:
		d.enqueued.Add(1)
		return nil
	default:
		d.dropped.Add(1)
		return ErrQueueFull
	}
}

// Complete снимает задание гидратации с учёта — движок вызывает после
// завершения обработки (ровно один CfExecute на задание, design.md).
// Идемпотентен: при фактическом снятии диапазон задания записывается в
// кольцо эха (D5) — отмена того же диапазона в пределах cancelEchoWindow
// признаётся эхом ответа и не применяется (change
// fix-cfapi-cancel-key-aliasing).
func (d *Dispatcher) Complete(job *FetchDataJob) {
	d.mu.Lock()
	if d.removeActiveLocked(job) {
		d.echoes[d.echoNext] = fetchEcho{transfer: job.TransferKey, off: job.RequiredOffset, len: job.RequiredLength, at: d.now()}
		d.echoNext = (d.echoNext + 1) % len(d.echoes)
	}
	d.mu.Unlock()
}

// CompletePlaceholders снимает задание наполнения с учёта.
func (d *Dispatcher) CompletePlaceholders(job *FetchPlaceholdersJob) {
	d.mu.Lock()
	if cur, ok := d.activePopulation[job.TransferKey]; ok && cur == job {
		delete(d.activePopulation, job.TransferKey)
	}
	d.mu.Unlock()
}

// Enqueued — всего принятых заданий.
func (d *Dispatcher) Enqueued() int64 { return d.enqueued.Load() }

// Dropped — всего отброшено при переполнении очередей.
func (d *Dispatcher) Dropped() int64 { return d.dropped.Load() }

// Cancelled — всего обработанных отмен.
func (d *Dispatcher) Cancelled() int64 { return d.cancelled.Load() }

// ActiveFetch — число заданий гидратации в реестре активных (очередь +
// воркеры; все задания передачи, change fix-cfapi-cancel-key-aliasing).
func (d *Dispatcher) ActiveFetch() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.activeFetchCount
}

// QueueCapacity — ёмкости очередей диспетчера (диагностика; ёмкость канала
// не изменяется после NewDispatcher).
func (d *Dispatcher) QueueCapacity() QueueOptions {
	return QueueOptions{
		FetchData:         cap(d.fetchData),
		FetchPlaceholders: cap(d.fetchPlaceholders),
		CloseCompletion:   cap(d.closeCompletion),
		FileRenamed:       cap(d.fileRenamed),
		FileDeleted:       cap(d.fileDeleted),
		Dehydrate:         cap(d.dehydrate),
		DirectoryCreated:  cap(d.directoryCreated),
		DirectoryRenamed:  cap(d.directoryRenamed),
		DirectoryDeleted:  cap(d.directoryDeleted),
		FetchDataOverflow: cap(d.fetchDataOverflow),
	}
}

// ActivePlaceholders — число заданий наполнения в реестре активных.
func (d *Dispatcher) ActivePlaceholders() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.activePopulation)
}
