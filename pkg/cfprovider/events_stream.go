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

// Читатель стрима WatchEvents и машина состояний канала
// (add-cfapi-events-consumer, design.md D7/D9/D13, задача 3.1): Run
// блокируется до отмены ctx, держит ОДИН активный стрим на поколение
// (счётчик поколений — читатель замещённого поколения по Aborted
// «superseded» выходит без изменения состояния и счётчиков), открывает
// стрим с курсором (первое открытие — Load, реконнекты — применённая
// позиция, после отклонения — хвост), кормит буфер применителя и решает
// вердикт старта (design.md D13): первый кадр определяет состояние и
// передаёт вызов Walk-хука планировщику requestWalk (events_walk.go:
// rate-limit, окно пик-часов и джиттер — задача 8.1). Backoff 1с→60с с джиттером
// [0;0.2], сброс после WatchStarted; watchdog 3×heartbeat_interval_ms
// без кадров (таймер пересоздаётся на каждом кадре, time.Now в Go
// монотонный — срабатывает сразу после сна системы); классификация
// окончания стрима по словарю D-18. Строки журнала — только форматы
// design.md D7 (без путей и байтов курсора; прерываний процесса нет —
// log.Fatal/os.Exit/panic запрещены; текст gRPC-ошибки — code=… msg=…
// с обрезкой на 256 байтах).
package cfprovider

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"time"

	"github.com/juicedata/juicefs/pkg/meta/pb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// eventsStartupWait — окно ожидания первого кадра старта (design.md D13:
// «стартовое ожидание первого кадра 30 с»); после окна — вердикт degraded
// с полным обходом, попытки стрима продолжаются.
const eventsStartupWait = 30 * time.Second

// Причины строк журнала (design.md D7 — стабильные токены).
const (
	reasonNoCursor       = "no-cursor"
	reasonCursorExpired  = "cursor-expired"
	reasonCursorInvalid  = "cursor-invalid"
	reasonRecovered      = "recovered"
	reasonCursorAccepted = "cursor-accepted"
	reasonWalkDone       = "walk-done"
	reasonUnimplemented  = "unimplemented"
	reasonProtocol       = "protocol"
	reasonPermission     = "permission"
	reasonStreamTimeout  = "stream-timeout"
)

// streamSignal — сигнал читателя стрима в Run: вердиктные кадры (Started/
// CursorRejected) и окончание стрима. События батчей и сердцебиения читатель
// ставит в буфер применителя (применённую позицию двигает только применитель)
// — в Run идут только решения о состояниях и реконнектах.
type streamSignal struct {
	kind     int // sigStarted | sigRejected | sigEnded
	started  *pb.WatchStarted
	rejected *pb.WatchCursorRejected
	err      error
}

const (
	sigStarted = iota
	sigRejected
	sigEnded
)

