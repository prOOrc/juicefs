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

// Подписчик на серверные события hub (add-cfapi-events-consumer,
// design.md D2, задача 2.1): API и конфиг. Клиент подключает подписку
// методом WithEvents (флаг --events-subscription serve, design.md D13/D20);
// читатель стрима и применитель — events_stream.go/events_apply.go
// (задачи 3.x/5.x). Обращений к cldapi.dll здесь нет — только существующие
// обёртки провайдера; файлы без build-тегов.
package cfprovider

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/juicedata/juicefs/pkg/meta/pb"
)

// EventsState — состояние канала событий (design.md D7; строковые значения —
// токены строк журнала и метрики cfapi_events_state).
type EventsState string

const (
	EventsStopped  EventsState = "stopped"  // Run не стартовал / ctx serve отменён
	EventsSyncing  EventsState = "syncing"  // ожидается обход; хвостовая подписка активна
	EventsLive     EventsState = "live"     // курсор подтверждён, события применяются
	EventsDegraded EventsState = "degraded" // стрим недоступен; обновление полными обходами
)

// WalkNeed — какой обход нужен (design.md D13: ход-хук решает по значению).
type WalkNeed int

const (
	NeedLocalScan WalkNeed = iota // только локальная часть сверки (RunLocalScan)
	NeedFullWalk                  // полный обход hub (RunWalk)
)

// WalkReason — причина обхода для хука Walk и меток cfapi_events_walks_total
// (design.md D16).
type WalkReason string

const (
	WalkReasonStartup          WalkReason = "startup"           // стартовый обход serve
	WalkReasonNoCursor         WalkReason = "no-cursor"         // курсора не было на старте
	WalkReasonCursorExpired    WalkReason = "cursor-expired"    // курсор отклонён как устаревший
	WalkReasonCursorInvalid    WalkReason = "cursor-invalid"    // курсор отклонён как неверный
	WalkReasonDegradedRecovery WalkReason = "degraded-recovery" // восстановление после degraded
	WalkReasonScheduled24h     WalkReason = "scheduled-24h"     // периодический reconciliation-walk
	WalkReasonAuthz            WalkReason = "authz"             // смена поколения полномочий
	// Долг полного обхода на старте с подтверждённым курсором
	// (fix-cfapi-events-reconcile-schedule D5): те же строки — причины
	// состояния syncing в журнале канала.
	WalkReasonReconcileStale WalkReason = "reconcile-stale" // отметка полного обхода отсутствует или устарела
	WalkReasonWalkPending    WalkReason = "walk-pending"    // прошлый полный обход не завершён
)

// EventsHooks — колбэки провайдера, вызываемые подписчиком (design.md D2).
// Walk вызывается из Run на старте и по расписанию; до его возврата события
// не применяются.
type EventsHooks struct {
	Walk func(ctx context.Context, need WalkNeed, reason WalkReason) error
}

// EventsMeta — необязательная возможность клиента меты: серверный стрим
// WatchEvents (design.md D1/D2; структурно совпадает с
// meta.WatchEventsStreamer — отдельный интерфейс, чтобы не трогать большой
// интерфейс клиента меты и его моки; serve проверяет через type assertion).
type EventsMeta interface {
	OpenWatchEvents(ctx context.Context, cursor []byte) (pb.MetaService_WatchEventsClient, error)
	SetOnAuthzGenerationChange(fn func())
}

