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

// Обёртки гейта дегидратации (change add-cfapi-dehydrate-primitive,
// design.md «pkg/cfapi/gate.go»): STANDARD-запрос на переданном хендле,
// открытие эксклюзивного oplock-хендла (EXCLUSIVE|WRITE_ACCESS — бисекция
// E_HANDLE 26300: CfUpdatePlaceholder(DEHYDRATE) из чужого процесса
// работает только с таким хендлом), обновление с дегидратацией на хендле
// и предикат «цель занята другим хендлом» для HRESULT. Примитив дегидратации
// (pkg/cfprovider/dehydrate.go) вызывает только эти обёртки —
// CfDehydratePlaceholder/CfRevertPlaceholder/CfCreatePlaceholders/
// CfHydratePlaceholder гейтом не используются (инвариант I4). Хендл гейта
// (change fix-cfapi-dehydrate-lazy-open, design.md D2) — только для
// CfSetPinState, CfUpdatePlaceholder и закрытия CfCloseHandle:
// info-запросы состояния цели — запросным хендлом
// (PlaceholderStandardInfoByPath). Запрет CfCloseHandle снят change'ом
// fix-cfapi-av-scan-stall: прежняя premis'а «CfCloseHandle даёт monolith-вид
// файла» опровергнута стендом 19.12.2026 (F22/F26 proposal — stall давал
// real-time антивирус, не способ закрытия), а kernel CloseHandle к
// ProtectedHandle в принципе неприменим — ERROR_INVALID_HANDLE, хендл
// не закрывался никогда (F25).
package cfapi

import (
	"errors"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Коды занятости цели (winerror.h): ERROR_SHARING_VIOLATION (32) — запись
// открыта другим процессом без совместимого доступа; ERROR_CLOUD_FILE_IN_USE
// (391) — фильтр держит цель (после гидрации exclusive-открытие занято до
// минут, design.md D2). Оба — в облике HRESULT_FROM_WIN32, как их возвращает
// CfOpenFileWithOplock.
var (
	errSharingViolationCode = hresultFromWin32(uint32(windows.ERROR_SHARING_VIOLATION))
	errCloudFileInUseCode   = hresultFromWin32(uint32(windows.ERROR_CLOUD_FILE_IN_USE))
)

// PlaceholderStandardInfoByHandle читает CF_PLACEHOLDER_STANDARD_INFO на
// переданном хендле (CfGetPlaceholderInfo, cfapi.h): OnDiskDataSize/
// ValidatedDataSize — дегидратированность, ModifiedDataSize — грязные байты,
// InSyncState/PinState — аттестация фильтра, хвост FileIdentity — inode
// записи. На хендле гейта дегидратации НЕ вызывается (change
// fix-cfapi-dehydrate-lazy-open, design.md D1/D2: состояние цели под oplock
// гейта читается запросным хендлом — PlaceholderStandardInfoByPath);
// вызывается PlaceholderStandardInfoByPath и прочими state-запросами.
// Тело чтения буфера — одно на by-path/by-handle (design.md
// Integration Points: PlaceholderStandardInfoByPath делегирует сюда).
func PlaceholderStandardInfoByHandle(h syscall.Handle) (*CFPlaceholderStandardInfo, error) {
	// Запас после хвостового FileIdentity[1] (cfapi.h:1013-1014): у записей
	// с непустой identity API пишет её целиком и при буфере ровно sizeof
	// структуры возвращает ERROR_MORE_DATA 0x800700EA (живой кейс 27.11 —
	// `clouddrive status` после выгрузки). Буфер и структура — ОДНА память:
	// результат — указатель на голову буфера (срез `make` не бэкит структуру —
	// регресс 27.11: классификатор видел нулевой InSyncState на всех записях
	// и ставил каждую в перевыгрузку).
	buf := make([]byte, unsafe.Sizeof(CFPlaceholderStandardInfo{})+4<<10)
	var returned uint32
	if err := CfGetPlaceholderInfo(h, PlaceholderInfoStandard, buf, &returned); err != nil {
		return nil, err
	}
	return (*CFPlaceholderStandardInfo)(unsafe.Pointer(&buf[0])), nil
}

// OpenDehydrateGate открывает эксклюзивный oplock-хендл цели
// (CfOpenFileWithOplock, CF_OPEN_FILE_FLAGS EXCLUSIVE|WRITE_ACCESS):
// единственный хендл, на котором CfUpdatePlaceholder(DEHYDRATE) работает из
// чужого процесса (бисекция E_HANDLE, design.md D2). Пока хендл держится,
// конфликтующие открытия других процессов блокируются разрывом oplock —
// значения, прочитанные Snapshot, действуют в момент UpdateDehydrate.
// Хендл предназначен только для CfSetPinState, CfUpdatePlaceholder и
// закрытия CfCloseHandle (ProtectedHandle — kernel CloseHandle к нему
// неприменим, F25); info-запросы — запросным хендлом
// (PlaceholderStandardInfoByPath, change fix-cfapi-dehydrate-lazy-open
// design.md D1/D2).
func OpenDehydrateGate(path string) (syscall.Handle, error) {
	var h syscall.Handle
	if err := CfOpenFileWithOplock(path, OpenFileFlagExclusive|OpenFileFlagWriteAccess, &h); err != nil {
		return 0, err
	}
	return h, nil
}

// UpdatePlaceholderDehydrate — CfUpdatePlaceholder на хендле гейта без
// метаданных, идентичностей и диапазонов (design.md D3): вся дегидратация
// выражена флагами CF_UPDATE_FLAGS (DEHYDRATE|MARK_IN_SYNC у примитива).
func UpdatePlaceholderDehydrate(h syscall.Handle, updateFlags uint32) error {
	return CfUpdatePlaceholder(h, nil, nil, 0, nil, 0, updateFlags, nil, 0)
}

// IsSharingOrInUse — ошибка открытия цели означает «цель занята другим
// хендлом» (HRESULT_FROM_WIN32(ERROR_SHARING_VIOLATION) или
// HRESULT_FROM_WIN32(ERROR_CLOUD_FILE_IN_USE)): такую занятость примитив
// повторяет до бюджета DehydrateGateAttempts (design.md D2); прочие
// неуспехи повтора не получают. Только HRESULTError-формы cldapi-вызовов:
// голый syscall.Errno(32) (CreateFile-открытия) — false.
func IsSharingOrInUse(err error) bool {
	var hr *HRESULTError
	if errors.As(err, &hr) {
		return hr.Code == errSharingViolationCode || hr.Code == errCloudFileInUseCode
	}
	return false
}