// Run — цикл читателя стрима (design.md D9/D13): блокируется до отмены
// ctx serve, держит не более одного активного стрима, реконнектится по
// словарю D-18, ни при каком исходе не завершает процесс. Возвращаемое
// значение — только nil (по ctx) или программная ошибка конфигурации
// (подписка не подключена).
func (e *Events) Run(ctx context.Context) error {
	if e == nil || e.meta == nil {
		return errors.New("cfprovider: events: subscription is not configured (WithEvents)")
	}

	// Применитель: один последовательный потребитель буфера + опрос
	// отложенных (design.md D2/D12); события применяются параллельно с
	// идущим обходом (design.md D15). Остановка — вместе с Run.
	applyCtx, applyCancel := context.WithCancel(ctx)
	defer func() {
		applyCancel()
		e.buf.close() // разблокировать feeder и читатель (backpressure)
		<-e.applyStop // применитель завершился (финальный flush — задача 9.1)
		e.wsStop()    // таймер отложенного обхода (задача 8.1)
		e.markRunDone()
	}()
	e.startApplier(applyCtx)

	// Слот смены поколения полномочий (design.md D17): немедленная отмена
	// текущего стрима и новый с применённым курсором без задержки backoff;
	// полный обход reason=authz планирует requestWalk (лимит и окно —
	// задача 8.1).
	authzCh := make(chan struct{}, 1)
	e.meta.SetOnAuthzGenerationChange(func() {
		select {
		case authzCh <- struct{}{}:
		default:
		}
	})

	// Нормализация конфигурации: неположительные значения лечатся
	// дефолтами P-значений (конвенция openEventsCursor).
	cfg := e.cfg
	if cfg.HeartbeatDefault <= 0 {
		cfg.HeartbeatDefault = DefaultEventsConfig().HeartbeatDefault
	}
	if cfg.DegradedRetry <= 0 {
		cfg.DegradedRetry = DefaultEventsConfig().DegradedRetry
	}
	if cfg.StreamTimeout <= 0 {
		cfg.StreamTimeout = DefaultEventsConfig().StreamTimeout
	}
	if cfg.StatsInterval <= 0 {
		cfg.StatsInterval = DefaultEventsConfig().StatsInterval
	}
	startupWait := e.startupWait
	if startupWait <= 0 {
		startupWait = eventsStartupWait
	}

	savedCursor := e.cursor.Load()
	hadCursor := len(savedCursor) > 0
	if !hadCursor {
		// курсора не было — syncing до завершения стартового обхода
		e.setState(EventsSyncing, reasonNoCursor)
	}

	// Хвостовой цикл resync: после отклонения курсора или старта без него
	// подписка открывается с пустым курсором; полный обход — после
	// WatchStarted хвоста («сохранить WatchStarted.cursor до начала
	// обхода» — спека «Повторная синхронизация»).
	openedTail := !hadCursor
	tailReason := WalkReasonNoCursor
	tailWalkPending := !hadCursor

	// Стартовый вердикт: окно ожидания первого кадра (однократно; канал
	// гасится после вердикта — приём из nil-канала в select блокируется).
	startupTimer := time.NewTimer(startupWait)
	defer startupTimer.Stop()
	var startupC <-chan time.Time = startupTimer.C

	watchdog := time.NewTimer(time.Hour)
	defer watchdog.Stop()
	statsTicker := time.NewTicker(cfg.StatsInterval)
	defer statsTicker.Stop()

	var (
		gen            int                    // поколение стрима (design.md D9: один активный стрим)
		backoffN       int                    // подряд неудачных попыток (сброс после WatchStarted)
		established    bool                   // текущее поколение получило WatchStarted
		hbInterval     = cfg.HeartbeatDefault // интервал watchdog (3× по кадру)
		brokenSince    = time.Now()
		degradedWalked bool // полный обход на текущий degraded-эпизод выполнен
	)
	wdPeriod := func() time.Duration {
		return hbInterval * time.Duration(e.cfg.WatchdogFactor)
	}

	for {
		if ctx.Err() != nil {
			return nil
		}
		// Стрим не устанавливается дольше StreamTimeout — degraded
		// (stream-timeout) с полным обходом эпизода (design.md D7/D9).
		if !established && time.Since(brokenSince) > cfg.StreamTimeout {
			e.setState(EventsDegraded, reasonStreamTimeout)
			if !degradedWalked {
				degradedWalked = true
				e.requestWalk(ctx, NeedFullWalk, WalkReasonDegradedRecovery)
			}
		}
		if ctx.Err() != nil {
			return nil
		}

		// Курсор открытия: первое поколение — сохранённый (Load), хвост —
		// пустой (tail), реконнекты — применённая позиция (design.md D9).
		var cur []byte
		if gen == 0 {
			cur = savedCursor
		} else if openedTail {
			cur = nil
		} else {
			cur = e.appliedCursor()
		}

		gen++
		streamCtx, cancel := context.WithCancel(ctx)
		stream, err := e.meta.OpenWatchEvents(streamCtx, cur)
		if err != nil {
			cancel()
			logStreamError("open", err)
			// Классификация отказа открытия (словарь D-18): reject курсора —
			// хвост без задержки; degraded-классы — свой повтор; лимит
			// подписок — DegradedRetry; прочее — backoff.
			verdict := classifyStreamEnd(err)
			delay := cfg.DegradedRetry
			switch {
			case verdict == endCursorInvalid || verdict == endCursorExpired:
				if !openedTail {
					tailReason = verdictWalkReason(verdict)
					tailWalkPending = true
					e.wsResetTail() // новый хвостовой эпизод (задача 8.1)
					e.setState(EventsSyncing, verdictReason(verdict))
				}
				openedTail = true
				delay = 0
			case verdict.isDegraded():
				e.setState(EventsDegraded, verdict.degradedReason())
				if !degradedWalked {
					degradedWalked = true
					e.requestWalk(ctx, NeedFullWalk, WalkReasonDegradedRecovery)
				}
			case verdict == endLimit:
				delay = cfg.DegradedRetry
			default:
				delay = e.backoffDelay(&backoffN)
			}
			if !sleepAttempt(ctx, authzCh, delay) {
				return nil
			}
			continue
		}
		// Новый стрим открыт: оптимизм по degraded-эпизоду сброшен.
		degradedWalked = false
		// Читатель в отдельном goroutine (Recv блокируется; watchdog
		// отменяет стрим снаружи — design.md D9).
		sigs := make(chan streamSignal, 8)
		frames := make(chan struct{}, 1)
		go e.pumpStream(streamCtx, stream, sigs, frames)

		established = false
		genTail := openedTail
		genHadCursor := len(cur) > 0
		watchdog.Reset(wdPeriod())

	waitLoop:
		for {
			select {
			case <-ctx.Done():
				cancel()
				return nil

			case sig := <-sigs:
				switch sig.kind {
				case sigStarted:
					// WatchStarted: backoff сброшен, интервал watchdog по
					// кадру (0 → HeartbeatDefault), курсор сохранён читателем.
					backoffN = 0
					established = true
					if ms := sig.started.GetHeartbeatIntervalMs(); ms > 0 {
						hbInterval = time.Duration(ms) * time.Millisecond
					}
					watchdog.Reset(wdPeriod())
					verdictDone := startupC != nil
					if verdictDone {
						startupTimer.Stop()
						startupC = nil // из nil-канала select не читает
					}
					e.handleStarted(ctx, verdictDone, genTail, genHadCursor, &openedTail, &tailWalkPending, tailReason)
				case sigRejected:
					// Курсор отклонён: syncing с причиной по Reason, стрим
					// закрыт, новый — с пустым курсором (design.md D13).
					if startupC != nil {
						startupTimer.Stop()
						startupC = nil
					}
					reason := reasonCursorExpired
					walkReason := WalkReasonCursorExpired
					if sig.rejected.GetReason() == pb.WatchCursorRejectReason_WATCH_CURSOR_REJECT_REASON_INVALID {
						reason = reasonCursorInvalid
						walkReason = WalkReasonCursorInvalid
					}
					e.setState(EventsSyncing, reason)
					openedTail = true
					tailReason = walkReason
					tailWalkPending = true
					e.wsResetTail() // новый хвостовой эпизод (задача 8.1)
					established = false
					brokenSince = time.Now() // эпизод «стрима нет» отсюда
					cancel()
					break waitLoop
				case sigEnded:
					cancel()
					if startupC != nil {
						startupTimer.Stop()
						startupC = nil // первый кадр не был вердиктом — вердикт по факту ошибки открытия/окончания ниже
					}
					wasEstablished := established
					established = false
					if wasEstablished {
						brokenSince = time.Now() // эпизод «стрима нет» отсюда
					}
					verdict := classifyStreamEnd(sig.err)
					if verdict == endSuperseded {
						// Замещённое поколение выходит без действий
						// (design.md D9): без состояния, без счётчиков.
						break waitLoop
					}
					logStreamError("stream", sig.err)
					e.incCounter(cntReconnects)
					eventsReconnectsTotal.WithLabelValues(reconnectReasonToken(verdict)).Inc() // design.md D19
					delay := e.backoffDelay(&backoffN)
					switch verdict {
					case endSlowConsumer:
						// «events: slow consumer» — мгновенный реконнект с
						// применённым курсором (design.md D9), без backoff.
						delay = 0
						openedTail = false
					case endLimit:
						// «subscription limit reached» — повтор через 60с.
						delay = cfg.DegradedRetry
					case endCursorInvalid, endCursorExpired:
						// Отказ сервера на курсор: хвост и resync — как
						// WatchCursorRejected (словарь D-18).
						e.setState(EventsSyncing, verdictReason(verdict))
						openedTail = true
						tailReason = verdictWalkReason(verdict)
						tailWalkPending = true
						e.wsResetTail() // новый хвостовой эпизод (задача 8.1)
						delay = 0
					case endUnimplemented, endProtocol, endPermission:
						e.setState(EventsDegraded, verdict.degradedReason())
						if !degradedWalked {
							degradedWalked = true
							e.requestWalk(ctx, NeedFullWalk, WalkReasonDegradedRecovery)
						}
						delay = cfg.DegradedRetry
					}
					if !sleepAttempt(ctx, authzCh, delay) {
						return nil
					}
					break waitLoop
				}

			case <-frames:
				// Любой кадр обновляет время последнего (спека «Открытие
				// стрима и протокол»): таймер watchdog пересоздаётся.
				watchdog.Reset(wdPeriod())

			case <-watchdog.C:
				// 3×heartbeat без кадров — канал разорван (design.md D9):
				// отмена стрима и реконнект с применённым курсором без
				// задержки. Пока Run был занят (обход), кадры копились в
				// frames — приоритет им: не рвать живой стрим.
				select {
				case <-frames:
					watchdog.Reset(cfg.HeartbeatDefault * time.Duration(e.cfg.WatchdogFactor))
					continue waitLoop
				default:
				}
				cancel()
				wasEstablished := established
				established = false
				if wasEstablished {
					brokenSince = time.Now()
				}
				e.incCounter(cntReconnects)
				eventsReconnectsTotal.WithLabelValues("watchdog").Inc() // design.md D19
				break waitLoop

			case <-authzCh:
				// Смена поколения полномочий (design.md D17): немедленная
				// переподписка с применённым курсором, без задержки; полный
				// обход reason=authz — по правилам лимита и окна (задача 8.1).
				cancel()
				established = false
				brokenSince = time.Now()
				openedTail = false // применённая позиция есть — не хвост
				e.requestWalk(ctx, NeedFullWalk, WalkReasonAuthz)
				break waitLoop

			case <-startupC:
				// Вердикт старта без первого кадра (design.md D13): degraded
				// с полным обходом; попытки стрима продолжаются.
				startupC = nil
				e.setState(EventsDegraded, reasonStreamTimeout)
				if !degradedWalked {
					degradedWalked = true
					e.requestWalk(ctx, NeedFullWalk, WalkReasonDegradedRecovery)
				}

			case <-statsTicker.C:
				logger.Info(e.statsLine())
			}
		}
		// Поколение завершено — следующая итерация открывает следующее.
	}
}

