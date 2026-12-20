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

// Фоновый walk hub (design.md D6, такт 2; задачи 2.7–2.11): после маркера
// готовности — обход всего backend в ширину (FIFO, пул из 4 воркеров),
// создание плейсхолдеров всех уровней примитивом populateDirectory
// (placeholders.go). Старт — StartWalk из serve после маркера (PoC-путь,
// design.md D13) или RunWalk из подписчика событий; локальная часть сверки
// при включённой подписке — RunLocalScan без запросов листинга hub (задачи
// 6.1/7.1, design.md D14). Остановка — отмена ctx или Stop: воркеры
// дорабатывают текущий каталог, журнал сброшен, в логе `walk cancelled:`
// (ровно одна строка), затем disconnect.
//
// Логика walk не зависит от pkg/cfapi напрямую — backend и создание идут
// через интерфейсы backendLister/placeholderStore, локальное перечисление
// через localLister: юнит-тесты работают на подменных реализациях без
// cldapi.dll (инвариант «Движок проверяется без CfAPI»).
package cfprovider

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
)

// walkWorkers — размер пула воркеров BFS (design.md D6.3).
const walkWorkers = 4

// permanentListError — явный маркер перманентной ошибки листинга: поддерево
// пропускается без повторов (design.md D6.6).
type permanentListError struct{ err error }

func (e *permanentListError) Error() string { return e.err.Error() }

func (e *permanentListError) Unwrap() error { return e.err }

// permanentListErrnos — errno-аналоги «4xx» для листинга (design.md D6.6:
// классификации HTTP-кодов в hub-клиенте нет — перманентные только 4xx).
// На Windows syscall.ENOENT/ENOTDIR равны ERROR_FILE_NOT_FOUND/
// ERROR_PATH_NOT_FOUND (zerrors_windows.go); EACCES/EPERM/EINVAL —
// прикладные значения syscall, которые возвращают слои meta/fs; Errno(5) —
// OS-код ERROR_ACCESS_DENIED. Всё прочее (сеть, таймауты, EIO) —
// транзиентное.
var permanentListErrnos = map[syscall.Errno]bool{
	syscall.ENOENT:   true, // каталога нет (аналог 404)
	syscall.ENOTDIR:  true, // путь — не каталог (аналог 400)
	syscall.EACCES:   true, // отказ доступа (аналог 403)
	syscall.EPERM:    true,
	syscall.EINVAL:   true,
	syscall.Errno(5): true, // ERROR_ACCESS_DENIED (OS-код)
}

type listErrorKind int

const (
	listTransient listErrorKind = iota
	listPermanent
)

// classifyListError — транзиентная/перманентная ошибка листинга (design.md
// D6.6): транзиентные — retry backoff без ограничения; перманентные — Warn,
// failed++, поддерево пропускается.
func classifyListError(err error) listErrorKind {
	var pl *permanentListError
	if errors.As(err, &pl) {
		return listPermanent
	}
	var eno syscall.Errno
	if errors.As(err, &eno) && permanentListErrnos[eno] {
		return listPermanent
	}
	return listTransient
}

// walkStats — счётчики прогресса walk (формат design.md D6.8:
// `walk: dirs=%d files=%d skipped=%d conflicts=%d failed=%d pending=%d elapsed=%s`).
type walkStats struct {
	mu        sync.Mutex
	dirs      int           // каталогов обработано
	files     int           // создано плейсхолдеров-файлов
	skipped   int           // existing: по индексу + восстановленные + усыновлённые + ALREADY_EXISTS
	adopted   int           // усыновлено по идентичности (подмножество skipped; строка `walk adopt:`)
	conflicts int           // конфликтов (одноимённые локальные записи с чужой/недоказанной идентичностью)
	failed    int           // каталогов с перманентной ошибкой листинга (поддеревья)
	fresh     freshCounters // сверка свежести (строка `walk fresh:` при ненулевой сумме)
	startedAt time.Time
}

func (s *walkStats) record(res *dirPopulation) {
	s.mu.Lock()
	s.dirs++
	s.files += res.createdFiles
	s.skipped += res.skipped
	s.adopted += res.adopted // усыновлённые учитываются и в skipped (спека «Плейсхолдеры из метаданных hub»)
	s.conflicts += res.conflicts
	s.failed += res.failedEntries // записи с отказом create-примитива (design.md D6.4)
	s.fresh.add(res.fresh)
	s.mu.Unlock()
}

func (s *walkStats) fail() {
	s.mu.Lock()
	s.failed++
	s.mu.Unlock()
}

// logAdopted — строка `walk adopt: entries=%d` (Info, только при
// ненулевом числе усыновлений; fix-cfapi-followups A1, спека
// «Усыновление синхронизированного плейсхолдера»). Усыновлённые записи уже
// учтены в skipped строки `walk:` — формат её байт-в-байт прежний.
func (s *walkStats) logAdopted() {
	s.mu.Lock()
	adopted := s.adopted
	s.mu.Unlock()
	if adopted > 0 {
		logger.Infof("walk adopt: entries=%d", adopted)
	}
}