// EventsConfig — параметры подписчика (P1–P14 proposal, design.md D20):
// все значения — константы DefaultEventsConfig, дополнительных флагов serve
// нет. Поля сгруппированы по подсистемам; ссылки — на разделы design.md.
type EventsConfig struct {
	// Дедупликация (design.md D10): кольцо последних uuid на процесс.
	DedupWindow int

	// Буфер и память (спека «Буфер и память»): очередь событий до применителя;
	// при заполнении читатель приостанавливает Recv (backpressure, ничего не
	// отбрасывается). MemoryBudget — суммарный потолок буфера, кольца дедупа,
	// журнала касаний и очереди отложенных.
	BufferMaxEvents int
	BufferMaxBytes  int64
	MemoryBudget    int64

	// Журнал касаний (design.md D15) и отложенные события (design.md D12,
	// fix-cfapi-events-v02-semantics D4: нарастающая пауза 1→32с, срок 60с
	// по обеим причинам).
	TouchJournalMax int
	DeferredMax     int
	DeferTick       time.Duration // базовый тик применителя и первая пауза повтора
	DeferRetryMax   time.Duration // потолок паузы повтора отложенного
	BusyDeferTTL    time.Duration // срок отложения по busy
	JournalDeferTTL time.Duration // срок отложения по журналу

	// Курсор на диске (design.md D8): файл, троттлинг записи.
	CursorMaxBytes     int
	CursorSaveEvents   int           // запись не чаще чем после стольких применённых событий
	CursorSaveInterval time.Duration // и не чаще чем раз в этот интервал

	// Стрим (design.md D9): сердцебиение, watchdog, backoff, деградация.
	HeartbeatDefault time.Duration // интервал по умолчанию, когда сервер не дал свой
	WatchdogFactor   int           // канал разорван после фактора без кадров
	BackoffBase      time.Duration // задержка первой неудачи
	BackoffMax       time.Duration // потолок задержки
	BackoffJitter    float64       // доля джиттера [0; BackoffJitter]
	DegradedRetry    time.Duration // повтор попыток в degraded
	StreamTimeout    time.Duration // стрим не устанавливается дольше — degraded

	// Обходы (design.md D16): лимит полных обходов, периодический обход.
	WalkMinInterval   time.Duration
	ReconcileInterval time.Duration
	ReconcileJitter   time.Duration

	// Применение (design.md D4/D7): допуск сравнения mtime, строка stats.
	MtimeSlack    time.Duration
	StatsInterval time.Duration

	// Завершение (спека «Завершение работы»): таймаут Shutdown по умолчанию;
	// реальный таймаут передаётся параметром Shutdown.
	ShutdownTimeout time.Duration
}

// DefaultEventsConfig — значения P1–P14 (design.md, proposal «Значения»;
// спека — авторитет). Единая точка правды: дополнительные --events-* флаги
// в MVP не вводятся (design.md D20).
func DefaultEventsConfig() EventsConfig {
	return EventsConfig{
		// Дедупликация: кольцо 10000 uuid.
		DedupWindow: 10000,

		// Буфер: 8192 событий / 16 МиБ полезной нагрузки; суммарный бюджет
		// памяти структур — 32 МиБ.
		BufferMaxEvents: 8192,
		BufferMaxBytes:  16 << 20,
		MemoryBudget:    32 << 20,

		// Журнал касаний 32768; очередь отложенных 4096, тик 1с, пауза
		// повтора до 32с, срок 60с по обеим причинам (busy и журнал —
		// fix-cfapi-events-v02-semantics, решение владельца № 4).
		TouchJournalMax: 32768,
		DeferredMax:     4096,
		DeferTick:       time.Second,
		DeferRetryMax:   32 * time.Second,
		BusyDeferTTL:    60 * time.Second,
		JournalDeferTTL: 60 * time.Second,

		// Курсор: файл ≤4096 байт, запись после 500 применённых событий
		// или раз в 5с (и только при изменении позиции).
		CursorMaxBytes:     4096,
		CursorSaveEvents:   500,
		CursorSaveInterval: 5 * time.Second,

		// Стрим: heartbeat по умолчанию 30000 мс (когда сервер не дал свой),
		// watchdog = 3×heartbeat; backoff 1с→60с с джиттером [0;0.2];
		// повтор в degraded 60с; стрим не устанавливается 120с — degraded.
		HeartbeatDefault: 30 * time.Second,
		WatchdogFactor:   3,
		BackoffBase:      time.Second,
		BackoffMax:       60 * time.Second,
		BackoffJitter:    0.2,
		DegradedRetry:    60 * time.Second,
		StreamTimeout:    120 * time.Second,

		// Обходы: не чаще одного полного за 10 мин; периодический — через 24ч
		// + джиттер ≤30 мин, в любой день и час (окно пик-часов снято —
		// fix-cfapi-events-v02-semantics, решение владельца № 8).
		WalkMinInterval:   10 * time.Minute,
		ReconcileInterval: 24 * time.Hour,
		ReconcileJitter:   30 * time.Minute,

		// Применение: допуск mtime 2с (конвенция freshMtimeSlack); строка
		// [events] stats раз в 10 мин.
		MtimeSlack:    2 * time.Second,
		StatsInterval: 10 * time.Minute,

		// Завершение: таймаут Shutdown по умолчанию 5с (передаётся параметром).
		ShutdownTimeout: 5 * time.Second,
	}
}

