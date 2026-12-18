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

// Restart-сверка свежести (fix-cfapi-followups A2, спека «Сверка при
// старте»): каждая своя запись-файл (известная индексу по совпавшему пути
// или усыновлённая) сверяется с записью hub по размеру (строго) и времени
// модификации (с допуском freshMtimeSlack). Каталоги исключены — NTFS
// двигает mtime каталога при любой смене записей, включая наши же
// createEntry (свалка ложных «локаль новее»). Stat-ошибка — ничего
// (удаление обработает reconcileDir). equal — ноль мутаций, строк и
// STANDARD-запросов (идемпотентность: рестарт без изменений выводит ноль
// строк свежести). Backend-новее (fix-cfapi-events-v02-semantics 6.1,
// design.md D6): правленная запись — конфликтная копия, затем ревалидация
// (createEntry, identity неизменен); pinned — ревалидация с сохранением
// pin и гидрацией (revalidatePlaceholder, резерв спайка 5.2).
package cfprovider

import (
	"strings"
	"time"
)

// freshMtimeSlack — допуск сравнения mtime (design.md A2: конвенция грубых
// меток — rsync --modify-window=2, Unison -fat; маскирует возможное усечение
// до секунд на переходах; ужесточение по пробе U-F2 — константа в одном
// месте).
const freshMtimeSlack = 2 * time.Second

// isUntrackedLocalEdit — признак нетрекнутой локальной правки (change
// cfapi-offline-edit-startup-reconcile, предикат design.md): плейсхолдер
// in sync (презумпция VerifyInSync/платформы) при ненулевом
// ModifiedDataSize (CF_PLACEHOLDER_STANDARD_INFO — грязные байты с
// последней синхронизации, трекаются фильтром наперекор залипшему in-sync;
// верификация probe'ом 12.12). inSync и modifiedDataSize — из уже
// выполняемого STANDARD-ответа (localPlaceholderState/placeholderSyncState)
// — детекция без дополнительных запросов. Устаревший плейсхолдер (чужая
// выгрузка не применена, локальных записей нет) даёт modified=0 — не
// подозрение; FETCH-гидрация читателем modified не поднимает.
func isUntrackedLocalEdit(inSync bool, modifiedDataSize int64) bool {
	return inSync && modifiedDataSize > 0
}

// freshVerdict — вердикт сверки свежести локальной записи и записи hub.
type freshVerdict int

const (
	freshEqual        freshVerdict = iota // размер и mtime (в допуске) совпадают
	freshLocalNewer                       // локальная запись новее — правка при выключенном serve
	freshBackendNewer                     // запись hub новее — правка с другой машины
	freshAmbiguous                        // размер разошёлся при |Δmtime| ≤ допуск — правили обе стороны
)

// String — причина для строк `walk classify:`/`walk fresh:` (Debug/Warn).
func (v freshVerdict) String() string {
	switch v {
	case freshEqual:
		return "equal"
	case freshLocalNewer:
		return "local-newer"
	case freshBackendNewer:
		return "backend-newer"
	default:
		return "ambiguous"
	}
}

// compareVersion — чистая сверка версии (design.md A2): размер строго,
// mtime с допуском freshMtimeSlack (границы допуска включительно); при
// разошедшемся размере и времени в пределах допуска — ambiguous.
func compareVersion(size int64, mtime time.Time, e BackendEntry) freshVerdict {
	backend := time.Unix(e.MtimeSec, int64(e.MtimeNsec))
	if size == e.Size {
		switch {
		case !mtime.Before(backend.Add(-freshMtimeSlack)) && !mtime.After(backend.Add(freshMtimeSlack)):
			return freshEqual
		case mtime.After(backend):
			return freshLocalNewer
		default:
			return freshBackendNewer
		}
	}
	switch {
	case mtime.After(backend.Add(freshMtimeSlack)):
		return freshLocalNewer
	case mtime.Before(backend.Add(-freshMtimeSlack)):
		return freshBackendNewer
	default:
		return freshAmbiguous
	}
}

// freshCounters — счётчики строки `walk fresh:` (design.md A2, Info при
// ненулевой сумме). Сверка в индекс не пишет. pinned — обновлённые
// pinned-записи (fix-cfapi-events-v02-semantics 6.1, решение № 2; прежде —
// skip).
type freshCounters struct {
	revalidated   int // ревалидаций backend-новее: markSelfEvent + Update(VerifyInSync|Dehydrate)
	queuedUpload  int // локальнее — в очередь выгрузки (reconcile-механизм)
	readonly      int // локальнее при --read-only — только Warn, без очереди
	pinned        int // обновлённые pinned-записи: unpin → Update → re-pin → гидрация
	ambiguous     int // размер разошёлся при |Δmtime| ≤ допуск — skip + Warn
	outOfSync     int // skip: конфликтная копия не создана / применителя нет
	uploadPending int // skip: backend новее при незавершённой выгрузке пути (change fix-cfapi-replay-idempotency, задача 6.2)
}

