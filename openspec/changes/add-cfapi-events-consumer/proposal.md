# Proposal: add-cfapi-events-consumer

## Why

Серверная часть канала событий применена в ветке (`fix-outbox-trim-zero-guard`,
`add-watch-events-rpc`, `add-meta-events-bridge`; capability `domain-events-delivery`):
drive-meta-proxy доставляет изменения hub по server-streaming RPC `WatchEvents` с
порядком по курсору, фильтрацией по поддереву сеанса и правам, сердцебиением и явным
отказом курсора. Клиент эти события не потребляет: пространство имён CfAPI-маунта
обновляется только обходом при старте провайдера — осознанный PoC-компромисс линии v3
(сценарий «Правка с другой машины подтягивается на рестарте» объявлен временным;
документ-требований `docs/v3-server-events-requirements.md` в репо приложения, волна 1
«события вместо рестарта»).

## What Changes

- **Подписчик в `pkg/meta`**: `WatchEventsStreamer` (необязательный интерфейс клиента
  меты), `OpenWatchEvents` по образцу `ScanChangelog` (заголовки сеанса
  `x-session-id` + authorization, `protocol_version = 1`, курсор), колбэк
  `SetOnAuthzGenerationChange` на смену поколения полномочий в ответе heartbeat сеанса.
- **Применитель в `pkg/cfprovider`**: потребитель стрима с машиной состояний
  `stopped|syncing|live|degraded`, курсор-файл `events.cursor` в state-dir (атомарная
  запись, троттлинг 500 событий/5с), дедуп по uuid (окно 10000), один последовательный
  применитель (буфер ≤8192 событий / 16 МиБ), отложенные события (busy 60с / журнал
  600с), маппинг всех семи типов `WatchEventType` + синтетики границы на существующие
  примитивы (`checkFreshness`-вердикты, `createEntry`, `classifyIdentity`,
  `store.Update`, `os.Rename` + перенос индекса, `markSelfEvent`, инвалидация кэшей
  `fs.FileSystem`), реконнект 1с→60с с джиттером, watchdog 3 пропущенных heartbeat,
  DEGRADED = PoC-поведение.
- **Обход**: `RunWalk` (реентерабельный полный обход без `Stop()`), `RunLocalScan`
  (локальная часть сверки без листинга hub), resync snapshot+tail (≤1/10мин),
  peak-hours-окно пн–пт 09:00–12:59:59 МСК в UTC (автоматические обходы вне окна,
  отложенный resync на 13:00 + джиттер ≤30мин), периодический reconciliation-walk 24ч
  + джиттер ≤30мин как предохранитель конфликтов, журнал касаний и предохранитель
  устаревшего листинга для согласования обхода с применителем.
- **Wiring**: флаг serve `--events-subscription` (default `false`), запуск потребителя
  в `cmd/clouddrive.go` после `WaitReady` (при выключенном флаге — прежний
  `StartWalk`-путь без изменений), `Shutdown(5s)` перед `provider.Stop()`.
- **Метрики**: `cfapi_events_*` (толерантная регистрация, без путей и секретов),
  строки журнала `[events] state=…` без слова FATAL — супервизор приложения не
  реагирует.

## Non-goals

UI/индикаторы и ручной resync (волна 2); изменения proto, моста, outbox и серверного
контракта `domain-events-delivery`; новые примитивы CfAPI/WinFsp; HTTP-эндпоинт метрик;
персистенция окна дедупликации; изменения поведения serve при выключенном флаге;
зазор D8 (продюсер `--outbox-enabled` на прокси — компаньон-чарт
`add-drive-meta-proxy-events-bridge` в agio-cloud, вне этого change); wire-протокол v2.

## Capabilities

### ADDED

- `domain-cfapi-events-consumer` — клиентский контракт: флаг и одна подписка на
  процесс, протокол и состояния, курсор на диске, реконнект/сердцебиение/сон,
  деградация, дедуп и порядок, буфер/память, применение всех семи типов + синтетики,
  отложенные события, инварианты применителя, resync, peak hours, reconciliation-walk,
  смена поколения полномочий, read-only, завершение, метрики.

### MODIFIED

- `domain-cfapi-provider` — «Сверка при старте» делится на локальную часть и часть по
  листингу hub; режим при запуске выбирается по флагу и курсору подписки; полный обход
  при включённом флаге удаляет призраки и не выгружает по устаревшему листингу.

### ADDED (в `domain-cfapi-provider`)

- «Точки входа обхода» — `walkCore`/`RunWalk`/`ErrWalkRunning`/`RunLocalScan` при
  неизменном одноразовом `StartWalk`.
- «Согласование обхода с применителем» — журнал касаний, лимит переполнения.

### skip_specs

`domain-events-delivery` — серверный контракт не меняется, клиентские дельты ссылаются
на его гарантии (курсор, сердцебиение, статусы D-18). Остальные capabilities форка —
без изменений.

## Impact

- Код: `pkg/meta/watch.go` (новый), `pkg/meta/grpc_client_events.go` (новый),
  `pkg/meta/grpc_client.go` (колбэк поколения), `pkg/cfprovider/events*.go` (новые),
  `pkg/cfprovider/localstate.go` (новый), `pkg/cfprovider/{walk,freshness,journal,index}.go`
  (рефакторинг без изменения поведения PoC), `cmd/clouddrive.go` (флаг, wiring).
- Совместимость: выключенный флаг — поведение байт-в-байт прежнее; v2-клиенты RPC не
  вызывают; движок против прокси без моста — DEGRADED, процесс жив.
- Релиз: приложение передаёт флаг только с движком, где флаг есть
  (change `add-engine-events-subscription` в репо приложения — второй, после этого).
