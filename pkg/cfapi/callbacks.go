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
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/juicedata/juicefs/pkg/utils"
)

// logger — следы цепочки NOTIFY (диагностика живой пробы этапа 5): в thunk
// close-completion логируется факт вызова фильтром (путь), уровень Debug —
// serve с --verbose/--log-level debug. Уровень Info по умолчанию следы
// скрывает — живой ретест проводить с --verbose.
var logger = utils.GetLogger("cfapi")

// Thunk'и callback'ов (design.md D5). Ограничения syscall.NewCallback и
// инвариант «thunk без ввода-вывода»: функция уровня пакета, без замыканий;
// на стеке callback'а только копирование полей в задание и постановка в
// очередь диспетчера; паника недопустима — она завершает процесс (nil-диспетчер
// и любые редкие ветки обрабатываются возвратом, а не паникой).
//
// CF_CALLBACK в cfapi.h — VOID-прототип: возврат фильтром игнорируется,
// thunk всегда возвращает 0 (возврат ошибки из callback'а — проба U13).
//
// Одиннадцать точек диспетчеризации по таблице D5 (fix-cfapi-followups
// 29.11: +NOTIFY_DEHYDRATE — без регистрации этого типа cldflt в API-пути
// дегидратации CfDehydratePlaceholder блокирует вызывающий процесс до
// ACK_DEHYDRATE, которого никто не шлёт, — вечное зависание; расследование
// 29.11, дефект «placeholder dehydrate виснет навсегда»). CF_CALLBACK_TYPE не
// различает файл/каталог: NOTIFY_RENAME и NOTIFY_DELETE несут флаг
// *_IS_DIRECTORY, по нему thunk маршрутизирует в файловый или каталоговый
// метод. Отдельного callback-типа создания каталога в cfapi.h нет (13 типов,
// U9): метод OnNotifyDirectoryCreated существует в интерфейсе, но
// OS-обратного вызова для него нет — источник задания определит проба
// U9/запасной механизм (D6). NOTIFY_DEHYDRATE_COMPLETION (тип 8) НЕ
// регистрируется — информационный, по cfapi.h необязательный; фильтр шлёт
// его после собственной дегидратации и ничего не ждёт в ответ.

// Задания — копии параметров callback'ов; живут дольше callback'а, поэтому
// содержат только скопированные значения, никаких указателей в память Windows.

// FetchDataJob — FETCH_DATA: задание гидратации (design.md D7).
type FetchDataJob struct {
	ConnectionKey  ConnectionKey
	TransferKey    TransferKey
	RequestKey     RequestKey
	FileID         uint64 // первые 8 байт FileIdentity — inode (LE), design.md D6
	Flags          uint32 // CF_CALLBACK_FETCH_DATA_FLAGS
	RequiredOffset int64
	RequiredLength int64
	OptionalOffset int64
	OptionalLength int64
	PriorityHint   uint8
	Path           string      // NormalizedPath (инструментирование пробы U3); пуст — фильтр не прислал
	Cancel         atomic.Bool // ставится OnCancelFetchData (реестр активных заданий)
	// FileKey — CF_CALLBACK_INFO.FileId (id файла у фильтра): ключ реестра
	// сессий явной гидратации (change add-explicit-self-hydration; движок
	// регистрирует сессии по CF_PLACEHOLDER_STANDARD_INFO.FileId того же
	// файла). 0 — ключ не раскрыт (задания вне колбэка — тесты):
	// widening-решение для таких заданий не принимается.
	FileKey int64
	// FileIdentity — КОПИЯ FileIdentity колбэка (change
	// add-explicit-self-hydration): ответ RESTART_HYDRATION эхом возвращает
	// identity записи; указатель в память Windows живёт лишь на стеке
	// callback'а, а задание переживает его — копия, не более
	// PlaceholderMaxFileIdentityLen.
	FileIdentity []byte
	// QueuedAt — момент постановки задания в очередь FETCH_DATA
	// (change cfapi-filter-timeout-diagnostics: ожидание воркера в логе
	// таймлайна; на стеке callback'а — только time.Now, I/O нет). Нулевое
	// значение у заданий вне диспетчера (тесты) — лог ожидания опускается.
	QueuedAt time.Time
	// FileSize — КОПИЯ CF_CALLBACK_INFO.FileSize (change
	// fix-cfapi-write-cold-placeholder): логический размер файла у фильтра на
	// момент колбэка. Признак требования платформы «весь файл» —
	// RequiredLength == FileSize (открытие на запись, создание секции после
	// FILE_FLAG_SEQUENTIAL_SCAN, чтение файла целиком одним запросом).
	// 0 — колбэк размера не нёс или задание создано вне колбэка (тесты):
	// требование не распознаётся.
	FileSize int64
}

