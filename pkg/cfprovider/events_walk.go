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

// Согласование обхода с применителем (add-cfapi-events-consumer,
// design.md D15, задача 7.1): журнал касаний (eventsTouchLog — применитель
// пишет мутированные пути, пока идёт обход; walkCore берёт снимок seq и
// пропускает свои мутации затронутых записей через walkSkipTouched),
// удаление призраков полным обходом (removeGhost — own-плейсхолдер in-sync,
// не pinned, без операций журнала, отсутствующий в успешном листинге своего
// каталога) и классификация локальной записи без записи hub для
// RunLocalScan (localScanIdentity). Переполнение журнала (TouchJournalMax)
// отменяет текущий BFS — перезапуск у walkCore, не более 2 за процесс
// (claimTouchRestart), далее — без журнала касаний (Warn). Планировщик
// обходов (requestWalk: rate-limit одного полного за WalkMinInterval, окно
// пик-часов в UTC, отложенные обходы с единственным таймером, периодический
// reconciliation 24ч, обход по смене поколения полномочий) и пик-часы —
// здесь же (design.md D16/D17, задача 8.1). Обращений к cldapi.dll здесь
// нет — только интерфейсы провайдера.
package cfprovider

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// maxTouchRestarts — бюджет перезапусков BFS при переполнении журнала
// касаний (design.md D15: не более 2 перезапусков за процесс).
const maxTouchRestarts = 2

// eventsTouchLog — журнал касаний (design.md D15): пути, мутированные
// применителем ПОКА ИДЁТ обход, с монотонным seq. Лимит — TouchJournalMax
// (32768): вставка сверх лимита ставит флаг переполнения (текущий обход
// отменяется и перезапускается с новым снимком — walkCore), прежние записи
// сохраняются. Вне обхода журнал пуст (end очищает, add — no-op). Апplier
// пишет (add), walk читает (touchedSince) — под одним mutex.
type eventsTouchLog struct {
	mu        sync.Mutex
	recording bool              // запись включена (идёт обход)
	seq       uint64            // монотонный счётчик касаний (никогда не сбрасывается)
	entries   map[string]uint64 // lower(fs-путь) → seq последнего касания
	count     int               // записанных путей с начала обхода (лимит — по путям)
	overflow  bool              // лимит превышен — обход отменяется и перезапускается
	max       int
}

// newEventsTouchLog — журнал касаний; неположительный лимит лечится
// дефолтом (конвенция конфигов подписчика — events_stream.go Run).
func newEventsTouchLog(max int) *eventsTouchLog {
	if max <= 0 {
		max = DefaultEventsConfig().TouchJournalMax
	}
	return &eventsTouchLog{entries: make(map[string]uint64), max: max}
}

// begin — сброс журнала и включение записи на время обхода; возвращает
// снимок seq для TouchedSince (все касания после begin имеют больший seq).
func (t *eventsTouchLog) begin() uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.recording = true
	t.entries = make(map[string]uint64)
	t.count = 0
	t.overflow = false
	return t.seq
}

// end — выключение записи и очистка: вне выполнения обхода журнал пуст
// (спека «Согласование обхода с применителем»).
func (t *eventsTouchLog) end() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.recording = false
	t.entries = make(map[string]uint64)
	t.count = 0
	t.overflow = false
}

// add — записать касание пути (применитель после исполненной мутации);
// вне обхода — no-op. Повторное касание того же пути обновляет его seq
// (число записей не растёт). Вставка нового пути сверх лимита — флаг
// переполнения, запись не выполняется (переполненный журнал ненадёжен:
// затронутый путь мог быть вытеснен).
func (t *eventsTouchLog) add(path string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.recording {
		return
	}
	low := strings.ToLower(path)
	if _, ok := t.entries[low]; !ok {
		if t.count >= t.max {
			t.overflow = true
			return
		}
		t.count++
	}
	t.seq++
	t.entries[low] = t.seq
}