// logFresh — строка `walk fresh: revalidated=%d queued-upload=%d readonly=%d
// pinned=%d ambiguous=%d out-of-sync=%d upload-pending=%d` (Info, только при
// ненулевой сумме; fix-cfapi-followups A2, спека «Сверка при старте»).
// upload-pending — пропуски ревалидации из-за незавершённой выгрузки пути
// (change fix-cfapi-replay-idempotency, задача 6.2). Рестарт без изменений
// не выводит строку: equal не увеличивает ни одного счётчика.
func (s *walkStats) logFresh() {
	s.mu.Lock()
	f := s.fresh
	s.mu.Unlock()
	if f.total() > 0 {
		logger.Infof("walk fresh: revalidated=%d queued-upload=%d readonly=%d pinned=%d ambiguous=%d out-of-sync=%d upload-pending=%d",
			f.revalidated, f.queuedUpload, f.readonly, f.pinned, f.ambiguous, f.outOfSync, f.uploadPending)
	}
}

// logf — строка лога walk: prefix — `walk:`, `walk complete:` или
// `walk cancelled:`; pending — очередь + каталоги в работе; elapsed — от
// старта walk.
func (s *walkStats) logf(prefix string, pending int) {
	s.mu.Lock()
	dirs, files, skipped, conflicts, failed := s.dirs, s.files, s.skipped, s.conflicts, s.failed
	startedAt := s.startedAt
	s.mu.Unlock()
	logger.Infof("%s dirs=%d files=%d skipped=%d conflicts=%d failed=%d pending=%d elapsed=%s",
		prefix, dirs, files, skipped, conflicts, failed, pending, time.Since(startedAt).Truncate(time.Millisecond))
}

// walkQueue — FIFO очередь BFS (design.md D6.3) с учётом каталогов в
// работе: `walk complete` — только когда очередь пуста и ничего не
// обрабатывается и не повторяется (design.md D6, шаг 8). Каждый каталог
// ставится в очередь ровно одним родителем; конфликт-каталоги не ставятся.
type walkQueue struct {
	mu       sync.Mutex
	notEmpty sync.Cond
	idleCh   chan struct{} // ёмкость 1: сигнал «очередь пуста и ничего в работе»
	items    []string
	inFlight int
	closing  bool // остановка: pop возвращает false, постановки игнорируются
}

func newWalkQueue() *walkQueue {
	q := &walkQueue{idleCh: make(chan struct{}, 1)}
	q.notEmpty.L = &q.mu
	return q
}

func (q *walkQueue) pushAll(dirs []string) {
	if len(dirs) == 0 {
		return
	}
	q.mu.Lock()
	if !q.closing {
		q.items = append(q.items, dirs...)
		// Ждущие в pop воркеры видят новые элементы (cond-протокол очереди).
		q.notEmpty.Broadcast()
	}
	q.mu.Unlock()
}

// pop блокируется до элемента; false — очередь закрыта (остановка walk).
func (q *walkQueue) pop() (string, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for {
		if q.closing {
			return "", false
		}
		if len(q.items) > 0 {
			dir := q.items[0]
			q.items = q.items[1:]
			q.inFlight++
			return dir, true
		}
		q.notEmpty.Wait()
	}
}

// finish отмечает каталог обработанным (его дети уже поставлены); при
// переходе в простое сигналит координатору.
func (q *walkQueue) finish() {
	q.mu.Lock()
	q.inFlight--
	idle := !q.closing && q.inFlight == 0 && len(q.items) == 0
	q.mu.Unlock()
	if idle {
		select {
		case q.idleCh <- struct{}{}:
		default:
		}
	}
}

// close — остановка: заблокированные pop выходят, новые постановки
// игнорируются; каталоги в работе дорабатываются (design.md D6, шаг 9).
func (q *walkQueue) close() {
	q.mu.Lock()
	q.closing = true
	q.mu.Unlock()
	q.notEmpty.Broadcast()
}

// pending — осталось обработать: очередь + каталоги в работе/повторе.
func (q *walkQueue) pending() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items) + q.inFlight
}

func (q *walkQueue) idle() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return !q.closing && q.inFlight == 0 && len(q.items) == 0
}

// ErrWalkRunning — второй параллельный полный обход (design.md D14,
// задача 6.1): RunWalk возвращает её, не запуская BFS, если другой обход
// выполняется.
var ErrWalkRunning = errors.New("cfprovider: walk is already running")

// walkTouchDisabled — значение снимка журнала касаний «журнал не активен»
// (design.md D15, задача 7.1): TouchedSince сравнивает seq > since — ни
// один seq не превышает максимум, мутации не пропускаются. Валидный снимок
// «любое касание после старта обхода» — 0.
const walkTouchDisabled = ^uint64(0)

