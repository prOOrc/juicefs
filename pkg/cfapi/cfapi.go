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

// Package cfapi — биндинг Windows Cloud Files API (cldapi.dll) без cgo
// (design.md D1): транскрипция структур cfapi.h, процедуры, thunk'и
// callback'ов, диспетчер заданий и пул страница-выровненных буферов.
//
// Движок провайдера (pkg/cfprovider) обращается к cldapi.dll только через
// этот пакет: интерфейс CallbackDispatcher и процедурные обёртки проверяются
// на подменных реализациях без зарегистрированного sync root.
package cfapi

import (
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// cldapi.dll — user-mode API Cloud Files; загрузка строго из System32.
// Обёртки-процедуры паникуют, если DLL не найдена: до CfConnectSyncRoot
// вызывайте Available (Windows 10 1709+ содержит cldapi.dll всегда).
var (
	modcldapi = windows.NewLazySystemDLL("cldapi.dll")

	procCfRegisterSyncRoot                = modcldapi.NewProc("CfRegisterSyncRoot")
	procCfUnregisterSyncRoot              = modcldapi.NewProc("CfUnregisterSyncRoot")
	procCfConnectSyncRoot                 = modcldapi.NewProc("CfConnectSyncRoot")
	procCfDisconnectSyncRoot              = modcldapi.NewProc("CfDisconnectSyncRoot")
	procCfCreatePlaceholders              = modcldapi.NewProc("CfCreatePlaceholders")
	procCfExecute                         = modcldapi.NewProc("CfExecute")
	procCfReportProviderProgress          = modcldapi.NewProc("CfReportProviderProgress")
	procCfGetTransferKey                  = modcldapi.NewProc("CfGetTransferKey")
	procCfReleaseTransferKey              = modcldapi.NewProc("CfReleaseTransferKey")
	procCfHydratePlaceholder              = modcldapi.NewProc("CfHydratePlaceholder")
	procCfDehydratePlaceholder            = modcldapi.NewProc("CfDehydratePlaceholder")
	procCfSetPinState                     = modcldapi.NewProc("CfSetPinState")
	procCfSetInSyncState                  = modcldapi.NewProc("CfSetInSyncState")
	procCfOpenFileWithOplock              = modcldapi.NewProc("CfOpenFileWithOplock")
	procCfRevertPlaceholder               = modcldapi.NewProc("CfRevertPlaceholder")
	procCfConvertToPlaceholder            = modcldapi.NewProc("CfConvertToPlaceholder")
	procCfUpdatePlaceholder               = modcldapi.NewProc("CfUpdatePlaceholder")
	procCfGetPlaceholderInfo              = modcldapi.NewProc("CfGetPlaceholderInfo")
	procCfGetPlaceholderStateFromFileInfo = modcldapi.NewProc("CfGetPlaceholderStateFromFileInfo")
	procCfGetSyncRootInfoByPath           = modcldapi.NewProc("CfGetSyncRootInfoByPath")
	procCfCloseHandle                     = modcldapi.NewProc("CfCloseHandle")
)

// HRESULTError — ошибка HRESULT, возвращённая процедурой cldapi.dll.
type HRESULTError struct {
	Call string
	Code HRESULT
}

func (e *HRESULTError) Error() string {
	return fmt.Sprintf("%s: HRESULT 0x%08x", e.Call, uint32(e.Code))
}

// hresult оборачивает код возврата процедуры в ошибку с контекстом вызова.
func hresult(r uintptr, call string) error {
	if hr := HRESULT(int32(r)); hr != 0 {
		return &HRESULTError{Call: call, Code: hr}
	}
	return nil
}

// Available проверяет, что cldapi.dll загрузилась.
func Available() error {
	return modcldapi.Load()
}

// bytesPtr копирует байты в новую память и возвращает указатель для
// полей-идентичностей (GC удерживает копию через поле структуры).
func bytesPtr(b []byte) unsafe.Pointer {
	if len(b) == 0 {
		return nil
	}
	c := make([]byte, len(b))
	copy(c, b)
	return unsafe.Pointer(&c[0])
}

// NewSyncRegistration заполняет CF_SYNC_REGISTRATION: StructSize, копии
// строк (UTF-16) и идентичностей. Структура владеет своей памятью —
// строки и идентичности копируются.
func NewSyncRegistration(providerName, providerVersion string, syncRootIdentity, fileIdentity []byte, providerID windows.GUID) (*CFSyncRegistration, error) {
	name, err := windows.UTF16PtrFromString(providerName)
	if err != nil {
		return nil, err
	}
	version, err := windows.UTF16PtrFromString(providerVersion)
	if err != nil {
		return nil, err
	}
	return &CFSyncRegistration{
		StructSize:             uint32(unsafe.Sizeof(CFSyncRegistration{})),
		ProviderName:           name,
		ProviderVersion:        version,
		SyncRootIdentity:       bytesPtr(syncRootIdentity),
		SyncRootIdentityLength: uint32(len(syncRootIdentity)),
		FileIdentity:           bytesPtr(fileIdentity),
		FileIdentityLength:     uint32(len(fileIdentity)),
		ProviderId:             providerID,
	}, nil
}

// NewSyncPolicies заполняет CF_SYNC_POLICIES: StructSize и политики.
func NewSyncPolicies(hydration CFHydrationPolicy, population CFPopulationPolicy, inSync, hardLink, placeholderManagement uint32) *CFSyncPolicies {
	return &CFSyncPolicies{
		StructSize:            uint32(unsafe.Sizeof(CFSyncPolicies{})),
		Hydration:             hydration,
		Population:            population,
		InSync:                inSync,
		HardLink:              hardLink,
		PlaceholderManagement: placeholderManagement,
	}
}

// CfRegisterSyncRoot регистрирует sync root (CF_REGISTER_FLAGS).
func CfRegisterSyncRoot(syncRootPath string, registration *CFSyncRegistration, policies *CFSyncPolicies, registerFlags uint32) error {
	path, err := windows.UTF16PtrFromString(syncRootPath)
	if err != nil {
		return err
	}
	r, _, _ := procCfRegisterSyncRoot.Call(
		uintptr(unsafe.Pointer(path)),
		uintptr(unsafe.Pointer(registration)),
		uintptr(unsafe.Pointer(policies)),
		uintptr(registerFlags),
	)
	return hresult(r, "CfRegisterSyncRoot")
}

// CfUnregisterSyncRoot снимает регистрацию sync root.
func CfUnregisterSyncRoot(syncRootPath string) error {
	path, err := windows.UTF16PtrFromString(syncRootPath)
	if err != nil {
		return err
	}
	r, _, _ := procCfUnregisterSyncRoot.Call(uintptr(unsafe.Pointer(path)))
	return hresult(r, "CfUnregisterSyncRoot")
}

// CfConnectSyncRoot подключает провайдер к sync root с таблицей callback'ов
// (см. CallbackTable в callbacks.go). CallbackContext возвращается фильтром
// в CF_CALLBACK_INFO.CallbackContext.
//
// Контракт времени жизни (design.md D7): фильтр читает callbackTable и
// callbackContext ПОСЛЕ возврата этой функции — всё время соединения.
// Прямые вызовы этой обёртки должны удерживать таблицу и контекст сами;
// безопасный путь — Connect, который копирует их в *Connection (см.
// connection.go). Передавать временные значения нельзя.
func CfConnectSyncRoot(syncRootPath string, callbackTable []CFCallbackRegistration, callbackContext uintptr, connectFlags uint32, connectionKey *ConnectionKey) error {
	path, err := windows.UTF16PtrFromString(syncRootPath)
	if err != nil {
		return err
	}
	var table uintptr
	if len(callbackTable) > 0 {
		table = uintptr(unsafe.Pointer(&callbackTable[0]))
	}
	r, _, _ := procCfConnectSyncRoot.Call(
		uintptr(unsafe.Pointer(path)),
		table,
		callbackContext,
		uintptr(connectFlags),
		uintptr(unsafe.Pointer(connectionKey)),
	)
	return hresult(r, "CfConnectSyncRoot")
}

// CfDisconnectSyncRoot разрывает соединение с sync root.
func CfDisconnectSyncRoot(connectionKey ConnectionKey) error {
	r, _, _ := procCfDisconnectSyncRoot.Call(uintptr(connectionKey.Internal))
	return hresult(r, "CfDisconnectSyncRoot")
}

// CfCreatePlaceholders создаёт плейсхолдеры в базовом каталоге; результаты
// записи каждой записи — в поле Result элементов массива.
func CfCreatePlaceholders(baseDirectoryPath string, placeholderArray []CFPlaceholderCreateInfo, createFlags uint32, entriesProcessed *uint32) error {
	path, err := windows.UTF16PtrFromString(baseDirectoryPath)
	if err != nil {
		return err
	}
	var array uintptr
	if len(placeholderArray) > 0 {
		array = uintptr(unsafe.Pointer(&placeholderArray[0]))
	}
	processed := uintptr(0)
	if entriesProcessed != nil {
		processed = uintptr(unsafe.Pointer(entriesProcessed))
	}
	r, _, _ := procCfCreatePlaceholders.Call(
		uintptr(unsafe.Pointer(path)),
		array,
		uintptr(len(placeholderArray)),
		uintptr(createFlags),
		processed,
	)
	return hresult(r, "CfCreatePlaceholders")
}

// CfExecute выполняет операцию провайдера (TRANSFER_DATA, TRANSFER_PLACEHOLDERS,
// ACK_*): единственный ответ на задание гидратации (design.md, инвариант).
func CfExecute(opInfo *CFOperationInfo, opParams *CFOperationParameters) error {
	r, _, _ := procCfExecute.Call(
		uintptr(unsafe.Pointer(opInfo)),
		uintptr(unsafe.Pointer(opParams)),
	)
	return hresult(r, "CfExecute")
}

// CfReportProviderProgress сообщает прогресс гидратации.
func CfReportProviderProgress(connectionKey ConnectionKey, transferKey TransferKey, progressTotal, progressCompleted int64) error {
	r, _, _ := procCfReportProviderProgress.Call(
		uintptr(connectionKey.Internal),
		uintptr(transferKey),
		uintptr(progressTotal),
		uintptr(progressCompleted),
	)
	return hresult(r, "CfReportProviderProgress")
}

// CfGetTransferKey получает CF_TRANSFER_KEY открытого файла — ключ для
// отмены (CANCEL-обработка, design.md D5).
func CfGetTransferKey(fileHandle syscall.Handle, transferKey *TransferKey) error {
	r, _, _ := procCfGetTransferKey.Call(
		uintptr(fileHandle),
		uintptr(unsafe.Pointer(transferKey)),
	)
	return hresult(r, "CfGetTransferKey")
}

// CfReleaseTransferKey освобождает ключ, полученный CfGetTransferKey (VOID).
func CfReleaseTransferKey(fileHandle syscall.Handle, transferKey *TransferKey) {
	procCfReleaseTransferKey.Call(
		uintptr(fileHandle),
		uintptr(unsafe.Pointer(transferKey)),
	)
}

// CfHydratePlaceholder запрашивает гидратацию диапазона; блокирует до
// завершения FETCH_DATA. Вызов допустим из горутин гидрации движка
// (не из FETCH-колбэк-потоков — см. change add-explicit-self-hydration,
// design C1/Windows-специфика); историческая пометка «из пула выгрузки»
// (design.md D3) снята change'ом.
func CfHydratePlaceholder(fileHandle syscall.Handle, startingOffset, length int64, hydrateFlags uint32, overlapped uintptr) error {
	r, _, _ := procCfHydratePlaceholder.Call(
		uintptr(fileHandle),
		uintptr(startingOffset),
		uintptr(length),
		uintptr(hydrateFlags),
		overlapped,
	)
	return hresult(r, "CfHydratePlaceholder")
}

// CfDehydratePlaceholder дегидратирует диапазон плейсхолдера.
func CfDehydratePlaceholder(fileHandle syscall.Handle, startingOffset, length int64, dehydrateFlags uint32, overlapped uintptr) error {
	r, _, _ := procCfDehydratePlaceholder.Call(
		uintptr(fileHandle),
		uintptr(startingOffset),
		uintptr(length),
		uintptr(dehydrateFlags),
		overlapped,
	)
	return hresult(r, "CfDehydratePlaceholder")
}

// CfSetPinState устанавливает состояние pin (CF_SET_PIN_FLAGS).
func CfSetPinState(fileHandle syscall.Handle, pinState, pinFlags uint32, overlapped uintptr) error {
	r, _, _ := procCfSetPinState.Call(
		uintptr(fileHandle),
		uintptr(pinState),
		uintptr(pinFlags),
		overlapped,
	)
	return hresult(r, "CfSetPinState")
}

// CfSetInSyncState устанавливает состояние синхронизации плейсхолдера.
func CfSetInSyncState(fileHandle syscall.Handle, inSyncState, inSyncFlags uint32, inSyncUsn *int64) error {
	var usn uintptr
	if inSyncUsn != nil {
		usn = uintptr(unsafe.Pointer(inSyncUsn))
	}
	r, _, _ := procCfSetInSyncState.Call(
		uintptr(fileHandle),
		uintptr(inSyncState),
		uintptr(inSyncFlags),
		usn,
	)
	return hresult(r, "CfSetInSyncState")
}

// CfConvertToPlaceholder преобразует обычный файл в плейсхолдер (U8).
func CfConvertToPlaceholder(fileHandle syscall.Handle, fileIdentity unsafe.Pointer, fileIdentityLength, convertFlags uint32, convertUsn *int64, overlapped uintptr) error {
	var usn uintptr
	if convertUsn != nil {
		usn = uintptr(unsafe.Pointer(convertUsn))
	}
	var identity uintptr
	if fileIdentity != nil {
		identity = uintptr(fileIdentity)
	}
	r, _, _ := procCfConvertToPlaceholder.Call(
		uintptr(fileHandle),
		identity,
		uintptr(fileIdentityLength),
		uintptr(convertFlags),
		usn,
		overlapped,
	)
	return hresult(r, "CfConvertToPlaceholder")
}

// CfUpdatePlaceholder обновляет метаданные/идентичность плейсхолдера
// (CF_UPDATE_FLAGS); диапазоны дегидратации — CF_FILE_RANGE.
func CfUpdatePlaceholder(fileHandle syscall.Handle, fsMetadata *CFFileMetadata, fileIdentity unsafe.Pointer, fileIdentityLength uint32, dehydrateRanges *CFFileRange, dehydrateRangeCount, updateFlags uint32, updateUsn *int64, overlapped uintptr) error {
	var metadata, ranges, usn uintptr
	if fsMetadata != nil {
		metadata = uintptr(unsafe.Pointer(fsMetadata))
	}
	if dehydrateRanges != nil {
		ranges = uintptr(unsafe.Pointer(dehydrateRanges))
	}
	if updateUsn != nil {
		usn = uintptr(unsafe.Pointer(updateUsn))
	}
	var identity uintptr
	if fileIdentity != nil {
		identity = uintptr(fileIdentity)
	}
	r, _, _ := procCfUpdatePlaceholder.Call(
		uintptr(fileHandle),
		metadata,
		identity,
		uintptr(fileIdentityLength),
		ranges,
		uintptr(dehydrateRangeCount),
		uintptr(updateFlags),
		usn,
		overlapped,
	)
	return hresult(r, "CfUpdatePlaceholder")
}

// openPlaceholderHandle открывает существующую реальную запись для
// Cf-операций по пути: CfConvertToPlaceholder (cfapi.h:808) и
// CfUpdatePlaceholder (cfapi.h:835) принимают HANDLE. ФЛАГИ ПО ЖИВОЙ
// ДИАГНОСТИКЕ ЭТАПА 5 (27.11): для ФАЙЛОВ — БЕЗ FILE_FLAG_BACKUP_SEMANTICS
// (convert/update на файловом хендле с BACKUP_SEMANTICS отвергается
// фильтром с 0x8007017c; успешный контрольный probe открывал без него);
// для КАТАЛОГОВ — BACKUP_SEMANTICS обязателен (иначе каталог не открыть).
// Доступ на запись — только файлам: каталог Windows с GENERIC_WRITE не
// открывает.
func openPlaceholderHandle(path string, isDir bool) (syscall.Handle, error) {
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
	h, err := windows.CreateFile(path16, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, flags, 0)
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", path, err)
	}
	return syscall.Handle(h), nil
}