// touchedSince — путь или любой его родительский каталог записан в журнал
// после снимка since (design.md D15: каталоги — для проверки предков:
// перенос каталога применителем делает пропуском все мутации walk в его
// поддереве). since == 0 — валидный снимок «любое касание после старта».
func (t *eventsTouchLog) touchedSince(rel string, since uint64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	low := strings.ToLower(rel)
	for {
		if seq, ok := t.entries[low]; ok && seq > since {
			return true
		}
		i := strings.LastIndexByte(low, '/')
		if i <= 0 {
			// больше предков нет: "/x" → корень (сам по себе не мутируется)
			return false
		}
		low = low[:i]
	}
}

// overflowed — журнал сообщил переполнение лимита с последнего begin.
func (t *eventsTouchLog) overflowed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.overflow
}

// beginTouchWalk — начало записи журнала касаний на время обхода (вызывает
// walkCore, design.md D15): журнал очищается, снимок seq возвращается
// обходу. nil-подписчик (подписка выключена) — 0.
func (e *Events) beginTouchWalk() uint64 {
	if e == nil {
		return 0
	}
	return e.touch.begin()
}

// endTouchWalk — конец записи журнала касаний: вне обхода журнал пуст.
func (e *Events) endTouchWalk() {
	if e == nil {
		return
	}
	e.touch.end()
}

// touchedSince — путь или родитель-каталог мутирован применителем после
// снимка since. nil-подписчик — false.
func (e *Events) touchedSince(rel string, since uint64) bool {
	if e == nil {
		return false
	}
	return e.touch.touchedSince(rel, since)
}

// touchOverflowed — журнал касаний сообщил переполнение с последнего
// beginTouchWalk. nil-подписчик — false.
func (e *Events) touchOverflowed() bool {
	if e == nil {
		return false
	}
	return e.touch.overflowed()
}

// touchJournalActive — журнал касаний доступен очередному обходу: подписка
// включена и бюджет перезапусков не исчерпан (после claimTouchRestart
// false — обходы идут без журнала, design.md D15). nil-подписчик — false.
func (e *Events) touchJournalActive() bool {
	if e == nil {
		return false
	}
	return !e.touchOff.Load()
}