// walkSkipTouched — гейт журнала касаний (design.md D15, задача 7.1):
// true — путь записи или один из её родительских каталогов мутирован
// применителем после старта обхода (снимок walkTouchSince), мутация walk по
// записи пропускается, счётчик walk_skipped_touched увеличен. Вне обхода и
// при выключенной подписке (events == nil) — false: прежнее поведение.
func (p *Provider) walkSkipTouched(rel string) bool {
	p.walkMu.Lock()
	since := p.walkTouchSince
	p.walkMu.Unlock()
	if since == walkTouchDisabled || p.events == nil {
		return false
	}
	if !p.events.touchedSince(rel, since) {
		return false
	}
	p.events.incCounter(cntWalkSkippedTouched)
	eventsWalkSkipped.Inc() // cfapi_events_walk_skipped_touched_total (задача 9.1)
	logger.Debugf("walk %s: touched by the applier since walk start; mutation skipped", rel)
	return true
}

// walkScanWaitTick — шаг ожидания завершения локального скана перед
// стартом обхода (ревью M5): скан уступает между каталогами по флагу
// walkPending (голодание невозможно — скан уступает; зависший скан —
// отказ старта обхода без блокировки).
const walkScanWaitTick = 20 * time.Millisecond

// DefaultWalkScanWaitBudget — бюджет ожидания уступки скана по умолчанию
// (единая точка правды для New и ревью финал: поле injectable — тесты).
const DefaultWalkScanWaitBudget = 30 * time.Second

// beginWalk — захват слота обхода с эксклюзивностью против локального скана
// (инвариант 3 design: обход и скан НИКОГДА не выполняются одновременно;
// walkTouchSince не изменяется под живым обходом). false — слот не получен;
// why — причина (для ErrWalkRunning вызывающего, ревью финал NIT).
//
// walkPending — только СИГНАЛ УСТУПКИ и чистится на КАЖДОМ выходе без
// слота (бюджет/отмена/другой обход) и в зачистке скана (ревью финал M1):
// залежавшийся флаг рвал бы каждый следующий скан на первой итерации.
// Пока beginWalk ждёт в цикле, запрос обхода не теряется: скан завершился —
// следующий тик захватывает слот; истёк бюджет — запрос сброшен вместе с
// флагом, повтор за вызывающим (планировщик обходов ретраит ErrWalkRunning).
func (p *Provider) beginWalk(ctx context.Context) (bool, string) {
	deadline := time.Now().Add(p.walkScanWaitBudget)
	for {
		p.mu.Lock()
		if p.walkRunning {
			p.mu.Unlock()
			p.clearWalkPending()
			return false, "another walk is running"
		}
		if !p.localScanRunning {
			p.walkPending = false
			p.walkRunning = true
			p.mu.Unlock()
			return true, ""
		}
		// Живой скан: запрос уступки и ожидание между каталогами.
		p.walkPending = true
		p.mu.Unlock()
		if time.Now().After(deadline) {
			logger.Warnf("walk start: local scan did not yield in %s; walk deferred to the scheduler retry", p.walkScanWaitBudget)
			p.clearWalkPending()
			return false, fmt.Sprintf("local scan did not yield within %s", p.walkScanWaitBudget)
		}
		if !sleepCtx(ctx, p.stopChan(), walkScanWaitTick) {
			p.clearWalkPending()
			return false, "cancelled or stopped while waiting for the local scan"
		}
	}
}

// clearWalkPending — сигнал уступки снят (любой выход beginWalk без слота
// и зачистка скана; ревью финал M1: флаг не залипает).
func (p *Provider) clearWalkPending() {
	p.mu.Lock()
	p.walkPending = false
	p.mu.Unlock()
}

// walkPendingFlag — запрошен ли обход (скан проверяет между каталогами).
func (p *Provider) walkPendingFlag() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.walkPending
}

// StartWalk запускает фоновый walk hub (design.md D6, такт 2) — вызывается
// из serve после маркера готовности; стартовая очередь — подкаталоги
// верхнего уровня, найденные populateTopLevel. `walk complete:`/
// `walk cancelled:` — ровно одна строка на запуск. Повторный вызов и вызов
// на остановленном провайдере второй walk не создают: false. PoC-путь
// без изменений: тело BFS — общий walkCore (design.md D14, задача 6.1),
// при выключенной подписке его поведение не отличается от прежнего
// координатора (runWalk).
func (p *Provider) StartWalk(ctx context.Context) bool {
	p.mu.Lock()
	if !p.running || p.walkStarted {
		p.mu.Unlock()
		return false
	}
	p.walkStarted = true
	p.mu.Unlock()
	if !p.hasDataPath() {
		// Режим этапа 1 (без data path): наполнения нет, walk не для чего.
		p.walkMu.Lock()
		p.walkStarted = false
		p.walkMu.Unlock()
		return false
	}
	initial := p.takeRootSubdirs()
	logger.Debugf("walk queued %d top-level directories", len(initial))
	// Эксклюзивность с обходом (design.md D14) и со сканом (ревью M5):
	// beginWalk ждёт уступки живого скана, второй параллельный обход не
	// начинается.
	acquired, why := p.beginWalk(ctx)
	if !acquired {
		p.walkMu.Lock()
		p.walkStarted = false
		p.walkMu.Unlock()
		logger.Debugf("walk %s: not started: %s", p.root, why)
		return false
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		defer func() {
			p.mu.Lock()
			p.walkRunning = false
			p.mu.Unlock()
		}()
		p.walkCore(ctx, WalkReasonStartup, initial)
	}()
	return true
}

