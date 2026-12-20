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

// Применитель серверных событий (add-cfapi-events-consumer, design.md D4,
// задача 5.1): один последовательный применитель — события из буфера по
// одному, в порядке получения; дедупликация до применения; неизвестный тип
// игнорируется. Мутации — строго по таблице design.md D4 (первая
// сработавшая проверка завершает), переиспользуют walk-примитивы:
// createEntry, store.Update(VerifyInSync|Dehydrate), markSelfEvent перед
// каждой мутацией, порядок «файл → индекс» при удалении, инвалидация
// fs.InvalidateEntry/InvalidateAttr после мутаций. В журнал выгрузки
// применитель не пишет ни в одном режиме (design.md D18); xattrs
// игнорируются. Строки журнала — без путей: корреляция по типу и inode
// (исключение — маркеры переживания правки surviving_edit_* в logger'е:
// путь по требованию учёта, change cfapi-surviving-edit).
package cfprovider

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/juicedata/juicefs/pkg/cfapi"
	"github.com/juicedata/juicefs/pkg/fs"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/meta/pb"
	"github.com/juicedata/juicefs/pkg/utils"
)

// eventsRootInode — inode корня меты (meta.RootInode): родитель записей
// верхнего уровня для InvalidateEntry.
const eventsRootInode = 1

// Ошибки достройки родительской цепочки DIR_CREATED/DIR_MOVED (без путей:
// компонент и причина — в журнале не нужны, корреляция по inode).
var (
	errEventsForeignParent = errors.New("events: parent occupied by a foreign record")
	errEventsParentCreate  = errors.New("events: parent create rejected (occupied)")
	errEventsParentMissing = errors.New("events: parent missing in meta")
)

// evCounter — счётчики применителя и читателя: строка `[events] stats`
// (design.md D7) плюс счётчики проверок спеки (истечение отложенных,
// невалидные пути, root_moved и т.д.).
type evCounter int

const (
	cntApplied evCounter = iota
	cntNoop
	cntConflict
	cntPinned
	cntJournal      // отложено по журналу (stats journal=…)
	cntBusy         // отложено по занятости
	cntDeferExpired // отложенные с истёкшим сроком
	cntDeferDropped // снятые с отложения из-за переполнения очереди
	cntDedup
	cntUnknown
	cntInvalid   // невалидные пути событий
	cntRootMoved // DIR_DELETED пути "/" (design.md D6)
	cntOutOfSync // skip: запись вне in-sync (инкремент — FILE_WRITTEN: отказ конфликтной копии)
	// Пережившая правка (change cfapi-surviving-edit): серверное удаление/
	// переименование dirty-записи — правка побеждает, выгрузка поставлена
	// (наблюдаемость цикла восстановления записи).
	cntSurvivedDelete
	cntSurvivedRename
	cntReconnects
	// Счётчики согласования обхода с применителем (design.md D15, задача
	// 7.1): пропуск мутации walk по журналу касаний, предохранитель
	// устаревшего листинга, переполнение журнала касаний (метрики — 9.1,
	// cfapi_events_walk_skipped_touched_total / cfapi_events_stale_listing_skipped_total).
	cntWalkSkippedTouched
	cntStaleListing
	cntWalkTouchOverflow
	// Подозрение нетрекнутой локальной правки (change
	// cfapi-offline-edit-startup-reconcile, задача 3.2): detected —
	// детекции детекторов (H1/H2/H3/H4); conflict — исходы арбитража
	// гейта «конфликтная копия»; upload — исходы «сброс + выгрузка»
	// (equal+признак; diverged считается прежней статистикой гейта).
	cntSuspectDetected
	cntSuspectConflict
	cntSuspectUpload
	evCountLast
)

// incCounter/counter — инкремент и чтение счётчика (пишут применитель и
// Run, читает строка stats и тесты).
func (e *Events) incCounter(k evCounter) {
	e.cntMu.Lock()
	e.cnt[k]++
	e.cntMu.Unlock()
}

func (e *Events) counter(k evCounter) int64 {
	e.cntMu.Lock()
	defer e.cntMu.Unlock()
	return e.cnt[k]
}

// applyVerdict — исход применения события (учёт отложенных: запись покидает
// очередь при любом исходе, кроме повторного отложения).
type applyVerdict int

const (
	verdictApplied  applyVerdict = iota // мутация исполнена
	verdictNoop                         // без действий (состояние уже верное)
	verdictSkipped                      // skip + Warn (конфликт/pinned/журнал/ошибка)
	verdictDeferred                     // отложено (busy/journal — events_defer.go)
	verdictIgnored                      // игнор без Warn (unknown/невалидный путь)
)

// eventsInvalidator — минимальная поверхность инвалидации кэша pkg/fs
// (design.md D4): вызовы после мутаций применителя. Реальная реализация —
// fsEventsInvalidator на p.fsys (ставится в newEvents); подменная — в
// тестах (fs.FileSystem в юнит-тестах не строится).
type eventsInvalidator interface {
	InvalidateEntry(parentIno uint64, name string)
	InvalidateAttr(ino uint64)
}

// fsEventsInvalidator — eventsInvalidator на fs.FileSystem (типы Ino
// pkg/meta).
type fsEventsInvalidator struct{ fsys *fs.FileSystem }

func (f fsEventsInvalidator) InvalidateEntry(parentIno uint64, name string) {
	f.fsys.InvalidateEntry(meta.Ino(parentIno), name)
}

func (f fsEventsInvalidator) InvalidateAttr(ino uint64) {
	f.fsys.InvalidateAttr(meta.Ino(ino))
}

// startApplier — запустить применителя (design.md D2: ОДИН последовательный
// применитель): feeder переносит события из буфера (Cond-очередь не встаёт
// в select) в канал, применитель разбирает их по одному в порядке
// получения; тикер — опрос отложенных (design.md D12). Завершение — отмена
// ctx: недоставленное событие повторится после рестарта (его позиция не
// успела стать применённой).
func (e *Events) startApplier(ctx context.Context) {
	items := make(chan eventsBufferItem, 64)
	go func() {
		for {
			it, ok := e.buf.pop()
			if !ok {
				close(items)
				return
			}
			select {
			case items <- it:
			case <-ctx.Done():
				close(items)
				return
			}
		}
	}()
	go func() {
		defer close(e.applyStop)
		ticker := time.NewTicker(e.deferTick())
		defer ticker.Stop()
		for {
			select {
			case it, ok := <-items:
				if !ok {
					return
				}
				e.applyItem(ctx, it)
			case <-ticker.C:
				e.syncEventGauges() // gauges буфера/отложенных (задача 9.1)
				e.retryDeferred(ctx)
			case <-ctx.Done():
				return
			}
		}
	}()
}

// applyItem — применить одно событие буфера (design.md D4/D10): дедуп до
// применения (drop + счётчик), неизвестный тип — игнор + счётчик; позиция
// курсора двигается при любом исходе (MarkApplied троттлит запись).
func (e *Events) applyItem(ctx context.Context, it eventsBufferItem) {
	ev := it.ev
	if ev == nil {
		e.markCursorApplied(it.cursor)
		return
	}
	if e.dedup.Seen(ev.GetUuid()) {
		e.incCounter(cntDedup)
		e.markCursorApplied(it.cursor)
		return
	}
	e.applyWatchEvent(ctx, ev)
	e.markCursorApplied(it.cursor)
}

// applyWatchEvent — точка применения события с журналом касаний (design.md
// D15, задача 7.1; fix-cfapi-events-echo-identity D3): путь события (и
// старый путь переносов) пишется в журнал касаний ДО начала мутации —
// сверка, увидевшая промежуточное состояние мутации («файл снят, индекс
// ещё нет»), пропустит путь; после исполненной мутации касание повторяется.
// Вне обхода add — no-op (журнал пуст). Здесь же окно супрессии
// самособытий переводставляется от ЗАВЕРШЕНИЯ мутации (rearmSelfEvents).
// Сама таблица мутаций — dispatchWatchEvent (без изменений).
// selfMutationFacts — фактический исход мутации применителя для завершения
// записи реестра собственных мутаций (change fix-cfapi-self-event-identity
// 4.1): обработчики собирают их ПОСЛЕ syscall'ов, rearmSelfEvents завершает
// записи при verdictApplied (в той же точке, где перевставляется окно
// супрессии). removed — мутация удалила объект по пути; placedID/placed —
// размещённый объект и его идентичность (identity события/записи).
type selfMutationFacts struct {
	removed  bool
	placedID uint64
	placed   bool
}

// setMutFacts — записать факты исхода по пути (lower ключ; вызывается
// обработчиком после syscall'ов успешной ветки).
func (e *Events) setMutFacts(rel string, facts selfMutationFacts) {
	e.mutFacts[strings.ToLower(rel)] = facts
}

// clearMutFacts — сбросить факты предыдущего события (verdictSkipped/
// deferred не завершают записи — факты не должны протекать в следующее).
func (e *Events) clearMutFacts() {
	for k := range e.mutFacts {
		delete(e.mutFacts, k)
	}
}

func (e *Events) applyWatchEvent(ctx context.Context, ev *pb.WatchEvent) applyVerdict {
	start := e.nowFn()
	e.clearMutFacts() // факты отказной ветки прошлого события не протекают
	e.touchRecord(ev) // касание ДО мутации (fix-cfapi-events-echo-identity D3)
	verdict := e.dispatchWatchEvent(ctx, ev)
	// Метрики применителя (design.md D19, задача 9.1): длительность и исход
	// с метками типа и вердикта — без путей; вид над учётом вердиктов.
	eventsApplySeconds.Observe(e.nowFn().Sub(start).Seconds())
	eventsAppliedTotal.WithLabelValues(eventTypeToken(ev.GetType()), verdictToken(verdict)).Inc()
	if verdict == verdictApplied {
		e.rearmSelfEvents(ev) // окно супрессии — от ЗАВЕРШЕНИЯ мутации
		e.touchRecord(ev)
	}
	return verdict
}