// handleStarted — WatchStarted: вердикт старта и восстановление состояний
// (design.md D7/D13). Стрим с подтверждённым курсором — live без hub-
// обхода, КРОМЕ долга полного обхода (fix-cfapi-events-reconcile-schedule
// D3: признак незавершённого обхода или устаревшая/отсутствующая отметка —
// полный обход до live с причиной долга); локальная часть сверки —
// единственный вызов хука с NeedLocalScan, на старте без долга. Хвостовой
// стрим — resync: полный обход после сохранения его стартовой позиции, затем
// live (walk-done). Реконнекты с применённым курсором без долга никакого
// нового обхода не порождают (строка live dedup'ится setState — повтор той
// же пары).
func (e *Events) handleStarted(ctx context.Context, firstVerdict, genTail, genHadCursor bool, openedTail, tailWalkPending *bool, tailReason WalkReason) {
	if genHadCursor && !genTail {
		// Долг полного обхода (fix-cfapi-events-reconcile-schedule D3):
		// позиция принята, но полнота пространства имён не доказана — полный
		// обход до live. Проверяется на каждом WatchStarted с принятым
		// курсором: неудачный обход (включая ErrWalkRunning) оставляет долг,
		// каждый следующий WatchStarted повторяет попытку. Без хука обходов
		// долг не проверяется: repay его нечем, канал не запирать.
		if e.hooks.Walk != nil {
			if reason, owed := e.startupWalkOwed(); owed {
				// Причина первого вердикта фиксируется до успешного
				// завершения обхода (setState дедуплицирует повторы пары).
				reason = e.wsFixStartupReason(reason)
				e.setState(EventsSyncing, string(reason))
				e.startupWalk(ctx, reason)
				return
			}
		}
		if firstVerdict && e.hooks.Walk != nil {
			// Свежая отметка: периодический обход планируется от неё
			// (fix-cfapi-events-reconcile-schedule D4), а не от «сейчас».
			e.armReconcileFromMark(ctx)
		}
		// сохранённый/применённый курсор принят — hub-обход не нужен
		e.setState(EventsLive, reasonCursorAccepted)
		if firstVerdict {
			// стартовый вердикт (design.md D13): только локальная часть
			// сверки — RunLocalScan; листинг hub не запрашивается
			e.requestWalk(ctx, NeedLocalScan, WalkReasonStartup)
		}
		return
	}
	// Хвост (нет курсора / курсор отклонён / восстановление без курсора):
	// полный обход по причине хвостового цикла, затем live (walk-done).
	// Неудавшийся обход остаётся в очереди хвоста: следующий WatchStarted
	// (реконнект) повторит его — состояние syncing, события применяются.
	// Отложенный планировщиком обход (лимит/окно) исполняется в горутине
	// таймера: о завершении сообщает wsTailDone — следующий WatchStarted
	// потребляет признак и переводит канал в live.
	if e.State() == EventsDegraded {
		e.setState(EventsSyncing, reasonRecovered)
	}
	if *tailWalkPending {
		if e.wsTailDone() {
			// Отложенный обход уже исполнен (live выставил executeWalk —
			// повтор поглощается setState): потребляем признак, дальше
			// реконнекты по применённой позиции.
			*tailWalkPending = false
			*openedTail = false
			e.setState(EventsLive, reasonWalkDone)
			return
		}
		if err := e.requestWalk(ctx, NeedFullWalk, tailReason); err == nil {
			*tailWalkPending = false
			*openedTail = false // позиция хвоста сохранена — далее реконнекты по ней
			e.setState(EventsLive, reasonWalkDone)
		}
		// errWalkDeferred — обход запланирован (лимит 10 мин / окно
		// пик-часов): состояние остаётся syncing, события применяются
		// (спека «Отложенный обход не останавливает доставку»); ошибка хука —
		// повтор на следующем WatchStarted (как прежде).
	}
}