// RunWalk — полный обход hub (design.md D14, задача 6.1): реентерабельный
// (вызов после завершения предыдущего запускает новый обход), эксклюзивный
// (второй параллельный вызов возвращает ErrWalkRunning без запуска BFS),
// возвращается по завершении BFS, отменяется через ctx или остановку
// провайдера. Точка входа подписчика событий (walkHook NeedFullWalk,
// design.md D13); при выключенной подписке BFS тот же, что у StartWalk.
// Стартовая очередь — корень: верхний уровень заселён populateTopLevel до
// маркера готовности, BFS достраивает глубину из листингов каталогов.
// Причина обхода для метрик планировщика — у вызывающего (design.md D16);
// здесь — нейтральный startup.
func (p *Provider) RunWalk(ctx context.Context) error {
	acquired, why := p.beginWalk(ctx)
	if !acquired {
		// Обёртка с причиной (ревью финал NIT): errors.Is(ErrWalkRunning)
		// для планировщика сохранён.
		return fmt.Errorf("%w: %s", ErrWalkRunning, why)
	}
	defer func() {
		p.mu.Lock()
		p.walkRunning = false
		p.mu.Unlock()
	}()
	p.walkCore(ctx, WalkReasonStartup, []string{"/"})
	return ctx.Err()
}

// walkCore — тело BFS, общее для всех точек входа обхода (design.md D14,
// задача 6.1): те же 4 воркера, тот же инвариант безопасного создания
// («имя было в перечислении и исчезло» — placeholders.go classifyOccupied),
// те же счётчики и строки журнала. Поверх BFS — журнал касаний (design.md
// D15, задача 7.1): при включённой подписке переполнение журнала отменяет
// текущую попытку и перезапускает обход — не более 2 перезапусков за
// процесс (events.claimTouchRestart), далее — без журнала касаний, Warn и
// счётчик. reason — причина обхода (строки Warn и метрики подписчика).
func (p *Provider) walkCore(ctx context.Context, reason WalkReason, initial []string) {
	for {
		useTouch := p.events.touchJournalActive()
		overflowed, external := p.walkCoreOnce(ctx, initial, useTouch)
		if external || !overflowed {
			return
		}
		p.events.incCounter(cntWalkTouchOverflow)
		if !p.events.claimTouchRestart() {
			// Бюджет перезапусков исчерпан: этот обход и дальнейшие идут без
			// журнала касаний (touchJournalActive false — design.md D15).
			logger.Warnf("[events] walk touch journal overflow; continuing without touch journal (reason=%s)", reason)
			p.walkCoreOnce(ctx, initial, false)
			return
		}
		logger.Warnf("[events] walk touch journal overflow; restarting walk (reason=%s)", reason)
	}
}