// CancelFetchDataJob — CANCEL_FETCH_DATA.
type CancelFetchDataJob struct {
	ConnectionKey ConnectionKey
	TransferKey   TransferKey
	RequestKey    RequestKey
	Flags         uint32 // CF_CALLBACK_CANCEL_FLAGS
	FileOffset    int64
	Length        int64
}

// FetchPlaceholdersJob — FETCH_PLACEHOLDERS: наполнение каталога (design.md D6).
type FetchPlaceholdersJob struct {
	ConnectionKey ConnectionKey
	TransferKey   TransferKey
	RequestKey    RequestKey
	Path          string // NormalizedPath каталога (REQUIRE_FULL_FILE_PATH)
	FileID        uint64 // первые 8 байт FileIdentity каталога — inode (LE), design.md D6
	Pattern       string // шаблон FindFirstFileW; пустой — все записи
	Cancel        atomic.Bool
}

// CancelFetchPlaceholdersJob — CANCEL_FETCH_PLACEHOLDERS.
type CancelFetchPlaceholdersJob struct {
	ConnectionKey ConnectionKey
	TransferKey   TransferKey
	RequestKey    RequestKey
	Flags         uint32
	FileOffset    int64
	Length        int64
}

// NotifyFileCloseCompletionJob — NOTIFY_FILE_CLOSE_COMPLETION: классификация
// файла, постановка выгрузки (design.md D8).
type NotifyFileCloseCompletionJob struct {
	ConnectionKey ConnectionKey
	TransferKey   TransferKey
	RequestKey    RequestKey
	Flags         uint32 // CF_CALLBACK_CLOSE_COMPLETION_FLAGS
	Path          string // NormalizedPath, скопирован внутри callback'а
	FileID        uint64
	FileSize      int64
}

// NotifyFileRenamedJob — NOTIFY_RENAME без CF_CALLBACK_RENAME_FLAG_IS_DIRECTORY.
type NotifyFileRenamedJob struct {
	ConnectionKey ConnectionKey
	TransferKey   TransferKey
	RequestKey    RequestKey
	Flags         uint32 // CF_CALLBACK_RENAME_FLAGS
	SourcePath    string
	TargetPath    string
	FileID        uint64
}

// NotifyFileDeletedJob — NOTIFY_DELETE без CF_CALLBACK_DELETE_FLAG_IS_DIRECTORY.
type NotifyFileDeletedJob struct {
	ConnectionKey ConnectionKey
	TransferKey   TransferKey
	RequestKey    RequestKey
	Flags         uint32 // CF_CALLBACK_DELETE_FLAGS
	Path          string
	FileID        uint64
}

// NotifyDehydrateJob — NOTIFY_DEHYDRATE (fix-cfapi-followups 29.11):
// blocked-style уведомление — вызывающий процесс CfDehydratePlaceholder
// заблокирован фильтром до ACK_DEHYDRATE (обработка в провайдере обязана
// ответить немедленно, без обращений в backend: контент уже там к моменту
// in-sync — см. AnswerDehydrate).
type NotifyDehydrateJob struct {
	ConnectionKey ConnectionKey
	TransferKey   TransferKey
	RequestKey    RequestKey
	Flags         uint32 // CF_CALLBACK_DEHYDRATE_FLAGS
	Reason        uint32 // CF_CALLBACK_DEHYDRATION_REASON
	Path          string
	FileID        uint64
}

// NotifyDirectoryCreatedJob — создание каталога (design.md D5, шаг 6).
// OS-обратного вызова нет (см. комментарий выше); источник заданий —
// запасной механизм U9, доставка через Dispatcher.OnNotifyDirectoryCreated.
type NotifyDirectoryCreatedJob struct {
	ConnectionKey ConnectionKey
	TransferKey   TransferKey
	RequestKey    RequestKey
	Path          string
	FileID        uint64
}

// NotifyDirectoryRenamedJob — NOTIFY_RENAME с CF_CALLBACK_RENAME_FLAG_IS_DIRECTORY.
type NotifyDirectoryRenamedJob struct {
	ConnectionKey ConnectionKey
	TransferKey   TransferKey
	RequestKey    RequestKey
	Flags         uint32
	SourcePath    string
	TargetPath    string
}

