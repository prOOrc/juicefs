# Design: fix-cfapi-events-reconcile-schedule

## Context

Стартовый вердикт и планировщик (`pkg/cfprovider/events_stream.go:417-458`,
`events_walk.go:354-461`):

```go
// handleStarted (сейчас)
if genHadCursor && !genTail {
    e.setState(EventsLive, reasonCursorAccepted)
    if firstVerdict {
        e.requestWalk(ctx, NeedLocalScan, WalkReasonStartup) // и всё: полного обхода нет
    }
    return
}

// executeWalk (сейчас): успех полного обхода → lastFullWalkEnd (память) → scheduleReconcile
e.mu.Lock()
e.lastFullWalkEnd = e.nowFn()
e.mu.Unlock()
e.wsMarkTailDone()
e.scheduleReconcile(ctx)
```

`lastFullWalkEnd` не переживает рестарт (`events.go:243`), а `scheduleReconcile` не вызывается
ниоткуда, кроме успешного полного обхода. Позиция хвостовой подписки сохраняется до начала
обхода (`pumpStream`: `cursor.Reset(Started.GetCursor())`, `events_stream.go:488`), поэтому
остановка посреди обхода оставляет на диске «подтверждённый» курсор.

Причины обхода (`events.go:57-66`): `startup`, `no-cursor`, `cursor-expired`, `cursor-invalid`,
`degraded-recovery`, `scheduled-24h`, `authz`. Причины состояния `syncing`:
`no-cursor`, `cursor-expired`, `cursor-invalid`, `recovered`.

## Goals / Non-Goals

**Goals:** при любом старте с подпиской полный обход выполняется не реже, чем раз в
`ReconcileInterval` + джиттер, считая по persisted-отметке; остановка посреди обхода не
оставляет «live»-старт с частично построенным пространством имён.

**Non-Goals:** значения периодов/лимита/окна; вынос обхода из цикла `Run`; правила удалений и
сверки свежести внутри обхода; формат позиций и троттлинг.

## Decisions

### D1. Два необязательных поля записи `events.cursor`

```go
// pkg/cfprovider/events_cursor.go
type eventsCursorRecord struct {
    ProtocolVersion int    `json:"protocol_version"`
    Cursor          string `json:"cursor"`
    SavedAt         string `json:"saved_at"`
    // Отметка полного обхода (change fix-cfapi-events-reconcile-schedule). Оба поля
    // необязательные: старая запись читается как «обход не завершался / не начинался»,
    // старый бинар — игнорирует неизвестные поля encoding/json.
    LastFullWalkAt string `json:"last_full_walk_at,omitempty"` // RFC3339 UTC
    WalkPending    bool   `json:"walk_pending,omitempty"`     // обход начат и не завершён
}

type eventsCursor struct {
    // ... прежние поля ...
    fullWalkAt  time.Time // last_full_walk_at; нулевое — полный обход не завершался
    walkPending bool      // walk_pending
}
```

`Load` разбирает `last_full_walk_at` `time.Parse(time.RFC3339)`; ошибка разбора — только
поле считается отсутствующим, курсор записи действует. `saveLocked` маршалит текущие
`c.fullWalkAt`/`c.walkPending` в каждой записи — троттлинг и `Reset` их не теряют.
Неразбираемая отметка не ломает запись: курсор важнее отметки (потеря отметки стоит одного
лишнего обхода, потеря курсора — повторной синхронизации).

### D2. Отметка на старте и по завершении полного обхода

```go
// pkg/cfprovider/events_cursor.go
// MarkFullWalkStarted — полный обход начат: признак на диск принудительно (обход,
// не завершённый до остановки процесса, повторяется на старте).
func (c *eventsCursor) MarkFullWalkStarted() error {
    c.mu.Lock()
    defer c.mu.Unlock()
    c.walkPending = true
    return c.saveLocked(c.positionOnDiskLocked())
}

// MarkFullWalkDone — полный обход завершился успешно: отметка + снятый признак.
func (c *eventsCursor) MarkFullWalkDone(at time.Time) error {
    c.mu.Lock()
    defer c.mu.Unlock()
    c.fullWalkAt, c.walkPending = at.UTC(), false
    return c.saveLocked(c.positionOnDiskLocked())
}

// positionOnDiskLocked — позиция для принудительной записи: применённая, иначе сохранённая.
func (c *eventsCursor) positionOnDiskLocked() []byte {
    if len(c.lastApplied) > 0 {
        return c.lastApplied
    }
    return c.lastSaved
}
```

```go
// pkg/cfprovider/events_walk.go — executeWalk
if need == NeedFullWalk {
    e.wsCountStart()
    eventsWalksTotal.WithLabelValues(string(reason)).Inc()
    if err := e.cursor.MarkFullWalkStarted(); err != nil {
        logger.Warnf("events cursor: %v", err)
    }
}
err := e.hooks.Walk(ctx, need, reason)
if err != nil { /* как прежде: признак остаётся установленным, включая отмену serve */ }
if need == NeedFullWalk {
    e.mu.Lock()
    e.lastFullWalkEnd = e.nowFn()
    e.mu.Unlock()
    if err := e.cursor.MarkFullWalkDone(e.lastFullWalkEnd); err != nil {
        logger.Warnf("events cursor: %v", err)
    }
    e.wsMarkTailDone()
    e.scheduleReconcile(ctx)
    switch reason {
    case WalkReasonNoCursor, WalkReasonCursorExpired, WalkReasonCursorInvalid,
        WalkReasonReconcileStale, WalkReasonWalkPending:
        if e.State() == EventsSyncing {
            e.setState(EventsLive, reasonWalkDone)
        }
    }
}
```

