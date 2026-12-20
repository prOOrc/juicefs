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

// Обёртки CfExecute — операции провайдера (план задач: файл operations.go
// наполняется этапами 3+ по потребности; на этапе 2 — ответ на
// FETCH_PLACEHOLDERS, design.md D5/D6; на этапе 3 — ответ на FETCH_DATA;
// на этапе 4 — pin/unpin и отложенные биндинги CfOpenFileWithOplock/
// CfRevertPlaceholder, задача 4.1).
package cfapi

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// AnswerFetchData отвечает на задание FETCH_DATA операцией TRANSFER_DATA
// (design.md D7): данные диапазона [offset, offset+length) плейсхолдера
// передаются фильтру за один CfExecute. Семантика по cfapi.h (union
// CF_OPERATION_PARAMETERS, ветка TransferData) и C-паттерну MS-сэмпла
// CloudMirror (Utilities.cpp, ApplyTransferStateToFile):
//
//	opInfo.Type = CF_OPERATION_TYPE_TRANSFER_DATA (0)
//	TransferData.Flags = NONE; CompletionStatus = status;
//	TransferData.Buffer = LPCVOID buf (страница-выровненный VirtualAlloc
//	из BufferPool — U4; nil допустим для ответа без данных);
//	TransferData.Offset/Length — LARGE_INTEGER запрошенного диапазона.
//	ParamSize = sizeof(CF_OPERATION_PARAMETERS) (union целиком — как в
//	AnswerFetchPlaceholders, живые пробы U2 27.11).
//
// status — CompletionStatus: StatusSuccess с данными либо код отказа
// (отмена — StatusCloudFileRequestCanceled, ошибки чтения — StatusFromErrno);
// при неуспешном статусе буфер игнорируется фильтром — buf nil, length 0.
// buf обязан начинаться на странице-выровненном адресе (BufferPool.Get).
//
// Ответ обязателен на каждое задание ровно один раз — иначе чтение
// вызывающего процесса остаётся подвешенным до таймаута фильтра.
func AnswerFetchData(conn ConnectionKey, transferKey TransferKey, requestKey RequestKey, status NTStatus, buf []byte, offset, length int64) error {
	opInfo := CFOperationInfo{
		StructSize:    uint32(unsafe.Sizeof(CFOperationInfo{})),
		Type:          OperationTypeTransferData,
		ConnectionKey: conn,
		TransferKey:   transferKey,
		RequestKey:    requestKey,
	}
	opParams := CFOperationParameters{
		// ParamSize — размер union'а CF_OPERATION_PARAMETERS целиком
		// (см. AnswerFetchPlaceholders: пробы U2 27.11; ветка TransferData
		// = 32 байта, union — 40).
		ParamSize: uint32(unsafe.Sizeof(CFOperationParameters{})),
	}
	p := opParams.OperationTransferData()
	p.Flags = OperationTransferDataFlagNone
	p.CompletionStatus = status
	if len(buf) > 0 {
		p.Buffer = unsafe.Pointer(&buf[0])
	}
	p.Offset = offset
	p.Length = length
	return CfExecute(&opInfo, &opParams)
}