// claimTouchRestart — израсходовать один перезапуск BFS при переполнении
// журнала касаний: true — перезапуск разрешён; false — бюджет исчерпан
// (не более maxTouchRestarts за процесс), подписчик переводится в режим
// «без журнала касаний» — Warn и счётчик у вызывающего (design.md D15).
func (e *Events) claimTouchRestart() bool {
	if e == nil {
		return false
	}
	for {
		n := e.touchRestarts.Load()
		if n >= maxTouchRestarts {
			e.touchOff.Store(true)
			return false
		}
		if e.touchRestarts.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

// localScanIdentity — классификация локальной записи БЕЗ записи hub
// (источник RunLocalScan — диск, design.md D13): 8-байтная FileIdentity —
// наш плейсхолдер (identity = inode, тот же формат, что пишет createEntry —
// design.md D6, инвариант FileIdentity), inode возвращается для усыновления;
// «не плейсхолдер» — plain; ошибка запроса — unknown (консервативно
// конфликт, как classifyIdentity walk). У walk ожидаемый inode известен из
// листинга — здесь доказательство только по формату identity: чужая
// 8-байтная запись другого провайдера в sync root невозможна (единственный
// экземпляр — именованный mutex, design.md D4).
func localScanIdentity(info *cfapi.CFPlaceholderStandardInfo, isPlaceholder bool, err error) (identityKind, uint64) {
	if err != nil {
		return identityUnknown, 0
	}
	if !isPlaceholder || info == nil {
		return identityPlain, 0
	}
	identity := info.FileIdentityBytes()
	if len(identity) != 8 {
		return identityForeign, 0
	}
	return identityOwn, info.InodeIdentity()
}

// removeGhost — удалить призрак полным обходом (design.md D15, задача 7.1;
// спека «Призрак удаляется полным обходом», только при включённой подписке
// — вызов из reconcileDir с УСПЕШНО полученным листингом каталога:
// каталог с не полученным листингом обходится без удалений, populateDirectory
// не вызывается после ошибки listDirWalk). Призрак — own-плейсхолдер in-sync,
// не pinned, без операций журнала, отсутствующий в листинге своего каталога.
// Гонки с применителем закрывает журнал касаний (walkSkipTouched); занятая
// запись (открытый дескриптор) — пропуск: призрак дойдёт на следующем
// обходе. Порядок мутаций — «файл → индекс» (design.md D3).
func (p *Provider) removeGhost(ctx context.Context, rel, local string) {
	if p.events == nil {
		return // прежнее поведение (stale U16 — не трогаем)
	}
	if p.walkSkipTouched(rel) {
		return // путь мутирован применителем после старта обхода
	}
	ino, known := p.idx.LookupPath(rel)
	if !known {
		// идентичность не доказуема без записи индекса — не трогаем
		logger.Debugf("walk ghost %s: no index entry; left untouched", rel)
		return
	}
	if p.journal != nil && p.journal.HasOpsFor(rel) {
		return // исполнится replayer'ом — не призрак
	}
	st := p.localPlaceholderState(local, ino)
	if st.identity != identityOwn || st.pinned || !st.inSync {
		return // правки/закрепления/чужая запись — не призрак
	}
	parentRel, name := splitEventPath(rel)
	parentIno := p.events.parentInoOf(ctx, parentRel) // до мутации (design.md D6)
	logger.Infof("walk ghost: %s: own placeholder absent from hub listing; removed", rel)
	p.markSelfEvent(strings.ToLower(rel))
	if err := p.remover.Remove(local); err != nil && !os.IsNotExist(err) {
		logger.Debugf("walk ghost %s: remove: %v; left for the next walk", rel, err)
		return
	}
	if err := p.idx.Delete(ino); err != nil {
		logger.Warnf("walk ghost %s: index delete: %v", rel, err)
	}
	p.events.invalidateEntry(parentIno, name)
}

// ---------------------------------------------------------------------------
// Планировщик обходов (design.md D16/D17, задача 8.1).
// ---------------------------------------------------------------------------

// Окно пик-часов (design.md D16, спека «Окно пик-часов»): UTC независимо от
// локальной зоны, понедельник–пятница, [06:00:00; 10:00:00) — секунды от
// полуночи. Константы — дефолт P-значений конфига (EventsConfig.Peak*UTC,
// неположительные лечатся здесь же).
const (
	peakStartUTC = 6 * 3600  // 09:00:00 МСК, включительно
	peakEndUTC   = 10 * 3600 // 13:00:00 МСК, не включительно
)

// walkRetryRunning — повторная проверка планировщика, когда полный обход уже
// идёт (спека «Периодический reconciliation-walk»: RunWalk вернул
// ErrWalkRunning — повторно проверять через час, второй обход не запускать).
const walkRetryRunning = time.Hour

// errWalkDeferred — обход не исполнен, а запланирован планировщиком (лимит
// 10 мин / окно пик-часов): requestWalk возвращает его вызывающим, решающим
// по нему (handleStarted оставляет хвостовой обход отложенным — состояние
// syncing сохраняется, события применяются).
var errWalkDeferred = errors.New("cfprovider: events: walk deferred by the scheduler")

// walkRequest — отложенный обход планировщика: слот один (новый момент
// перебивает старый, только если он раньше). ctx — контекст serve, которым
// исполнение проверяется при срабатывании таймера (горутина таймера не
// связана с вызывающим).
type walkRequest struct {
	ctx    context.Context
	need   WalkNeed
	reason WalkReason
	at     time.Time
	peak   bool // запрошен в окне пик-часов (peak_deferred строки журнала)
}

// eventsWalkState — состояние планировщика (поле Events.ws, нулевое значение
// готово к работе): единственный отложенный обход с таймером, счётчик
// начатых полных обходов и признак «канал уже был live» (исключение
// стартового обхода действует только до первого live — спека «Смена
// поколения полномочий» требует от authz учёта окна), признак исполненного
// отложенного хвостового обхода (сверка Run/handleStarted: исполнение
// происходит в горутине таймера, вне цикла Run).
type eventsWalkState struct {
	mu         sync.Mutex
	timer      *time.Timer
	pending    walkRequest
	hasPending bool
	started    int  // начатые полные обходы (исключение старта — до первого)
	everLive   bool // канал уже был live (исключение старта истекло)
	tailDone   bool // отложенный хвостовой обход исполнен
	// startupReason — причина долга первого вердикта старта с принятым
	// курсором (fix-cfapi-events-reconcile-schedule D3): фиксируется до
	// успешного завершения обхода, чтобы повторные WatchStarted печатали ту
	// же пару state+reason (после начатого, но не завершённого обхода
	// walkPending уже true — свежий расчёт дал бы walk-pending вместо
	// первоначальной причины).
	startupReason WalkReason
}

// requestWalk — планировщик обходов (design.md D13/D16, задача 8.1). Локальная
// часть сверки (NeedLocalScan) исполняется немедленно — листинг hub не
// запрашивается, лимит и окно пик-часов на неё не действуют. Полный обход:
// rate-limit — не более одного полного за WalkMinInterval на процесс (точка
// отсчёта — окончание предыдущего, lastFullWalkEnd), окно пик-часов — в окне
// автоматические обходы не запускаются. Запрошенный в лимите/окне обход
// переносится: момент = max(конец лимита, конец окна) + джиттер ≤30 мин для
// пик-окна, ровно конец лимита для чистого rate-limit (спека «Лимит
// частоты»: «обход запущен через 1 минуту»); строка журнала design.md D7
// (`resync reason=… scheduled_at=… peak_deferred=…` / `reconcile
// scheduled_at=…`). Первый полный обход до первого live (старт serve:
// no-cursor, degraded-recovery) — исключение: допускается немедленно, в том
// числе в окне (спека «Окно пик-часов»: «Старт в окне»). Повторный запрос
// ТОЙ ЖЕ причины не перезаказывает запланированный обход (повторные
// WatchStarted хвоста не плодят таймеры); запрос другой причины ставится в
// единственный слот, если его момент раньше (поздний reconciliation не
// отменяет более ранний resync/authz — design.md D16 «таймер один»).
// Возвращаемое значение: nil — обход исполнен; errWalkDeferred — запланирован
// (состояние syncing сохраняет вызывающий); прочая ошибка — отказ хука.
func (e *Events) requestWalk(ctx context.Context, need WalkNeed, reason WalkReason) error {
	if e.hooks.Walk == nil {
		return nil
	}
	if need != NeedFullWalk {
		return e.executeWalk(ctx, need, reason)
	}
	if pending, ok := e.wsPendingReason(); ok && pending == reason {
		return errWalkDeferred // тот же обход уже запланирован
	}
	now := e.nowFn()
	exempt := e.walkStartupExempt()
	peak := e.inPeakWindow(now)
	limitAt := time.Time{}
	if mi := e.walkMinInterval(); mi > 0 {
		if end := e.lastFullWalkEndTime(); !end.IsZero() {
			limitAt = end.Add(mi)
		}
	}
	var deferTo time.Time
	if !exempt {
		switch {
		case limitAt.After(now) && peak:
			// лимит и окно: max(конец лимита, конец окна) + джиттер (design.md D16)
			at := limitAt
			if pEnd := e.peakEndOfDay(now); pEnd.After(at) {
				at = pEnd
			}
			deferTo = at.Add(e.walkJitter())
		case limitAt.After(now):
			deferTo = limitAt // ровно конец лимита (спека «Лимит частоты»)
		case peak:
			deferTo = e.nextOutsidePeak(now) // конец окна того же дня + джиттер
		}
	}
	if deferTo.IsZero() || !deferTo.After(now) {
		return e.executeWalk(ctx, need, reason)
	}
	e.wsSchedule(walkRequest{ctx: ctx, need: need, reason: reason, at: deferTo, peak: peak},
		e.walkLogLine(reason, deferTo, peak))
	return errWalkDeferred
}

// executeWalk — исполнение обхода через хук (тело прежней requestWalk,
// задача 3.1): успешный полный обход запоминает момент окончания
// (lastFullWalkEnd) и перезаводит периодический обход (design.md D16:
// «таймер один, перекидывается по факту завершения»). ErrWalkRunning —
// занятость обхода, а не сбой: строка failed не пишется, решение о повторе —
// у планировщика; прочая ошибка — строка канала, решение о повторе — у
// вызывающего (повторный WatchStarted хвоста, degraded-эпизод).
// Полный обход (fix-cfapi-events-reconcile-schedule D2): перед хуком
// признак walk_pending принудительно на диск (обход, не завершённый до
// остановки процесса, повторяется на старте — правило равномерное для всех
// причин, включая периодический и authz: закрывает заодно обрыв authz-обхода,
// который иначе не повторился бы никогда); после успешного хука — отметка
// last_full_walk_at и снятый признак (отказ/отмена хука признак не снимает).
func (e *Events) executeWalk(ctx context.Context, need WalkNeed, reason WalkReason) error {
	if e.hooks.Walk == nil {
		return nil
	}
	if need == NeedFullWalk {
		e.wsCountStart()
		eventsWalksTotal.WithLabelValues(string(reason)).Inc() // design.md D19
		if err := e.cursor.MarkFullWalkStarted(); err != nil {
			logger.Warnf("events cursor: %v", err) // отказ записи — Warn, работа продолжается
		}
	}
	err := e.hooks.Walk(ctx, need, reason)
	if err != nil {
		if ctx.Err() != nil {
			return err // отмена serve — не сбой обхода (признак остаётся)
		}
		if errors.Is(err, ErrWalkRunning) {
			return err
		}
		logger.Warnf("[events] walk reason=%s failed", reason)
		return err
	}
	if need == NeedFullWalk {
		e.mu.Lock()
		end := e.nowFn()
		e.lastFullWalkEnd = end
		e.mu.Unlock()
		if err := e.cursor.MarkFullWalkDone(end); err != nil {
			logger.Warnf("events cursor: %v", err)
		}
		e.wsClearStartupReason() // долг закрыт успешным обходом — фиксация причины снята (D3)
		e.wsMarkTailDone()
		e.scheduleReconcile(ctx)
		// Отложенный планировщиком хвостовой обход завершён — канал live
		// (walk-done) не дожидаясь следующего WatchStarted (design.md D7:
		// syncing→live по завершении полного обхода; исполнение происходит в
		// горутине таймера, вне handleStarted). Причины — хвостовой цикл
		// resync и долг стартового обхода (reconcile-stale/walk-pending);
		// degraded-recovery состояние не меняет (спека «Деградация»:
		// degraded до появления стрима). Повтор той же пары в handleStarted
		// поглощается setState.
		switch reason {
		case WalkReasonNoCursor, WalkReasonCursorExpired, WalkReasonCursorInvalid,
			WalkReasonReconcileStale, WalkReasonWalkPending:
			if e.State() == EventsSyncing {
				e.setState(EventsLive, reasonWalkDone)
			}
		}
	}
	return nil
}

// scheduleReconcile — периодический reconciliation-обход (спека
// «Периодический reconciliation-walk»): через ReconcileInterval после
// окончания полного обхода + джиттер [0;30мин]. Вызывается по факту
// завершения полного обхода; слот планировщика один — wsSchedule перебивает
// только более ранним моментом, поэтому отложенный resync/authz не теряется,
// а его исполнение перезаведёт reconcile само.
func (e *Events) scheduleReconcile(ctx context.Context) {
	e.scheduleReconcileAt(ctx, e.nowFn())
}

// armReconcileFromMark — планирование периодического обхода от
// persisted-отметки (fix-cfapi-events-reconcile-schedule D4): старт со
// свежей отметкой ставит обход на last_full_walk_at + ReconcileInterval +
// джиттер, а не от «сейчас» — при любом старте полный обход выполняется не
// реже раза в ReconcileInterval + джиттер, считая по отметке. Вызывается
// только из handleStarted (ветка без долга обхода): при свежей отметке момент
// всегда в будущем, иначе сработала бы ветка reconcile-stale.
func (e *Events) armReconcileFromMark(ctx context.Context) {
	e.scheduleReconcileAt(ctx, e.cursor.FullWalkAt())
}

// scheduleReconcileAt — назначить периодический обход от базового момента
// base (сейчас — по завершении обхода, отметка — на старте со свежей
// отметкой): base + ReconcileInterval + джиттер [0;30мин]; момент в окне
// пик-часов — перенос на конец окна того же дня (+ джиттер, сценарий
// «Попадание в окно»; пока действует требование «Окно пик-часов» — их судьбу
// решает fix-cfapi-events-v02-semantics).
func (e *Events) scheduleReconcileAt(ctx context.Context, base time.Time) {
	at := base.Add(e.reconcileInterval()).Add(e.walkJitter())
	if e.inPeakWindow(at) { // пока действует требование «Окно пик-часов»
		at = e.peakEndOfDay(at).Add(e.walkJitter())
	}
	e.wsSchedule(walkRequest{ctx: ctx, need: NeedFullWalk, reason: WalkReasonScheduled24h, at: at},
		fmt.Sprintf("[events] reconcile scheduled_at=%s", at.UTC().Format(time.RFC3339)))
}

// wsRun — таймер планировщика сработал: исполнение отложенного обхода.
// ErrWalkRunning (обход уже идёт) — повторная проверка через час, второй
// обход не запускается (спека «Периодический reconciliation-walk»); прочая
// ошибка хука — хвостовой триггер повторится на следующем WatchStarted,
// reconcile перезаведётся по завершении очередного полного обхода.
func (e *Events) wsRun() {
	req, ok := e.wsTakePending()
	if !ok || req.ctx.Err() != nil {
		return
	}
	err := e.executeWalk(req.ctx, req.need, req.reason)
	if errors.Is(err, ErrWalkRunning) {
		at := e.nowFn().Add(walkRetryRunning)
		e.wsSchedule(walkRequest{ctx: req.ctx, need: req.need, reason: req.reason, at: at},
			e.walkLogLine(req.reason, at, false))
	}
}

// wsSchedule — поставить отложенный обход: слот один, новый момент перебивает
// старый только если он РАНЬШЕ (поздний reconciliation не отменяет
// отложенные resync/authz — design.md D16 «таймер один»); line != "" —
// строка журнала о планировании (design.md D7), пишется вне замка.
func (e *Events) wsSchedule(req walkRequest, line string) {
	e.ws.mu.Lock()
	if e.ws.hasPending && !req.at.Before(e.ws.pending.at) {
		e.ws.mu.Unlock()
		return // уже запланирован не позднее — не перебиваем
	}
	if e.ws.timer != nil {
		e.ws.timer.Stop()
	}
	e.ws.pending = req
	e.ws.hasPending = true
	d := req.at.Sub(e.nowFn())
	if d < 0 {
		d = 0
	}
	e.ws.timer = time.AfterFunc(d, e.wsRun)
	e.ws.mu.Unlock()
	if line != "" {
		logger.Info(line)
	}
}

// wsTakePending — забрать отложенный обход (вызывается таймером): слот
// освобождается до исполнения, чтобы решение о повторе ставило новый.
func (e *Events) wsTakePending() (walkRequest, bool) {
	e.ws.mu.Lock()
	defer e.ws.mu.Unlock()
	if !e.ws.hasPending {
		return walkRequest{}, false
	}
	req := e.ws.pending
	e.ws.pending = walkRequest{}
	e.ws.hasPending = false
	if e.ws.timer != nil {
		e.ws.timer.Stop() // уже сработал — no-op; на всякий случай снимаем
		e.ws.timer = nil
	}
	return req, true
}

// wsStop — остановить планировщик (возврат Run / Shutdown, задачи 8.1/9.1):
// таймер снят, отложенный обход забыт. Триггеры не теряются: хвостовой
// повторится на следующем WatchStarted, reconcile перезаводится по
// завершении очередного полного обхода.
func (e *Events) wsStop() {
	e.ws.mu.Lock()
	if e.ws.timer != nil {
		e.ws.timer.Stop()
		e.ws.timer = nil
	}
	e.ws.hasPending = false
	e.ws.mu.Unlock()
}

// wsPendingReason — причина уже запланированного обхода (повторный запрос
// той же причины не перезаказывает таймер); ok=false — слот свободен.
func (e *Events) wsPendingReason() (WalkReason, bool) {
	e.ws.mu.Lock()
	defer e.ws.mu.Unlock()
	return e.ws.pending.reason, e.ws.hasPending
}

// wsCountStart — полный обход начат (исключение стартового обхода действует
// только до первого).
func (e *Events) wsCountStart() {
	e.ws.mu.Lock()
	e.ws.started++
	e.ws.mu.Unlock()
}

// wsMarkTailDone — обход исполнен планировщиком (в горутине таймера);
// handleStarted потребляет признак и переводит канал в live (walk-done).
func (e *Events) wsMarkTailDone() {
	e.ws.mu.Lock()
	e.ws.tailDone = true
	e.ws.mu.Unlock()
}

// wsTailDone — отложенный хвостовой обход исполнен; признак потребляется
// (true возвращается один раз).
func (e *Events) wsTailDone() bool {
	e.ws.mu.Lock()
	done := e.ws.tailDone
	e.ws.tailDone = false
	e.ws.mu.Unlock()
	return done
}

// wsFixStartupReason — причина долга стартового вердикта (fix-cfapi-events-
// reconcile-schedule D3): первый вердикт фиксирует её в eventsWalkState
// (startupReason) до успешного завершения обхода — повторные WatchStarted
// печатают ту же пару state+reason, хотя walkPending после начатого обхода
// уже true и свежий расчёт дал бы walk-pending.
func (e *Events) wsFixStartupReason(reason WalkReason) WalkReason {
	e.ws.mu.Lock()
	defer e.ws.mu.Unlock()
	if e.ws.startupReason == "" {
		e.ws.startupReason = reason
	}
	return e.ws.startupReason
}

// wsClearStartupReason — успешный полный обход закрыл долг: фиксация причины
// снята, следующий долг (если будет) фиксирует свою.
func (e *Events) wsClearStartupReason() {
	e.ws.mu.Lock()
	e.ws.startupReason = ""
	e.ws.mu.Unlock()
}

// wsMarkLive — канал был live (setState): исключение стартового обхода
// истекает — дальнейшие обходы соблюдают лимит и окно (спека «Смена
// поколения полномочий» для authz).
func (e *Events) wsMarkLive() {
	e.ws.mu.Lock()
	e.ws.everLive = true
	e.ws.mu.Unlock()
}

// wsResetTail — новый хвостовой эпизод (курсор отклонён/отвергнут): признак
// исполненного хвостового обхода предыдущего эпизода сброшен.
func (e *Events) wsResetTail() {
	e.ws.mu.Lock()
	e.ws.tailDone = false
	e.ws.mu.Unlock()
}

// walkStartupExempt — исключение стартового обхода (design.md D16: «стартовый
// обход при запуске — исключение», спека «Окно пик-часов»: «Старт в окне»):
// первый полный обход процесса, пока канал ни разу не был live.
func (e *Events) walkStartupExempt() bool {
	e.ws.mu.Lock()
	defer e.ws.mu.Unlock()
	return e.ws.started == 0 && !e.ws.everLive
}

// pendingWalk — отложенный обход планировщика (диагностика и тесты задачи
// 8.1): причина, момент исполнения, признак peak-переноса; ok=false —
// ничего не запланировано.
func (e *Events) pendingWalk() (reason WalkReason, at time.Time, peak, ok bool) {
	e.ws.mu.Lock()
	defer e.ws.mu.Unlock()
	return e.ws.pending.reason, e.ws.pending.at, e.ws.pending.peak, e.ws.hasPending
}

// lastFullWalkEndTime — момент окончания последнего полного обхода
// (rate-limit, design.md D16); нулевое — полных обходов ещё не было.
func (e *Events) lastFullWalkEndTime() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lastFullWalkEnd
}

// walkLogLine — строка планирования обхода (design.md D7): reconcile — для
// периодического обхода (только момент), resync — для повторных синхронизаций
// и authz (причина + peak_deferred). RFC3339 UTC, без путей и курсоров.
func (e *Events) walkLogLine(reason WalkReason, at time.Time, peak bool) string {
	if reason == WalkReasonScheduled24h {
		return fmt.Sprintf("[events] reconcile scheduled_at=%s", at.UTC().Format(time.RFC3339))
	}
	return fmt.Sprintf("[events] resync reason=%s scheduled_at=%s peak_deferred=%t",
		reason, at.UTC().Format(time.RFC3339), peak)
}

// inPeakWindow — окно пик-часов для момента t (design.md D16): UTC независимо
// от локальной зоны, понедельник–пятница, [PeakStartUTC; PeakEndUTC);
// неположительные границы конфига лечатся константами по умолчанию.
func (e *Events) inPeakWindow(t time.Time) bool {
	u := t.UTC()
	if wd := u.Weekday(); wd == time.Saturday || wd == time.Sunday {
		return false
	}
	s := u.Hour()*3600 + u.Minute()*60 + u.Second()
	start, end := e.peakBounds()
	return s >= start && s < end
}

// nextOutsidePeak — ближайший момент вне окна (design.md D16): сегодня
// 10:00:00 UTC + джиттер [0;30мин]; если момент не позже now — сейчас
// (вызывающий проверит лимит: исполнение без отсрочки проходит requestWalk).
func (e *Events) nextOutsidePeak(now time.Time) time.Time {
	at := e.peakEndOfDay(now).Add(e.walkJitter())
	if !at.After(now) {
		return now
	}
	return at
}

// peakEndOfDay — конец окна пик-часов дня момента t (перенос «на конец окна
// того же дня» — design.md D16).
func (e *Events) peakEndOfDay(t time.Time) time.Time {
	_, end := e.peakBounds()
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC).
		Add(time.Duration(end) * time.Second)
}