// NotifyDirectoryDeletedJob — NOTIFY_DELETE с CF_CALLBACK_DELETE_FLAG_IS_DIRECTORY.
type NotifyDirectoryDeletedJob struct {
	ConnectionKey ConnectionKey
	TransferKey   TransferKey
	RequestKey    RequestKey
	Flags         uint32
	Path          string
}

// Приёмник заданий; устанавливается до CfConnectSyncRoot (SetDispatcher).
var currentDispatcher atomic.Value // хранит dispatcherHolder

type dispatcherHolder struct {
	d CallbackDispatcher
}

// SetDispatcher устанавливает приёмник заданий callback'ов. nil возвращает
// поведение «задание отброшено без паники» (для тестов и остановки).
func SetDispatcher(d CallbackDispatcher) {
	currentDispatcher.Store(dispatcherHolder{d: d})
}

// dispatch возвращает текущий приёмник или nil (thunk тогда молча отбрасывает
// задание — паника недопустима).
func dispatch() CallbackDispatcher {
	if h, ok := currentDispatcher.Load().(dispatcherHolder); ok {
		return h.d
	}
	return nil
}

// utf16ToString копирует UTF-16 строку из памяти Windows в Go string —
// только чтение памяти внутри callback'а, без I/O.
func utf16ToString(p *uint16) string {
	if p == nil {
		return ""
	}
	return windows.UTF16PtrToString(p)
}

// Thunk'и — функции уровня пакета; адреса фиксируются в переменных уровня
// пакета (syscall.NewCallback не принимает замыкания).

var (
	fetchDataThunk                 = syscall.NewCallback(fetchDataCallback)
	cancelFetchDataThunk           = syscall.NewCallback(cancelFetchDataCallback)
	fetchPlaceholdersThunk         = syscall.NewCallback(fetchPlaceholdersCallback)
	cancelFetchPlaceholdersThunk   = syscall.NewCallback(cancelFetchPlaceholdersCallback)
	notifyFileCloseCompletionThunk = syscall.NewCallback(notifyFileCloseCompletionCallback)
	notifyRenameThunk              = syscall.NewCallback(notifyRenameCallback) // файл + каталог по флагу
	notifyDeleteThunk              = syscall.NewCallback(notifyDeleteCallback) // файл + каталог по флагу
	notifyDehydrateThunk           = syscall.NewCallback(notifyDehydrateCallback)
)

// CallbackTable возвращает таблицу регистрации callback'ов для
// CfConnectSyncRoot: восемь OS-типов покрывают одиннадцать точек
// диспетчеризации D5 (переименование/удаление файла и каталога различаются
// флагом; NOTIFY_DEHYDRATE_COMPLETION не регистрируется — информационный,
// см. комментарий выше); конец — CF_CALLBACK_REGISTRATION_END.
func CallbackTable() []CFCallbackRegistration {
	return []CFCallbackRegistration{
		{Type: CallbackTypeFetchData, Callback: fetchDataThunk},
		{Type: CallbackTypeCancelFetchData, Callback: cancelFetchDataThunk},
		{Type: CallbackTypeFetchPlaceholders, Callback: fetchPlaceholdersThunk},
		{Type: CallbackTypeCancelFetchPlaceholders, Callback: cancelFetchPlaceholdersThunk},
		{Type: CallbackTypeNotifyFileCloseCompletion, Callback: notifyFileCloseCompletionThunk},
		{Type: CallbackTypeNotifyRename, Callback: notifyRenameThunk},
		{Type: CallbackTypeNotifyDelete, Callback: notifyDeleteThunk},
		{Type: CallbackTypeNotifyDehydrate, Callback: notifyDehydrateThunk},
		{Type: CallbackTypeNone, Callback: 0},
	}
}

// copyFileIdentity — копия identity колбэка в Go-память (задания переживают
// стек callback'а; указатель в память Windows после возврата thunk'а мёртв).
// Длина ограничена PlaceholderMaxFileIdentityLen (cfapi.h).
func copyFileIdentity(p unsafe.Pointer, length uint32) []byte {
	if p == nil || length == 0 {
		return nil
	}
	if length > PlaceholderMaxFileIdentityLen {
		length = PlaceholderMaxFileIdentityLen
	}
	b := make([]byte, length)
	copy(b, unsafe.Slice((*byte)(p), int(length)))
	return b
}