// newRestartHydrationOperation — сборка операции CfExecute
// CF_OPERATION_TYPE_RESTART_HYDRATION (change add-explicit-self-hydration,
// дизайн C2): ответ на мелкий FETCH_DATA внутри активной сессии явной
// гидратации — СИГНАЛ платформе перезапустить гидратацию файла своими
// порциями. Маршаллинг по cfapi.h (union CF_OPERATION_PARAMETERS, ветка
// RestartHydration, SDK 26100 — поля без диапазонов):
//
//	opInfo.Type = CF_OPERATION_TYPE_RESTART_HYDRATION (3)
//	RestartHydration.Flags = заданные флаги (прод — NONE);
//	RestartHydration.FsMetadata = nil (опциональное — метаданные фильтр
//	    берёт с записи);
//	RestartHydration.FileIdentity = эхо identity колбэка (копия в задании);
//	RestartHydration.FileIdentityLength = длина копии (0 при пустой);
//	ParamSize = sizeof(CF_OPERATION_PARAMETERS) (union целиком — как в
//	    AnswerFetchData/AnswerFetchPlaceholders).
//
// Буфера данных в вызове НЕТ по определению ветки (T0.1: параметры
// RestartHydration в SDK 26100 не несят MinimumOffset/MinimumLength —
// размер повторных запросов определяет платформа). Сборка выделена в
// чистую функцию для юнит-проверки маршаллинга — CfExecute в юнитах не
// вызывается (design.md Testing).
func newRestartHydrationOperation(conn ConnectionKey, transferKey TransferKey, requestKey RequestKey, fileIdentity []byte, flags uint32) (*CFOperationInfo, *CFOperationParameters) {
	opInfo := &CFOperationInfo{
		StructSize:    uint32(unsafe.Sizeof(CFOperationInfo{})),
		Type:          OperationTypeRestartHydration,
		ConnectionKey: conn,
		TransferKey:   transferKey,
		RequestKey:    requestKey,
	}
	opParams := &CFOperationParameters{
		// ParamSize — размер union'а целиком (см. AnswerFetchData).
		ParamSize: uint32(unsafe.Sizeof(CFOperationParameters{})),
	}
	p := opParams.OperationRestartHydration()
	p.Flags = flags
	if len(fileIdentity) > 0 {
		p.FileIdentity = bytesPtr(fileIdentity)
		p.FileIdentityLength = uint32(len(fileIdentity))
	}
	return opInfo, opParams
}

// AnswerRestartHydration отвечает на задание FETCH_DATA операцией
// RESTART_HYDRATION (change add-explicit-self-hydration, дизайн C2) — см.
// newRestartHydrationOperation. fileIdentity — копия FileIdentity колбэка
// (FetchDataJob.FileIdentity); пустая — эхо без identity (поле опциональное,
// фильтр берёт его с записи). Ответ обязателен на задание ровно один раз —
// как TRANSFER_DATA: фильтр завершает исходный запрос гидратации и
// пере-запрашивает данные своими порциями.
func AnswerRestartHydration(conn ConnectionKey, transferKey TransferKey, requestKey RequestKey, fileIdentity []byte, flags uint32) error {
	opInfo, opParams := newRestartHydrationOperation(conn, transferKey, requestKey, fileIdentity, flags)
	return CfExecute(opInfo, opParams)
}

// AnswerFetchPlaceholders отвечает на задание FETCH_PLACEHOLDERS операцией
// TRANSFER_PLACEHOLDERS: записи создаются фильтром относительно каталога,
// с которым связан TransferKey (RelativeFileName каждой записи — имя внутри
// этого каталога, без разделителей пути).
//
// status — CompletionStatus ответа (StatusSuccess, при отмене — код отказа);
// placeholders — записи плейсхолдеров (nil допустим, например при отмене);
// total — PlaceholderTotalCount: полное число записей каталога (не EOF, см.
// провайдера); entriesProcessed — EntriesProcessed: кумулятивный счётчик
// обработанных провайдером записей. Живая проба 27.11: фильтр завершает
// population по processed >= total — single-shot ответ должен нести
// processed = полное число записей каталога (== count, когда каталог
// передаётся целиком), иначе create пендится вечно.
//
// Ответ обязателен на каждое задание ровно один раз — иначе перечисление
// каталога в Explorer остаётся подвешенным до таймаута фильтра.
func AnswerFetchPlaceholders(conn ConnectionKey, transferKey TransferKey, requestKey RequestKey, status NTStatus, placeholders []CFPlaceholderCreateInfo, total int64, entriesProcessed uint32) error {
	opInfo := CFOperationInfo{
		StructSize:    uint32(unsafe.Sizeof(CFOperationInfo{})),
		Type:          OperationTypeTransferPlaceholders,
		ConnectionKey: conn,
		TransferKey:   transferKey,
		RequestKey:    requestKey,
	}
	opParams := CFOperationParameters{
		// ParamSize — размер ВСЕЙ структуры параметров (union целиком).
		// cfapi.h ParamSize не документирует; в MS-сэмпле CloudMirror
		// встречается и размер активной ветки (sizeof(opParams.TransferData)).
		// Живые пробы U2 (27.11): (1) ParamSize=32 (размер ветки
		// TransferPlaceholders) при count=0/NULL-массиве — E_INVALIDARG;
		// (2) с union-размером count=0+SUCCESS принят фильтром — легальный
		// ответ «населено, можно создавать» (на provider'е: пустой каталог
		// или каталог, всё содержимое которого уже на диске). Если union
		// целиком когда-нибудь отвергается — вернуть размер ветки.
		ParamSize: uint32(unsafe.Sizeof(CFOperationParameters{})),
	}
	p := opParams.OperationTransferPlaceholders()
	p.Flags = OperationTransferPlaceholdersFlagNone
	p.CompletionStatus = status
	p.PlaceholderTotalCount = total
	if len(placeholders) > 0 {
		p.PlaceholderArray = &placeholders[0]
	}
	p.PlaceholderCount = uint32(len(placeholders))
	p.EntriesProcessed = entriesProcessed
	return CfExecute(&opInfo, &opParams)
}