// walkCoreOnce — одна попытка BFS walkCore: прежний координатор runWalk
// (пул воркеров BFS, прогресс не чаще раза в 5с, `walk complete:` ровно
// один раз при опустошении очереди; при отмене — воркеры дорабатывают
// текущие каталоги, `walk cancelled:`; design.md D6, шаги 5–9) плюс журнал
// касаний (design.md D15, задача 7.1): при useTouch — снимок seq в
// walkTouchSince, включение записи применителя до возврата, отмена попытки
// изнутри при переполнении (cancelRun — ctx вызывающего не задет).
// Возвращает: overflowed — журнал касаний сообщил переполнение; external —
// отмена снаружи (ctx или остановка провайдера). q.closing выставляет
// только координатор — сигнал idleCh внутри цикла всегда означает честное
// опустошение.
func (p *Provider) walkCoreOnce(ctx context.Context, initial []string, useTouch bool) (overflowed, external bool) {
	stats := &walkStats{startedAt: time.Now()}
	q := newWalkQueue()
	// Снимок канала остановки на весь walk (паттерн воркеров наполнения,
	// provider.go): Stop закрывает канал — координатор завершается;
	// захваченный закрытый канал читаем навсегда, select не зависает.
	// nil-снимок (walk вне Start — юнит-тесты логики) в select не участвует.
	stop := p.stopChan()
	q.pushAll(initial)
	// Пустая стартовая очередь (верхний уровень без каталогов) — сразу
	// «complete».
	if q.idle() {
		select {
		case q.idleCh <- struct{}{}:
		default:
		}
	}
	// Журнал касаний (design.md D15, задача 7.1): пока идёт BFS, применитель
	// пишет мутированные пути; воркеры сверяют снимок seq перед мутациями
	// (walkSkipTouched). Вне обхода снимок остаётся выключенным.
	var ev *Events
	if useTouch {
		ev = p.events
		p.walkMu.Lock()
		p.walkTouchSince = ev.beginTouchWalk()
		p.walkMu.Unlock()
		defer func() {
			p.walkMu.Lock()
			p.walkTouchSince = walkTouchDisabled
			p.walkMu.Unlock()
			ev.endTouchWalk()
		}()
	}
	// Внутренняя отмена попытки: переполнение журнала касаний отменяет
	// текущий BFS (перезапуск — у walkCore), ctx вызывающего не задевается.
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	var workers sync.WaitGroup
	for i := 0; i < walkWorkers; i++ {
		workers.Add(1)
		p.wg.Add(1)
		go func() {
			defer workers.Done()
			defer p.wg.Done()
			p.walkWorker(runCtx, stop, q, stats)
		}()
	}
	progress := time.NewTicker(p.walkProgressInterval)
	defer progress.Stop()
	complete := false
	cancelled := false
	for !complete && !cancelled {
		select {
		case <-runCtx.Done():
			cancelled = true
		case <-stop:
			cancelled = true
		case <-q.idleCh:
			// Очередь пуста и ничего в работе (design.md D6, шаг 8).
			complete = true
		case <-progress.C:
			if ev != nil && ev.touchOverflowed() {
				// Переполнение журнала касаний: текущая попытка отменяется и
				// перезапускается с новым снимком (design.md D15, задача 7.1).
				cancelRun()
				continue
			}
			if !q.idle() {
				stats.logf("walk:", q.pending())
			}
		}
	}
	// Остановка: воркеры дорабатывают текущие каталоги (pop в закрытой
	// очереди возвращает false), журнал к этому моменту сброшен порциями.
	q.close()
	workers.Wait()
	// Ровно одна финальная строка (design.md D6.8): остановка — cancelled,
	// честное опустошение — complete. Усыновления и сверка свежести —
	// отдельными строками с префиксами `walk adopt:`/`walk fresh:` (в
	// формат `walk:` не входят).
	if cancelled || ctx.Err() != nil {
		stats.logf("walk cancelled:", q.pending())
		stats.logAdopted()
		stats.logFresh()
	} else {
		stats.logf("walk complete:", q.pending())
		stats.logAdopted()
		stats.logFresh()
	}
	return ev != nil && ev.touchOverflowed(), ctx.Err() != nil || stopClosed(stop)
}

// runWalk — прежний координатор walk без журнала касаний: PoC-путь тестов
// логики BFS (walk_test.go). Поведение байт-в-байт как до выноса walkCore
// (design.md D14, задача 6.1): без подписки событий walkCoreOnce — тот же
// поток.
func (p *Provider) runWalk(ctx context.Context, initial []string) {
	_, _ = p.walkCoreOnce(ctx, initial, false)
}

// walkWorker — воркер пула BFS: каталог из очереди → рабочий цикл → дети в
// очередь → отметка обработки (design.md D6, шаг 6). stop — снимок канала
// остановки координатора (см. walkCoreOnce).
func (p *Provider) walkWorker(ctx context.Context, stop chan struct{}, q *walkQueue, stats *walkStats) {
	for {
		dir, ok := q.pop()
		if !ok {
			return
		}
		children := p.walkOne(ctx, stop, stats, dir)
		q.pushAll(children)
		q.finish()
	}
}

// stopClosed — остановлен ли walk по снятому каналу: закрытый канал — да;
// nil (юнит-тесты логики, walk вне Start) — нет.
func stopClosed(stop chan struct{}) bool {
	if stop == nil {
		return false
	}
	select {
	case <-stop:
		return true
	default:
		return false
	}
}

// walkOne — рабочий цикл каталога D (design.md D6, шаги 6.1–6.6): листинг с
// retry (транзиентные — backoff, перманентные — Warn+failed, поддерево
// пропускается), примитив наполнения, один Warn на конфликт-каталог,
// счётчики. Возвращает подкаталоги к обходу.
func (p *Provider) walkOne(ctx context.Context, stop chan struct{}, stats *walkStats, dir string) []string {
	entries, err := p.listDirWalk(ctx, stop, dir)
	if err != nil {
		// Остановка — не «сбой листинга» (финальную строку логирует
		// координатор); перманентная — Warn, failed++, поддерево
		// пропускается (design.md D6.6).
		if ctx.Err() == nil && !stopClosed(stop) {
			stats.fail()
			logger.Warnf("walk failed: %s: %v (subtree skipped)", dir, err)
		}
		return nil
	}
	res := populateDirectory(ctx, p, dir, entries)
	if res.conflicts > 0 {
		// Один Warn на каталог (design.md D6.8), до 10 примеров имён.
		logger.Warnf("walk conflict: %s: skipped %d hub entries, e.g. %v", dir, res.conflicts, res.conflictExamples)
	}
	stats.record(res)
	return res.subdirs
}