// rearmSelfEvents — перевставить окно супрессии самособытий на все
// затронутые мутацией пути (fix-cfapi-events-echo-identity D3): окно
// отсчитывается от завершения мутации применителя, а не только от её
// начала — эхо watcher'а приходит ПОСЛЕ мутации и должно попасть в окно
// при любой длительности мутации. Здесь же (change
// fix-cfapi-self-event-identity 4.1) завершаются записи реестра собственных
// мутаций фактическим исходом, собранным обработчиками (selfMutationFacts):
// та же точка, где перевставляется окно (спека «Инварианты применителя»);
// фактов нет (сигнальные ветки verdictApplied без мутаций — suspect,
// постановка выгрузки) — записи нет, завершать нечего.
func (e *Events) rearmSelfEvents(ev *pb.WatchEvent) {
	if rel, ok := eventPathOf(ev.GetPath()); ok {
		e.p.markSelfEvent(strings.ToLower(rel))
		e.settleMutFact(rel)
	}
	if old := ev.GetOldPath(); old != "" {
		if oldRel, ok := eventPathOf(old); ok {
			e.p.markSelfEvent(strings.ToLower(oldRel))
			e.settleMutFact(oldRel)
		}
	}
}

// settleMutFact — завершить запись реестра по пути собранными фактами
// (change fix-cfapi-self-event-identity 4.1); фактов нет — записей нет.
func (e *Events) settleMutFact(rel string) {
	key := strings.ToLower(rel)
	facts, ok := e.mutFacts[key]
	if !ok {
		return
	}
	delete(e.mutFacts, key)
	e.p.settleSelfMutation(rel, facts.removed, facts.placedID, facts.placed)
}

// touchRecord — записать мутированные пути события в журнал касаний.
func (e *Events) touchRecord(ev *pb.WatchEvent) {
	if rel, ok := eventPathOf(ev.GetPath()); ok {
		e.touch.add(rel)
	}
	if old := ev.GetOldPath(); old != "" {
		if oldRel, ok := eventPathOf(old); ok {
			e.touch.add(oldRel)
		}
	}
}

// dispatchWatchEvent — диспетчер таблицы design.md D4: семь типов и UNKNOWN.
func (e *Events) dispatchWatchEvent(ctx context.Context, ev *pb.WatchEvent) applyVerdict {
	switch ev.GetType() {
	case pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN:
		return e.applyFileWritten(ctx, ev)
	case pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED:
		return e.applyFileCreated(ctx, ev)
	case pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED:
		return e.applyFileDeleted(ctx, ev)
	case pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED:
		return e.applyFileRenamed(ctx, ev)
	case pb.WatchEventType_WATCH_EVENT_TYPE_DIR_CREATED:
		return e.applyDirCreated(ctx, ev)
	case pb.WatchEventType_WATCH_EVENT_TYPE_DIR_DELETED:
		return e.applyDirDeleted(ctx, ev)
	case pb.WatchEventType_WATCH_EVENT_TYPE_DIR_MOVED:
		return e.applyDirMoved(ctx, ev)
	default:
		// UNKNOWN(0) и типы вне 1..7: игнор + счётчик, стрим жив (design.md D4).
		e.incCounter(cntUnknown)
		return verdictIgnored
	}
}

// markCursorApplied — сообщить применённую позицию (ошибка записи курсора
// не останавливает применителя: повтор батча гарантируется сохранённой
// позицией, дегидратация записи — Warn).
func (e *Events) markCursorApplied(cursor []byte) {
	if err := e.cursor.MarkApplied(cursor); err != nil {
		logger.Warnf("events cursor: %v", err)
	}
}

// eventTypeToken — токен типа события для строк журнала (корреляция по
// типу и inode — строки канала без путей, design.md D7).
func eventTypeToken(t pb.WatchEventType) string {
	switch t {
	case pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED:
		return "FILE_CREATED"
	case pb.WatchEventType_WATCH_EVENT_TYPE_DIR_CREATED:
		return "DIR_CREATED"
	case pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED:
		return "FILE_DELETED"
	case pb.WatchEventType_WATCH_EVENT_TYPE_DIR_DELETED:
		return "DIR_DELETED"
	case pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED:
		return "FILE_RENAMED"
	case pb.WatchEventType_WATCH_EVENT_TYPE_DIR_MOVED:
		return "DIR_MOVED"
	case pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN:
		return "FILE_WRITTEN"
	default:
		return "UNKNOWN"
	}
}

// isDeleteEventType — событие удаления (повтор отложенного: применение
// только при отсутствии записи в мете — design.md D12).
func isDeleteEventType(t pb.WatchEventType) bool {
	return t == pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED ||
		t == pb.WatchEventType_WATCH_EVENT_TYPE_DIR_DELETED
}

// eventPathOf — валидация и нормализация пути события (спека «Инварианты
// применителя»): только fs-стиль относительно корня ("/a/b"), без "..",
// обратных слэшей, Windows-томов (":") и пустого пути. "/" — корень
// (легитимен только для DIR_DELETED — root_moved, design.md D6). Компоненты
// "." и пустые схлопываются; ".." — отказ ДО схлопывания (иначе "/../x"
// очистился бы до "/x" и вышел бы за root незамеченным).
func eventPathOf(p string) (string, bool) {
	if p == "" || strings.ContainsAny(p, "\\:") || !strings.HasPrefix(p, "/") {
		return "", false
	}
	parts := strings.Split(p[1:], "/")
	clean := make([]string, 0, len(parts))
	for _, part := range parts {
		switch part {
		case "", ".":
			continue
		case "..":
			return "", false // выход за root — игнор + счётчик
		default:
			clean = append(clean, part)
		}
	}
	if len(clean) == 0 {
		return "/", true
	}
	return "/" + strings.Join(clean, "/"), true
}

// splitEventPath — родитель и имя записи по fs-пути ("/a/b" → "/", "b";
// "/" → "", "").
func splitEventPath(rel string) (string, string) {
	if rel == "/" {
		return "", ""
	}
	i := strings.LastIndexByte(rel, '/')
	if i <= 0 {
		return "/", rel[1:]
	}
	return rel[:i], rel[i+1:]
}

// entryFromEvent — BackendEntry из полей события (design.md D3): size,
// mtime_ns → Sec+Nsec, mode — контроль «файл/каталог» (бит S_IFDIR, когда
// producer его несёт, обязан совпадать с типом события: DIR_* — каталог),
// inode — identity. ok=false — путь невалиден или записи не согласованы.
// Read-only атрибут — тем же путём, что walk: makeFsMetadata ставит
// Directory/Normal, права mode на запись плейсхолдера walk не переносит.
func entryFromEvent(ev *pb.WatchEvent) (BackendEntry, bool) {
	if ev == nil {
		return BackendEntry{}, false
	}
	rel, ok := eventPathOf(ev.GetPath())
	if !ok || rel == "/" {
		return BackendEntry{}, false
	}
	var isDir bool
	switch ev.GetType() {
	case pb.WatchEventType_WATCH_EVENT_TYPE_DIR_CREATED, pb.WatchEventType_WATCH_EVENT_TYPE_DIR_MOVED:
		isDir = true
	default:
		isDir = false
	}
	if mt := ev.GetMode() & syscall.S_IFMT; mt != 0 && (mt == syscall.S_IFDIR) != isDir {
		return BackendEntry{}, false // тип события противоречит режиму
	}
	_, name := splitEventPath(rel)
	ns := ev.GetMtimeNs()
	return BackendEntry{
		Name:      name,
		Inode:     ev.GetInode(),
		Size:      int64(ev.GetSize()),
		MtimeSec:  ns / int64(time.Second),
		MtimeNsec: uint32(ns % int64(time.Second)),
		IsDir:     isDir,
	}, ev.GetInode() != 0 // identity без inode невозможна
}

// parentInoOf — inode родителя для InvalidateEntry: индекс, затем backend
// Stat (Lookup-цепочка — design.md D6: синтетические удаления инвалидации
// по path определяют родителя ДО мутации). 0 — не резолвится (инвалидация
// входа пропускается).
func (e *Events) parentInoOf(ctx context.Context, parentRel string) uint64 {
	if parentRel == "" {
		return 0
	}
	if parentRel == "/" {
		return eventsRootInode
	}
	if ino, ok := e.p.idx.LookupPath(parentRel); ok {
		return ino
	}
	if e.p.ibackend == nil {
		return 0
	}
	mctx := meta.WrapWithCancel(ctx, uint32(os.Getpid()), uint32(utils.GetCurrentUID()), []uint32{uint32(utils.GetCurrentGID())})
	defer mctx.Cancel()
	if ino, _, errno := e.p.ibackend.Stat(mctx, parentRel); errno == 0 {
		return ino
	}
	return 0
}

// invalidateEntry/invalidateAttr — инвалидация кэша pkg/fs после мутаций
// (design.md D4); inv == nil (юнит-тесты) — no-op.
func (e *Events) invalidateEntry(parentIno uint64, name string) {
	if e.inv == nil || parentIno == 0 || name == "" {
		return
	}
	e.inv.InvalidateEntry(parentIno, name)
}

func (e *Events) invalidateAttr(ino uint64) {
	if e.inv == nil || ino == 0 {
		return
	}
	e.inv.InvalidateAttr(ino)
}

// journalHolds/journalHoldsUnder — nil-безопасные гейты журнала выгрузки
// (HasOpsFor/HasOpsUnder; design.md D4/D11).
func (e *Events) journalHolds(rel string) bool {
	return e.p.journal != nil && e.p.journal.HasOpsFor(rel)
}

func (e *Events) journalHoldsUnder(rel string) bool {
	return e.p.journal != nil && e.p.journal.HasOpsUnder(rel)
}

// deferEvent — снять событие в отложенные (design.md D12; нарастающая пауза
// fix-cfapi-events-v02-semantics 7.1 — решение владельца № 4): ключ
// lower(path), первое отложение — пауза DeferTick (1с), повтор той же записи
// — удвоенная до DeferRetryMax (32с), новое событие с тем же ключом —
// пауза сброшена; срок 60с для busy и для journal. Курсор при этом НЕ
// удерживается (позиция сообщена в обычном порядке).
func (e *Events) deferEvent(ev *pb.WatchEvent, reason string) applyVerdict {
	rel, ok := eventPathOf(ev.GetPath())
	if !ok {
		e.incCounter(cntInvalid)
		return verdictIgnored
	}
	ttl := e.cfg.BusyDeferTTL
	if reason == deferReasonJournal {
		ttl = e.cfg.JournalDeferTTL
	}
	if ttl <= 0 {
		ttl = DefaultEventsConfig().JournalDeferTTL
	}
	if !e.defq.put(deferredEvent{
		typ:    eventTypeToken(ev.GetType()),
		path:   rel,
		low:    strings.ToLower(rel),
		ino:    ev.GetInode(),
		reason: reason,
		ev:     ev,
	}, e.nowFn(), ttl, e.deferTick(), e.deferRetryMax()) {
		e.incCounter(cntDeferDropped)
		logger.Warnf("events apply %s: deferred queue overflow; skipped (inode %d)", eventTypeToken(ev.GetType()), ev.GetInode())
		return verdictSkipped
	}
	if reason == deferReasonBusy {
		e.incCounter(cntBusy)
	} else {
		e.incCounter(cntJournal)
	}
	return verdictDeferred
}