// placeholderQueryOpenMode — режим открытия записи для CfGetPlaceholderInfo
// (change add-fetch-worker-release-antihang, design.md D9): доступ только на
// чтение и полный совместный доступ (параллельная гидратация и читатели
// пользователя не должны получать ERROR_SHARING_VIOLATION от
// FETCH-пробы/`clouddrive status`); FILE_FLAG_BACKUP_SEMANTICS — только
// каталогам (файловый хендл с ним фильтр отвергает 0x8007017c — живая
// диагностика этапа 5, см. openPlaceholderHandle).
// fix-cfapi-stale-readopt: ФАЙЛЫ открываются с FILE_READ_ATTRIBUTES вместо
// GENERIC_READ — data-доступ к дефидрированному плейсхолдеру включает
// гидрационную семантику фильтра: без CF_CONNECT_FLAG_BLOCK_SELF_IMPLICIT_
// HYDRATION open провайдера запускает неявную гидрацию (самовызов из
// fetch-пайплайна — pinnedSizeOf), с флагом — open блокируется до явной
// гидрации, которая для state-запроса не придёт (живой кейс 18.12: 10
// горутин fetch-джобов висели в CreateFile минутами, hydrate-tree —
// code=stall). Запрос состояния не читает данные — атрибутного доступа
// достаточно; каталогам GENERIC_READ оставлен (data-семантики у каталогов
// нет, а BACKUP_SEMANTICS-хендл и так требуется).
func placeholderQueryOpenMode(isDir bool) (access, shareMode, createFlags uint32) {
	flags := uint32(0)
	if isDir {
		flags = windows.FILE_FLAG_BACKUP_SEMANTICS
		return windows.GENERIC_READ,
			windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE, flags
	}
	return windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE, flags
}

