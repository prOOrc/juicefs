# Design: fix-cfapi-events-cursor-precision

## Context

Позиция подписчика живёт в трёх местах:

- на диске — `events.cursor` (`events_cursor.go`), поле `lastSaved`;
- в памяти — `eventsCursor.lastApplied` (то, что вернёт `Applied()` для реконнектов,
  watchdog и переподписки, `events_cursor.go:184-188`);
- в буфере — `eventsBufferItem.cursor` у каждого события (`events_buffer.go:38-41`).

Сегодня вторая и третья точки обгоняют применителя:

```go
// pkg/cfprovider/events_stream.go:492-509 (сейчас)
case *pb.WatchEventsResponse_Events:
    batch := f.Events
    for _, ev := range batch.GetEvents() {
        if !e.buf.push(ev, batch.GetCursor()) { // курсор — КОНЕЦ батча у каждого события
            ...
        }
    }
...
case *pb.WatchEventsResponse_Heartbeat:
    // Позиция остаётся у хвоста и по троттлингу (design.md D8).
    if err := e.cursor.MarkApplied(f.Heartbeat.GetCursor()); err != nil { ... }

// pkg/cfprovider/events_apply.go:184-197 (сейчас): MarkApplied после КАЖДОГО события
// pkg/cfprovider/events_cursor.go:194-198 (сейчас): Reset пишет диск, lastApplied не трогает
```

`applyItem` уже умеет «пустое» событие: `ev == nil → markCursorApplied(it.cursor)`
(`events_apply.go:186-189`).

Серверная фактура (`pkg/meta/events_bridge_server.go:115-126`, `:318-329`): пустой запрос —
хвост (`WatchStarted.cursor` = id новейшей записи); `0-0` — «с начала окна удержания»;
`0-0` же возвращается в `WatchStarted` и сердцебиениях при пустом кольце; любая иная позиция
при пустом кольце — `EXPIRED`.

## Goals / Non-Goals

**Goals:** применённая позиция (память и диск) никогда не обгоняет позицию, предшествующую
старейшему неприменённому событию; смена поколения не наследует прежнюю позицию; `0-0` не
переживает рестарт как подтверждённая позиция.

**Non-Goals:** формат файла, троттлинг, атомарность; правила реконнекта; серверная семантика
`0-0`; сохраняемые признаки старта (change `fix-cfapi-events-reconcile-schedule`).

## Decisions

### D1. Событие несёт позицию до батча, маркер — позицию батча

```go
// pkg/cfprovider/events_stream.go — pumpStream
var delivered []byte // позиция, полностью доставленная в буфер до текущего батча
...
case *pb.WatchEventsResponse_Started:
    eventsFramesTotal.WithLabelValues("started").Inc()
    if err := e.cursor.Reset(f.Started.GetCursor()); err != nil { ... }
    delivered = append([]byte(nil), f.Started.GetCursor()...)
    sigs <- streamSignal{kind: sigStarted, started: f.Started}
case *pb.WatchEventsResponse_Events:
    eventsFramesTotal.WithLabelValues("batch").Inc()
    batch := f.Events
    end := batch.GetCursor()
    for _, ev := range batch.GetEvents() {
        if !e.buf.push(ev, delivered) { // позиция ДО батча: событие ещё не в применённой позиции
            lastErr = ctx.Err()
            return
        }
    }
    if n := len(batch.GetEvents()); n > 0 {
        if !e.buf.push(nil, end) { // маркер конца батча: позиция двигается только здесь
            lastErr = ctx.Err()
            return
        }
    }
    delivered = append(delivered[:0], end...)
```

Каждое событие батча при применении сообщает позицию, которая уже была применённой, — записи
нет (`MarkApplied`: «позиция не изменилась — писать нечего», `events_cursor.go:157-159`).
Только маркер конца батча двигает позицию. Обрыв на любом событии батча оставляет позицию
предшествующей батчу — после рестарта батч доставляется целиком; повторное применение
идемпотентно по маппингу (design.md D10).

### D2. Сердцебиение — маркер в той же очереди

```go
case *pb.WatchEventsResponse_Heartbeat:
    eventsFramesTotal.WithLabelValues("heartbeat").Inc()
    // Позиция сердцебиения применяется только после всего полученного до него:
    // маркер идёт через буфер за событиями предыдущих батчей.
    if !e.buf.push(nil, f.Heartbeat.GetCursor()) {
        lastErr = ctx.Err()
        return
    }
```