// deferTick — базовый тик применителя и первая пауза повтора отложенных
// (P-значение); неположительное лечится дефолтом (конвенция Run).
func (e *Events) deferTick() time.Duration {
	if e.cfg.DeferTick <= 0 {
		return DefaultEventsConfig().DeferTick
	}
	return e.cfg.DeferTick
}

// deferRetryMax — потолок паузы повтора отложенных (P-значение);
// неположительное лечится дефолтом.
func (e *Events) deferRetryMax() time.Duration {
	if e.cfg.DeferRetryMax <= 0 {
		return DefaultEventsConfig().DeferRetryMax
	}
	return e.cfg.DeferRetryMax
}

// lookupBackendEntry — Lookup записи меты по родителю/имени (design.md D12
// «перечитывается из меты»): один листинг каталога backend. err != nil —
// ответа нет (листинг не удался): вызывающий оставляет событие отложенным;
// found=false — запись в мете отсутствует (листинг успешен).
func (e *Events) lookupBackendEntry(ctx context.Context, rel string) (BackendEntry, bool, error) {
	if e.p.backend == nil || rel == "" || rel == "/" {
		return BackendEntry{}, false, nil
	}
	parentRel, name := splitEventPath(rel)
	entries, err := e.p.backend.List(ctx, parentRel)
	if err != nil {
		return BackendEntry{}, false, err
	}
	for _, en := range entries {
		if en.Name == name {
			return en, true, nil
		}
	}
	return BackendEntry{}, false, nil
}

// metaEventOf — пересобрать событие с атрибутами записи меты: повтор
// отложенного применяет состояние Lookup, а не поля исходного кадра
// (design.md D12). Тип, путь, uuid исходные (дедуп-окно неповреждённо).
func metaEventOf(ev *pb.WatchEvent, en BackendEntry) *pb.WatchEvent {
	return &pb.WatchEvent{
		Type:    ev.GetType(),
		Inode:   en.Inode,
		Parent:  ev.GetParent(),
		Name:    en.Name,
		Path:    ev.GetPath(),
		OldPath: ev.GetOldPath(),
		Size:    uint64(en.Size),
		MtimeNs: en.MtimeSec*int64(time.Second) + int64(en.MtimeNsec),
		Mode:    ev.GetMode(),
		Uuid:    ev.GetUuid(),
	}
}

// retryDeferred — один проход опроса отложенных (вызывается применителем
// раз в cfg.DeferTick): истёкшие снимаются с Warn и счётчиком; не дозревшие
// до retryAt ждут следующего тика; освободившиеся — перечитываются из меты
// и применяются (design.md D12).
func (e *Events) retryDeferred(ctx context.Context) {
	now := e.nowFn()
	for _, d := range e.defq.snapshot() {
		if ctx.Err() != nil {
			return
		}
		if now.After(d.until) {
			if _, ok := e.defq.pop(d.low); ok {
				e.incCounter(cntDeferExpired)
				logger.Warnf("events apply %s: deferred %s expired; skipped (inode %d)", d.typ, d.reason, d.ino)
			}
			continue
		}
		if d.retryAt.After(now) {
			continue // пауза повтора ещё не истекла (нарастающая пауза — 7.1)
		}
		if d.reason == deferReasonJournal && e.journalHolds(d.path) {
			continue // операция журнала ещё в работе — ждём дальше
		}
		e.retryDeferredItem(ctx, d)
	}
}

// retryDeferredItem — повтор одного отложенного события: Lookup из меты
// решает, что делать (удаление — только если записи в мете нет; создание/
// запись/перенос — по атрибутам меты). Неудавшийся Lookup и повторное
// отложение оставляют запись в очереди — до истечения срока.
func (e *Events) retryDeferredItem(ctx context.Context, d deferredEvent) {
	ev := d.ev
	rel, ok := eventPathOf(ev.GetPath())
	if !ok {
		e.defq.pop(d.low)
		return
	}
	entry, found, lerr := e.lookupBackendEntry(ctx, rel)
	if lerr != nil {
		return // мета недоступна — ждём следующего опроса
	}
	if isDeleteEventType(ev.GetType()) {
		if found {
			// запись в мете есть: hub запись вернул — удалять локальную нельзя
			// (design.md D12); отложенное неактуально
			e.defq.pop(d.low)
			logger.Debugf("events apply %s: deferred %s released, record exists in meta; dropped (inode %d)", d.typ, d.reason, d.ino)
			return
		}
	} else {
		if !found {
			// в мете записи больше нет — применять нечего
			e.defq.pop(d.low)
			logger.Debugf("events apply %s: deferred %s released, record gone from meta; dropped (inode %d)", d.typ, d.reason, d.ino)
			return
		}
		ev = metaEventOf(ev, entry)
	}
	if e.applyWatchEvent(ctx, ev) != verdictDeferred {
		e.defq.pop(d.low) // применено/пропущено/проигнорировано — из очереди
	}
}

// applyFileWritten — FILE_WRITTEN по таблице design.md D1 (v0.2): записи
// нет или inode другой → как FILE_CREATED; plain/foreign/unknown →
// конфликт; журнал → отложить; файл исчез → как FILE_CREATED; версии равны
// (size совпадает, mtime в допуске) → без действий — сравнение ДО ветки
// правок (design.md D1: иначе эхо собственной выгрузки создавало бы
// конфликтную копию самого себя); правленная запись (вне in-sync) →
// конфликтная копия + создание записи версии события (pinned уходит с
// копией — решение владельца № 6); признак нетрекнутой локальной правки —
// задача выгрузки без Update (H4, change
// cfapi-offline-edit-startup-reconcile: ревалидация затёрла бы правку,
// арбитраж — гейт воркера); иначе — обновление: markSelfEvent →
// Update(VerifyInSync|Dehydrate), для pinned — с сохранением pin и
// гидрацией (резерв спайка 5.2 — revalidatePlaceholder), затем
// InvalidateAttr. Расхождение размера при mtime в допуске и mtime события
// старше локального — расхождение (применяется). Счётчик pinned —
// обновлённые pinned-записи.
func (e *Events) applyFileWritten(ctx context.Context, ev *pb.WatchEvent) applyVerdict {
	rel, ok := eventPathOf(ev.GetPath())
	if !ok {
		e.incCounter(cntInvalid)
		return verdictIgnored
	}
	entry, ok := entryFromEvent(ev)
	if !ok {
		e.incCounter(cntInvalid)
		logger.Warnf("events apply FILE_WRITTEN: inconsistent event; ignored (inode %d)", ev.GetInode())
		return verdictIgnored
	}
	local := localJoin(e.p.root, rel)
	// «локальной записи нет или её inode отличен» — по записи индекса
	// (identity-первая свёрка walk): нет записи или другой inode — ветка
	// FILE_CREATED (там решат занятое имя и identity).
	if ino, known := e.p.idx.LookupPath(rel); !known || ino != ev.GetInode() {
		return e.applyFileCreated(ctx, ev)
	}
	// Один STANDARD-запрос (localPlaceholderState — localstate.go): identity,
	// pin и in-sync из одного ответа.
	st := e.p.localPlaceholderState(local, ev.GetInode())
	if st.identity != identityOwn {
		// plain/foreign/unknown — конфликт без мутаций
		e.incCounter(cntConflict)
		logger.Warnf("events apply FILE_WRITTEN: %s record; conflict, skipped (inode %d)", st.identity, ev.GetInode())
		return verdictSkipped
	}
	if e.journalHolds(rel) {
		return e.deferEvent(ev, deferReasonJournal)
	}
	// Один StatOf (как assessFreshness): файл исчез — пересоздание веткой
	// FILE_CREATED; прочая stat-ошибка — состояние недоказано, skip.
	size, mtime, isDir, serr := e.p.store.StatOf(local)
	if serr != nil {
		if os.IsNotExist(serr) {
			return e.applyFileCreated(ctx, ev)
		}
		logger.Warnf("events apply FILE_WRITTEN: local state unavailable; skipped (inode %d)", ev.GetInode())
		return verdictSkipped
	}
	if isDir {
		logger.Warnf("events apply FILE_WRITTEN: local record is a directory; skipped (inode %d)", ev.GetInode())
		return verdictSkipped
	}
	// «не новее → нет действий» = размер и mtime совпадают в допуске
	// (уточнение design.md D4); любое расхождение применяется. Проверка ДО
	// ветки правок (design.md D1): эхо собственной выгрузки — без действий.
	evMtime := time.Unix(0, ev.GetMtimeNs())
	slack := e.cfg.MtimeSlack
	if size == entry.Size && !mtime.Before(evMtime.Add(-slack)) && !mtime.After(evMtime.Add(slack)) {
		e.incCounter(cntNoop)
		return verdictNoop
	}
	// Сброс окон агрегации fetch (change add-fetch-aggregator, design.md D11):
	// событие дошло сюда только при расхождении с версией события — ниже
	// контент записи backend заменяется; окна файла с прежним содержимым
	// устаревают. Ложный сброс (skip-ветка) стоит одного re-open ~70 мс.
	if e.p.fetchAgg != nil {
		e.p.fetchAgg.resetByIno(ev.GetInode())
	}
	// Отметка «требование прервано» (change fix-cfapi-whole-file-resume,
	// design.md D4): содержание записи заменено — продолжение не имеет
	// предмета.
	e.p.clearWholeFileInterrupted(ev.GetInode())
	if !st.inSync {
		// правленная запись: конфликтная копия (pinned уходит с ней —
		// решение № 6), затем создание записи версии события
		parentRel, _ := splitEventPath(rel)
		if _, ok := e.makeConflictCopy(parentRel, rel, local, mtime); !ok {
			e.incCounter(cntOutOfSync)
			logger.Warnf("events apply FILE_WRITTEN: conflict copy failed; skipped (inode %d)", ev.GetInode())
			return verdictSkipped
		}
		// имя свободно; индекс освобождается ДО создания (сбой создания не
		// оставляет мёртвую запись — рекреация следующим событием/walk)
		if err := e.p.idx.Delete(ev.GetInode()); err != nil {
			logger.Warnf("events apply FILE_WRITTEN: index delete failed: %v", err)
		}
		return e.createRecord(ctx, parentRel, rel, local, entry)
	}
	// Подозрение нетрекнутой локальной правки (change
	// cfapi-offline-edit-startup-reconcile, H4): in-sync залип (VerifyInSync
	// прошёл бы), но фильтр несёт грязные байты — ревалидация затёрла бы
	// локальную правку удалённым обновлением (онлайн-класс «проглоченной
	// правки», R9 12.12). Update не выполняется (и markSelfEvent не нужен —
	// мутации нет): задача выгрузки, арбитраж исхода — гейт воркера
	// ([suspect_arbitrated]).
	if isUntrackedLocalEdit(st.inSync, st.modified) {
		e.incCounter(cntSuspectDetected)
		logger.Warnf("events apply FILE_WRITTEN: %s: untracked local edit; upload queued, update skipped (inode %d)", rel, ev.GetInode())
		// Задача от события пользователя — originEvent (гвард регресса не
		// действует, ревью 1 MINOR 4/D5).
		e.p.queueUpload(ingestTask{fsPath: rel, local: local, key: strings.ToLower(rel), origin: originEvent})
		return verdictSkipped
	}
	// Обновление до версии события (pinned — с сохранением pin и гидрацией,
	// резерв спайка 5.2): супрессия ДО Update обязательна (сбой Update или
	// снятие in-sync фильтром иначе родили бы выгрузку устаревшего контента
	// поверх новой версии backend).
	if err := e.p.revalidatePlaceholder(entry, rel, local, st.pinned); err != nil {
		logger.Warnf("events apply FILE_WRITTEN: update failed; skipped (inode %d)", ev.GetInode())
		return verdictSkipped
	}
	if st.pinned {
		e.incCounter(cntPinned) // обновлённые pinned-записи (решение № 2)
	}
	// Видимость в проводнике (design.md D22, best-effort): Update —
	// CfUpdatePlaceholder, метаданные изменились БЕЗ файлового события —
	// строка свойств может не перерисоваться без F5. Создание/удаление/
	// перенос идут файловыми API — для них вызов не дублируется.
	notifyShellUpdate(local)
	e.invalidateAttr(ev.GetInode())
	// Латентность доставки (design.md D19, задача 9.1): приближение по
	// mtime события (времени коммита сервера в кадре нет), отрицательное — 0.
	lat := e.nowFn().Sub(time.Unix(0, ev.GetMtimeNs()))
	if lat < 0 {
		lat = 0
	}
	eventsDeliveryLatency.WithLabelValues("mtime").Observe(lat.Seconds())
	e.incCounter(cntApplied)
	return verdictApplied
}