// placeholderQueryCreateFile — CreateFile-обёртка query-хендлов state-запросов
// (минимальный тест-хук: тесты фиксируют фактический режим открытия
// PlaceholderStandardInfoByPath/PlaceholderStateByPath — атрибутный доступ
// для файла; в проде переменная не переопределяется, поведение совпадает с
// прямым windows.CreateFile).
var placeholderQueryCreateFile = windows.CreateFile

// openPlaceholderQueryHandle открывает запись для STANDARD-запроса
// (CfGetPlaceholderInfo) в режиме placeholderQueryOpenMode. Для
// convert/update/revert используется openPlaceholderHandle — у тех операций
// доступ на запись обязателен, режим не меняется (инвариант I8).
func openPlaceholderQueryHandle(path string, isDir bool) (syscall.Handle, error) {
	path16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	access, shareMode, flags := placeholderQueryOpenMode(isDir)
	h, err := placeholderQueryCreateFile(path16, access, shareMode, nil, windows.OPEN_EXISTING, flags, 0)
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", path, err)
	}
	return syscall.Handle(h), nil
}

// ConvertToPlaceholderByPath — CfConvertToPlaceholder по пути (convert-примитив
// создания записей, design.md D6.4): открывает хендл сам (одна обёртка для
// файла и каталога); identity удерживает вызывающий байт-срез на время вызова.
func ConvertToPlaceholderByPath(path string, isDir bool, fileIdentity []byte, convertFlags uint32) error {
	h, err := openPlaceholderHandle(path, isDir)
	if err != nil {
		return err
	}
	defer func() {
		_ = windows.CloseHandle(windows.Handle(h))
	}()
	var identity unsafe.Pointer
	if len(fileIdentity) > 0 {
		identity = unsafe.Pointer(&fileIdentity[0])
	}
	return CfConvertToPlaceholder(h, identity, uint32(len(fileIdentity)), convertFlags, nil, 0)
}