// listDirWalk — листинг каталога для walk (design.md D6.6): транзиентная
// ошибка — backoff p.walkRetryDelay → p.walkRetryMax без ограничения;
// перманентная — сразу наружу (поддерево пропускается). Отмена ctx или
// остановка провайдера (закрытый stop) прерывают ожидание.
func (p *Provider) listDirWalk(ctx context.Context, stop chan struct{}, dir string) ([]BackendEntry, error) {
	delay := p.walkRetryDelay
	for attempt := 1; ; attempt++ {
		entries, err := p.backend.List(ctx, dir)
		if err == nil {
			return entries, nil
		}
		if classifyListError(err) == listPermanent {
			return nil, err
		}
		if ctx.Err() != nil || stopClosed(stop) {
			return nil, err
		}
		logger.Debugf("walk %s: transient list error (attempt %d): %v; retrying in %s", dir, attempt, err, delay)
		if !sleepCtx(ctx, stop, delay) {
			return nil, err
		}
		delay *= 2
		if delay > p.walkRetryMax {
			delay = p.walkRetryMax
		}
	}
}

// RunLocalScan — локальная часть сверки при старте (design.md D13, задача
// 6.1; причина прохода — startup): эксклюзивность и телометрия — в
// runLocalScan (change fix-cfapi-write-meta-create, задача 3.3). Хук
// walkHook подписчика (NeedLocalScan) вызывает её один раз на старт.
func (p *Provider) RunLocalScan(ctx context.Context) error {
	return p.runLocalScan(ctx, "startup")
}

// runLocalScan — один проход локальной части сверки (change
// fix-cfapi-write-meta-create, задача 3.3): перечисление локальных
// каталогов sync root; запросы листинга hub — только классификатором
// plain-файлов вне индекса (по одному на каталог с таким файлом). Те же
// хелперы, что walk (localLister, STANDARD-классификация, reconcile-очереди
// queueUpload/journalAdd); источник — диск, а не листинг. Эксклюзивность:
// второй параллельный вызов/скан цикла — Debug и nil без обхода и без
// строки итога (спека «Параллельный вызов»); walkRunning — тот же слот
// (инвариант «журнал касаний не делится»). Итог — ровно одна строка INFO
// `local scan:` (спека «Строка итога локального скана»); unproven > 0 —
// повтор с причиной unproven-retry, пока счётчик подряд проходов меньше
// localRescanUnprovenMax, иначе — только периодический скан. --read-only
// отключает проход целиком (спека «Режим без записи»). Поверх скана —
// журнал касаний (fix-cfapi-events-echo-identity D4): тот же wrap, что
// walkCore — применитель пишет мутированные пути, localScanDir гейтит
// постановки очередей (walkSkipTouched), иначе очередь удаления читала бы
// промежуточное состояние мутации применителя («файл снят, индекс ещё нет»).
func (p *Provider) runLocalScan(ctx context.Context, reason string) error {
	if !p.hasDataPath() {
		return nil // режим этапа 1: сверять нечего
	}
	if p.readOnly {
		logger.Debugf("local scan %s: skipped: read-only mode", reason)
		return nil
	}
	p.mu.Lock()
	if p.walkRunning || p.localScanRunning {
		p.mu.Unlock()
		logger.Debugf("local scan %s: skipped, walk or another local scan is running", reason)
		return nil
	}
	p.localScanRunning = true
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.localScanRunning = false
		// Сигнал уступки чистится зачисткой скана (ревью финал M1): флаг,
		// взведённый beginWalk'ом дождавшегося бюджетом/отмены, не рвёт
		// следующие сканы. Обход, ещё ждущий в своём цикле, не теряется —
		// он захватывает слот по факту localScanRunning == false.
		p.walkPending = false
		p.mu.Unlock()
	}()
	// Журнал касаний (fix-cfapi-events-echo-identity D4): тот же wrap, что
	// в walkCore — снимок seq в walkTouchSince, включение записи применителя
	// до возврата. Вне скана снимок остаётся выключенным.
	var ev *Events
	if p.events.touchJournalActive() {
		ev = p.events
		p.walkMu.Lock()
		p.walkTouchSince = ev.beginTouchWalk()
		p.walkMu.Unlock()
		defer func() {
			p.walkMu.Lock()
			p.walkTouchSince = walkTouchDisabled
			p.walkMu.Unlock()
			ev.endTouchWalk()
		}()
	}
	dirs := []string{"/"}
	// Остановка — снятие канала провайдера так же, как отмена ctx
	// (change fix-cfapi-write-meta-create, ревью M3): закрытие stop посреди
	// скана при живом ctx прерывает проход между каталогами.
	stop := p.stopChan()
	stats := &localScanStats{startedAt: time.Now()}
	for len(dirs) > 0 {
		if ctx.Err() != nil || stopClosed(stop) {
			break // спуск прерван между каталогами (остановка провайдера/ctx)
		}
		if p.walkPendingFlag() {
			// Уступка запрошенному обходу (ревью M5): оставшиеся каталоги —
			// следующий проход; полноту покрывает сам обход (populateDirectory
			// + reconcileDir) либо очередной периодический скан.
			logger.Debugf("local scan %s: yielding to a requested walk", reason)
			break
		}
		dir := dirs[0]
		dirs = dirs[1:]
		names, err := p.local.ListNames(localJoin(p.root, dir))
		if err != nil {
			// Каталог не читается — записи не классифицируются и очередь
			// удаления по нему не запускается (перечисленных каталогов нет).
			logger.Warnf("local scan %s: list: %v", dir, err)
			continue
		}
		p.localScanDir(ctx, dir, names, &dirs, stats)
	}
	// Итог прохода — ровно одна строка (даже при отмене: пройденное видно).
	stats.log(reason)
	p.localRescanCnt.Add(1)
	p.rescanMu.Lock()
	p.rescanLastEnd = p.clock.Now()
	p.rescanMu.Unlock()
	if stats.unproven > 0 {
		p.rescanMu.Lock()
		p.rescanUnprovenPasses++
		retry := p.rescanUnprovenPasses < localRescanUnprovenMax
		p.rescanMu.Unlock()
		if retry {
			p.requestLocalRescan("unproven-retry")
		}
	} else {
		p.rescanMu.Lock()
		p.rescanUnprovenPasses = 0
		p.rescanMu.Unlock()
	}
	return ctx.Err()
}