// revalidatePlaceholder — ревалидация плейсхолдера до версии записи hub
// entry (общий хелпер применителя FILE_WRITTEN и сверке свежести —
// design.md D3/D6): супрессия собственного события ДО Update (сбой на
// середине иначе родил бы выгрузку устаревшего контента поверх новой
// версии backend), затем Update(size/mtime, VerifyInSync|Dehydrate).
//
// Pinned (решение владельца № 2 — копия актуальна и доступна офлайн):
// ОБЯЗАТЕЛЬНЫЙ резерв по спайку 5.2 (tasks.md §5) — Update с DEHYDRATE на
// pinned платформа ОТКЛОНЯЕТ (0x80070188 «cannot be performed on pinned
// cloud files»), поэтому: unpin → Update → re-pin → гидрация. Гидрация —
// ЯВНАЯ, платформой (change add-explicit-self-hydration, спека «Явная
// гидратация pinned-плейсхолдеров движком»): store.Hydrate выпускает
// CfHydratePlaceholder на [0, размер плейсхолдера) поддиапазонами с сессией
// явной гидратации (hydration.go; widening её джобам неприменим — change
// fix-cfapi-hydration-restart-rejected); историческая гидрация чтением
// (os.ReadFile — FETCH_DATA по 4096 байт, ~12 КиБ/с; отклонение по спайку
// 5.2(3)) заменена.
// Сбой unpin — отказ без мутаций (ошибка возвратом); сбой Update —
// восстановление pin и отказ; сбои re-pin/гидрации — обновление остаётся
// (Warn), требование сформулировано по результату (pinned + данные новой
// версии локально).
func (p *Provider) revalidatePlaceholder(entry BackendEntry, rel, local string, pinned bool) error {
	p.markSelfEvent(strings.ToLower(rel))
	// Реестр собственных мутаций (change fix-cfapi-self-event-identity,
	// tasks 4.2/4.3 — общий хелпер применителя и сверки свежести):
	// in-place ревалидация — размещающая мутация с НЕИЗМЕННОЙ идентичностью
	// (placedID = inode записи hub); завершается фактическим исходом Update.
	p.markSelfMutation(rel, 0, 0)
	// Шаги цепочки — записи REVALIDATE (change add-fetch-diagnostics,
	// design.md D7, задача 4.1): по порядку относительно FETCH_CANCEL/
	// FETCH_JOB видно, кто ведёт ретрай-цикл гидрации — движок или фильтр.
	if pinned {
		if err := p.store.SetPinState(local, cfapi.PinStateUnpinned, cfapi.SetPinFlagNone); err != nil {
			logRevalidateStep(entry.Inode, "unpin", entry.Size, err)
			p.settleSelfMutation(rel, false, 0, false)
			return fmt.Errorf("unpin: %w", err)
		}
		logRevalidateStep(entry.Inode, "unpin", entry.Size, nil)
	}
	uerr := p.store.Update(local, makeFsMetadata(entry), cfapi.UpdateFlagVerifyInSync|cfapi.UpdateFlagDehydrate)
	if uerr != nil {
		logRevalidateStep(entry.Inode, "update", entry.Size, uerr)
		if pinned {
			// обновление не состоялось — вернуть запись в исходное состояние
			if rerr := p.store.SetPinState(local, cfapi.PinStatePinned, cfapi.SetPinFlagNone); rerr != nil {
				logger.Warnf("revalidate: re-pin after failed update: %v", rerr)
			}
		}
		p.settleSelfMutation(rel, false, 0, false)
		return fmt.Errorf("update: %w", uerr)
	}
	logRevalidateStep(entry.Inode, "update", entry.Size, nil)
	// Снятие метки «битый» свидетельством смены данных (change
	// fix-cfapi-fetch-fail-fast, design.md D9): плейсхолдер обновлён до
	// новой серверной версии — данные объекта заменены.
	p.clearBrokenMark(entry.Inode, "revalidate")
	p.settleSelfMutation(rel, false, entry.Inode, true)
	if pinned {
		if rerr := p.store.SetPinState(local, cfapi.PinStatePinned, cfapi.SetPinFlagNone); rerr != nil {
			logRevalidateStep(entry.Inode, "repin", entry.Size, rerr)
			logger.Warnf("revalidate: re-pin failed (update kept): %v", rerr)
		} else {
			logRevalidateStep(entry.Inode, "repin", entry.Size, nil)
		}
		// Явная гидратация (change add-explicit-self-hydration, спека
		// «Явная гидратация pinned-плейсхолдеров движком»): begin/end вокруг
		// store.Hydrate (design.md D7) — CfHydratePlaceholder на
		// [0, placeholderSize) поддиапазонами (hydration.go), чтения через
		// sync root нет. Контекста у пути нет, deadline=none; «прочитано» —
		// размер записи при успехе (данные валидны — fetch'ей нет), 0 при
		// ошибке.
		hydrateStart := time.Now()
		logRevalidateHydrateBegin(entry.Inode, entry.Size, false, 0)
		herr := p.store.Hydrate(local)
		hRead := entry.Size
		if herr != nil {
			hRead = 0
		}
		logRevalidateHydrateEnd(entry.Inode, entry.Size, false, 0, hRead, time.Since(hydrateStart), herr)
		if herr != nil {
			// обновление состоялось; офлайн-данные появятся при следующем
			// обращении (Warn без отмены обновления)
			logger.Warnf("revalidate: pinned re-hydration failed (update kept): %v", herr)
		}
	}
	return nil
}