// fetchDataCallback — thunk FETCH_DATA: marshal → dispatch, без I/O.
func fetchDataCallback(info *CFCallbackInfo, params *CFCallbackParameters) uintptr {
	p := params.FetchDataParams()
	job := &FetchDataJob{
		ConnectionKey:  info.ConnectionKey,
		TransferKey:    info.TransferKey,
		RequestKey:     info.RequestKey,
		FileID:         fileIDOf(info.FileIdentity, info.FileIdentityLength),
		Flags:          p.Flags,
		RequiredOffset: p.RequiredFileOffset,
		RequiredLength: p.RequiredLength,
		OptionalOffset: p.OptionalFileOffset,
		OptionalLength: p.OptionalLength,
		PriorityHint:   info.PriorityHint,
		Path:           utf16ToString(info.NormalizedPath), // только копирование памяти
		FileKey:        info.FileId,                        // ключ сессий явной гидратации
		FileIdentity:   copyFileIdentity(info.FileIdentity, info.FileIdentityLength),
		FileSize:       info.FileSize, // требование «весь файл»
	}
	if d := dispatch(); d != nil {
		// Очередь переполнена: диспетчер посчитал drop; возврат из VOID-callback
		// ничего не меняет (U13 — отдельная проба этапа 3).
		_ = d.OnFetchData(job)
	}
	return 0
}

// cancelFetchDataCallback — thunk CANCEL_FETCH_DATA: marshal → dispatch.
func cancelFetchDataCallback(info *CFCallbackInfo, params *CFCallbackParameters) uintptr {
	p := params.CancelParams()
	job := &CancelFetchDataJob{
		ConnectionKey: info.ConnectionKey,
		TransferKey:   info.TransferKey,
		RequestKey:    info.RequestKey,
		Flags:         p.Flags,
		FileOffset:    p.FileOffset,
		Length:        p.Length,
	}
	if d := dispatch(); d != nil {
		_ = d.OnCancelFetchData(job)
	}
	return 0
}

// fetchPlaceholdersCallback — thunk FETCH_PLACEHOLDERS.
func fetchPlaceholdersCallback(info *CFCallbackInfo, params *CFCallbackParameters) uintptr {
	p := params.FetchPlaceholdersParams()
	job := &FetchPlaceholdersJob{
		ConnectionKey: info.ConnectionKey,
		TransferKey:   info.TransferKey,
		RequestKey:    info.RequestKey,
		Path:          utf16ToString(info.NormalizedPath),
		FileID:        fileIDOf(info.FileIdentity, info.FileIdentityLength),
		Pattern:       utf16ToString(p.Pattern),
	}
	if d := dispatch(); d != nil {
		_ = d.OnFetchPlaceholders(job)
	}
	return 0
}

// cancelFetchPlaceholdersCallback — thunk CANCEL_FETCH_PLACEHOLDERS.
func cancelFetchPlaceholdersCallback(info *CFCallbackInfo, params *CFCallbackParameters) uintptr {
	p := params.CancelParams()
	job := &CancelFetchPlaceholdersJob{
		ConnectionKey: info.ConnectionKey,
		TransferKey:   info.TransferKey,
		RequestKey:    info.RequestKey,
		Flags:         p.Flags,
		FileOffset:    p.FileOffset,
		Length:        p.Length,
	}
	if d := dispatch(); d != nil {
		_ = d.OnCancelFetchPlaceholders(job)
	}
	return 0
}

// notifyFileCloseCompletionCallback — thunk NOTIFY_FILE_CLOSE_COMPLETION.
// След вызова фильтром (живая проба этапа 5): Debugf до постановки в
// очередь — это первая точка, по которой ретест отличает «фильтр не
// вызвал callback» от «задание потерялось дальше»; форматирование —
// только копированные поля, I/O на стеке callback'а по-прежнему нет.
func notifyFileCloseCompletionCallback(info *CFCallbackInfo, params *CFCallbackParameters) uintptr {
	p := params.CloseCompletionParams()
	job := &NotifyFileCloseCompletionJob{
		ConnectionKey: info.ConnectionKey,
		TransferKey:   info.TransferKey,
		RequestKey:    info.RequestKey,
		Flags:         p.Flags,
		Path:          utf16ToString(info.NormalizedPath),
		FileID:        fileIDOf(info.FileIdentity, info.FileIdentityLength),
		FileSize:      info.FileSize,
	}
	logger.Debugf("NOTIFY_FILE_CLOSE_COMPLETION callback: path=%q fileID=%d size=%d flags=%#x", job.Path, job.FileID, job.FileSize, job.Flags)
	if d := dispatch(); d != nil {
		_ = d.OnNotifyFileCloseCompletion(job)
	}
	return 0
}