// Events — подписчик на серверные события (design.md D2): конфиг, клиент
// меты, хуки, курсор на диске, кольцо дедупликации, буфер событий. Каркас:
// конструктор тихий, без горутин; читатель стрима (Run), применитель и
// Shutdown — задачи 3.x/5.x/9.x того же change и дополнят этот тип.
type Events struct {
	p     *Provider // мутации применителя — непубличные примитивы провайдера
	meta  EventsMeta
	cfg   EventsConfig
	hooks EventsHooks

	mu    sync.Mutex
	state EventsState
	// stateReason — причина последней строки `[events] state=… reason=…`:
	// повтор ТОЙ ЖЕ ПАРЫ не логируется (документация setState), смена
	// причины при том же состоянии (например degraded protocol → degraded
	// permission) — логируется как переход.
	stateReason string

	cursor *eventsCursor // events_cursor.go: events.cursor в state-dir
	dedup  *eventsDedup  // events_dedup.go: кольцо uuid после реконнекта
	buf    *eventsBuffer // events_buffer.go: очередь читатель → применитель

	// Задачи 3.1/5.1: читатель стрима (events_stream.go), применитель
	// (events_apply.go) и отложенные (events_defer.go) дополняют каркас.
	// applyStop закрывается при завершении применителя (Run ждёт его).
	applyStop chan struct{}
	defq      *eventsDeferred // отложенные события (design.md D12)

	// Инвалидация кэша pkg/fs (design.md D4): InvalidateEntry/InvalidateAttr
	// после мутаций. nil — no-op: *fs.FileSystem в юнит-тестах не строится
	// (инвариант «Движок проверяется без CfAPI»); подменная реализация — в
	// тестах.
	inv eventsInvalidator

	// Файловые примитивы применителя с точкой подмены в тестах (busy-
	// сценарии спеки симулируются инъекцией sharing violation, а не реальным
	// открытым дескриптором).
	renameFn    func(oldpath, newpath string) error // os.Rename (FILE_RENAMED/DIR_MOVED)
	removeAllFn func(path string) error             // os.RemoveAll (DIR_MOVED «новое построено»)

	// Факты мутаций применителя для реестра собственных мутаций (change
	// fix-cfapi-self-event-identity 4.1): обработчики пишут фактический
	// исход ПОСЛЕ syscall'ов (selfMutationFacts по lower пути), rearmSelfEvents
	// завершает записи реестра при verdictApplied. Применитель однопоточен
	// (единственный цикл applyItem); карта очищается в начале каждого события —
	// факты отказных веток (verdictSkipped/deferred — завершения нет, запись
	// остаётся в полёте до TTL) не протекают в следующее событие.
	mutFacts map[string]selfMutationFacts

	// Планировщик обходов (design.md D16; точка расширения задачи 8.1):
	// момент окончания последнего полного обхода и окно ожидания первого
	// кадра старта (design.md D13: 30с). now — часы подписчика (задача 8.1):
	// точка инъекции для тестов расписания (rate-limit,
	// reconciliation — реальные часы в тестах не спятся); nil — time.Now.
	// ws — состояние планировщика (eventsWalkState, events_walk.go):
	// таймер отложенного обхода и служебные признаки; нулевое значение
	// готово к работе.
	lastFullWalkEnd time.Time
	startupWait     time.Duration
	now             func() time.Time
	ws              eventsWalkState

	// Завершение (задача 9.1): канал возврата Run (Shutdown ждёт читателя и
	// применителя) и однократность Shutdown (повторный вызов — no-op).
	runDone      chan struct{}
	runDoneOnce  sync.Once
	shutdownOnce sync.Once

	// Журнал касаний (design.md D15, задача 7.1; events_walk.go): применитель
	// пишет мутированные пути, пока идёт обход (walkCore — beginTouchWalk/
	// endTouchWalk), walk сверяет снимок seq перед мутациями. touchRestarts —
	// бюджет перезапусков обхода при переполнении журнала (не более 2 за
	// процесс), touchOff — режим «без журнала касаний» после исчерпания
	// бюджета (дальнейшие обходы идут без защиты, Warn).
	touch         *eventsTouchLog
	touchRestarts atomic.Int32
	touchOff      atomic.Bool

	// Счётчики строки `[events] stats` (design.md D7) и проверок спеки;
	// инкремент — применитель и Run, чтение — строка stats и тесты.
	cntMu sync.Mutex
	cnt   [evCountLast]int64
}