// applyFileCreated — FILE_CREATED по таблице design.md D1 (v0.2). Операция
// журнала на путь откладывает событие до её исполнения (спека «Операция
// журнала на имя»: после — состояние записи из меты). Имя свободно →
// createEntry (identity = inode, MARK_IN_SYNC|DEHYDRATE — как walk;
// примитив сам ставит супрессию на путь); plain/foreign/unknown → конфликт;
// own с тем же inode → без действий; own с другим inode у чистого старого
// (in-sync, pinned или нет — решение владельца № 1) → identity-first
// замена (удалить старый файл → индекс, создать новый); старый с правками
// → конфликтная копия старой записи (makeConflictCopy), затем та же
// замена; отказ копии — конфликт без мутаций; в остальных состояниях →
// конфликт.
func (e *Events) applyFileCreated(ctx context.Context, ev *pb.WatchEvent) applyVerdict {
	rel, ok := eventPathOf(ev.GetPath())
	if !ok {
		e.incCounter(cntInvalid)
		return verdictIgnored
	}
	entry, ok := entryFromEvent(ev)
	if !ok {
		e.incCounter(cntInvalid)
		logger.Warnf("events apply FILE_CREATED: inconsistent event; ignored (inode %d)", ev.GetInode())
		return verdictIgnored
	}
	if e.journalHolds(rel) {
		return e.deferEvent(ev, deferReasonJournal)
	}
	local := localJoin(e.p.root, rel)
	parentRel, _ := splitEventPath(rel)
	if ino, known := e.p.idx.LookupPath(rel); !known {
		return e.createRecord(ctx, parentRel, rel, local, entry)
	} else if ino == ev.GetInode() {
		// own с тем же inode — без действий (identity — тот же inode);
		// файл под записью исчез (repair после сбоя) — пересоздание веткой
		// создания, записи индекса это не меняет
		if _, _, _, serr := e.p.store.StatOf(local); serr != nil && os.IsNotExist(serr) {
			return e.createRecord(ctx, parentRel, rel, local, entry)
		}
		e.incCounter(cntNoop)
		return verdictNoop
	} else {
		// запись с другим inode: решает её состояние
		st := e.p.localPlaceholderState(local, ino)
		if st.identity != identityOwn {
			e.incCounter(cntConflict)
			logger.Warnf("events apply FILE_CREATED: %s record; conflict, skipped (inode %d)", st.identity, ev.GetInode())
			return verdictSkipped
		}
		if !st.inSync {
			// старый с правками: конфликтная копия, затем та же замена
			// (решение владельца № 5); mtime копии — локальное время
			// модификации правленной записи
			_, mtime, _, serr := e.p.store.StatOf(local)
			if serr != nil {
				logger.Warnf("events apply FILE_CREATED: local state unavailable; conflict, skipped (inode %d)", ev.GetInode())
				e.incCounter(cntConflict)
				return verdictSkipped
			}
			if _, ok := e.makeConflictCopy(parentRel, rel, local, mtime); !ok {
				e.incCounter(cntConflict)
				logger.Warnf("events apply FILE_CREATED: conflict copy failed; conflict without mutations, skipped (inode %d)", ev.GetInode())
				return verdictSkipped
			}
			if err := e.p.idx.Delete(ino); err != nil {
				logger.Warnf("events apply FILE_CREATED: index delete failed: %v", err)
			}
			return e.createRecord(ctx, parentRel, rel, local, entry)
		}
		// identity-first замена чистого старого (pinned не защищает —
		// решение владельца № 1): удалить старый (файл → индекс), создать новый.
		// Реестр собственных мутаций (change fix-cfapi-self-event-identity,
		// tasks 4.1/4.2): removedID — идентичность удаляемого старого, одно
		// эхо REMOVED; завершение — по фактам после createRecord (rearm).
		e.p.markSelfEvent(strings.ToLower(rel))
		e.p.markSelfMutation(rel, ino, 1)
		if err := e.p.remover.Remove(local); err != nil && !os.IsNotExist(err) {
			if isSharingViolation(err) {
				return e.deferEvent(ev, deferReasonBusy)
			}
			logger.Warnf("events apply FILE_CREATED: old record removal failed; skipped (inode %d)", ev.GetInode())
			return verdictSkipped
		}
		if err := e.p.idx.Delete(ino); err != nil {
			logger.Warnf("events apply FILE_CREATED: index delete failed: %v", err)
		}
		v := e.createRecord(ctx, parentRel, rel, local, entry)
		if v == verdictApplied {
			// Старый удалён (нашим Remove — не not-exist), новый размещён
			// createEntry'ем с идентичностью события.
			e.setMutFacts(rel, selfMutationFacts{removed: true, placedID: ev.GetInode(), placed: true})
		}
		return v
	}
}

// createRecord — ветка «создать запись»: createEntry + запись индекса +
// инвалидация входа. createEntry сам ставит окно супрессии до мутации
// (placeholders.go). Занятое имя (EEXIST) переклассифицируется по
// идентичности, как classifyOccupied walk: своя — усвоена (без действий),
// прочая — конфликт.
func (e *Events) createRecord(ctx context.Context, parentRel, rel, local string, entry BackendEntry) applyVerdict {
	kind, _ := createEntry(e.p, parentRel, entry)
	switch kind {
	case resultCreated:
		if err := e.p.idx.Put(entry.Inode, rel); err != nil {
			logger.Warnf("events apply: index put failed: %v", err)
		}
		e.invalidateEntry(e.parentInoOf(ctx, parentRel), entry.Name)
		e.incCounter(cntApplied)
		return verdictApplied
	case resultExists:
		if classifyIdentity(e.p.store, local, entry.Inode) == identityOwn {
			e.incCounter(cntNoop)
			return verdictNoop // наш плейсхолдер с той же identity — усвоен
		}
		e.incCounter(cntConflict)
		logger.Warnf("events apply %s: name occupied by another record; conflict (inode %d)", eventTypeToken(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED), entry.Inode)
		return verdictSkipped
	default:
		logger.Warnf("events apply %s: create failed; skipped (inode %d)", eventTypeToken(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED), entry.Inode)
		return verdictSkipped
	}
}

// applyFileDeleted — FILE_DELETED по таблице design.md D4 (в редакции B0
// v0.2: pinned не защищает чистую запись — решение владельца № 1): записи
// нет → без действий; own in-sync (pinned или нет) без журнала →
// markSelfEvent → удалить файл → удалить запись индекса → InvalidateEntry;
// правка (вне in-sync) → правка побеждает: файл остаётся, выгрузка
// поставлена по текущему пути + счётчик и маркер surviving_edit_delete
// (change cfapi-surviving-edit); журнал/plain/foreign → skip + Warn;
// busy → отложить. Файл удаляется раньше записи индекса (design.md D3:
// сбой между шагами оставляет запись индекса без файла — её уберёт очередь
// удаления при следующей сверке).
func (e *Events) applyFileDeleted(ctx context.Context, ev *pb.WatchEvent) applyVerdict {
	rel, ok := eventPathOf(ev.GetPath())
	if !ok {
		e.incCounter(cntInvalid)
		return verdictIgnored
	}
	ino, known := e.p.idx.LookupPath(rel)
	if !known {
		e.incCounter(cntNoop)
		return verdictNoop // записи нет — без действий
	}
	// Identity-first (fix-cfapi-events-echo-identity D5): inode события
	// ненулевой и отличен от inode записи — по пути находится другой файл,
	// событие относится к записи, которой здесь нет. Нулевой inode
	// (синтетика границы) — прежнее поведение по пути.
	if ev.GetInode() != 0 && ev.GetInode() != ino {
		e.incCounter(cntConflict)
		logger.Warnf("events apply FILE_DELETED: path holds another identity; skipped (inode %d)", ev.GetInode())
		return verdictSkipped
	}
	// Сброс окон агрегации fetch (change add-fetch-aggregator, design.md D11):
	// файл удаляется/заменяется ниже (включая surviving-edit — контент
	// меняется довыгрузкой); окна с прежним содержимым устаревают.
	if e.p.fetchAgg != nil {
		e.p.fetchAgg.resetByIno(ev.GetInode())
	}
	// Отметка «требование прервано» (change fix-cfapi-whole-file-resume,
	// design.md D4): файл удалён или заменён — продолжение не имеет предмета.
	e.p.clearWholeFileInterrupted(ev.GetInode())
	local := localJoin(e.p.root, rel)
	parentRel, name := splitEventPath(rel)
	parentIno := e.parentInoOf(ctx, parentRel) // до мутации (design.md D6)
	st := e.p.localPlaceholderState(local, ino)
	if st.identity != identityOwn {
		// plain/foreign/unknown — не трогаем
		logger.Warnf("events apply FILE_DELETED: %s record; skipped (inode %d)", st.identity, ev.GetInode())
		return verdictSkipped
	}
	if !st.inSync {
		// Правка побеждает удаление (change cfapi-surviving-edit, решение
		// владельца 11.12: довыгрузка пережившей правки — приоритет над
		// skip-веткой применителя): файл остаётся на диске, выгрузка
		// ставится по текущему пути — запись backend возникает снова, после
		// выгрузки файл in-sync. Конфликтная копия при удалении не
		// создаётся (решение владельца № 4). Постановка — journalAdd-форма;
		// HasPending и дедупликация журнала (ключ Type+lower(Path))
		// гардируют дубли. verdictApplied: событие доведено до разрешающего
		// действия — постановки выгрузки (локальных мутаций применитель не
		// делает, skip-исхода нет); исполнение — штатный конвейер runIngest:
		// dirty-плейсхолдер, state query успешен → not-in-sync → upload
		// (skip-гейт skipKnownUnchanged не задействован — файл остаётся
		// плейсхолдером, NOT_A_CLOUD_FILE не возникает).
		if e.p.journal == nil || !e.p.journal.HasPending(OpUpload, rel) {
			e.p.journalAdd(JournalOp{Type: OpUpload, Path: rel})
		}
		e.incCounter(cntSurvivedDelete)
		logger.Infof("events apply FILE_DELETED: surviving edit; upload queued [surviving_edit_delete] %s (inode %d)", rel, ev.GetInode())
		return verdictApplied
	}
	if e.journalHolds(rel) {
		logger.Warnf("events apply FILE_DELETED: journal operation pending; skipped (inode %d)", ev.GetInode())
		return verdictSkipped
	}
	// Реестр собственных мутаций (change fix-cfapi-self-event-identity,
	// tasks 4.1/4.2): removedID — идентичность удаляемой записи, одно эхо
	// REMOVED (watcher); NOTIFY_DELETE-эхо опознаётся по identity.
	e.p.markSelfEvent(strings.ToLower(rel))
	e.p.markSelfMutation(rel, ino, 1)
	removedByUs := false
	if err := e.p.remover.Remove(local); err != nil {
		if os.IsNotExist(err) {
			// файла уже нет (пользователь удалил) — доводим индекс до диска;
			// удаление не наше — счётчик эхо завершением обнуляется
		} else if isSharingViolation(err) {
			return e.deferEvent(ev, deferReasonBusy)
		} else {
			logger.Warnf("events apply FILE_DELETED: remove failed; skipped (inode %d)", ev.GetInode())
			return verdictSkipped
		}
	} else {
		removedByUs = true
	}
	if err := e.p.idx.Delete(ino); err != nil {
		logger.Warnf("events apply FILE_DELETED: index delete failed: %v", err)
	}
	e.invalidateEntry(parentIno, name)
	e.setMutFacts(rel, selfMutationFacts{removed: removedByUs})
	e.incCounter(cntApplied)
	return verdictApplied
}