// startupWalkOwed — нужен ли полный обход до live при принятом курсоре, и
// причина долга (fix-cfapi-events-reconcile-schedule D3). Признак
// walk_pending проверяется первым: он точнее описывает состояние файла
// (прошлый обход начат и не завершён). Иначе — отметка отсутствует, не
// разобралась или с неё прошло больше ReconcileInterval (период
// периодического обхода — тот же предохранитель).
func (e *Events) startupWalkOwed() (WalkReason, bool) {
	if e.cursor.WalkPending() {
		return WalkReasonWalkPending, true
	}
	if at := e.cursor.FullWalkAt(); at.IsZero() || e.nowFn().Sub(at) > e.reconcileInterval() {
		return WalkReasonReconcileStale, true
	}
	return "", false
}

// startupWalk — полный обход по долгу старта (fix-cfapi-events-reconcile-
// schedule D3): идёт до первого live, поэтому попадает под существующее
// исключение стартового обхода (walkStartupExempt — без лимита 10 минут и
// без переноса по окну). Обход выполняется синхронно в цикле Run, как
// хвостовой. Неудача хука (включая ErrWalkRunning) оставляет долг:
// walkPending уже true (D2), каждый следующий WatchStarted повторяет
// попытку; состояние до тех пор syncing, события применяются.
func (e *Events) startupWalk(ctx context.Context, reason WalkReason) {
	_ = e.requestWalk(ctx, NeedFullWalk, reason)
}