// localScanDir — классификация одного локально перечисленного каталога
// (хелпер RunLocalScan и сквозного спуска scanLocalSubtree): усыновление/
// очередь выгрузки/конфликт по записям и очередь удаления по записям индекса
// без файла. Спуск в подкаталоги — через dirs (known, усыновлённые и
// созданные/усыновлённые scanLocalOnlyDir каталоги; конфликтные — нет, как
// walk). Мутации записей гейтятся журналом касаний (walkSkipTouched —
// fix-cfapi-events-echo-identity D4, как в reconcileDir: запись,
// мутированная применителем во время скана, в очереди не участвует).
//
// Решение по plain-файлу вне индекса — classifyScanPlain (change
// fix-cfapi-write-meta-create, design.md §1): листинг родительского каталога
// hub — ленивый (первый identityPlain-файл каталога), один на каталог,
// кэш — локальные переменные функции; имя ищется без учёта регистра. Гард
// журнала и read-only — до листинга: путь, который ведёт replayer или
// воркер, не стоит запроса к hub. stats — счётчики строки итога (nil —
// сквозной спуск поддерева).
func (p *Provider) localScanDir(ctx context.Context, dir string, names []string, dirs *[]string, stats *localScanStats) {
	// Кэш листинга каталога hub (design.md §1): один листинг на каталог,
	// только при первом plain-файле вне индекса.
	var (
		hubNames map[string]struct{} // нижний регистр имени → «имя есть в hub»
		hubErr   error
		hubDone  bool
	)
	dirHubNames := func() (map[string]struct{}, error) {
		if !hubDone {
			hubDone = true
			if p.backend == nil {
				hubErr = errors.New("backend lister unavailable")
			} else {
				entries, lerr := p.backend.List(ctx, dir)
				hubErr = lerr
				hubNames = hubNamesOf(entries)
			}
			if hubErr != nil {
				// Один Warn на каталог за проход (ревью M7): причина отказа
				// листинга видна в логе, а не только счётчиком unproven
				// (после потолка unproven-retry повтор — периодический скан).
				logger.Warnf("local scan %s: hub listing failed: %v; plain files outside the index are not proven this pass", dir, hubErr)
			}
		}
		return hubNames, hubErr
	}
	if stats != nil {
		stats.dirs++
	}
	for _, name := range names {
		rel := fsJoin(dir, name)
		local := localJoin(p.root, rel)
		if stats != nil {
			stats.entries++
		}
		if p.walkSkipTouched(rel) {
			continue // путь мутирован применителем после старта скана
		}
		if _, known := p.idx.LookupPath(rel); known {
			// Запись индекса: каталог — спуск; файл — сверка состояния
			// in-sync (один STANDARD-запрос, как reconcileDir). Файла нет —
			// отсутствие разберёт очередь удаления ниже.
			if _, _, isDir, serr := p.store.StatOf(local); serr != nil {
				logger.Debugf("local scan %s: stat: %v; left to the delete queue", rel, serr)
				continue
			} else if isDir {
				*dirs = append(*dirs, rel)
				continue
			}
			isPh, inSync, modified, qerr := p.standardOnce(local)
			if qerr != nil {
				// состояние недоказано (занятая запись) — следующая сверка
				logger.Debugf("local scan %s: state unavailable: %v", rel, qerr)
				continue
			}
			// Признак нетрекнутой локальной правки (change
			// cfapi-offline-edit-startup-reconcile, H3): известный in-sync
			// плейсхолдер с грязными байтами — офлайн-правка при выключенном
			// serve; молчаливый пропуск проглотил бы её. Задача выгрузки БЕЗ
			// запросов к hub (носитель локальный — hub-less сверка старта
			// сохранена); арбитраж исхода — гейт воркера ([suspect_arbitrated]).
			if isPh && isUntrackedLocalEdit(inSync, modified) {
				if p.events != nil {
					p.events.incCounter(cntSuspectDetected)
				}
				logger.Debugf("local scan %s: untracked local edit; upload queued", rel)
				// originScan задаёт вызывающий (replay 2/2, ревью 1 MINOR 4).
				p.queueUpload(ingestTask{fsPath: rel, local: local, key: strings.ToLower(rel), origin: originScan})
				if stats != nil {
					stats.queuedUpload++
				}
				continue
			}
			if isPh && inSync {
				continue
			}
			logger.Debugf("local scan %s: placeholder out of sync; upload queued", rel)
			// originScan задаёт вызывающий (replay 2/2, ревью 1 MINOR 4).
			p.queueUpload(ingestTask{fsPath: rel, local: local, key: strings.ToLower(rel), origin: originScan})
			if stats != nil {
				stats.queuedUpload++
			}
			continue
		}
		// Нет записи индекса: решает идентичность STANDARD-записи (как
		// classifyOccupied walk). own — 8-байтная FileIdentity (формат
		// createEntry: identity = inode) — усыновление; plain — классификатор
		// скана (имя в hub → задача НИКОГДА, design.md §1); foreign/unknown —
		// конфликт без мутаций.
		info, isPh, ierr := p.store.StandardInfoOf(local)
		kind, ownIno := localScanIdentity(info, isPh, ierr)
		if kind == identityOwn {
			if perr := p.idx.Put(ownIno, rel); perr != nil {
				logger.Warnf("local scan %s: adopt: %v", rel, perr)
			} else if stats != nil {
				stats.adopted++
			}
		}
		_, _, isDir, serr := p.store.StatOf(local)
		if serr == nil && isDir {
			if kind == identityOwn {
				*dirs = append(*dirs, rel) // свой каталог — спуск
				continue
			}
			if kind == identityPlain {
				// Локальный каталог без записи индекса (change
				// fix-cfapi-write-meta-create, D2): усыновление или создание
				// в backend; при успехе — спуск, записи классифицируются.
				if p.scanLocalOnlyDir(ctx, rel, stats) {
					*dirs = append(*dirs, rel)
				}
				continue
			}
			// Чужой каталог без записи индекса — поддерево не спускается
			// (инвариант «локальный файл пользователя не перезаписывается и
			// не удаляется», как конфликт-каталог walk).
			logger.Warnf("local scan %s: %s directory; skipped", rel, kind)
			continue
		}
		switch kind {
		case identityOwn:
			// запись исчезла между перечислением и статом — нечего сверять
		case identityPlain:
			// Гард журнала и read-only — до листинга: путь, который ведёт
			// replayer или воркер, не стоит запроса к hub (design.md §1).
			decision := p.classifyScanPlain(rel, false, nil)
			if decision == scanPlainUpload {
				hub, lerr := dirHubNames() // один листинг на каталог — при первом plain-файле
				var inHub bool
				if hub != nil {
					_, inHub = hub[strings.ToLower(name)]
				}
				decision = p.classifyScanPlain(rel, inHub, lerr)
			}
			if decision == scanPlainUpload {
				// originScan задаёт вызывающий (replay 2/2, ревью 1 MINOR 4).
				p.queueUpload(ingestTask{fsPath: rel, local: local, key: strings.ToLower(rel), origin: originScan})
				if stats != nil {
					stats.queuedUpload++
				}
			} else {
				stats.noteScanPlain(rel, decision)
			}
		default:
			logger.Warnf("local scan %s: %s record; conflict, skipped", rel, kind)
		}
	}
	// Очередь удаления: записи индекса каталога без локального файла (как
	// reconcileDir (б); повтор уже ведёт replayer).
	for _, ie := range p.idx.PathsInDir(dir) {
		local := localJoin(p.root, ie.Path)
		if _, err := os.Stat(local); err == nil {
			continue
		} else if !os.IsNotExist(err) {
			logger.Warnf("local scan %s: stat: %v", ie.Path, err)
			continue
		}
		if p.walkSkipTouched(ie.Path) {
			continue // путь мутирован применителем после старта скана
		}
		if p.journal != nil && p.journal.HasPending(OpDelete, ie.Path) {
			continue // повтор уже ведёт replayer
		}
		if p.uploadPendingOrActive(ie.Path) {
			// Идёт выгрузка пути (ревью M9): в окне remove+recreate
			// финализации имя на диске временно отсутствует — удаление
			// только что выгруженной записи не ставится (разберёт её
			// собственная финализация либо replayer).
			continue
		}
		logger.Infof("local scan %s: index entry missing on disk; delete queued", ie.Path)
		p.journalAdd(JournalOp{Type: OpDelete, Path: ie.Path, Ino: ie.Ino})
		if stats != nil {
			stats.queuedDelete++
		}
	}
}