// applyFileRenamed — FILE_RENAMED по таблице design.md D1 (в редакции B0
// v0.2 — fix-cfapi-events-v02-semantics 4.1: чистый pinned источник
// переносится — решение владельца № 1; правленый источник — skip, остаётся
// на старом пути — решение № 4; правленая цель — конфликтная копия цели,
// затем перенос — решение № 5, без исключения для pinned: pin уходит с
// копией — решение № 6; pinned не препятствует чистой цели — решение № 1).
// ПОРЯДОК ПРОВЕРОК — identity-first (fix-cfapi-events-echo-identity D5–D7,
// ниже до гейтов skip): old_path пуст, записи по old_path нет или её inode
// отличен от ненулевого inode события → как FILE_CREATED(new_path)
// (identity-first: по старому пути другой файл — перенести нечего); затем
// skip-гейты и ветки таблицы: журнал на старом или новом → skip + Warn;
// источник
// вне in-sync → правка побеждает, сплит по именам: файл остаётся на старом
// пути, выгрузка ставится по нему + счётчик и маркер surviving_edit_rename
// (change cfapi-surviving-edit); новое имя занято plain/foreign/журналом →
// skip + Warn + счётчик; занято
// правленой own-целью (вне in-sync) → конфликтная копия цели
// (makeConflictCopy; отказ — конфликт без мутаций) и перенос; занято
// чистым own-плейсхолдером (in-sync, pinned или нет — призрак) → цель
// удаляется (файл → индекс; busy — отложить) и перенос выполняется; иначе
// markSelfEvent на оба пути, markSelfRename пары ДО os.Rename (эхо
// опознаётся по паре), os.Rename (identity сохраняется), восстановление
// in-sync записи, indexAfterBackendRename → инвалидация обоих входов и
// атрибута; busy → отложить.
func (e *Events) applyFileRenamed(ctx context.Context, ev *pb.WatchEvent) applyVerdict {
	newRel, ok := eventPathOf(ev.GetPath())
	oldRel, oldOK := eventPathOf(ev.GetOldPath())
	if !ok || newRel == "/" || (ev.GetOldPath() != "" && !oldOK) || (oldOK && oldRel == "/") {
		e.incCounter(cntInvalid)
		return verdictIgnored
	}
	if ev.GetOldPath() == "" || !oldOK {
		return e.applyFileCreated(ctx, ev) // старого нет — как FILE_CREATED
	}
	// Identity-first (fix-cfapi-events-echo-identity D5): записи по старому
	// пути нет или её inode отличен от ненулевого inode события — перенести
	// нечего, применяем как FILE_CREATED с путём N (нулевой inode события —
	// прежнее поведение по пути).
	oldIno, known := e.p.idx.LookupPath(oldRel)
	if !known || (ev.GetInode() != 0 && ev.GetInode() != oldIno) {
		return e.applyFileCreated(ctx, ev)
	}
	newLocal := localJoin(e.p.root, newRel)
	oldLocal := localJoin(e.p.root, oldRel)
	_, newName := splitEventPath(newRel)
	_, oldName := splitEventPath(oldRel)
	newParentRel, _ := splitEventPath(newRel)
	oldParentRel, _ := splitEventPath(oldRel)
	newParentIno := e.parentInoOf(ctx, newParentRel) // до мутации
	oldParentIno := e.parentInoOf(ctx, oldParentRel)
	// Гейты skip + Warn (спека: вторая проверка — до решения о занятой
	// цели): журнал на любом из путей, источник вне in-sync. Pinned источник
	// переносится наравне с чистым (fix-cfapi-events-v02-semantics 4.1 —
	// решение владельца № 1).
	if e.journalHolds(oldRel) || e.journalHolds(newRel) {
		logger.Warnf("events apply FILE_RENAMED: journal operation pending; skipped (inode %d)", ev.GetInode())
		return verdictSkipped
	}
	st := e.p.localPlaceholderState(oldLocal, oldIno)
	if st.identity != identityOwn {
		logger.Warnf("events apply FILE_RENAMED: %s record; skipped (inode %d)", st.identity, ev.GetInode())
		return verdictSkipped
	}
	if !st.inSync {
		// Правка побеждает переименование — сплит по именам (change
		// cfapi-surviving-edit, решение владельца 11.12 — приоритет над
		// skip-веткой): правленый источник остаётся на СТАРОМ пути и
		// довыгружается туда — на сервере существуют обе записи (прежнее
		// имя с правкой, новое — версия без правки), без потери и
		// перезаписи. Следование переименованию (перенацеливание отложенной
		// выгрузки на новый путь) — follow-up. Постановка — journalAdd-форма,
		// дедупликация журнала (ключ Type+lower(Path)) гардирует дубли
		// (гейт журнала выше и так снимает события на путь с ожидающей
		// операцией — до этой ветки дубликаты постановки не доходят).
		// Вердикт — как в ветке переживания удаления (см. applyFileDeleted).
		e.p.journalAdd(JournalOp{Type: OpUpload, Path: oldRel})
		e.incCounter(cntSurvivedRename)
		logger.Infof("events apply FILE_RENAMED: surviving edit; upload queued [surviving_edit_rename] %s (inode %d)", oldRel, ev.GetInode())
		return verdictApplied
	}
	// Занятое имя (fix-cfapi-events-echo-identity D6 в редакции B0 v0.2 —
	// fix-cfapi-events-v02-semantics 4.1): правленая own-цель (вне in-sync;
	// pinned или нет — pin уходит с копией, решение владельца № 6) —
	// конфликтная копия цели (makeConflictCopy; решение № 5), затем перенос;
	// чистая own-цель (in-sync, pinned или нет — решение владельца № 1, без
	// операций журнала) — призрак: записи с этим именем на сервере больше
	// нет — удаляется (файл → индекс; busy — отложить) и перенос
	// выполняется. Прочая занятая цель (plain, foreign, журнал) — skip +
	// Warn + счётчик конфликтов (отказ копии правленой цели — тоже конфликт
	// без мутаций). removedTarget — факт удаления цели нашими руками (для
	// фактов реестра собственных мутаций после переноса).
	removedTarget := false
	if tIno, occupied := e.p.idx.LookupPath(newRel); occupied {
		tst := e.p.localPlaceholderState(newLocal, tIno)
		if tst.identity != identityOwn || e.journalHolds(newRel) {
			e.incCounter(cntConflict)
			logger.Warnf("events apply FILE_RENAMED: target occupied; skipped (inode %d)", ev.GetInode())
			return verdictSkipped
		}
		if !tst.inSync {
			// правленая цель: конфликтная копия цели (правки не теряются,
			// rename переносит pin вместе с файлом; отказ Revert — резерв
			// copyAsPlainFile), затем перенос; mtime копии — локальное
			// время модификации цели
			_, tMtime, _, serr := e.p.store.StatOf(newLocal)
			if serr != nil {
				e.incCounter(cntConflict)
				logger.Warnf("events apply FILE_RENAMED: target state unavailable; skipped (inode %d)", ev.GetInode())
				return verdictSkipped
			}
			if _, ok := e.makeConflictCopy(newParentRel, newRel, newLocal, tMtime); !ok {
				e.incCounter(cntConflict)
				logger.Warnf("events apply FILE_RENAMED: target conflict copy failed; skipped (inode %d)", ev.GetInode())
				return verdictSkipped
			}
			if err := e.p.idx.Delete(tIno); err != nil {
				logger.Warnf("events apply FILE_RENAMED: target index delete failed: %v", err)
			}
		} else {
			// чистая цель (pinned или нет): удалить (файл → индекс).
			// Реестр собственных мутаций (change fix-cfapi-self-event-identity,
			// tasks 4.1/4.2): removedID — идентичность удаляемой цели, одно
			// эхо REMOVED; завершение записи нового пути — по фактам после
			// переноса (rearm: removedID цели + placedID источника).
			removedTarget = false
			e.p.markSelfEvent(strings.ToLower(newRel))
			e.p.markSelfMutation(newRel, tIno, 1)
			if err := e.p.remover.Remove(newLocal); err != nil && !os.IsNotExist(err) {
				if isSharingViolation(err) {
					return e.deferEvent(ev, deferReasonBusy)
				}
				logger.Warnf("events apply FILE_RENAMED: target removal failed; skipped (inode %d)", ev.GetInode())
				return verdictSkipped
			} else if err == nil {
				removedTarget = true
			}
			if err := e.p.idx.Delete(tIno); err != nil {
				logger.Warnf("events apply FILE_RENAMED: target index delete failed: %v", err)
			}
		}
	}
	if exists, _, err := e.p.store.StateOf(newLocal); err == nil && exists {
		e.incCounter(cntConflict)
		logger.Warnf("events apply FILE_RENAMED: target occupied; skipped (inode %d)", ev.GetInode())
		return verdictSkipped // осталась запись без индекса: plain-файл и пр.
	}
	e.p.markSelfEvent(strings.ToLower(oldRel))
	e.p.markSelfEvent(strings.ToLower(newRel))
	// Реестр собственных мутаций (change fix-cfapi-self-event-identity,
	// tasks 4.1/4.2, rename — обе части пары): старый путь — removedID
	// переносимого (после переноса путь пуст); новый — слияние с записью
	// снятия цели (removedID цели сохраняется, счётчик эхо берётся максимумом).
	e.p.markSelfMutation(oldRel, oldIno, 0)
	e.p.markSelfMutation(newRel, 0, 0)
	// Пара путей записывается ДО os.Rename (fix-cfapi-events-echo-identity
	// D2/D3): notifyRenamePaths опознаёт эхо по совпадению пары; запись до
	// мутации закрывает гонку «эхо раньше переноса индекса».
	e.p.markSelfRename(strings.ToLower(oldRel), strings.ToLower(newRel))
	if err := e.renameFn(oldLocal, newLocal); err != nil {
		if isSharingViolation(err) {
			return e.deferEvent(ev, deferReasonBusy)
		}
		logger.Warnf("events apply FILE_RENAMED: rename failed; skipped (inode %d)", ev.GetInode())
		return verdictSkipped
	}
	// Факты исхода для завершения записей реестра (rearm при verdictApplied):
	// старый путь опустел (перенос — removed), новый хранит источник
	// (placedID = inode источника); удаление цели — факт removedTarget.
	e.setMutFacts(oldRel, selfMutationFacts{removed: true})
	e.setMutFacts(newRel, selfMutationFacts{removed: removedTarget, placedID: oldIno, placed: true})
	// In-sync сохраняется после переноса (fix-cfapi-events-echo-identity
	// D7): содержимое записи байт-в-байт совпадает с backend — иначе
	// закрытие по новому пути классифицируется как правка и уходит в
	// выгрузку (живой круг 11.1: повторная выгрузка → эхо FILE_WRITTEN).
	// SetInSync — тот же примитив, которым финализация выгрузки помечает
	// запись, под тем же бюджетом финализации (change
	// cfapi-ingest-read-deadline): тот же тип риска (CfOpenFileWithOplock).
	// Гейт реестра зависших вызовов ПЕРЕД вызовом: живая запись пути —
	// re-assert пропускается без обращения (задача пути в полёте); вердикт
	// не меняется ни при отказе, ни при пропуске (E3). Каталоги правилом не
	// затронуты — выгрузке не подлежат.
	if nst := e.p.localPlaceholderState(newLocal, oldIno); nst.identity == identityOwn && !nst.inSync {
		newKey := strings.ToLower(newRel)
		if e.p.ingestStuckGate(newKey) {
			logger.Warnf("events apply FILE_RENAMED: re-assert in-sync skipped; stuck registry live [ingest_source_stuck] (inode %d)", ev.GetInode())
		} else if err := e.p.setInSyncBounded(ctx, newKey, newLocal, newRel); err != nil {
			logger.Warnf("events apply FILE_RENAMED: re-assert in-sync failed (phase finalize): %v", err)
		}
	}
	e.reindexAfterRename(ctx, oldRel, newRel, oldIno, false)
	e.invalidateEntry(oldParentIno, oldName)
	e.invalidateEntry(newParentIno, newName)
	e.invalidateAttr(ev.GetInode())
	e.incCounter(cntApplied)
	return verdictApplied
}