// UpdatePlaceholderByPath — CfUpdatePlaceholder по пути (fallback дегидратации
// convert-примитива, design.md D6.4); fsMetadata может быть nil.
func UpdatePlaceholderByPath(path string, fsMetadata *CFFileMetadata, updateFlags uint32) error {
	h, err := openPlaceholderHandle(path, false)
	if err != nil {
		return err
	}
	defer func() {
		_ = windows.CloseHandle(windows.Handle(h))
	}()
	return CfUpdatePlaceholder(h, fsMetadata, nil, 0, nil, 0, updateFlags, nil, 0)
}

// PlaceholderStandardInfoByPath читает CF_PLACEHOLDER_STANDARD_INFO по пути
// (CfGetPlaceholderInfo, cfapi.h): OnDiskDataSize/ValidatedDataSize —
// дегидратированность плейсхолдера; проверка при усыновлении плейсхолдера без
// индексной записи (краш-окно fallback-дегидратации, design.md D6.4).
// Хендл — только на чтение с полным совместным доступом
// (openPlaceholderQueryHandle, change add-fetch-worker-release-antihang,
// design.md D9): запрос состояния не конкурирует за доступ с параллельной
// гидратацией и читателями пользователя. Тело чтения буфера — в
// PlaceholderStandardInfoByHandle (одно на by-path/by-handle, design.md
// add-cfapi-dehydrate-primitive).
func PlaceholderStandardInfoByPath(path string, isDir bool) (*CFPlaceholderStandardInfo, error) {
	h, err := openPlaceholderQueryHandle(path, isDir)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = windows.CloseHandle(windows.Handle(h))
	}()
	return PlaceholderStandardInfoByHandle(h)
}