// AnswerDelete отвечает на уведомление NOTIFY_DELETE (design.md D5, этап 6;
// живая проба U19 27.11: удаление blocked-style — операция пользователя
// не завершается, пока провайдер не ответит): CF_OPERATION_TYPE_ACK_DELETE.
// Флаги CF_OPERATION_ACK_DELETE_FLAG_NONE; CompletionStatus — StatusSuccess
// (удаление доведено) либо код отказа (фильтр завершает удаление ошибкой);
// каталоги идут через тот же колбэк с флагом *_IS_DIRECTORY — отдельной
// ack-операции для них нет (header: union-ветка AckDelete одна).
// ParamSize — размер union'а целиком (см. AnswerFetchPlaceholders).
//
// Ответ обязателен на каждое уведомление ровно один раз — иначе rm в
// вызывающем процессе остаётся подвешенным (U19).
func AnswerDelete(conn ConnectionKey, transferKey TransferKey, requestKey RequestKey, flags uint32, status NTStatus) error {
	opInfo := CFOperationInfo{
		StructSize:    uint32(unsafe.Sizeof(CFOperationInfo{})),
		Type:          OperationTypeAckDelete,
		ConnectionKey: conn,
		TransferKey:   transferKey,
		RequestKey:    requestKey,
	}
	opParams := CFOperationParameters{
		ParamSize: uint32(unsafe.Sizeof(CFOperationParameters{})),
	}
	p := opParams.OperationAckDelete()
	p.Flags = flags
	p.CompletionStatus = status
	return CfExecute(&opInfo, &opParams)
}

// AnswerRename отвечает на уведомление NOTIFY_RENAME (design.md D5, этап 6;
// blocked-style — как NOTIFY_DELETE, U19): CF_OPERATION_TYPE_ACK_RENAME,
// флаги CF_OPERATION_ACK_RENAME_FLAG_NONE. Файл и каталог — тот же колбэк
// (флаг *_IS_DIRECTORY), одна ack-операция. Ответ обязателен ровно один раз
// на уведомление — иначе mv подвешен.
func AnswerRename(conn ConnectionKey, transferKey TransferKey, requestKey RequestKey, flags uint32, status NTStatus) error {
	opInfo := CFOperationInfo{
		StructSize:    uint32(unsafe.Sizeof(CFOperationInfo{})),
		Type:          OperationTypeAckRename,
		ConnectionKey: conn,
		TransferKey:   transferKey,
		RequestKey:    requestKey,
	}
	opParams := CFOperationParameters{
		ParamSize: uint32(unsafe.Sizeof(CFOperationParameters{})),
	}
	p := opParams.OperationAckRename()
	p.Flags = flags
	p.CompletionStatus = status
	return CfExecute(&opInfo, &opParams)
}