// pumpStream — читатель одного поколения стрима: Recv до ошибки, кадры —
// по типам. WatchStarted сохраняет стартовую позицию курсора безусловно
// (design.md D8; resync: «сохранить WatchStarted.cursor до начала обхода»)
// и сообщает её Run (вердикт старта); батч — в буфер применителя целиком
// (push блокируется при заполнении — backpressure, design.md D9): события
// несут позицию, предшествующую батчу, а после последнего события ставится
// маркер конца батча с курсором батча — применённая позиция двигается
// только маркером; сердцебиение — маркер в той же очереди (позиция
// применяется применителем после всего полученного до него; при тишине
// позиция остаётся у хвоста и по троттлингу записи — design.md D8); любой
// кадр будит watchdog Run.
func (e *Events) pumpStream(ctx context.Context, stream pb.MetaService_WatchEventsClient, sigs chan<- streamSignal, frames chan<- struct{}) {
	ping := func() {
		select {
		case frames <- struct{}{}:
		default:
		}
	}
	var lastErr error
	// delivered — позиция, полностью доставленная в буфер до текущего
	// батча (fix-cfapi-events-cursor-precision D1): события батча несут её,
	// потому что курсор батча станет применённым только его маркером конца.
	// Копия (не переиспользование среза): элементы буфера хранят срез
	// курсора как есть — запись в общий backing array искажала бы курсоры
	// уже поставленных событий.
	var delivered []byte
	defer func() {
		sigs <- streamSignal{kind: sigEnded, err: lastErr}
	}()
	for {
		frame, err := stream.Recv()
		if err != nil {
			lastErr = err
			return
		}
		ping()
		switch f := frame.GetFrame().(type) {
		case *pb.WatchEventsResponse_Started:
			eventsFramesTotal.WithLabelValues("started").Inc() // design.md D19
			if err := e.cursor.Reset(f.Started.GetCursor()); err != nil {
				logger.Warnf("events cursor: %v", err)
			}
			delivered = append([]byte(nil), f.Started.GetCursor()...)
			sigs <- streamSignal{kind: sigStarted, started: f.Started}
		case *pb.WatchEventsResponse_Events:
			eventsFramesTotal.WithLabelValues("batch").Inc()
			batch := f.Events
			end := batch.GetCursor()
			for _, ev := range batch.GetEvents() {
				if !e.buf.push(ev, delivered) { // позиция ДО батча: событие ещё не в применённой позиции
					lastErr = ctx.Err() // буфер закрыт при остановке serve
					return
				}
			}
			if n := len(batch.GetEvents()); n > 0 {
				if !e.buf.push(nil, end) { // маркер конца батча: позиция двигается только здесь
					lastErr = ctx.Err()
					return
				}
			}
			delivered = append([]byte(nil), end...)
		case *pb.WatchEventsResponse_CursorRejected:
			eventsFramesTotal.WithLabelValues("rejected").Inc()
			sigs <- streamSignal{kind: sigRejected, rejected: f.CursorRejected}
		case *pb.WatchEventsResponse_Heartbeat:
			eventsFramesTotal.WithLabelValues("heartbeat").Inc()
			// Позиция сердцебиения применяется только после всего полученного
			// по стриму до него: маркер идёт через буфер за событиями
			// предыдущих батчей (FIFO). При тишине позиция остаётся у хвоста
			// и по троттлингу записи (design.md D8).
			if !e.buf.push(nil, f.Heartbeat.GetCursor()) {
				lastErr = ctx.Err()
				return
			}
		default:
			// Кадр без полезной нагрузки — только обновление времени.
		}
	}
}

