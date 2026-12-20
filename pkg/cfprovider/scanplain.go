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

// Классификатор plain-файла вне индекса (change fix-cfapi-write-meta-create,
// дефект D1 proposal.md): единое правило решения для RunLocalScan,
// reconcileDir и компенсирующего rescana. Единственный входной факт —
// наличие имени в листинге родительского каталога hub: имени нет — задача
// выгрузки нового файла; имя есть — задача не ставится НИ при каком размере
// и времени модификации (зонд стенда 17.50: 1163 из 1750 plain-файлов
// «новее» по mtime — копии из реставрации; mtime не доказательство правки).
// Размер и mtime в решении не участвуют; сверка версий — только для строки
// диагностики `Hub:` (PlainHubStatus, change fix-cfapi-write-meta-create).
//
// Локальные каталоги вне индекса (дефект D2): scanLocalOnlyDir /
// scanLocalSubtree — усыновление или создание каталога в backend тем же
// примитивом, что живой путь (propagateDirCreate), затем классификация
// записей общими правилами.
//
// cldapi.dll не вызывается: hub — backendLister, локальное состояние —
// placeholderStore (инвариант «Движок проверяется без CfAPI»).
package cfprovider

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"
)

// scanPlainDecision — решение скана по plain-файлу вне индекса
// (change fix-cfapi-write-meta-create, design.md §1).
type scanPlainDecision int

const (
	scanPlainUpload   scanPlainDecision = iota // имени нет в hub — задача выгрузки нового файла
	scanPlainKeep                              // имя есть в hub — задача не ставится никогда
	scanPlainHeld                              // путь ведёт журнал или идущая выгрузка — без задачи
	scanPlainUnproven                          // листинг hub не получен — пропуск до следующего скана
	scanPlainReadOnly                          // режим без записи — задача не ставится
)

// classifyScanPlain — единое правило для RunLocalScan и reconcileDir
// (design.md §1): inHub — имя найдено в листинге родительского каталога hub
// (без учёта регистра), hubErr — ошибка этого листинга. Размер и mtime в
// решении не участвуют. Гард журнала и read-only стоит ДО проверки hub:
// путь, который ведёт replayer или воркер, не стоит запроса к hub, а
// оборванная выгрузка нового файла (имя уже создано в backend) остаётся за
// replayer'ом и не получает второго решения.
func (p *Provider) classifyScanPlain(rel string, inHub bool, hubErr error) scanPlainDecision {
	if p.readOnly {
		return scanPlainReadOnly
	}
	if p.uploadPendingOrActive(rel) || (p.journal != nil && p.journal.HasOpsFor(rel)) {
		return scanPlainHeld // повтор ведёт replayer, идущую выгрузку — воркер
	}
	switch {
	case hubErr != nil:
		return scanPlainUnproven
	case inHub:
		return scanPlainKeep // mtime не доказательство правки (зонд стенда 17:50)
	}
	return scanPlainUpload
}

// localScanStats — счётчики одного прохода локального скана (строка итога
// `local scan:` — спека «Строка итога локального скана»; Info, ровно одна
// на проход).
type localScanStats struct {
	dirs         int // каталогов обработано (перечислено)
	entries      int // записей классифицировано
	queuedUpload int // задач выгрузки поставлено (plain вне hub, out-of-sync, подозрение)
	queuedDelete int // операций удаления поставлено (запись индекса без файла)
	adopted      int // усыновлено по идентичности (own) и по листингу hub (каталоги)
	createdDirs  int // каталогов создано в backend (local-only каталоги)
	plainKept    int // plain-файлов с именем в hub, оставленных без задачи
	journalHeld  int // plain-файлов, удержанных журналом или идущей выгрузкой
	unproven     int // plain-файлов с недоказанным листингом hub
	startedAt    time.Time
}

// noteScanPlain — строка и счётчик прохода по решению классификатора
// (design.md §1). scanPlainUpload не приходит (задача поставлена
// вызывающим), scanPlainReadOnly — почетный пропуск (режим без записи
// отсекается на входе скана).
func (s *localScanStats) noteScanPlain(rel string, d scanPlainDecision) {
	if s == nil {
		return
	}
	switch d {
	case scanPlainKeep:
		s.plainKept++
		logger.Debugf("local scan %s: plain file, name in hub; kept as is [scan_plain_kept] reason=name_in_hub", rel)
	case scanPlainHeld:
		s.journalHeld++
		logger.Debugf("local scan %s: plain file; journal or active upload holds the path; skipped [scan_plain_held]", rel)
	case scanPlainUnproven:
		s.unproven++
		logger.Debugf("local scan %s: plain file, hub listing failed; not proven [scan_plain_unproven]", rel)
	default:
	}
}

// log — строка итога прохода (спека «Строка итога локального скана»):
// `local scan: reason=<строка> dirs=<int> entries=<int> queued-upload=<int>
// queued-delete=<int> adopted=<int> created-dirs=<int> plain-kept=<int>
// journal-held=<int> unproven=<int> elapsed=<длительность>` — Info, ровно
// одна за проход.
func (s *localScanStats) log(reason string) {
	logger.Infof("local scan: reason=%s dirs=%d entries=%d queued-upload=%d queued-delete=%d adopted=%d created-dirs=%d plain-kept=%d journal-held=%d unproven=%d elapsed=%s",
		reason, s.dirs, s.entries, s.queuedUpload, s.queuedDelete, s.adopted, s.createdDirs, s.plainKept, s.journalHeld, s.unproven, time.Since(s.startedAt).Truncate(time.Millisecond))
}