// AnswerDehydrate отвечает на уведомление NOTIFY_DEHYDRATE операцией
// CF_OPERATION_TYPE_ACK_DEHYDRATE (fix-cfapi-followups 29.11, дефект
// «placeholder dehydrate виснет навсегда»). Дегидратация через
// CfDehydratePlaceholder — blocked-style, как NOTIFY_DELETE/RENAME (U19):
// фильтр блокирует вызывающий процесс, пока провайдер не ответит ровно
// одним ACK_DEHYDRATE; расследование 29.11 показало, что без ответа CLI
// висит навсегда («60-секундный таймаут» cfapi сбрасывается любой операцией
// провайдера — ожидание бесконечно). Флаги CF_OPERATION_ACK_DEHYDRATE_FLAG_
// NONE; FileIdentity не заполняется (nil/0 — опциональное эхо identity в
// cfapi.h, фильтр берёт его с записи). Немедленный StatusSuccess семантически
// правелен без обращений в backend: к моменту, когда запись могла стать
// in-sync, её контент уже выгружен (инвариант U18-α — Flush подтверждён до
// финализации), а validate-политика не включается (DehydrationPolicy не
// задаётся) — терять нечего, отказ не нужен никогда.
//
// Ответ обязателен на каждое уведомление ровно один раз — иначе дегидратация
// в вызывающем процессе остаётся подвешенной навсегда.
func AnswerDehydrate(conn ConnectionKey, transferKey TransferKey, requestKey RequestKey, flags uint32, status NTStatus) error {
	opInfo := CFOperationInfo{
		StructSize:    uint32(unsafe.Sizeof(CFOperationInfo{})),
		Type:          OperationTypeAckDehydrate,
		ConnectionKey: conn,
		TransferKey:   transferKey,
		RequestKey:    requestKey,
	}
	opParams := CFOperationParameters{
		// ParamSize — размер union'а целиком (см. AnswerFetchPlaceholders).
		ParamSize: uint32(unsafe.Sizeof(CFOperationParameters{})),
	}
	p := opParams.OperationAckDehydrate()
	p.Flags = flags
	p.CompletionStatus = status
	return CfExecute(&opInfo, &opParams)
}

// CfOpenFileWithOplock открывает запись sync root хендлом, пригодным для
// Cf-операций плейсхолдеров (cfapi.h:765): protected-хендл держит oplock
// фильтра и переживает дегидратацию/гидрацию записи. Флаги —
// CF_OPEN_FILE_FLAGS (OpenFileFlag*).
func CfOpenFileWithOplock(filePath string, flags uint32, protectedHandle *syscall.Handle) error {
	path, err := windows.UTF16PtrFromString(filePath)
	if err != nil {
		return err
	}
	r, _, _ := procCfOpenFileWithOplock.Call(
		uintptr(unsafe.Pointer(path)),
		uintptr(flags),
		uintptr(unsafe.Pointer(protectedHandle)),
	)
	return hresult(r, "CfOpenFileWithOplock")
}

// CfCloseHandle закрывает защищённый хендл, полученный из
// CfOpenFileWithOplock (cfapi.h: ProtectedHandle). Контракт платформы — без
// результата: STDAPI_(VOID) CfCloseHandle(HANDLE) (Windows SDK 10.0.26100.0,
// cfapi.h:786-789); значение регистра возврата не определено и не читается
// (change fix-cfapi-cancel-key-aliasing, design.md D12: на стенде после
// успешного закрытия регистр равен 0x00000001 — чтение его как HRESULT
// давало ложный отказ на каждом успешном закрытии). Kernel CloseHandle к
// такому значению неприменим — ERROR_INVALID_HANDLE, и «закрытие» им ничего
// не освобождало: незакрытый ProtectedHandle живёт до выхода процесса
// (стенд 19.12.2026, факт F25 proposal fix-cfapi-av-scan-stall — утечка ~3
// дескрипторов ядра на вызов). Обязателен для ВСЕХ значений
// CfOpenFileWithOplock; хендлы windows.CreateFile закрываются
// windows.CloseHandle, как прежде.
func CfCloseHandle(handle syscall.Handle) {
	_, _, _ = procCfCloseHandle.Call(uintptr(handle)) // регистр возврата не читается: STDAPI_(VOID)
}

// CfRevertPlaceholder откатывает запись в обычный (не-плейсхолдер) файл
// (cfapi.h:854): содержимое становится локальным, связь с sync engine
// разрывается. Отложенный биндинг этапа 6 (проба U15 — осиротевшие
// плейсхолдеры блокируют удаление); подключён cleanup-режимом
// (fix-cfapi-followups A4) через RevertPlaceholderByPath.
func CfRevertPlaceholder(fileHandle syscall.Handle, revertFlags uint32, overlapped uintptr) error {
	r, _, _ := procCfRevertPlaceholder.Call(
		uintptr(fileHandle),
		uintptr(revertFlags),
		overlapped,
	)
	return hresult(r, "CfRevertPlaceholder")
}