// appliedCursor — применённая позиция в памяти, а при её отсутствии —
// сохранённая на диске (реконнекты/watchdog/переподписка — design.md D9).
func (e *Events) appliedCursor() []byte {
	if cur := e.cursor.Applied(); len(cur) > 0 {
		return cur
	}
	return e.cursor.Load()
}

// backoffDelay — задержка реконнекта: min(BackoffMax, BackoffBase×2^(n−1))
// × (1 + jitter[0; BackoffJitter]), финальный потолок BackoffMax
// (design.md D9; спека «Задержки … не превышают 60 секунд»). Чистая
// функция от n — тест проверяет удвоение, потолок и границы джиттера.
func (e *Events) backoffDelay(n *int) time.Duration {
	base := e.cfg.BackoffBase
	if base <= 0 {
		base = DefaultEventsConfig().BackoffBase
	}
	max := e.backoffMax()
	d := base
	if *n > 0 {
		// n — число подряд неудачных попыток ДО текущей: попытка n+1 ждёт
		// base×2^n (1с, 2с, 4с … — спека «Задержка растёт и ограничена»).
		for i := 0; i < *n && d < max; i++ {
			d *= 2
		}
	}
	*n++
	if d > max {
		d = max
	}
	j := e.cfg.BackoffJitter
	if j <= 0 {
		return d
	}
	if j > 1 {
		j = 1
	}
	d += time.Duration(float64(d) * j * rand.Float64())
	if d > max {
		d = max
	}
	return d
}

func (e *Events) backoffMax() time.Duration {
	if e.cfg.BackoffMax <= 0 {
		return DefaultEventsConfig().BackoffMax
	}
	return e.cfg.BackoffMax
}

// streamEndVerdict — классификация окончания стрима (словарь D-18,
// design.md D9).
type streamEndVerdict int