// reindexAfterRename — проводка индекса после успешного переноса
// (indexAfterBackendRename с пере-резолвом через backend Stat; без
// write-API — этап 1/юнит-тесты — перенос напрямую: Put нового пути,
// RenamePrefix префикса каталога).
func (e *Events) reindexAfterRename(ctx context.Context, oldRel, newRel string, ino uint64, isDir bool) {
	if e.p.ibackend != nil {
		mctx := meta.WrapWithCancel(ctx, uint32(os.Getpid()), uint32(utils.GetCurrentUID()), []uint32{uint32(utils.GetCurrentGID())})
		defer mctx.Cancel()
		if err := e.p.indexAfterBackendRename(mctx, oldRel, newRel, ino, isDir); err != nil {
			logger.Warnf("events apply: index rename: %v", err)
		}
		return
	}
	if got, ok := e.p.idx.LookupPath(oldRel); ok {
		ino = got
	}
	if err := e.p.idx.Put(ino, newRel); err != nil {
		logger.Warnf("events apply: index put failed: %v", err)
	}
	if isDir {
		if _, err := e.p.idx.RenamePrefix(oldRel, newRel); err != nil {
			logger.Warnf("events apply: index prefix rename: %v", err)
		}
	}
}

// applyDirCreated — DIR_CREATED по таблице design.md D4: запись существует
// → без действий; занято plain-записью или журнал на пути → skip + Warn;
// иначе достроить отсутствующих родителей (Lookup меты по компонентам от
// корня) и создать каталог плейсхолдером createEntry.
func (e *Events) applyDirCreated(ctx context.Context, ev *pb.WatchEvent) applyVerdict {
	rel, ok := eventPathOf(ev.GetPath())
	if !ok || rel == "/" {
		e.incCounter(cntInvalid)
		return verdictIgnored
	}
	entry, ok := entryFromEvent(ev)
	if !ok {
		e.incCounter(cntInvalid)
		logger.Warnf("events apply DIR_CREATED: inconsistent event; ignored (inode %d)", ev.GetInode())
		return verdictIgnored
	}
	if _, known := e.p.idx.LookupPath(rel); known {
		e.incCounter(cntNoop)
		return verdictNoop // существует — без действий
	}
	local := localJoin(e.p.root, rel)
	parentRel, name := splitEventPath(rel)
	if e.journalHolds(rel) {
		logger.Warnf("events apply DIR_CREATED: journal operation pending; skipped (inode %d)", ev.GetInode())
		return verdictSkipped
	}
	if exists, _, err := e.p.store.StateOf(local); err == nil && exists {
		// имя занято локально без записи индекса: своя — усвоена, прочая — конфликт
		if classifyIdentity(e.p.store, local, ev.GetInode()) == identityOwn {
			if err := e.p.idx.Put(entry.Inode, rel); err != nil {
				logger.Warnf("events apply: index put failed: %v", err)
			}
			e.incCounter(cntNoop)
			return verdictNoop
		}
		e.incCounter(cntConflict)
		logger.Warnf("events apply DIR_CREATED: name occupied; conflict, skipped (inode %d)", ev.GetInode())
		return verdictSkipped
	}
	if err := e.ensureParents(ctx, parentRel); err != nil {
		logger.Warnf("events apply DIR_CREATED: parent chain failed; skipped (inode %d)", ev.GetInode())
		return verdictSkipped
	}
	// Лист цепочки — из Lookup меты (спека «Родителя нет»: созданы a, a/b,
	// a/b/c с identity inode из меты; для a/b/c — третий запрос Lookup).
	// Листинг отстал и записи нет — остаётся поле события (единственный
	// источник: событие свежее листинга).
	if metaEntry, found, lerr := e.lookupBackendEntry(ctx, rel); lerr == nil && found {
		if metaEntry.IsDir {
			metaEntry.Name = name // имя пути — на случай расхождения регистра
			entry = metaEntry
		}
	}
	kind, _ := createEntry(e.p, parentRel, entry)
	switch kind {
	case resultCreated:
		if err := e.p.idx.Put(entry.Inode, rel); err != nil {
			logger.Warnf("events apply: index put failed: %v", err)
		}
		e.invalidateEntry(e.parentInoOf(ctx, parentRel), name)
		e.incCounter(cntApplied)
		return verdictApplied
	case resultExists:
		e.incCounter(cntNoop) // создан параллельно (walk/усвоение)
		return verdictNoop
	default:
		logger.Warnf("events apply DIR_CREATED: create failed; skipped (inode %d)", ev.GetInode())
		return verdictSkipped
	}
}

// ensureParents — достроить цепочку родителей dirRel (design.md D4
// DIR_CREATED «родителя нет»): для каждого отсутствующего компонента —
// один Lookup меты (листинг каталога backend), создать createEntry и
// записать индекс. Локально существующий компонент без записи индекса
// считается чужим занятым именем — ошибка (конфликт решит walk).
func (e *Events) ensureParents(ctx context.Context, dirRel string) error {
	if e.p.backend == nil || dirRel == "" || dirRel == "/" {
		return nil
	}
	cur := "/"
	for _, comp := range strings.Split(strings.TrimPrefix(dirRel, "/"), "/") {
		next := fsJoin(cur, comp)
		if _, known := e.p.idx.LookupPath(next); known {
			cur = next
			continue
		}
		if exists, _, err := e.p.store.StateOf(localJoin(e.p.root, next)); err == nil && exists {
			return errEventsForeignParent
		}
		entries, err := e.p.backend.List(ctx, cur)
		if err != nil {
			return err
		}
		found := false
		for _, en := range entries {
			if en.Name == comp {
				kind, cerr := createEntry(e.p, cur, en)
				if kind != resultCreated {
					if cerr != nil {
						return cerr
					}
					return errEventsParentCreate
				}
				if perr := e.p.idx.Put(en.Inode, next); perr != nil {
					logger.Warnf("events apply: index put failed: %v", perr)
				}
				found = true
				break
			}
		}
		if !found {
			return errEventsParentMissing
		}
		cur = next
	}
	return nil
}

// applyDirDeleted — DIR_DELETED по таблице design.md D4 и design.md D6
// (path "/" — root_moved: chroot сеанса привязан к inode, sync root
// удалять нельзя): нет → без действий; пуст и нет операций журнала под ним
// → markSelfEvent → rmdir → индекс → InvalidateEntry; непуст, но все дети —
// own-плейсхолдеры с отложенным busy-удалением → отложить; иначе skip +
// Warn.
func (e *Events) applyDirDeleted(ctx context.Context, ev *pb.WatchEvent) applyVerdict {
	rel, ok := eventPathOf(ev.GetPath())
	if !ok {
		e.incCounter(cntInvalid)
		return verdictIgnored
	}
	if rel == "/" {
		// перенесён сам корень маунта (design.md D6): игнор + Warn + счётчик
		e.incCounter(cntRootMoved)
		logger.Warnf("events apply DIR_DELETED: mount root moved; ignored")
		return verdictSkipped
	}
	ino, known := e.p.idx.LookupPath(rel)
	if !known {
		e.incCounter(cntNoop)
		return verdictNoop // нет — без действий
	}
	// Identity-first (fix-cfapi-events-echo-identity D5): inode события
	// ненулевой и отличен от inode записи — по пути другой каталог.
	// Нулевой inode — прежнее поведение по пути.
	if ev.GetInode() != 0 && ev.GetInode() != ino {
		e.incCounter(cntConflict)
		logger.Warnf("events apply DIR_DELETED: path holds another identity; skipped (inode %d)", ev.GetInode())
		return verdictSkipped
	}
	local := localJoin(e.p.root, rel)
	parentRel, name := splitEventPath(rel)
	parentIno := e.parentInoOf(ctx, parentRel) // до мутации (design.md D6)
	names, lerr := e.p.local.ListNames(local)
	if lerr != nil {
		logger.Warnf("events apply DIR_DELETED: local listing failed; skipped (inode %d)", ev.GetInode())
		return verdictSkipped
	}
	journaled := e.journalHoldsUnder(rel)
	if len(names) == 0 && !journaled {
		return e.removeDirRecord(ctx, rel, local, ino, parentIno, name, ev)
	}
	if len(names) > 0 {
		// все дети — own-плейсхолдеры с отложенным busy-удалением → отложить
		allDeferred := true
		for _, n := range names {
			childRel := fsJoin(rel, n)
			childIno, childKnown := e.p.idx.LookupPath(childRel)
			if !childKnown {
				allDeferred = false
				break
			}
			st := e.p.localPlaceholderState(localJoin(e.p.root, childRel), childIno)
			if st.identity != identityOwn || !e.defq.hasBusyDeleteFor(strings.ToLower(childRel)) {
				allDeferred = false
				break
			}
		}
		if allDeferred {
			return e.deferEvent(ev, deferReasonBusy)
		}
		logger.Warnf("events apply DIR_DELETED: directory not empty; skipped (inode %d)", ev.GetInode())
		return verdictSkipped
	}
	// пуст, но журнал под ним — skip + Warn (первый гейт требует !HasOpsUnder)
	logger.Warnf("events apply DIR_DELETED: journal operation pending; skipped (inode %d)", ev.GetInode())
	return verdictSkipped
}