func (c *freshCounters) add(d freshCounters) {
	c.revalidated += d.revalidated
	c.queuedUpload += d.queuedUpload
	c.readonly += d.readonly
	c.pinned += d.pinned
	c.ambiguous += d.ambiguous
	c.outOfSync += d.outOfSync
	c.uploadPending += d.uploadPending
}

func (c freshCounters) total() int {
	return c.revalidated + c.queuedUpload + c.readonly + c.pinned + c.ambiguous + c.outOfSync + c.uploadPending
}

// freshCheck — исход сверки одной записи: вердикт, флаги и дельта счётчиков.
type freshCheck struct {
	verdict freshVerdict
	isDir   bool
	statErr error
	counts  freshCounters
}

// checkFreshness — сверка свежести записи-файла (fix-cfapi-followups A2):
// оценка вынесена в assessFreshness (localstate.go, design.md D3, задача
// 4.1 — поведение и запросы прежние), здесь — выбор действия. Каталоги и
// stat-ошибки — без вердикта (ноль действий); equal — ноль
// STANDARD-запросов (идемпотентность тёплого рестарта). При разошедшейся
// версии — состояние STANDARD-записи (identity, pin, in-sync из
// assessFreshness) и ДЕЙСТВИЯ вердикта (2.3): localNewer — очередь
// выгрузки (read-only → Warn; out-of-sync → ветка за reconcileDir);
// backendNewer — markSelfEvent + Update(VerifyInSync|Dehydrate)
// (pinned/out-of-sync → skip + Warn); при признаке нетрекнутой локальной
// правки — задача выгрузки без ревалидации (H1, change
// cfapi-offline-edit-startup-reconcile); ambiguous — skip + Warn. Ошибка
// STANDARD-запроса — консервативный skip без действий и без счётчика
// (повтор на следующем walk: ревалидация на недоказанном состоянии могла
// бы задеть pinned).
func (p *Provider) checkFreshness(e BackendEntry, rel, localPath string) freshCheck {
	var fc freshCheck
	assess, err := p.assessFreshness(e, rel, localPath)
	if err != nil {
		fc.statErr = err
		return fc
	}
	fc.isDir = assess.isDir
	fc.verdict = assess.verdict
	if fc.verdict == freshEqual {
		return fc
	}
	// Состояние STANDARD-записи. Недоказанное состояние (ошибка запроса или
	// не плейсхолдер — прежде inline-проверка «serr/isPh/info») —
	// консервативный skip без действий и без счётчика (см. шапку функции).
	if assess.identity == identityUnknown || assess.identity == identityPlain {
		logger.Debugf("walk fresh: %s: state unavailable (%v); skipped", rel, assess.stateErr)
		return fc
	}
	switch fc.verdict {
	case freshLocalNewer:
		// Локаль новее: out-of-sync по фильтру — ветка остаётся за очередью
		// выгрузки сверки (reconcileDir ставит её в очередь — дедупликация),
		// без Warn (design.md A2); read-only — только Warn; иначе — очередь
		// выгрузки тем же механизмом, что reconcileDir.
		if !assess.inSync {
			fc.counts.outOfSync++
			logger.Debugf("walk fresh: %s: local newer, out-of-sync; left to reconcile queue", rel)
			return fc
		}
		if p.readOnly {
			fc.counts.readonly++
			logger.Warnf("walk fresh: %s: local newer; read-only mode, upload not queued", rel)
			return fc
		}
		// Предохранитель устаревшего листинга — D-relax (change
		// insync-size-mismatch-gate, §4, решение владельца; прежде — skip
		// без постановки, design.md D15, задача 7.1): ветка больше не
		// skip-ает — состояние направляется на воркер-верификацию (падение в
		// queueUpload ниже), счётчики сохранены как диагностика.
		// Безопасность обеспечивает гейт in-sync-skip в runIngest: свежий
		// List на устаревшем листинге даёт равные размеры — skip без сброса
		// и без выгрузки (сценарий D15 «откат сервера его же контентом»
		// нейтрализуется свежей сверкой). При events == nil ветка неактивна.
		if p.events != nil && assess.identity == identityOwn && (p.journal == nil || !p.journal.HasOpsFor(rel)) {
			p.events.incCounter(cntStaleListing)
			eventsStaleListing.Inc() // cfapi_events_stale_listing_skipped_total (задача 9.1)
			logger.Debugf("walk fresh: %s: local newer on in-sync placeholder without journal ops; stale listing, directed to worker verification", rel)
		}
		logger.Debugf("walk fresh: %s: local newer; upload queued", rel)
		fc.counts.queuedUpload++
		p.queueUpload(ingestTask{fsPath: rel, local: localPath, key: strings.ToLower(rel), origin: originScan})
	case freshBackendNewer:
		// Backend новее (fix-cfapi-events-v02-semantics 6.1, design.md D6).
		// Правленная запись (вне in-sync) — конфликтная копия правленной
		// записи (makeConflictCopy), затем ревалидация: запись снята с пути,
		// плейсхолдер версии hub строится заново createEntry-примитивом —
		// identity inode НЕ изменен (backend-newer той же записи), запись
		// индекса остаётся валидной (сверка в индекс не пишет); отказ копии —
		// прежний skip + Warn. Pinned — ревалидация с сохранением pin и
		// гидрацией (решение владельца № 2; резерв спайка 5.2 —
		// revalidatePlaceholder: unpin → Update → re-pin → явная гидратация
		// CfHydratePlaceholder, change add-explicit-self-hydration).
		if !assess.inSync {
			if p.events == nil {
				// применителя нет (подписка выключена) — копию создать нечем:
				// прежний skip + Warn (повтор на следующем walk/рестарте)
				fc.counts.outOfSync++
				logger.Warnf("walk fresh: %s: backend newer, out-of-sync (both sides edited); skipped", rel)
				return fc
			}
			parentRel, _ := splitEventPath(rel)
			if _, ok := p.events.makeConflictCopy(parentRel, rel, localPath, assess.mtime); !ok {
				fc.counts.outOfSync++
				logger.Warnf("walk fresh: %s: conflict copy failed; skipped", rel)
				return fc
			}
			if kind, cerr := createEntry(p, parentRel, e); kind != resultCreated {
				// копия правок сохранена; записи плейсхолдера на пути нет,
				// индекс освобождается — рекреация следующим walk
				// (имя свободно, inode вне индекса → to-create)
				if derr := p.idx.Delete(e.Inode); derr != nil {
					logger.Warnf("walk fresh: %s: index delete failed: %v", rel, derr)
				}
				logger.Warnf("walk fresh: %s: placeholder recreate failed: %v", rel, cerr)
				return fc
			}
			fc.counts.revalidated++
			return fc
		}
		// Подозрение нетрекнутой локальной правки (change
		// cfapi-offline-edit-startup-reconcile, H1): backendNewer при
		// признаке (in-sync залип, фильтр несёт грязные байты) — ревалидация
		// и pinned-цепочка затёрли бы локальную правку (потеря R9 12.12).
		// Детектор — ходок (R2): задача выгрузки, арбитраж исхода — гейт
		// воркера ([suspect_arbitrated]). Ветка стоит ДО pinned-ветки и
		// ПОСЛЕ out-of-sync (сюда доходит только in-sync backendNewer);
		// ambiguous (отдельный case ниже) детекцию не получает — прежний
		// skip + Warn (S6). Read-only — как ветка localNewer: Warn без
		// очереди (спека «Режим без записи»).
		if isUntrackedLocalEdit(assess.inSync, assess.modifiedDataSize) {
			if p.readOnly {
				fc.counts.readonly++
				logger.Warnf("walk fresh: %s: untracked local edit; read-only mode, upload not queued", rel)
				return fc
			}
			if p.events != nil {
				p.events.incCounter(cntSuspectDetected)
			}
			fc.counts.queuedUpload++
			logger.Debugf("walk fresh: %s: untracked local edit; upload queued", rel)
			p.queueUpload(ingestTask{fsPath: rel, local: localPath, key: strings.ToLower(rel), origin: originScan})
			return fc
		}
		// Незавершённая выгрузка пути (change fix-cfapi-replay-idempotency,
		// задача 6.1/D7, инвариант I-5): ревалидация с дегидратацией (в т.ч.
		// pinned-цепочка с гидрацией) затёрла бы локальные данные, которых
		// ещё нет в backend. Доказательство — журнал (OpUpload ожидает) или
		// живая выгрузка; пропуск без мутаций до её завершения.
		if p.uploadPendingOrActive(rel) {
			fc.counts.uploadPending++
			logger.Warnf("walk fresh: %s: backend newer; upload pending or in flight; revalidation skipped [walk_upload_pending]", rel)
			return fc
		}
		if assess.pinned {
			if err := p.revalidatePlaceholder(e, rel, localPath, true); err != nil {
				logger.Warnf("walk fresh: %s: pinned revalidation failed: %v", rel, err)
				return fc
			}
			fc.counts.pinned++ // обновлённые pinned-записи (решение № 2)
			return fc
		}
		// Ревалидация: супрессия собственного watcher-события ОБЯЗАТЕЛЬНА до
		// Update (при сбое Update на середине или снятии in-sync фильтром
		// событие родило бы выгрузку устаревшего контента поверх новой
		// версии backend; цена — слепое окно 10с, самоизлечивается следующим
		// walk). Update обновляет size/mtime до записи hub и дегидратирует
		// (DEHYDRATE обязателен: гидратированный stale-контент без него
		// остался бы старым; следующее чтение FETCH'нет новую версию).
		if err := p.revalidatePlaceholder(e, rel, localPath, false); err != nil {
			logger.Warnf("walk fresh: %s: revalidation failed: %v", rel, err)
			return fc
		}
		fc.counts.revalidated++
	case freshAmbiguous:
		fc.counts.ambiguous++
		logger.Warnf("walk fresh: %s: both sides diverged within %s slack; skipped", rel, freshMtimeSlack)
	}
	return fc
}