Признак ставится на каждый полный обход (включая периодический и `authz`): равномерное
правило «начатый и не завершённый обход повторяется на старте» закрывает заодно обрыв
`authz`-обхода, который иначе не повторился бы никогда (смена поколения — внутрипроцессное
событие).

### D3. Стартовый вердикт: долг обхода выводится из сохранённого состояния

```go
// pkg/cfprovider/events_stream.go — handleStarted
if genHadCursor && !genTail {
    if reason, owed := e.startupWalkOwed(); owed {
        // Позиция принята, но полнота пространства имён не доказана: полный обход до live.
        // Причина фиксируется при первом вердикте (setState дедуплицирует повторы пары).
        e.setState(EventsSyncing, reason)
        e.startupWalk(ctx, reason)
        return
    }
    if firstVerdict {
        e.armReconcileFromMark(ctx) // свежая отметка: периодический обход от неё
    }
    e.setState(EventsLive, reasonCursorAccepted)
    if firstVerdict {
        e.requestWalk(ctx, NeedLocalScan, WalkReasonStartup)
    }
    return
}

// startupWalkOwed — нужен ли полный обход до live; причина долга.
func (e *Events) startupWalkOwed() (WalkReason, bool) {
    if e.cursor.WalkPending() {
        return WalkReasonWalkPending, true
    }
    if at := e.cursor.FullWalkAt(); at.IsZero() || e.nowFn().Sub(at) > e.reconcileInterval() {
        return WalkReasonReconcileStale, true
    }
    return "", false
}
```

`startupWalk` — `e.requestWalk(ctx, NeedFullWalk, reason)`; стартовый обход идёт до первого
`live`, поэтому попадает под существующее исключение `walkStartupExempt`
(`events_walk.go:593-597`): без лимита 10 минут и без переноса по окну. Обход выполняется
синхронно в цикле `Run`, как хвостовой. Неудача хука (включая `ErrWalkRunning`) оставляет
долг: `walkPending` уже `true` (D2), так что каждый следующий `WatchStarted` повторяет
попытку, пока обход не завершится; состояние до тех пор `syncing`.

Причина `walk-pending` проверается первой: она точнее описывает состояние файла. Чтобы
повторные `WatchStarted` печатали ту же пару state+reason, причина первого вердикта
запоминается в `eventsWalkState` (`startupReason`) до успешного завершения обхода.

### D4. Планирование периодического обхода от отметки

```go
// pkg/cfprovider/events_walk.go
func (e *Events) armReconcileFromMark(ctx context.Context) {
    e.scheduleReconcileAt(ctx, e.cursor.FullWalkAt())
}

// scheduleReconcile — теперь частный случай: база — момент завершения обхода.
func (e *Events) scheduleReconcile(ctx context.Context) { e.scheduleReconcileAt(ctx, e.nowFn()) }

func (e *Events) scheduleReconcileAt(ctx context.Context, base time.Time) {
    at := base.Add(e.reconcileInterval()).Add(e.walkJitter())
    if e.inPeakWindow(at) { // пока действует требование «Окно пик-часов»
        at = e.peakEndOfDay(at).Add(e.walkJitter())
    }
    e.wsSchedule(walkRequest{ctx: ctx, need: NeedFullWalk, reason: WalkReasonScheduled24h, at: at},
        fmt.Sprintf("[events] reconcile scheduled_at=%s", at.UTC().Format(time.RFC3339)))
}
```

При свежей отметке момент всегда в будущем: иначе сработала бы ветка `reconcile-stale`.
Единый слот планировщика (`wsSchedule`: перебивает только более ранним моментом) не даёт
конфликта с отложенными resync/authz.

### D5. Новые константы и причины

```go
// pkg/cfprovider/events.go
WalkReasonReconcileStale WalkReason = "reconcile-stale" // отметка полного обхода отсутствует или устарела
WalkReasonWalkPending    WalkReason = "walk-pending"    // прошлый полный обход не завершён
```

Причины `syncing` в строках `[events] state=… reason=…`: `reconcile-stale`, `walk-pending`.
Метка `cfapi_events_walks_total{reason}` получает два новых значения; новых семейств нет.

## Risks / Trade-offs

- [Первый старт после обновления — полный обход (отметки в старом файле нет)] → осознанно:
  один обход закрывает дыру «рестарт без обхода»; время в `syncing` видно в журнале и
  (через `add-tray-events-state`) в трее как «Индексация».
- [Стартовый обход синхронно блокирует цикл `Run` на время обхода] → прежнее поведение
  хвостового обхода; читатель стрима и применитель работают в своих горутинах, события
  применяются. Watchdog на время обхода не тикает (F-15, вне рамок).
- [Сдвиг системных часов назад (отметка в будущем)] → считается свежей, следующий обход
  запланирован на отметку + 24 ч. Часы вперёд — лишний обход на старте. Дешёвые исходы.
- [Каждый полный обход добавляет две принудительные записи `events.cursor`] → две атомарные
  записи за обход; периодический обход — раз в 24 ч.
- [Отказ записи отметки (диск недоступен)] → Warn; поведение в памяти остаётся корректным,
  на старте — лишний обход.

## Migration Plan

Формат обратно и вперёд совместим (необязательные поля). Действий при установке нет.

## Open Questions

- (нет блокирующих; значения 24 ч / джиттер / окно пик-часов — предмет
  `fix-cfapi-events-v02-semantics`)