// scanLocalOnlyDir — локальный каталог без плейсхолдера и без записи в
// индексе (change fix-cfapi-write-meta-create, дефект D2, design.md §2).
// Возврат true — каталог известен backend и индексу; записи каталога
// классифицируются. Каталог есть в hub — усыновление в индекс без мутации
// диска; отсутствует — создание примитивом propagateDirCreate (тот же, что
// живой путь notifyDirCreate); имя занято файлом hub — конфликт без мутаций.
// Повтор или конфликт, который ведёт журнал/применитель, — false без
// запросов (HasOpsUnder). stats — счётчики прохода локального скана (nil
// для ветки reconcileDir полного обхода — там счётчиков строки `local
// scan:` нет).
func (p *Provider) scanLocalOnlyDir(ctx context.Context, rel string, stats *localScanStats) bool {
	if p.ibackend == nil || p.walkSkipTouched(rel) || (p.journal != nil && p.journal.HasOpsUnder(rel)) {
		return false // повтор или конфликт ведёт журнал / применитель
	}
	e, err := p.backendEntryStat(ctx, rel)
	switch {
	case err == nil && !e.IsDir:
		logger.Warnf("local scan %s: name occupied by a backend file; conflict, skipped [scan_local_dir]", rel)
		return false
	case err == nil:
		// Усыновление без мутации диска — как classifyOccupied (a).
		if perr := p.idx.Put(e.Inode, rel); perr != nil {
			logger.Warnf("local scan %s: adopt: %v [scan_local_dir]", rel, perr)
			return false
		}
		if stats != nil {
			stats.adopted++
		}
		return true
	case !errors.Is(err, os.ErrNotExist):
		logger.Warnf("local scan %s: backend stat: %v; not proven [scan_local_dir]", rel, err)
		return false
	}
	if err := p.propagateDirCreate(ctx, rel); err != nil {
		// Правило журнала notifyDirCreate (ingest.go:2832-2843):
		// перманентная ошибка — без журнала, прочая — OpMkdir (повтор
		// replayer'ом); записи каталога в очередь не ставятся (их Create
		// получил бы ENOENT) — повтор следующим сканом.
		logger.Warnf("local scan %s: create in backend: %v [scan_local_dir]", rel, err)
		switch {
		case errors.Is(err, os.ErrNotExist), isPermanentOpError(err):
		case permanentJournalErrno(errToErrno(err)):
		default:
			p.journalAdd(JournalOp{Type: OpMkdir, Path: rel})
		}
		return false
	}
	if stats != nil {
		stats.createdDirs++
	}
	return true
}

// scanLocalSubtree — локальное перечисление поддерева каталога, созданного
// или усыновлённого scanLocalOnlyDir (design.md §2): записи каждого уровня
// классифицируются localScanDir (plain вне hub → выгрузка как новые,
// known-плейсхолдеры → сверка состояния). Спуск только в локальные каталоги
// по StatOf (os.Lstat): ссылки и junction — не каталоги для спуска.
func (p *Provider) scanLocalSubtree(ctx context.Context, rel string) {
	dirs := []string{rel}
	for len(dirs) > 0 {
		if ctx.Err() != nil {
			return
		}
		dir := dirs[0]
		dirs = dirs[1:]
		names, err := p.local.ListNames(localJoin(p.root, dir))
		if err != nil {
			logger.Warnf("local scan %s: list: %v", dir, err)
			continue
		}
		p.localScanDir(ctx, dir, names, &dirs, nil)
	}
}

// PlainHubStatus — строка `Hub:` команды `clouddrive status <путь>` для
// plain-записи sync root (design.md §6): решение скана по правилу «Скан не
// выгружает plain-файл с именем в hub». compareVersion — только описание,
// на решение скана не влияет. localIsDir — локальная запись каталог
// (plain-каталог скан создаёт в backend, а не выгружает — отдельный текст,
// ревью NIT 14).
func PlainHubStatus(size int64, mtime time.Time, localIsDir, inHub bool, e BackendEntry, err error) string {
	switch {
	case err != nil:
		return "not checked (hub listing failed: " + err.Error() + "); the scan uploads nothing until the listing succeeds"
	case !inHub && localIsDir:
		return "name not in hub; the scan creates the directory in the backend"
	case !inHub:
		return "name not in hub; the scan uploads it as a new file"
	case e.IsDir:
		return "name in hub is a directory; not uploaded by the scan"
	}
	relation := "same time, different size"
	switch compareVersion(size, mtime, e) {
	case freshEqual:
		relation = "equal"
	case freshLocalNewer:
		relation = "newer"
	case freshBackendNewer:
		relation = "older"
	}
	return "name in hub; local " + relation + "; not uploaded by the scan (only a change made while serve is running is uploaded)"
}

// hubNamesOf — листинг родительского каталога hub в множество имён в нижнем
// регистре (единая точка для localScanDir и диагностики; leaf — имя каталога
// листинга, стиль fs).
func hubNamesOf(entries []BackendEntry) map[string]struct{} {
	hub := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		hub[strings.ToLower(e.Name)] = struct{}{}
	}
	return hub
}
