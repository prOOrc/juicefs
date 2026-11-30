# Design — fix-outbox-trim-zero-guard

## Architectural Context

- Публикация события идёт в той же `TxPipelined`, что и мутация (`pkg/meta/redis.go:1352`,
  `publishFileWrittenToPipe` `redis_event.go:42/54`). `XAdd` и `XTrimMaxLen` ставятся в конвейер
  в `pkg/meta/redis_outbox.go:90-98` (одиночный вариант `AddEvent`, `:81`; поле payload —
  `"data"` со строкой JSON, `:90-94`) и `:114-122` (пакетный `AddEventToPipe`, `:100`; `XTrimMaxLen`
  `:120-121`). Других вызовов `XTrimMaxLen` в репозитории нет.
- `TrimMaxLen` — поле `OutboxConfig` (`pkg/meta/config.go:38-48`), дефолт 10000
  (`config.go:86`). Флаг `--trim-max-len` объявлен в `cmd/outbox.go:115-120` (Int64Flag, дефолт
  10000, env `JFS_OUTBOX_TRIM_MAX_LEN`) → `outboxCfg` (`:259`) → `meta.NewRedisOutbox` (`:265`).
  Для meta-proxy `outboxConfFromContext` (`cmd/meta_proxy.go:70-79`) `TrimMaxLen` не трогает —
  всегда дефолт 10000.
- go-redis v9 отправляет `XTRIM key MAXLEN <n>` для любого `n`, включая 0.

## Component Map

| Компонент | Файл | Изменение |
|---|---|---|
| Публикация outbox | `pkg/meta/redis_outbox.go` | гард в двух точках |
| Тесты | `pkg/meta/redis_outbox_test.go`, `cmd/outbox_test.go` | новые |

## Execution Flow

Публикация → `pipe.XAdd` → (`TrimMaxLen > 0` ? `pipe.XTrimMaxLen` : ничего) → `EXEC`.
Остальное без изменений: потребители записи (`RedisOutbox.processMessage`, `redis_outbox.go:320`,
читает `msg.Values["data"]`, `json.Unmarshal` `:339`) и relay `juicefs outbox` не затрагиваются.

## Ключевой блок

```go
// pkg/meta/redis_outbox.go — одиночный вариант (:96) и пакетный (:120-121)
pipe.XAdd(ctx, &redis.XAddArgs{Stream: o.stream, Values: values})
if o.config.TrimMaxLen > 0 {
	pipe.XTrimMaxLen(ctx, o.stream, o.config.TrimMaxLen)
}
```

## Invariants

- I1. При `TrimMaxLen > 0` последовательность команд конвейера не меняется.
- I2. При `TrimMaxLen <= 0` команда `XTRIM` не отправляется.
- I3. Пропуск `XTrimMaxLen` ничего не сдвигает у вызывателей: `AddEventToPipe` не сохраняет
  cmd-указатели XAdd/XTrim, publish-точки в `TxPipelined` (`redis.go:1612-1614`, `:1927/:2316`,
  `:2793-2795`, `:3232`) результатов конвейера по индексу не читают; по указателю читается только
  нерелевантный `rpush` (`redis.go:3226/:3240`, вне outbox). Проверено фактурой.

## Decisions & Rationale

- **D-01 Гард в двух точках, а не `XAddArgs.MaxLen`.** Замена `XADD` + `XTRIM` на
  `XADD … MAXLEN` меняет поведение для `TrimMaxLen > 0` и wire-трафик; минимум изменений —
  условный пропуск команды.
- **D-02 Условие `> 0`, а не `!= 0`.** Отрицательное значение так же не должно запускать `XTRIM`.
- **D-03 Справка и дефолт не трогаются** — код приводится к уже обещанному поведению
  (`"Maximum length of the Redis stream (0 to disable trimming)"`, `cmd/outbox.go:115-120`).
- **D-04 Отдельный change:** не связан контрактом с F0/F1, не должен блокировать их ревью.

## Integration Points

- Потребители окна удержания: релей `juicefs outbox` и мост `add-meta-events-bridge`. При
  `TrimMaxLen = 0` мост использует кольцо 10000 (design `add-meta-events-bridge`, D-04).
- Значение по умолчанию для meta-proxy — 10000 (`DefaultConf`); гард в этом change фактически
  защищает standalone-команду `juicefs outbox` и прямых пользователей `--trim-max-len 0`.

## Open Questions

Нет — инвариант I3 (читают ли вызыватели результаты конвейера по индексу) закрыт фактурой.
