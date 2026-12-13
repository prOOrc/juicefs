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

// One-shot приведение регистра индекса к фактическому регистру backend
// (change fix-cfapi-backend-path-case, задача 4.1; design.md D5): полевые
// state-dir'ы несут byIno с lower-путями (окно дефекта fsPathOf), ленивое
// самолечение не покрывает окно до первого обхода — upload/reconcile/readFetch
// читают byIno напрямую. Приведение выполняется при старте ДО журнала/сверки/
// наблюдателей: обход листинга backend сверху вниз по известным индексу
// каталогам (один листинг на известный каталог, однократно — маркер в
// state-dir), переписывание только существующих byIno-записей при
// расхождении регистра; byPath не трогается (lower-ключи — норматив).
// Сбой/недоступный backend — ошибка без маркера: приведение повторится при
// следующем старте; маркер означает «приведение выполнено» навсегда.
package cfprovider

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// indexCaseRepairMarker — маркер-файл выполненного приведения в каталоге
// состояния (имя — «index-case-repair.done», задача 4.1). Отсутствие маркера
// при старте означает, что приведение ещё не выполнялось (поле после апгрейда
// либо прошлый старт был офлайн).
const indexCaseRepairMarker = "index-case-repair.done"

// IndexCaseRepairMarkerPath — путь маркера приведения в каталоге состояния
// (диагностика/стенд: наличие файла = приведение выполнено).
func IndexCaseRepairMarkerPath(stateDir string) string {
	return filepath.Join(stateDir, indexCaseRepairMarker)
}

// RepairIndexCase приводит пути записей индекса к фактическому регистру
// backend (задача 4.1). Маркер есть — no-op без единого листинга (второй
// старт бесплатен). Обход — от корня: каждая запись листинга, известная
// индексу по lower-ключу и совпадающая идентичностью (inode), переписывается
// при расхождении регистра (idx.Put — verbatim-значение, lower-ключ byPath
// сохраняется); спуск — только в каталоги, известные индексу (dir-известность:
// у каталога вне индекса известных потомков не бывает). Возвращает число
// переписанных записей. Ошибка на любом листинге — возврат БЕЗ маркера:
// уже переписанные записи остаются (шаг идемпотентен), продолжение — при
// следующем старте.
func RepairIndexCase(ctx context.Context, backend backendLister, idx *Index, stateDir string) (int, error) {
	if backend == nil || idx == nil || stateDir == "" {
		return 0, fmt.Errorf("cfprovider: index case repair needs backend, index and state dir")
	}
	marker := IndexCaseRepairMarkerPath(stateDir)
	if _, err := os.Stat(marker); err == nil {
		return 0, nil
	} else if !os.IsNotExist(err) {
		return 0, fmt.Errorf("cfprovider: stat marker %s: %w", marker, err)
	}
	rewritten, err := repairIndexCaseDir(ctx, backend, idx, "/")
	if err != nil {
		return rewritten, err
	}
	if err := os.WriteFile(marker, []byte(time.Now().UTC().Format(time.RFC3339Nano)+"\n"), 0o644); err != nil {
		return rewritten, fmt.Errorf("cfprovider: write marker %s: %w", marker, err)
	}
	logger.Infof("index case repair complete: %d entries rewritten; marker %s", rewritten, marker)
	return rewritten, nil
}

// repairIndexCaseDir — рекурсивный обход каталога dir (путь в стиле fs).
// Идентичность-гарт (ino == e.Inode): запись индекса по lower-ключу может
// быть устаревшей (запись удалена и пересоздана другим клиентом) — перезапись
// чужого inode испортила бы карту; расходится с нижним регистром только
// несоответствие, которое лечится сверкой/событиями.
func repairIndexCaseDir(ctx context.Context, backend backendLister, idx *Index, dir string) (int, error) {
	entries, err := backend.List(ctx, dir)
	if err != nil {
		return 0, fmt.Errorf("cfprovider: index case repair list %s: %w", dir, err)
	}
	rewritten := 0
	for _, e := range entries {
		rel := fsJoin(dir, e.Name)
		ino, known := idx.LookupPath(rel)
		if !known || ino != e.Inode {
			continue // неизвестна индексу либо идентичность разошлась — не трогаем
		}
		if prev, ok := idx.Path(ino); ok && prev != rel {
			if err := idx.Put(ino, rel); err != nil {
				return rewritten, fmt.Errorf("cfprovider: index case repair put %s (ino %d): %w", rel, ino, err)
			}
			rewritten++
		}
		if e.IsDir {
			// Спуск только в каталоги, известные индексу (задача 4.1):
			// известность гарантирована ранним continue (неизвестная либо
			// разошедшаяся запись не доходит до сюда); у каталога вне индекса
			// известных потомков не бывает — лишний листинг чужого поддерева
			// не делается (один листинг на ИЗВЕСТНЫЙ каталог, design.md
			// Invariants).
			n, err := repairIndexCaseDir(ctx, backend, idx, rel)
			rewritten += n
			if err != nil {
				return rewritten, err
			}
		}
	}
	return rewritten, nil
}