// removeDirRecord — удалить пустой каталог и его запись (общий хвост
// DIR_DELETED: файл раньше индекса, инвалидация после; busy — отложить
// исходное событие). Pinned каталог не защищён (fix-cfapi-events-v02-semantics
// 3.3: решение владельца № 1).
func (e *Events) removeDirRecord(ctx context.Context, rel, local string, ino, parentIno uint64, name string, ev *pb.WatchEvent) applyVerdict {
	st := e.p.localPlaceholderState(local, ino)
	if st.identity != identityOwn {
		logger.Warnf("events apply DIR_DELETED: %s record; skipped (inode %d)", st.identity, ev.GetInode())
		return verdictSkipped
	}
	// Реестр собственных мутаций (change fix-cfapi-self-event-identity,
	// tasks 4.1/4.2): removedID — идентичность удаляемого каталога, одно эхо
	// REMOVED (watcher); NOTIFY_DIRECTORY_DELETED-эхо в гонке до чистки
	// индекса опознаётся счётчиком (X=0).
	e.p.markSelfEvent(strings.ToLower(rel))
	e.p.markSelfMutation(rel, ino, 1)
	removedByUs := false
	if err := e.p.remover.Remove(local); err != nil {
		if os.IsNotExist(err) {
			// каталога уже нет — доводим индекс до диска; удаление не наше
		} else if isSharingViolation(err) {
			return e.deferEvent(ev, deferReasonBusy)
		} else {
			logger.Warnf("events apply DIR_DELETED: remove failed; skipped (inode %d)", ev.GetInode())
			return verdictSkipped
		}
	} else {
		removedByUs = true
	}
	if err := e.p.idx.Delete(ino); err != nil {
		logger.Warnf("events apply DIR_DELETED: index delete failed: %v", err)
	}
	e.invalidateEntry(parentIno, name)
	e.setMutFacts(rel, selfMutationFacts{removed: removedByUs})
	e.incCounter(cntApplied)
	return verdictApplied
}

// applyDirMoved — DIR_MOVED по таблице design.md D4/D5 (в редакции B0 v0.2:
// pinned в старом поддереве не препятствует его удалению — решение владельца
// № 1/№ 5) и fix-cfapi-events-echo-identity D5: old_path пуст, записи по
// old_path нет или её inode отличен от ненулевого inode события → как
// DIR_CREATED(new_path) (identity-first: по старому пути другой каталог —
// перенести нечего); old_path и new_path существуют → новое авторитетно
// ТОЛЬКО при совпадении inode записи нового пути с inode события, иначе —
// skip + Warn + счётчик: удалить старое поддерево (нет журнала под
// old_path и нет занятых дескрипторов — иначе skip + Warn);
// old_path есть, new_path нет, под old_path журнал → skip + Warn; иначе —
// достроить родителей new_path → markSelfEvent на оба пути, markSelfRename
// пары ДО os.Rename → os.Rename → indexAfterBackendDirRename → инвалидация
// обоих входов и атрибута; busy → отложить.
func (e *Events) applyDirMoved(ctx context.Context, ev *pb.WatchEvent) applyVerdict {
	newRel, ok := eventPathOf(ev.GetPath())
	oldRel, oldOK := eventPathOf(ev.GetOldPath())
	if !ok || newRel == "/" || (ev.GetOldPath() != "" && !oldOK) {
		e.incCounter(cntInvalid)
		return verdictIgnored
	}
	if ev.GetOldPath() == "" || !oldOK {
		return e.applyDirCreated(ctx, ev) // старого нет — как DIR_CREATED
	}
	// Identity-first (fix-cfapi-events-echo-identity D5): по старому пути
	// другой каталог (запись с иным inode) либо старого нет вовсе —
	// перенести нечего, применяем как DIR_CREATED с путём N (нулевой inode
	// события — прежнее поведение по пути). Отсутствие записи по O решает
	// «чужой каталог» только при отсутствии и локального каталога O:
	// индекс может уже указывать на N (walk построил поддерево записью
	// того же inode — Put перезаписывает прежний путь записи), это сценарий
	// «Новое поддерево уже построено», а не чужой каталог.
	oldIno, knownOld := e.p.idx.LookupPath(oldRel)
	oldLocal := localJoin(e.p.root, oldRel)
	newLocal := localJoin(e.p.root, newRel)
	// «существуют» — локально (спека DIR_MOVED).
	_, oldExists, _ := e.p.store.StateOf(oldLocal)
	_, newExists, _ := e.p.store.StateOf(newLocal)
	if !knownOld && !oldExists {
		return e.applyDirCreated(ctx, ev)
	}
	if knownOld && ev.GetInode() != 0 && ev.GetInode() != oldIno {
		return e.applyDirCreated(ctx, ev)
	}
	_, oldName := splitEventPath(oldRel)
	_, newName := splitEventPath(newRel)
	oldParentRel, _ := splitEventPath(oldRel)
	newParentRel, _ := splitEventPath(newRel)
	oldParentIno := e.parentInoOf(ctx, oldParentRel) // до мутации
	newParentIno := e.parentInoOf(ctx, newParentRel)

	if oldExists && newExists {
		// «новое поддерево уже построено»: новое авторитетно, только если
		// это ТОТ ЖЕ каталог (fix-cfapi-events-echo-identity D5: inode
		// записи нового пути совпадает с inode события; нулевой inode —
		// прежнее поведение по пути), иначе чужое поддерево не трогается.
		nIno, nKnown := e.p.idx.LookupPath(newRel)
		if !nKnown || (ev.GetInode() != 0 && ev.GetInode() != nIno) {
			e.incCounter(cntConflict)
			logger.Warnf("events apply DIR_MOVED: target holds another directory; skipped (inode %d)", ev.GetInode())
			return verdictSkipped
		}
		// новое авторитетно, старое долой (pinned под старым не препятствует:
		// копия поддерева построена обходом без pin — решение владельца № 1/№ 5)
		if e.journalHoldsUnder(oldRel) {
			logger.Warnf("events apply DIR_MOVED: old subtree journaled; skipped (inode %d)", ev.GetInode())
			return verdictSkipped
		}
		e.p.markSelfEvent(strings.ToLower(oldRel))
		// Реестр собственных мутаций (change fix-cfapi-self-event-identity,
		// tasks 4.1/4.2): removedID — идентичность удаляемого поддерева,
		// одно эхо REMOVED на корень старого пути (дети — вне скоупа гейта,
		// прежнее поведение).
		e.p.markSelfMutation(oldRel, oldIno, 1)
		removedOld := false
		if err := e.removeAllFn(oldLocal); err != nil {
			if isSharingViolation(err) {
				return e.deferEvent(ev, deferReasonBusy)
			}
			logger.Warnf("events apply DIR_MOVED: old subtree removal failed; skipped (inode %d)", ev.GetInode())
			return verdictSkipped
		}
		removedOld = true
		// Запись индекса самого каталога снимается, только если она всё ещё
		// указывает под старый префикс (Put нового пути мог её перезаписать).
		if knownOld {
			if cur, _ := e.p.idx.Path(oldIno); cur == "" || strings.HasPrefix(strings.ToLower(cur), strings.ToLower(oldRel)) {
				if err := e.p.idx.Delete(oldIno); err != nil {
					logger.Warnf("events apply DIR_MOVED: index delete failed: %v", err)
				}
			}
		}
		if _, err := e.p.idx.DeletePrefix(oldRel); err != nil {
			logger.Warnf("events apply DIR_MOVED: index prefix delete: %v", err)
		}
		e.invalidateEntry(oldParentIno, oldName)
		e.setMutFacts(oldRel, selfMutationFacts{removed: removedOld})
		e.incCounter(cntApplied)
		return verdictApplied
	}
	// старый есть, нового нет
	if e.journalHoldsUnder(oldRel) || e.journalHolds(newRel) {
		logger.Warnf("events apply DIR_MOVED: journal operation pending; skipped (inode %d)", ev.GetInode())
		return verdictSkipped
	}
	if err := e.ensureParents(ctx, newParentRel); err != nil {
		logger.Warnf("events apply DIR_MOVED: parent chain failed; skipped (inode %d)", ev.GetInode())
		return verdictSkipped
	}
	e.p.markSelfEvent(strings.ToLower(oldRel))
	e.p.markSelfEvent(strings.ToLower(newRel))
	// Реестр собственных мутаций (change fix-cfapi-self-event-identity,
	// tasks 4.1/4.2, rename — обе части пары): старый путь — removedID
	// переносимого каталога; новый — размещающий (placedID = inode).
	e.p.markSelfMutation(oldRel, oldIno, 0)
	e.p.markSelfMutation(newRel, 0, 0)
	// Пара путей записывается ДО os.Rename (fix-cfapi-events-echo-identity
	// D2/D3): эхо переноса каталога опознаётся по совпадению пары.
	e.p.markSelfRename(strings.ToLower(oldRel), strings.ToLower(newRel))
	if err := e.renameFn(oldLocal, newLocal); err != nil {
		if isSharingViolation(err) {
			return e.deferEvent(ev, deferReasonBusy)
		}
		logger.Warnf("events apply DIR_MOVED: rename failed; skipped (inode %d)", ev.GetInode())
		return verdictSkipped
	}
	if err := e.p.indexAfterBackendDirRename(oldRel, newRel); err != nil {
		logger.Warnf("events apply DIR_MOVED: index rename: %v", err)
	}
	e.invalidateEntry(oldParentIno, oldName)
	e.invalidateEntry(newParentIno, newName)
	e.invalidateAttr(ev.GetInode())
	// Факты исхода для завершения записей реестра (rearm): старый путь
	// опустел, новый хранит перенесённый каталог (inode сохраняется).
	e.setMutFacts(oldRel, selfMutationFacts{removed: true})
	e.setMutFacts(newRel, selfMutationFacts{placedID: oldIno, placed: true})
	e.incCounter(cntApplied)
	return verdictApplied
}