// notifyRenameCallback — thunk NOTIFY_RENAME: маршрутизация файл/каталог по
// CF_CALLBACK_RENAME_FLAG_IS_DIRECTORY. След вызова фильтром (трассировка
// U19: без него «нет NOTIFY_RENAME в логе» ничего не доказывает — ретест
// отличает «фильтр не вызвал callback» от «задание потерялось дальше»;
// документированное отступление D5 — как в close-completion, только копии
// полей, I/O на стеке callback'а нет).
func notifyRenameCallback(info *CFCallbackInfo, params *CFCallbackParameters) uintptr {
	p := params.RenameParams()
	source := utf16ToString(info.NormalizedPath)
	target := utf16ToString(p.TargetPath)
	logger.Debugf("NOTIFY_RENAME callback: %q -> %q isDir=%v flags=%#x", source, target, p.Flags&CallbackRenameFlagIsDirectory != 0, p.Flags)
	if d := dispatch(); d != nil {
		if p.Flags&CallbackRenameFlagIsDirectory != 0 {
			_ = d.OnNotifyDirectoryRenamed(&NotifyDirectoryRenamedJob{
				ConnectionKey: info.ConnectionKey,
				TransferKey:   info.TransferKey,
				RequestKey:    info.RequestKey,
				Flags:         p.Flags,
				SourcePath:    source,
				TargetPath:    target,
			})
		} else {
			_ = d.OnNotifyFileRenamed(&NotifyFileRenamedJob{
				ConnectionKey: info.ConnectionKey,
				TransferKey:   info.TransferKey,
				RequestKey:    info.RequestKey,
				Flags:         p.Flags,
				SourcePath:    source,
				TargetPath:    target,
				FileID:        fileIDOf(info.FileIdentity, info.FileIdentityLength),
			})
		}
	}
	return 0
}

// notifyDeleteCallback — thunk NOTIFY_DELETE: маршрутизация файл/каталог по
// CF_CALLBACK_DELETE_FLAG_IS_DIRECTORY. След вызова фильтром (трассировка
// U19 — см. notifyRenameCallback).
func notifyDeleteCallback(info *CFCallbackInfo, params *CFCallbackParameters) uintptr {
	p := params.DeleteParams()
	path := utf16ToString(info.NormalizedPath)
	logger.Debugf("NOTIFY_DELETE callback: path=%q isDir=%v flags=%#x", path, p.Flags&CallbackDeleteFlagIsDirectory != 0, p.Flags)
	if d := dispatch(); d != nil {
		if p.Flags&CallbackDeleteFlagIsDirectory != 0 {
			_ = d.OnNotifyDirectoryDeleted(&NotifyDirectoryDeletedJob{
				ConnectionKey: info.ConnectionKey,
				TransferKey:   info.TransferKey,
				RequestKey:    info.RequestKey,
				Flags:         p.Flags,
				Path:          path,
			})
		} else {
			_ = d.OnNotifyFileDeleted(&NotifyFileDeletedJob{
				ConnectionKey: info.ConnectionKey,
				TransferKey:   info.TransferKey,
				RequestKey:    info.RequestKey,
				Flags:         p.Flags,
				Path:          path,
				FileID:        fileIDOf(info.FileIdentity, info.FileIdentityLength),
			})
		}
	}
	return 0
}

// notifyDehydrateCallback — thunk NOTIFY_DEHYDRATE (fix-cfapi-followups
// 29.11, дефект «placeholder dehydrate виснет навсегда»: без регистрации
// этого типа фильтр блокирует вызывающий процесс CfDehydratePlaceholder до
// ACK_DEHYDRATE, которого никто не шлёт). След вызова фильтром (трассировка
// U19 — см. notifyDeleteCallback); только копии полей, I/O на стеке
// callback'а нет.
func notifyDehydrateCallback(info *CFCallbackInfo, params *CFCallbackParameters) uintptr {
	p := params.DehydrateParams()
	job := &NotifyDehydrateJob{
		ConnectionKey: info.ConnectionKey,
		TransferKey:   info.TransferKey,
		RequestKey:    info.RequestKey,
		Flags:         p.Flags,
		Reason:        p.Reason,
		Path:          utf16ToString(info.NormalizedPath), // только копирование памяти
		FileID:        fileIDOf(info.FileIdentity, info.FileIdentityLength),
	}
	logger.Debugf("NOTIFY_DEHYDRATE callback: path=%q fileID=%d flags=%#x reason=%d", job.Path, job.FileID, job.Flags, job.Reason)
	if d := dispatch(); d != nil {
		_ = d.OnNotifyDehydrate(job)
	}
	return 0
}
