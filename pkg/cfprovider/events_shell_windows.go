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

// Уведомление проводника об изменениях (add-cfapi-events-consumer,
// design.md D22): CfUpdatePlaceholder меняет метаданные плейсхолдера без
// файлового события — строка свойств в проводнике может не обновиться без
// F5. Best-effort SHChangeNotify(SHCNE_UPDATEITEM, SHCNF_PATHW, path) через
// LazyDLL shell32.dll: без cgo (CGO_ENABLED=0 сохраняется), без проверки
// результата (визуальная свежесть — не корректность; проверяется только
// живой пробой, в unit-гейты не входит), no-op при отказе загрузки DLL или
// отсутствии экспорта. Вызывается ТОЛЬКО после мутаций, обновивших
// метаданные без файлового события (applyFileWritten — store.Update);
// создание/удаление/перенос идут обычными файловыми API — проводник видит
// их сам.
package cfprovider

import (
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// shcneUpdateItem — SHCNE_UPDATEITEM (shlobj_core.h): изменился указанный
// не-каталог (0x00002000).
const shcneUpdateItem = 0x00002000

// shcnfPathW — SHCNF_PATHW (shlobj_core.h): dwItem1 — строка пути в UTF-16
// (0x0005). Бит SHCNF_FLUSH не ставится — вызов остаётся асинхронным
// (best-effort, без ожидания проводника).
const shcnfPathW = 0x0005

// shellNotifyMu/Once/Proc — ленивая привязка SHChangeNotify (однократная):
// shell32.dll и экспорт существуют на любой Windows, отказ трактуется как
// «уведомлений нет» — no-op навсегда.
var (
	shellNotifyOnce sync.Once
	shellNotifyProc *windows.LazyProc // nil — вызовов нет
)

// shChangeNotifyProc — процедура SHChangeNotify или nil (отказ загрузки).
func shChangeNotifyProc() *windows.LazyProc {
	shellNotifyOnce.Do(func() {
		dll := windows.NewLazySystemDLL("shell32.dll")
		if err := dll.Load(); err != nil {
			logger.Debugf("shell notify: shell32.dll load failed: %v; explorer refresh is best-effort only", err)
			return
		}
		proc := dll.NewProc("SHChangeNotify")
		if err := proc.Find(); err != nil {
			logger.Debugf("shell notify: SHChangeNotify not found: %v; explorer refresh is best-effort only", err)
			return
		}
		shellNotifyProc = proc
	})
	return shellNotifyProc
}

// notifyShellUpdate — запрос проводнику на обновление записи (best-effort,
// design.md D22). Call на валидной процедуре не паникует; результат void,
// ошибка потока игнорируется — визуальный намёк, не гарантия.
func notifyShellUpdate(path string) {
	proc := shChangeNotifyProc()
	if proc == nil {
		return
	}
	p16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return
	}
	proc.Call(uintptr(shcneUpdateItem), uintptr(shcnfPathW), uintptr(unsafe.Pointer(p16)), 0) //nolint:errcheck
}
