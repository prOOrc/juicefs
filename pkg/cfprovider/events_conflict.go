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
// (conflictName); собственный перенос правленной записи под конфликтное имя
// дополняет этот файл применителем.
package cfprovider

import (
	"fmt"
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