// WithEvents подключает подписчика на события hub (design.md D2/D13; задача
// 2.1): serve вызывает после WithJournal — каталог состояния events.cursor
// берётся рядом с ops.journal. meta == nil — программная ошибка вызывающего:
// подписка не подключается (serve проверяет assertion заранее — design.md
// D13). Нулевой конфиг лечится дефолтом (P1–P14 — константы, design.md D20).
// Возвращает провайдера для цепочки вызовов (прецедент WithJournal).
func (p *Provider) WithEvents(meta EventsMeta, cfg EventsConfig, hooks EventsHooks) *Provider {
	if meta == nil {
		return p
	}
	if cfg == (EventsConfig{}) {
		cfg = DefaultEventsConfig()
	}
	p.events = newEvents(p, meta, cfg, hooks)
	return p
}

// Events — подключённый подписчик (nil — подписка выключена: флаг
// --events-subscription не задан, поведение без изменений — design.md D13).
func (p *Provider) Events() *Events {
	return p.events
}

// newEvents — тихий конструктор подписчика (задача 2.1): структуры созданы,
// горутин нет — их запускает Run (задача 3.1). Примитивы применителя
// получают дефолты (os.Rename/os.RemoveAll, инвалидатор pkg/fs при
// подключённом data path) — точки подмены для тестов busy-класса.
func newEvents(p *Provider, meta EventsMeta, cfg EventsConfig, hooks EventsHooks) *Events {
	e := &Events{
		p:           p,
		meta:        meta,
		cfg:         cfg,
		hooks:       hooks,
		state:       EventsStopped,
		cursor:      openEventsCursor(p.eventsStateDir(), cfg),
		dedup:       newEventsDedup(cfg.DedupWindow),
		buf:         newEventsBuffer(cfg.BufferMaxEvents, cfg.BufferMaxBytes),
		applyStop:   make(chan struct{}),
		defq:        newEventsDeferred(cfg.DeferredMax),
		touch:       newEventsTouchLog(cfg.TouchJournalMax),
		renameFn:    os.Rename,
		removeAllFn: os.RemoveAll,
		mutFacts:    make(map[string]selfMutationFacts),
		startupWait: eventsStartupWait,
		now:         time.Now,
		runDone:     make(chan struct{}),
	}
	if p.fsys != nil {
		e.inv = fsEventsInvalidator{fsys: p.fsys}
	}
	return e
}

// State — текущее состояние канала (design.md D7); до старта Run — stopped.
func (e *Events) State() EventsState {
	if e == nil {
		return EventsStopped
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.state
}

// setState — смена состояния канала со строкой журнала
// `[events] state=<state> reason=<reason>` (design.md D7: без путей и без
// байтов курсора; повтор той же пары state+reason не логируется — смена
// причины при том же состоянии пишется как переход). Причины syncing:
// no-cursor, cursor-expired, cursor-invalid, recovered, reconcile-stale,
// walk-pending (два последних — долг полного обхода на старте,
// fix-cfapi-events-reconcile-schedule D5/D7); live: cursor-accepted,
// walk-done; degraded: unimplemented, protocol, permission, stream-timeout;
// stopped: shutdown.
func (e *Events) setState(st EventsState, reason string) {
	e.mu.Lock()
	changed := e.state != st || e.stateReason != reason
	e.state = st
	e.stateReason = reason
	e.mu.Unlock()
	if changed {
		logger.Infof("[events] state=%s reason=%s", st, reason)
	}
	e.markStateMetrics(st) // gauge cfapi_events_state (задача 9.1)
	if st == EventsLive {
		e.wsMarkLive() // исключение стартового обхода истекает с первым live (задача 8.1)
	}
}

// markRunDone — Run завершился (задача 9.1): Shutdown ждёт этот сигнал,
// отсчитывая таймаут завершения текущей мутации применителя.
func (e *Events) markRunDone() {
	e.runDoneOnce.Do(func() { close(e.runDone) })
}

// nowFn — текущий момент по часам подписчика (задача 8.1); поле now
// заполняет newEvents (time.Now), тесты расписания подставляют свои часы.
func (e *Events) nowFn() time.Time {
	if e.now != nil {
		return e.now()
	}
	return time.Now()
}

// eventsStateDir — каталог состояния для events.cursor: каталог журнала
// операций (events.cursor рядом с ops.journal — design.md D8; serve ставит
// журнал раньше WithEvents — design.md D13), а без журнала (режим
// диагностики/тестов) — каталог тома по умолчанию (index.go DefaultStateDir).
func (p *Provider) eventsStateDir() string {
	if p.journal != nil {
		return filepath.Dir(p.journal.path)
	}
	return DefaultStateDir(p.volume)
}
