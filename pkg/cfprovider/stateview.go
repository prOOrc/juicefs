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

// Миграция state-dir при смене видения тома (fix-cfapi-followups A6.2):
// индекс плейсхолдеров и журнал операций хранят пути в координатах видения
// (whole-volume или каталог --subdir). Смена --subdir делает состояние
// несовместимым: populateDirectory пропускает создание записей (inode
// известен индексу под старым путём — защита «удаление не дошло до
// backend»), а reconcile ставит в очередь удаления старых путей, которых
// в новом видении нет; вложенные записи старого видения не очищаются
// никогда (walk не заходит в каталоги, которых нет в новом видении) —
// sync root остаётся пустым навсегда. Живой кейс 28.11: апгрейд
// whole-volume → --subdir companies/<code> при сохранном state-dir.
// Единственная консистентная миграция — сброс состояния: pending-операции
// журнала ссылаются на пути старого видения и в новом невалидны.
package cfprovider

import (
	"os"
	"path/filepath"
)

// viewMarkerName — маркер видения в state-dir (значение --subdir,
// пустая строка = весь том).
const viewMarkerName = "view.txt"

// ResetStateIfViewChanged сбрасывает index/journal state-dir'а, если
// видение тома (subdir) изменилось относительно предыдущего запуска, и
// записывает маркер. Возврат true — состояние сброшено (было состояние
// прежнего видения); false — видение не менялось либо состояния ещё нет
// (первый запуск, маркер только фиксируется).
func ResetStateIfViewChanged(stateDir, view string) (bool, error) {
	// Вызов в serve стоит ДО NewIndex/NewJournal — их MkdirAll ещё не
	// выполнялся: первая установка создаёт state-dir здесь.
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return false, err
	}
	markerPath := filepath.Join(stateDir, viewMarkerName)
	prev, readErr := os.ReadFile(markerPath)
	if readErr == nil && string(prev) == view {
		return false, nil // видение не менялось
	}
	// Несовпадение или отсутствие маркера. Сброс нужен только при наличии
	// состояния прежнего видения; чистый запуск — маркер фиксируется без
	// сброса (и без Warn в вызывающем коде). needsResizeJournalName —
	// реестр «объявленный размер ≠ размер backend» (change
	// fix-cfapi-replay-idempotency, design.md, стык с
	// ResetStateIfViewChanged): пути видозависимы, как у индекса и ops —
	// файл сбрасывается вместе с остальными (финальное ревью M2).
	journals := []string{indexJournalName, opsJournalName, BrokenJournalName, needsResizeJournalName}
	hasState := false
	for _, name := range journals {
		if _, err := os.Stat(filepath.Join(stateDir, name)); err == nil {
			hasState = true
			break
		}
	}
	if hasState {
		for _, name := range journals {
			if err := os.Remove(filepath.Join(stateDir, name)); err != nil && !os.IsNotExist(err) {
				return false, err
			}
		}
	}
	if err := os.WriteFile(markerPath, []byte(view), 0644); err != nil {
		return false, err
	}
	return hasState, nil
}