// openRevertHandle — хендл записи для CfRevertPlaceholder (fix-cfapi-followups
// A4). Режимы открытия — те же, что у openPlaceholderHandle (cfapi.go, живая
// диагностика этапа 5): файлы — GENERIC_READ|GENERIC_WRITE БЕЗ
// FILE_FLAG_BACKUP_SEMANTICS (файловый хендл с ним фильтр для Cf-операций
// отвергает с 0x8007017c), каталоги — GENERIC_READ с BACKUP_SEMANTICS
// (обязателен). Расширения для revert: DELETE-доступ — только при
// RevertFlagDelete (право DELETE отдельное от GENERIC_WRITE и допустимо
// каталогам); FILE_SHARE_DELETE в шаринге — revert не должен мешать
// параллельной работе пользователя (у openPlaceholderHandle шаринг
// read+write — поведением convert/update не меняется).
func openRevertHandle(path string, isDir bool, revertFlags uint32) (syscall.Handle, error) {
	path16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	access := uint32(windows.GENERIC_READ | windows.GENERIC_WRITE)
	flags := uint32(0)
	if isDir {
		access = windows.GENERIC_READ
		flags = windows.FILE_FLAG_BACKUP_SEMANTICS
	}
	if revertFlags&RevertFlagDelete != 0 {
		access |= windows.DELETE
	}
	h, err := windows.CreateFile(path16, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, flags, 0)
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", path, err)
	}
	return syscall.Handle(h), nil
}

// RevertPlaceholderByPath — CfRevertPlaceholder по пути (cleanup осиротевших
// плейсхолдеров, fix-cfapi-followups A4): содержимое плейсхолдера становится
// локальным, связь с sync engine разрывается. revertFlags — CF_REVERT_FLAGS
// (продукт использует RevertFlagNone и удаляет запись отдельным os.Remove —
// точка подтверждения «стал plain»; RevertFlagDelete — проба U-C3).
//
// Директорийность — по os.Lstat (метаданные, без гидрации); режимы хендла —
// openRevertHandle. На записи вне sync root/не-плейсхолдере вызов возвращает
// ошибку (сентинел ERROR_NOT_A_CLOUD_FILE различается cfapi.IsNotAPlaceholder).
func RevertPlaceholderByPath(path string, revertFlags uint32) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("lstat %s: %w", path, err)
	}
	h, err := openRevertHandle(path, fi.IsDir(), revertFlags)
	if err != nil {
		return fmt.Errorf("CfRevertPlaceholder %s: %w", path, err)
	}
	defer func() {
		_ = windows.CloseHandle(windows.Handle(h))
	}()
	if err := CfRevertPlaceholder(h, revertFlags, 0); err != nil {
		return fmt.Errorf("CfRevertPlaceholder %s: %w", path, err)
	}
	return nil
}

