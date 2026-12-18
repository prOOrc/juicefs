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

// Тесты query-хендла STANDARD-запроса (change add-fetch-worker-release-
// antihang, задача 4.2; спека «FETCH-проба не конкурирует за доступ»):
// режим открытия — чистая таблица; STANDARD-запрос не получает
// ERROR_SHARING_VIOLATION на файле, открытом читателем без совместного
// доступа на запись/удаление (до change'а проба открывала запись с
// GENERIC_WRITE и получала sharing violation при параллельной гидратации —
// спам fetch-probe-failed). Реальный cldapi.dll без зарегистрированного
// sync root — прецедент operations_test.go.
package cfapi

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// TestPlaceholderQueryOpenMode — спека «режим открытия запроса»
// (fix-cfapi-stale-readopt): файлы — FILE_READ_ATTRIBUTES (data-доступ к
// дефидрированному плейсхолдеру включает гидрационную семантику фильтра и
// блокирует state-запрос), шаринг FILE_SHARE_READ|WRITE|DELETE,
// FILE_FLAG_BACKUP_SEMANTICS — только каталогу (каталогам оставлен
// GENERIC_READ — data-семантики нет).
func TestPlaceholderQueryOpenMode(t *testing.T) {
	cases := []struct {
		name      string
		isDir     bool
		wantAcc   uint32
		wantShare uint32
		wantFlags uint32
	}{
		{
			name:      "file: attributes-only, full sharing, no backup semantics",
			isDir:     false,
			wantAcc:   uint32(windows.FILE_READ_ATTRIBUTES),
			wantShare: uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE),
			wantFlags: 0,
		},
		{
			name:      "dir: read-only, full sharing, backup semantics",
			isDir:     true,
			wantAcc:   uint32(windows.GENERIC_READ),
			wantShare: uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE),
			wantFlags: uint32(windows.FILE_FLAG_BACKUP_SEMANTICS),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			access, shareMode, flags := placeholderQueryOpenMode(tc.isDir)
			if access != tc.wantAcc {
				t.Errorf("access = %#x, ожидается %#x (GENERIC_READ)", access, tc.wantAcc)
			}
			if shareMode != tc.wantShare {
				t.Errorf("shareMode = %#x, ожидается %#x (READ|WRITE|DELETE)", shareMode, tc.wantShare)
			}
			if flags != tc.wantFlags {
				t.Errorf("createFlags = %#x, ожидается %#x (BACKUP_SEMANTICS только каталогу)", flags, tc.wantFlags)
			}
		})
	}
}

// TestPlaceholderStandardInfoNoSharingViolation — спека «нет конфликта
// доступа с читателем»: файл, открытый другим хендлом БЕЗ совместного
// доступа на запись и удаление, STANDARD-запросом читается (ошибка — «не
// плейсхолдер», не ERROR_SHARING_VIOLATION).
func TestPlaceholderStandardInfoNoSharingViolation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "plain.bin")
	if err := os.WriteFile(path, []byte("placeholder probe sharing test"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	// Читатель: GENERIC_READ с шарингом ТОЛЬКО на чтение — прежний режим
	// пробы (GENERIC_WRITE) получал бы ERROR_SHARING_VIOLATION.
	path16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatalf("utf16: %v", err)
	}
	h, err := windows.CreateFile(path16, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatalf("open reader handle: %v", err)
	}
	defer func() {
		_ = windows.CloseHandle(h)
	}()

	info, err := PlaceholderStandardInfoByPath(path, false)
	if err == nil {
		t.Fatalf("STANDARD-запрос на обычном файле вернул %+v, ожидается ошибка «не плейсхолдер»", info)
	}
	if errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("STANDARD-запрос получил ERROR_SHARING_VIOLATION (режим открытия не исправлен): %v", err)
	}
}

// TestPlaceholderStateByPathAttributesOnly — state-запрос `status PATH` НЕ
// гидрирует плейсхолдер (дефект стенда 18.12 23:41, M0): PlaceholderStateByPath
// открывает ФАЙЛ атрибутным доступом placeholderQueryOpenMode —
// FILE_READ_ATTRIBUTES БЕЗ GENERIC_READ (data-открытие дефидрированного
// плейсхолдера запускает неявную гидрацию фильтром), полный шаринг, без
// FILE_FLAG_BACKUP_SEMANTICS; каталог — GENERIC_READ с BACKUP_SEMANTICS
// (тип записи — os.Lstat, без data-доступа). Хук placeholderQueryCreateFile
// фиксирует фактический режим открытия через openPlaceholderQueryHandle —
// тот же путь, что у STANDARD-запроса (один режим на все state-запросы).
// Семантика результата сохранена: plain-файл — NO_STATES (INVALID → NO_STATES).
func TestPlaceholderStateByPathAttributesOnly(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "state.bin")
	if err := os.WriteFile(filePath, []byte("plain state probe"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	dirPath := filepath.Join(dir, "subdir")
	if err := os.MkdirAll(dirPath, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	cases := []struct {
		name      string
		path      string
		isFile    bool
		wantAcc   uint32
		wantFlags uint32
	}{
		{
			name:      "file: attributes-only, no GENERIC_READ",
			path:      filePath,
			isFile:    true,
			wantAcc:   uint32(windows.FILE_READ_ATTRIBUTES),
			wantFlags: 0,
		},
		{
			name:      "dir: read + backup semantics",
			path:      dirPath,
			wantAcc:   uint32(windows.GENERIC_READ),
			wantFlags: uint32(windows.FILE_FLAG_BACKUP_SEMANTICS),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotAcc, gotShare, gotFlags uint32
			var calls int
			prev := placeholderQueryCreateFile
			placeholderQueryCreateFile = func(name *uint16, access, mode uint32, sa *windows.SecurityAttributes, disposition, flags uint32, template windows.Handle) (windows.Handle, error) {
				calls++
				gotAcc, gotShare, gotFlags = access, mode, flags
				return windows.CreateFile(name, access, mode, sa, disposition, flags, template)
			}
			defer func() { placeholderQueryCreateFile = prev }()

			state, err := PlaceholderStateByPath(tc.path)
			if err != nil {
				t.Fatalf("PlaceholderStateByPath(%s): %v", tc.path, err)
			}
			if calls != 1 {
				t.Fatalf("открытий = %d, ожидается 1", calls)
			}
			if gotAcc != tc.wantAcc {
				t.Errorf("access = %#x, ожидается %#x", gotAcc, tc.wantAcc)
			}
			if tc.isFile && gotAcc&windows.GENERIC_READ != 0 {
				t.Errorf("файл открыт с GENERIC_READ — data-доступ гидрирует плейсхолдер (дефект 18.12)")
			}
			if wantShare := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE); gotShare != wantShare {
				t.Errorf("shareMode = %#x, ожидается %#x (READ|WRITE|DELETE)", gotShare, wantShare)
			}
			if gotFlags != tc.wantFlags {
				t.Errorf("flags = %#x, ожидается %#x", gotFlags, tc.wantFlags)
			}
			// plain-файл: INVALID от CfGetPlaceholderStateFromFileInfo —
			// NO_STATES, не отказ (семантика результата не менялась).
			if tc.isFile && state != PlaceholderStateNoStates {
				t.Errorf("state = %#x, ожидается NO_STATES (plain-файл)", state)
			}
		})
	}
}