const (
	endNormal        streamEndVerdict = iota
	endSuperseded                     // Aborted «superseded by a newer stream»
	endSlowConsumer                   // ResourceExhausted «events: slow consumer»
	endLimit                          // ResourceExhausted «subscription limit reached»
	endCursorInvalid                  // InvalidArgument (reject INVALID)
	endCursorExpired                  // OutOfRange (reject EXPIRED)
	endUnimplemented
	endProtocol
	endPermission
)

func (v streamEndVerdict) isDegraded() bool {
	return v == endUnimplemented || v == endProtocol || v == endPermission
}

func (v streamEndVerdict) degradedReason() string {
	switch v {
	case endUnimplemented:
		return reasonUnimplemented
	case endProtocol:
		return reasonProtocol
	case endPermission:
		return reasonPermission
	}
	return ""
}

func verdictReason(v streamEndVerdict) string {
	if v == endCursorInvalid {
		return reasonCursorInvalid
	}
	return reasonCursorExpired
}

func verdictWalkReason(v streamEndVerdict) WalkReason {
	if v == endCursorInvalid {
		return WalkReasonCursorInvalid
	}
	return WalkReasonCursorExpired
}

// classifyStreamEnd — статус окончания стрима по словарю D-18: degraded-
// классы, хвост-классы, slow consumer, лимит подписок, замещение;
// Unavailable/EOF/Canceled/Internal «no session» и прочие — обычный
// реконнект (endNormal).
func classifyStreamEnd(err error) streamEndVerdict {
	if err == nil {
		return endNormal
	}
	st, ok := status.FromError(err)
	if !ok {
		// context.Canceled/локальные ошибки — обычный реконнект
		return endNormal
	}
	msg := st.Message()
	switch st.Code() {
	case codes.Unimplemented:
		return endUnimplemented
	case codes.FailedPrecondition:
		if strings.Contains(msg, "unsupported protocol_version") {
			return endProtocol
		}
		return endNormal
	case codes.PermissionDenied:
		return endPermission
	case codes.ResourceExhausted:
		switch {
		case strings.Contains(msg, "slow consumer"):
			return endSlowConsumer
		case strings.Contains(msg, "subscription limit reached"):
			return endLimit
		}
		return endNormal
	case codes.InvalidArgument:
		return endCursorInvalid
	case codes.OutOfRange:
		return endCursorExpired
	case codes.Aborted:
		if strings.Contains(msg, "superseded") {
			return endSuperseded
		}
		return endNormal
	default:
		return endNormal
	}
}

// logStreamError — строка канала об ошибке gRPC: code=<code> msg=<обрезка
// 256> (design.md D7), без путей и без байтов курсора.
func logStreamError(what string, err error) {
	code := "unknown"
	msg := ""
	if st, ok := status.FromError(err); ok {
		code = st.Code().String()
		msg = st.Message()
	} else if err != nil {
		msg = err.Error()
	}
	if len(msg) > 256 {
		msg = msg[:256]
	}
	logger.Warnf("[events] %s error code=%s msg=%s", what, code, msg)
}

// statsLine — строка `[events] stats` (design.md D7): раз в StatsInterval;
// buffered — текущая длина буфера, deferred — текущая длина очереди
// отложенных (оба gauge). suspect-* — диагностика нетрекнутых правок
// (change cfapi-offline-edit-startup-reconcile, задача 3.2): detected —
// детекции детекторов, conflict/upload — исходы арбитража гейта.
func (e *Events) statsLine() string {
	return fmt.Sprintf(
		"[events] stats applied=%d noop=%d conflict=%d pinned=%d journal=%d deferred=%d dedup=%d unknown=%d suspect-detected=%d suspect-conflict=%d suspect-upload=%d buffered=%d",
		e.counter(cntApplied), e.counter(cntNoop), e.counter(cntConflict), e.counter(cntPinned),
		e.counter(cntJournal), e.defq.len(), e.counter(cntDedup), e.counter(cntUnknown),
		e.counter(cntSuspectDetected), e.counter(cntSuspectConflict), e.counter(cntSuspectUpload), e.buf.Len(),
	)
}

// sleepAttempt — пауза между попытками: false — ctx serve отменён;
// смена поколения полномочий (authzCh) прерывает паузу — реконнект
// немедленно (design.md D17).
func sleepAttempt(ctx context.Context, authzCh <-chan struct{}, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-authzCh:
		return true
	case <-timer.C:
		return true
	}
}