// PlaceholderStateByPath — CF_PLACEHOLDER_STATE записи sync root по пути
// (cfapi.h CfGetPlaceholderStateFromFileInfo): атрибуты FileBasicInfo
// (GetFileInformationByHandleEx) скармливаются функции напрямую, live-хендл
// после запроса закрывается. Используется ТОЛЬКО `status <путь>` (5.7) и
// Repair State (add-clouddrive-repair) — классификация
// close-уведомлений/watcher-событий переведена на честный
// CF_PLACEHOLDER_STANDARD_INFO (после convert-DEHYDRATE фильтр чистит
// basic-атрибуты, и эта эвристика возвращает 0 для реального плейсхолдера —
// живой ретест 27.11). Семантика результата (живая проба этапа 5,
// 2026-11-27): NO_STATES=0 — файл не плейсхолдер; INVALID=0xffffffff
// функция вернула для свежесозданного plain-файла вместо NO_STATES —
// трактуется так же, как NO_STATES (0, nil), не отказ. Ошибкой остаётся
// только реальный отказ API — открытие или GetFileInformationByHandleEx.
//
// Открытие — АТРИБУТНЫМ режимом placeholderQueryOpenMode через
// openPlaceholderQueryHandle (тот же режим, что STANDARD-запрос; один режим
// на все state-запросы): допущение «GENERIC_READ и запрос атрибутов данных
// не читают» опровергнуто живьём на стенде (дефект 18.12 23:41) —
// data-открытие дефидрированного плейсхолдера включает гидрационную
// семантику фильтра, `clouddrive status PATH` полностью гидратировал
// холодный плейсхолдер за секунды (тот же класс, что дефект №3 от 18.12,
// комментарий placeholderQueryOpenMode). ФАЙЛЫ открываются с
// FILE_READ_ATTRIBUTES — data-доступа у state-запроса нет; каталоги —
// GENERIC_READ|FILE_FLAG_BACKUP_SEMANTICS (тип записи определяется os.Lstat
// — метаданные, без открытия), data-семантики у каталогов нет. Шаринг
// read+write+delete не мешает параллельной работе пользователя.
func PlaceholderStateByPath(path string) (uint32, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return cfapiPlaceholderStateInvalid, fmt.Errorf("lstat %s: %w", path, err)
	}
	h, err := openPlaceholderQueryHandle(path, fi.IsDir())
	if err != nil {
		return cfapiPlaceholderStateInvalid, fmt.Errorf("open %s: %w", path, err)
	}
	defer func() {
		_ = windows.CloseHandle(windows.Handle(h))
	}()
	var bi FileBasicInfo // FILE_BASIC_INFO — тот же layout, что CF_FS_METADATA.BasicInfo (structs.go)
	buf := (*[unsafe.Sizeof(bi)]byte)(unsafe.Pointer(&bi))[:]
	if err := windows.GetFileInformationByHandleEx(windows.Handle(h), windows.FileBasicInfo, &buf[0], uint32(len(buf))); err != nil {
		return cfapiPlaceholderStateInvalid, fmt.Errorf("GetFileInformationByHandleEx(%s): %w", path, err)
	}
	state := CfGetPlaceholderStateFromFileInfo(buf, FileInfoBasicInfo)
	if state == cfapiPlaceholderStateInvalid {
		// INVALID — «не удалось определить состояние» (cfapi.h); живая проба
		// этапа 5 показала его для plain-файла, где ожидается NO_STATES.
		// Для выгрузки это класс «новый файл» — возвращаем NO_STATES как
		// валидный результат (семантика MS: 0 = не плейсхолдер), не отказ.
		logger.Debugf("PlaceholderStateByPath(%s): INVALID from CfGetPlaceholderStateFromFileInfo; treating as plain file (NO_STATES)", path)
		return PlaceholderStateNoStates, nil
	}
	return state, nil
}

// cfapiPlaceholderStateInvalid — CF_PLACEHOLDER_INVALID из cfapi.h (все
// единицы): ошибка CfGetPlaceholderStateFromFileInfo.
const cfapiPlaceholderStateInvalid = uint32(0xffffffff)

// SetInSyncStateByPath — CfSetInSyncState по пути (write-путь выгрузки,
// design.md D8: изменённый плейсхолдер после подтверждённого Flush
// помечается синхронизированным; inSync=TrackNone при регистрации сам
// состояние не переключает). inSyncState — CF_IN_SYNC_STATE
// (InSyncStateInSync/InSyncStateNotInSync). Операция → закрытие хендла
// CfCloseHandle (ProtectedHandle, cfapi.h — kernel CloseHandle его не
// закрывает, change fix-cfapi-av-scan-stall).
func SetInSyncStateByPath(path string, inSyncState uint32) error {
	var h syscall.Handle
	if err := CfOpenFileWithOplock(path, OpenFileFlagNone, &h); err != nil {
		return fmt.Errorf("CfOpenFileWithOplock(%s): %w", path, err)
	}
	defer func() {
		CfCloseHandle(h)
	}()
	if err := CfSetInSyncState(h, inSyncState, SetInSyncFlagNone, nil); err != nil {
		return fmt.Errorf("CfSetInSyncState(%s, %d): %w", path, inSyncState, err)
	}
	return nil
}

