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

// Тест помощника размера выделения (change fix-cfapi-av-scan-stall, задача
// 1.2): FileAllocationSize на реальном NTFS-файле — неотрицательное
// значение без ошибки, на несуществующем пути — ошибка.
//
// mutate_test_job_number: 27
package cfapi

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// TestFileAllocationSize — размер выделения обычного файла ≥ 0 (классификация
// «рассогласованного» плейсхолдера использует только знак и порог, см.
// cfprovider.IsInconsistentPlaceholder); несуществующий путь — ошибка.
func TestFileAllocationSize(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "plain.bin")
	if err := os.WriteFile(path, []byte("data"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	alloc, err := FileAllocationSize(path)
	if err != nil {
		t.Fatalf("FileAllocationSize(%s): %v", path, err)
	}
	if alloc < 0 {
		t.Fatalf("размер выделения = %d, ожидается ≥ 0", alloc)
	}
	if _, err := FileAllocationSize(filepath.Join(dir, "missing.bin")); err == nil {
		t.Fatal("FileAllocationSize(несуществующий путь) = nil, ожидается ошибка")
	}
}

// TestByPathPlainHandlesClosed — сценарий «Обычные хендлы» (change
// fix-cfapi-av-scan-stall, инвариант I6): хендлы PlaceholderStandardInfoByPath,
// ConvertToPlaceholderByPath и RevertPlaceholderByPath (windows.CreateFile)
// закрываются windows.CloseHandle. На обычном файле (не плейсхолдер) обёртки
// отвечают ошибкой Cf-вызова, но их хендлы к этому моменту закрыты: если бы
// хендл остался открытым, последующее ЭКСКЛЮТИВНОЕ открытие файла дало бы
// sharing violation (хендлы открыты с совместным доступом — эксклюзивный
// запрашивающий ничего не получает, пока чужой хендл жив).
func TestByPathPlainHandlesClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plain.bin")
	if err := os.WriteFile(path, []byte("data"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	// Каждая обёртка выполняется и отвечает ошибкой Cf-вызова (файл вне sync
	// root — не плейсхолдер): открытый CreateFile-хендл дошёл до defer-закрытия.
	if _, err := PlaceholderStandardInfoByPath(path, false); err == nil {
		t.Fatal("PlaceholderStandardInfoByPath(обычный файл) = nil, ожидается ошибка")
	}
	if err := ConvertToPlaceholderByPath(path, false, nil, 0); err == nil {
		t.Fatal("ConvertToPlaceholderByPath(обычный файл вне sync root) = nil, ожидается ошибка")
	}
	if err := RevertPlaceholderByPath(path, RevertFlagNone); err == nil {
		t.Fatal("RevertPlaceholderByPath(обычный файл вне sync root) = nil, ожидается ошибка")
	}
	// Эксклюзивное открытие после обёрток: успех — значит хендлы закрыты.
	path16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatalf("UTF16PtrFromString: %v", err)
	}
	h, err := windows.CreateFile(path16, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatalf("эксклюзивное открытие после by-path обёрток = %v, ожидается успех (хендлы CreateFile закрыты windows.CloseHandle)", err)
	}
	if err := windows.CloseHandle(h); err != nil {
		t.Fatalf("CloseHandle: %v", err)
	}
	// Удаление вдобавок подтверждает отсутствие живых хендлов (delete-pending
	// не остаётся).
	if err := os.Remove(path); err != nil {
		t.Fatalf("Remove после обёрток = %v, ожидается успех (нет живых хендлов)", err)
	}
}