Свойство: в момент применения маркера сердцебиения все события, полученные по стриму до
него, применены (буфер FIFO). События, полученные после сердцебиения, имеют id больше его
позиции, поэтому неприменённые «хвосты» позицию не нарушают. Альтернатива «продвигать
позицию сердцебиения, только когда буфер пуст» (отдельное поле + повторные проверки)
даёт то же свойство большим числом состояний — отклонена. При тишине поведение прежнее:
позиция остаётся у хвоста (design.md D8), иначе кольцо вытеснит её.

Маркеры занимают слоты счётчика `maxEvents` буфера (при батче 64 события — не более 1/65
ёмкости); тест бюджета памяти («Нагрузка в пределах бюджета») ставит события без маркеров и
не меняется. `eventPayloadBytes(nil) == 0` — байтовый учёт не растёт.

### D3. `Reset` меняет и позицию в памяти

```go
// pkg/cfprovider/events_cursor.go
func (c *eventsCursor) Reset(cursor []byte) error {
    c.mu.Lock()
    defer c.mu.Unlock()
    // Новое поколение: прежняя применённая позиция недействительна — иначе реконнект
    // до первого применённого события повторит запрос отклонённого курсора (F-12).
    c.lastApplied = append([]byte(nil), cursor...)
    return c.saveLocked(cursor)
}
```

`WatchStarted` — подтверждение запрошенной позиции (спека «Открытие стрима и протокол»);
после него применённой считается позиция кадра.

### D4. `0-0` не попадает на диск как позиция

```go
// pkg/cfprovider/events_cursor.go
// eventsCursorWindowStart — старт окна удержания сервера (pkg/meta/events_bridge.go
// eventsCursorWindowStart): в памяти — легитимная позиция повтора, на диске — нет.
const eventsCursorWindowStart = "0-0"

// onDiskCursor — позиция в виде, который хранится в файле: 0-0 → пустой курсор
// (Load вернёт «отсутствует»: следующий старт — хвост и полный обход).
func onDiskCursor(cursor []byte) []byte {
    if string(cursor) == eventsCursorWindowStart {
        return nil
    }
    return cursor
}
```

`saveLocked` пишет и запоминает в `lastSaved` значение `onDiskCursor(cursor)`;
`MarkApplied` сравнивает с `lastSaved` тоже нормализованную позицию — иначе каждое
сердцебиение пустого кольца перезаписывало бы файл и накручивало
`cfapi_events_cursor_saves_total`. `Load` прогоняет прочитанную позицию через ту же
нормализацию: файл с `0-0`, записанный прежней версией, считается отсутствующим сразу, без
ожидания первой перезаписи.

Почему нельзя просто выбросить `0-0` и в памяти: реконнект с пустым курсором — для сервера
новая хвостовая подписка, а для клиента — сигнал повторной синхронизации (полный обход на
каждом пробуждении из сна, пока кольцо пусто). Внутри жизни процесса `0-0` корректен: окно
ещё не могло быть обрезано мимо применённой позиции без ведома применителя. Опасен только
рестарт: сервер принимает `0-0` вечно, даже когда окно давно обрезано.

## Risks / Trade-offs

- [Буфер заполнен, читатель блокируется на `push` маркера] → та же обратная связь, что у
  событий: `slow consumer` → реконнект с применённой позицией, которая теперь честна.
- [Позиция на диске отстаёт от реальной на размер неприменённого батча] → осознанно: цена
  повторного применения одного батча против потери его хвоста.
- [После рестарта при пустом кольце — полный обход] → кольцо пусто, только если том не выдал
  ни одного события; ценой одного обхода закрывается невосполнимая дыра окна удержания.
- [Тесты, фиксировавшие прежнее продвижение] → обновляются с объяснением в tasks.md; перечень
  выясняется на apply по прогону `go test ./pkg/cfprovider/ -run 'TestEvents' -count=1`.

## Migration Plan

Формат файла не меняется. Существующий `events.cursor` с `0-0` (записан прежней версией)
после обновления читается как отсутствующий: следующий старт — хвост и полный обход (D4,
`Load`). Иных действий при установке образа не требуется.

## Open Questions

- (нет блокирующих)