// SetPinStateByPath — pin/unpin по пути (задача 4.1, cfapi.h:909):
// CfOpenFileWithOplock → CfSetPinState → закрытие хендла CfCloseHandle
// (ProtectedHandle — kernel CloseHandle его не закрывает, change
// fix-cfapi-av-scan-stall). pinState —
// CF_PIN_STATE (PinStatePinned/PinStateUnpinned/...), pinFlags —
// CF_SET_PIN_FLAGS (SetPinFlag*; RECURSE — флаг --recursive команды).
//
// Вызов безопасен из ЛЮБОГО процесса с доступом к записи — в том числе из
// CLI-процесса `juicefs clouddrive pin` (design.md D3 ограничивает только
// пул воркеров провайдера: воркер гидратации не должен вызывать
// CfSetPinState/CfHydratePlaceholder, чтобы не блокировать себя на
// собственную очередь). Состояние pin фильтр хранит персистентно
// (переживает перезапуск провайдера); гидрация — по FETCH_DATA к живому
// соединению, поэтому скачивание содержимого требует работающего serve.
//
// Проба U5 (этап 4): рекурсивный pin каталога фильтр выполняет сам —
// FETCH_DATA приходит в serve пачкой на все файлы поддерева и обслуживается
// пулом гидратации (--hydration-workers); CLI-процесс не участвует.
// Unpin (PinStateUnpinned): фильтр дешидратирует запись с уведомлением
// NOTIFY_DEHYDRATE; callback зарегистрирован с fix-cfapi-followups 29.11
// (дефект «placeholder dehydrate виснет навсегда»: без регистрации фильтр
// блокирует unpin навсегда — см. AnswerDehydrate), провайдер отвечает
// немедленным ACK_DEHYDRATE StatusSuccess без backend-действий.
func SetPinStateByPath(path string, pinState, pinFlags uint32) error {
	var h syscall.Handle
	if err := CfOpenFileWithOplock(path, OpenFileFlagNone, &h); err != nil {
		return fmt.Errorf("CfOpenFileWithOplock(%s): %w", path, err)
	}
	defer func() {
		CfCloseHandle(h)
	}()
	if err := CfSetPinState(h, pinState, pinFlags, 0); err != nil {
		return fmt.Errorf("CfSetPinState(%s): %w", path, err)
	}
	return nil
}

// HydrateHandle — защищённый хендл записи, открытый на время явной
// гидратации всех её диапазонов (change fix-cfapi-cancel-key-aliasing):
// одно CfOpenFileWithOplock на файл, все CfHydratePlaceholder на этом
// хендле, одно CfCloseHandle после последнего диапазона либо при выходе до
// него. Прежний примитив «гидратация одного диапазона по пути» закрывал
// хендл на каждом стыке диапазонов — последнее закрытие рвало внутренний
// запрос передачи, и поздняя отмена платформы попадала в уже выставленные
// запросы следующего диапазона (факты F30/F33 proposal). Вызывается из
// CLI-процесса — ВНЕ пула воркеров serve (спека «Изоляция пула
// гидратации»).
type HydrateHandle struct {
	h      syscall.Handle
	path   string
	closed bool
}

// OpenHydrateHandle открывает запись sync root защищённым хендлом
// (CfOpenFileWithOplock) для гидратации всех её диапазонов. Хендл закрывается
// Close (ProtectedHandle — kernel CloseHandle его не закрывает, change
// fix-cfapi-av-scan-stall).
func OpenHydrateHandle(path string) (*HydrateHandle, error) {
	var h syscall.Handle
	if err := CfOpenFileWithOplock(path, OpenFileFlagNone, &h); err != nil {
		return nil, fmt.Errorf("CfOpenFileWithOplock(%s): %w", path, err)
	}
	return &HydrateHandle{h: h, path: path}, nil
}

// Range — CfHydratePlaceholder диапазона [off, off+length) на открытом
// хендле (диапазоны 8 МиБ = один FETCH явной гидрации HIGH-полосы, профиль
// «Скачать сейчас» приложения); блокирует до завершения гидрации диапазона.
// Тексты ошибок — прежние (примитив «гидратация одного диапазона по пути»).
func (s *HydrateHandle) Range(off, length int64) error {
	if s.closed {
		return fmt.Errorf("CfHydratePlaceholder(%s, [%d,%d)): handle closed", s.path, off, off+length)
	}
	if err := CfHydratePlaceholder(s.h, off, length, HydrateFlagNone, 0); err != nil {
		return fmt.Errorf("CfHydratePlaceholder(%s, [%d,%d)): %w", s.path, off, off+length, err)
	}
	return nil
}

// Close — закрыть хендл одним CfCloseHandle; повторный вызов — no-op.
// Возвращает nil всегда: у CfCloseHandle нет результата (change
// fix-cfapi-cancel-key-aliasing, design.md D12) — вызывающий его не разбирает.
func (s *HydrateHandle) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	CfCloseHandle(s.h)
	return nil
}