// peakBounds — границы окна в секундах от полуночи UTC (P-значения; у
// DefaultEventsConfig это peakStartUTC/peakEndUTC).
func (e *Events) peakBounds() (start, end int) {
	start, end = e.cfg.PeakStartUTC, e.cfg.PeakEndUTC
	if start <= 0 {
		start = peakStartUTC
	}
	if end <= 0 {
		end = peakEndUTC
	}
	return start, end
}

// walkMinInterval — минимальный интервал между полными обходами
// (P-значение); неположительное лечится дефолтом (конвенция Run).
func (e *Events) walkMinInterval() time.Duration {
	if e.cfg.WalkMinInterval <= 0 {
		return DefaultEventsConfig().WalkMinInterval
	}
	return e.cfg.WalkMinInterval
}

// reconcileInterval — период периодического обхода (P-значение);
// неположительное лечится дефолтом.
func (e *Events) reconcileInterval() time.Duration {
	if e.cfg.ReconcileInterval <= 0 {
		return DefaultEventsConfig().ReconcileInterval
	}
	return e.cfg.ReconcileInterval
}

// walkJitter — джиттер планирования [0; ReconcileJitter] (30 мин по
// умолчанию); неположительное лечится дефолтом.
func (e *Events) walkJitter() time.Duration {
	j := e.cfg.ReconcileJitter
	if j <= 0 {
		j = DefaultEventsConfig().ReconcileJitter
	}
	return time.Duration(rand.Int63n(int64(j) + 1))
}
