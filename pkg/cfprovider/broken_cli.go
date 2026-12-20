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

// Логика подкоманды `clouddrive broken` и строки Broken в `status` (change
// fix-cfapi-fetch-fail-fast, design.md D11): отчёт без изменения состояния,
// снятие меток надгробиями. cmd — тонкая обвязка; грамматика вывода —
// capability clouddrive-broken. Отчёты всегда с кодом 0 (в том числе для
// битой записи) — broken PATH используется как предпроверка перед --clear.
package cfprovider

import (
	"fmt"
	"io"
	"time"
)

// RunBrokenReport — отчёт меток: fsPath == "" — все метки (broken placeholders:
// N и по строке на метку в порядке путей), иначе — состояние одного пути
// (broken=yes/no). Возврат 0 — код выхода; ошибка — отказ чтения state-dir.
func RunBrokenReport(reg *BrokenRegistry, fsPath string, out io.Writer) (int, error) {
	if fsPath == "" {
		marks := reg.List()
		if _, err := fmt.Fprintf(out, "broken placeholders: %d\n", len(marks)); err != nil {
			return 1, err
		}
		for _, m := range marks {
			if _, err := fmt.Fprintf(out, "inode %d since %s reason=%s path=%s\n",
				m.Ino, m.Since.UTC().Format(time.RFC3339), m.Reason, m.Path); err != nil {
				return 1, err
			}
		}
		return 0, nil
	}
	m, ok := reg.LookupPath(fsPath)
	if !ok {
		if _, err := fmt.Fprintf(out, "path=%s broken=no\n", fsPath); err != nil {
			return 1, err
		}
		return 0, nil
	}
	if _, err := fmt.Fprintf(out, "path=%s broken=yes inode=%d since=%s reason=%s\n",
		fsPath, m.Ino, m.Since.UTC().Format(time.RFC3339), m.Reason); err != nil {
		return 1, err
	}
	return 0, nil
}

// RunBrokenClear — снятие меток: fsPath == "" — снять все (cleared all marks=N),
// иначе — снять метку пути (cleared path=<fs путь> marks=<0|1>). Возврат 0 —
// код выхода; ошибка — отказ записи state-dir.
func RunBrokenClear(reg *BrokenRegistry, fsPath string, out io.Writer) (int, error) {
	if fsPath == "" {
		n, err := reg.ClearAll()
		if err != nil {
			return 1, err
		}
		if _, err := fmt.Fprintf(out, "cleared all marks=%d\n", n); err != nil {
			return 1, err
		}
		return 0, nil
	}
	cleared, err := reg.ClearPath(fsPath)
	if err != nil {
		return 1, err
	}
	if _, err := fmt.Fprintf(out, "cleared path=%s marks=%d\n", fsPath, boolToInt(cleared)); err != nil {
		return 1, err
	}
	return 0, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// BrokenStatusLine — значение строки `Broken:` команды status: состояние
// одного пути; stateDir == "" — n/a (каталог состояния не задан). Метка по
// пути с ИНЫМ inode, чем у записи индекса (файл удалён и создан заново —
// время жизни метки, финальное интеграционное ревью D13), устарела: путь
// не показывается битым до снятия метки prune'ом (сверка та же, что в
// CLI-блокере дегидратации cloudDriveDehydrateOps.Blocked). Недоступный
// индекс — прежний ответ (метка пути видна: устаревание не доказано).
func BrokenStatusLine(stateDir, fsPath string) string {
	if stateDir == "" {
		return "n/a (pass --state-dir or --volume-name to look up)"
	}
	reg, err := LoadBrokenRegistry(stateDir)
	if err != nil {
		return "n/a (broken registry unavailable)"
	}
	defer reg.Close()
	m, ok := reg.LookupPath(fsPath)
	if !ok {
		return "no"
	}
	if ix, ierr := OpenIndexReadOnly(stateDir); ierr == nil {
		defer ix.Close()
		if cur, ok := ix.LookupPath(fsPath); ok && cur != m.Ino {
			return "no"
		}
	}
	return fmt.Sprintf("chunks missing (since %s)", m.Since.UTC().Format(time.RFC3339))
}