// fileStandardInformation — FILE_STANDARD_INFO (winbase.h) в layout'е
// Windows: размер выделения, конец файла, число линков, флаги удаления и
// каталога. Нужен только FileAllocationSize.
type fileStandardInformation struct {
	AllocationSize int64
	EndOfFile      int64
	NumberOfLinks  uint32
	DeletePending  bool
	Directory      bool
}

// FileAllocationSize — размер выделения записи (FILE_STANDARD_INFO по
// query-хендлу openPlaceholderQueryHandle): у здорового дегидратированного
// плейсхолдера он 0, у «рассогласованного» (остаток прерванной гидрации,
// change fix-cfapi-av-scan-stall) — равен размеру файла или кратен единицам
// выделения. Ошибка — путь не существует/не открывается; классификация
// callers не меняет запись.
func FileAllocationSize(path string) (int64, error) {
	h, err := openPlaceholderQueryHandle(path, false)
	if err != nil {
		return 0, err
	}
	defer func() {
		_ = windows.CloseHandle(windows.Handle(h))
	}()
	var info fileStandardInformation
	if err := windows.GetFileInformationByHandleEx(windows.Handle(h), windows.FileStandardInfo,
		(*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		return 0, fmt.Errorf("file standard info %s: %w", path, err)
	}
	return info.AllocationSize, nil
}

// StandardStateDescriptions — словесное состояние STANDARD-записи для отчёта
// `clouddrive status` (контракт вывода команды — строки байт-в-байт прежние):
// inSync — «in-sync»/«not in-sync»/«in-sync state unknown» по CF_IN_SYNC_STATE,
// hydration — «dehydrated»/«hydrated»/«empty» по логическому размеру и
// OnDiskDataSize (fix-cfapi-followups A1: общий хелпер интерпретации
// STANDARD-ответа — классификация и отчёт читают одни поля).
func StandardStateDescriptions(logicalSize int64, info *CFPlaceholderStandardInfo) (inSync, hydration string) {
	inSync = "in-sync state unknown"
	switch info.InSyncState {
	case InSyncStateInSync:
		inSync = "in-sync"
	case InSyncStateNotInSync:
		inSync = "not in-sync"
	}
	switch {
	case logicalSize > 0 && info.OnDiskDataSize == 0:
		hydration = "dehydrated"
	case logicalSize > 0:
		hydration = "hydrated"
	default:
		hydration = "empty"
	}
	return inSync, hydration
}

// CfGetPlaceholderInfo читает информацию о плейсхолдере; минимум —
// CF_PLACEHOLDER_BASIC_INFO (pin/in-sync, design.md D1).
func CfGetPlaceholderInfo(fileHandle syscall.Handle, infoClass uint32, infoBuffer []byte, returnedLength *uint32) error {
	var buf, ret uintptr
	if len(infoBuffer) > 0 {
		buf = uintptr(unsafe.Pointer(&infoBuffer[0]))
	}
	if returnedLength != nil {
		ret = uintptr(unsafe.Pointer(returnedLength))
	}
	r, _, _ := procCfGetPlaceholderInfo.Call(
		uintptr(fileHandle),
		uintptr(infoClass),
		buf,
		uintptr(len(infoBuffer)),
		ret,
	)
	return hresult(r, "CfGetPlaceholderInfo")
}

// CfGetPlaceholderStateFromFileInfo возвращает CF_PLACEHOLDER_STATE из буфера
// GetFileInformationByHandleEx (ошибка — PlaceholderStateInvalid).
func CfGetPlaceholderStateFromFileInfo(infoBuffer []byte, infoClass uint32) uint32 {
	var buf uintptr
	if len(infoBuffer) > 0 {
		buf = uintptr(unsafe.Pointer(&infoBuffer[0]))
	}
	state, _, _ := procCfGetPlaceholderStateFromFileInfo.Call(buf, uintptr(infoClass))
	return uint32(state)
}

// CfGetSyncRootInfoByPath читает информацию sync root, содержащего путь
// (CF_SYNC_ROOT_INFO_CLASS; минимум — CF_SYNC_ROOT_BASIC_INFO). Ошибка
// означает, что путь вне зарегистрированного sync root — так провайдер
// проверяет регистрацию при старте (design.md D4).
func CfGetSyncRootInfoByPath(filePath string, infoClass uint32, infoBuffer []byte, returnedLength *uint32) error {
	path, err := windows.UTF16PtrFromString(filePath)
	if err != nil {
		return err
	}
	var buf, ret uintptr
	if len(infoBuffer) > 0 {
		buf = uintptr(unsafe.Pointer(&infoBuffer[0]))
	}
	if returnedLength != nil {
		ret = uintptr(unsafe.Pointer(returnedLength))
	}
	r, _, _ := procCfGetSyncRootInfoByPath.Call(
		uintptr(unsafe.Pointer(path)),
		uintptr(infoClass),
		buf,
		uintptr(len(infoBuffer)),
		ret,
	)
	return hresult(r, "CfGetSyncRootInfoByPath")
}
