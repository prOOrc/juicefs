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

// Тесты схемы имени конфликтной копии (fix-cfapi-events-v02-semantics,
// задача 1.1, спека «Конфликтные копии»): формат, локальная зона mtime,
// суффиксы « (N)» при занятом имени.
package cfprovider

import (
	"testing"
	"time"
)

// TestConflictName — спека «Имя конфликтной копии»: «doc.txt» с локальным
// временем модификации 2026-12-07 11:30 → «doc (conflict 2026-12-07
// 11-30).txt»; расширение (последняя точка имени) — за скобками, имя без
// расширения и имя из ведущей точки («.gitignore») копируются целиком.
func TestConflictName(t *testing.T) {
	// time.Local — локальная зона процесса: conflictName переводит mtime
	// в неё (mtime.Local()), стены часы 11:30 сохраняются.
	mtime := time.Date(2026, 12, 7, 11, 30, 5, 0, time.Local)
	cases := []struct {
		name string
		want string
	}{
		{"doc.txt", "doc (conflict 2026-12-07 11-30).txt"},
		{"Makefile", "Makefile (conflict 2026-12-07 11-30)"},
		{".gitignore", ".gitignore (conflict 2026-12-07 11-30)"},
		{"archive.tar.gz", "archive.tar (conflict 2026-12-07 11-30).gz"},
	}
	for _, tc := range cases {
		if got := conflictName(tc.name, mtime, func(string) bool { return false }); got != tc.want {
			t.Errorf("conflictName(%q) = %q, ожидается %q", tc.name, got, tc.want)
		}
	}
}

// TestConflictNameLocalZone — локальная зона: mtime, построенный в UTC,
// форматируется стенами часами ЛОКАЛЬНОЙ зоны (не UTC): ожидаемый штамп
// вычисляется тем же переводом, расхождение «Local против UTC» ловится на
// машине с зоной, отличной от UTC.
func TestConflictNameLocalZone(t *testing.T) {
	mtimeUTC := time.Date(2026, 12, 7, 11, 30, 0, 0, time.UTC)
	want := "doc (conflict " + mtimeUTC.Local().Format("2006-01-02 15-04") + ").txt"
	if got := conflictName("doc.txt", mtimeUTC, func(string) bool { return false }); got != want {
		t.Errorf("conflictName = %q, ожидается %q (локальная зона mtime)", got, want)
	}
}

// TestConflictNameCollision — спека «Занятое имя»: базовое имя и суффикс
// « (2)» заняты → ближайший свободный « (3)»; свободное имя — без суффикса.
func TestConflictNameCollision(t *testing.T) {
	mtime := time.Date(2026, 12, 7, 11, 30, 0, 0, time.Local)
	base := "doc (conflict 2026-12-07 11-30).txt"
	two := "doc (conflict 2026-12-07 11-30) (2).txt"
	occupied := map[string]bool{base: true}
	got := conflictName("doc.txt", mtime, func(n string) bool { return occupied[n] })
	if got != two {
		t.Fatalf("conflictName = %q, ожидается %q", got, two)
	}
	occupied[two] = true
	got = conflictName("doc.txt", mtime, func(n string) bool { return occupied[n] })
	want := "doc (conflict 2026-12-07 11-30) (3).txt"
	if got != want {
		t.Fatalf("conflictName = %q, ожидается %q", got, want)
	}
}
