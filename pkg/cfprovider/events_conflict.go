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

// Конфликтные копии правленных записей (fix-cfapi-events-v02-semantics,
// ADDED «Конфликтные копии», design.md D2): событие, заменяющее или
// удаляющее own-плейсхолдер с невыгруженными правками, сначала сохраняет
// правки под именем «<имя без расширения> (conflict YYYY-MM-DD HH-MM)[
// (N)]<расширение>» — обычным файлом того же каталога. Здесь — схема имени
// (conflictName) и перенос правленной записи под конфликтное имя
// (makeConflictCopy): rename → Revert из процесса serve (посторонний
// процесс фильтр отклоняет — спайк 5.1, 0x8007018B); отказ revert —
// резерв copyAsPlainFile (содержимое читается и записывается как plain).
package cfprovider

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// conflictName — имя конфликтной копии для записи name: «<имя без
// расширения> (conflict YYYY-MM-DD HH-MM)<расширение>». Дата-время —
// локальная зона момента mtime (локальное время модификации правленной
// записи, решение владельца 07.12 № 3), секунды в имени не участвуют.
// Занятое имя (taken) — ближайший свободный суффикс « (2)», « (3)» и далее
// перед расширением.
func conflictName(name string, mtime time.Time, taken func(string) bool) string {
	base, ext := splitNameExt(name)
	stamp := mtime.Local().Format("2006-01-02 15-04")
	candidate := fmt.Sprintf("%s (conflict %s)%s", base, stamp, ext)
	for n := 2; taken(candidate); n++ {
		candidate = fmt.Sprintf("%s (conflict %s) (%d)%s", base, stamp, n, ext)
	}
	return candidate
}

// splitNameExt — имя без расширения и расширение (с точкой). Расширение —
// хвост после последней точки имени; имя из одной ведущей точки
// («.gitignore») расширения не имеет.
func splitNameExt(name string) (string, string) {
	ext := filepath.Ext(name)
	if ext == name {
		ext = ""
	}
	return strings.TrimSuffix(name, ext), ext
}

// conflictTaken — предикат занятости имени n в каталоге parentRel (проба
// conflictName «первый свободный номер»): путь существует локально
// (плейсхолдер или обычная запись). Ошибка состояния — имя считается
// занятым (консервативно: суффикс лучше перезаписи чужой записи).
func (e *Events) conflictTaken(parentRel, n string) bool {
	exists, _, err := e.p.store.StateOf(localJoin(e.p.root, fsJoin(parentRel, n)))
	return err != nil || exists
}

// makeConflictCopy — перенести правленную запись rel каталога parentRel под
// конфликтное имя как обычный файл (design.md D2). mtime — локальное время
// модификации правленной записи (StatOf вызывающего). Возвращает
// относительный путь копии; ok=false — копия не создана (вызывающий делает
// skip: правленная запись остаётся без изменений).
//
// Супрессия: markSelfEvent на ИСХОДНЫЙ путь (эхо удаления/замены записи) и
// markSelfRename на пару (исходный, копия) — эхо переноса не уходит в
// backend как Rename (по серверному пути должна остаться запись события).
// Конфликтный путь окном супрессии НЕ закрывается: классификация закрытия
// обязана увидеть новый обычный файл и поставить его в выгрузку.
//
// Основной путь: rename → store.Revert (CfRevertPlaceholder из процесса
// serve; спайк 5.1 — из постороннего процесса фильтр отклоняет
// 0x8007018B). Отказ revert — резерв: запись возвращается на место
// rename'ом (эхо возврата — обратной парой), содержимое снимается обычной
// записью файла (copyAsPlainFile); исходная запись удаляется ПОСЛЕ
// записанной копии (правки не теряются), отказ удаления — откат копии.
// Отказ обоих способов — ok=false.
func (e *Events) makeConflictCopy(parentRel, rel, local string, mtime time.Time) (string, bool) {
	_, name := splitEventPath(rel)
	cn := conflictName(name, mtime, func(n string) bool { return e.conflictTaken(parentRel, n) })
	conflictRel := fsJoin(parentRel, cn)
	conflictLocal := localJoin(e.p.root, conflictRel)
	relLow := strings.ToLower(rel)
	conflictLow := strings.ToLower(conflictRel)
	e.p.markSelfEvent(relLow)
	// Реестр собственных мутаций (change fix-cfapi-self-event-identity,
	// tasks 4.2): removedID — идентичность переносимой правленой записи;
	// счётчик эхо REMOVED — на резерв copyAsPlainFile (его Remove источника
	// даёт watcher-REMOVED). Сам перенос опознаётся парой (markSelfRename),
	// завершение записи исходного пути — за вызывающим (применитель — rearm
	// по фактам после createRecord, walk — createEntry под копией).
	if removedID, known := e.p.idx.LookupPath(rel); known {
		e.p.markSelfMutation(rel, removedID, 1)
	} else {
		e.p.markSelfMutation(rel, 0, 1)
	}
	// Пара путей записывается ДО rename (fix-cfapi-events-echo-identity
	// D2/D3): эхо опознаётся по совпадению пары, запись закрывает гонку.
	e.p.markSelfRename(relLow, conflictLow)
	if err := e.renameFn(local, conflictLocal); err != nil {
		logger.Debugf("events conflict copy: rename failed: %v", err)
		return "", false
	}
	if err := e.p.store.Revert(conflictLocal); err != nil {
		logger.Warnf("events conflict copy: revert failed: %v; falling back to plain copy", err)
		// Резерв: вернуть запись на место (эхо возврата — обратная пара) и
		// снять копию чтением-записью.
		e.p.markSelfRename(conflictLow, relLow)
		if rerr := e.renameFn(conflictLocal, local); rerr != nil {
			logger.Warnf("events conflict copy: rename back failed: %v", rerr)
			return "", false
		}
		return e.copyAsPlainFile(parentRel, rel, local, mtime)
	}
	return conflictRel, true
}

// copyAsPlainFile — резерв makeConflictCopy (отказ Revert): содержимое
// правленной записи local читается и записывается обычным файлом под
// конфликтным именем каталога parentRel (по design.md D2 — plain
// чтение-запись). Чтение — через helper ReadHydrated (change
// add-explicit-self-hydration, C5: самочтение контента плейсхолдеров —
// только с гарантией явной гидратации; ошибка гидратации — возврат без
// чтения). Исходная запись удаляется после записанной копии — имя
// освобождается для замены состоянием события (за вызывающим); отказ
// удаления — копия откатывается, ok=false (правленная запись не тронута).
func (e *Events) copyAsPlainFile(parentRel, rel, local string, mtime time.Time) (string, bool) {
	_, name := splitEventPath(rel)
	cn := conflictName(name, mtime, func(n string) bool { return e.conflictTaken(parentRel, n) })
	conflictRel := fsJoin(parentRel, cn)
	conflictLocal := localJoin(e.p.root, conflictRel)
	data, err := e.p.store.ReadHydrated(local)
	if err != nil {
		logger.Warnf("events conflict copy: read failed: %v", err)
		return "", false
	}
	if err := os.WriteFile(conflictLocal, data, 0o666); err != nil {
		logger.Warnf("events conflict copy: write failed: %v", err)
		return "", false
	}
	if err := e.p.remover.Remove(local); err != nil {
		// Откат: копия не создана, правленная запись остаётся на месте.
		_ = os.Remove(conflictLocal)
		logger.Warnf("events conflict copy: original record removal failed: %v", err)
		return "", false
	}
	return conflictRel, true
}
