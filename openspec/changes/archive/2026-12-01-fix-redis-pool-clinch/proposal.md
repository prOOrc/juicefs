# Proposal: fix-redis-pool-clinch

## Why

Prod-инцидент sigma 01.12.2026: после деплоя fork-сборки `agio-v1.4.4_20261128b_5224e17a2` s3-gateway за 12 часов клинчует redis-пул соединений (PoolSize=10 при GOMAXPROCS=1) — 873 pool timeout, EIO на все записи ~2 часа, откат на v1.4.1. Root-cause диагностирован (расследование 01.12, explorer+architect, верифицировано 14 flush-дампами): **nested borrow второго конна из пула ВНУТРИ watch-колбэков** — публикация outbox-событий вызывает `reconstructPath` (чтения общим клиентом `rdb.Get`/`rdb.HScan` на каждом уровне дерева пути) пока watch-конн удержан транзакцией. Гейт `outbox.Enabled()` стоит после реконструкции, поэтому стоимость платится даже при выключенном outbox (воспроизведение без флагов подтверждено инцидентом). Удержание конна консервируют: вечная EIO-петля `prepareID` (pkg/vfs/writer.go), `errno()→debug.Stack` на каждый фейл (838 горутин в дампах), PoolTimeout=31s. Фикс нужен для безопасного возврата fork-линии в prod (sigma) и снятия латентного риска с ligma-stage.

## What Changes

- **Устранение nested borrow**: вычисление пути события (`reconstructPath`, снимок xattr для Moved) выносится из watch-колбэков и выполняется **до** `m.txn(...)`, под гейтом `outbox.Enabled()`; внутри txf-замыканий остаются только вызовы `tx.*`/`pipe.*`. Событие остаётся в том же MULTI/EXEC (transactional outbox сохраняется). JSON событий не меняется.
- **Бюджет на `prepareID`** (pkg/vfs/writer.go): EIO-петля ретраев NewSlice ограничивается экспоненциальным backoff с cap, лимитом попыток/времени и выходом по ctx; при исчерпании — штатная ветка «slice failed».
- **Дешёвое логирование фейлов**: `errno()` (pkg/meta/utils.go) не собирает `debug.Stack()` на горячем пути (загейчено debug-режимом), throttle повторяющихся ошибок по (операция, errno); `handleLuaResult` (pkg/meta/redis.go) выполняет fallback HGet/Get только для script-ошибок, не для pool timeout / context-ошибок.
- **Явные дефолты пула redis-меты**: `PoolSize` = max(10×GOMAXPROCS, 64), `PoolTimeout` = 5s, `ReadTimeout` = 10s (URL-параметры `pool_size`/`pool_timeout`/`read-timeout` переопределяют; решение владельца 01.12).
- **Гард-тесты**: AST-гвард «в замыканиях `txn()`/`Watch()` нет вызовов общего клиента» + рантайм-репро клинча (малый пул, глубокое дерево, параллельные мутации — ассерт: ноль pool timeout) + тест zero-cost при выключенном outbox + тест бюджета prepareID + тест throttle.

## Capabilities

### New Capabilities

_(нет)_

### Modified Capabilities

- `domain-outbox`: требование «Event emission from meta operations» — путь события и снимок xattr вычисляются **до** мета-транзакции (вне watch-колбэка), при выключенном outbox не выполняется ни одно чтение общего клиента; наблюдаемый формат событий и транзакционность (событие в том же MULTI/EXEC) сохраняются без изменений.

## Non-goals

- **go-redis форк не трогается** (replace `prOOrc/go-redis/v9 v9.18.1` в go.mod): инертность доказана дампами (ноль горутин в push-обработке), его фикс reply-desync корректен.
- **Не меняется формат и семантика событий** (типы, JSON-поля, uuid/mtime/xattrs — как в действующей domain-outbox).
- **P2 follow-ups — вне change** (кандидаты на отдельный change): отменяемость mctx в gateway и derive request-ctx; Flock polling 5ms → экспонента; кеш inode→path (path-hint) для сокращения стоимости реконструкции; экспорт `PoolStats()` в prometheus-метрики и алерты — **решение владельца 01.12: отложить отдельным change перед stage-soak/канари** (до того — Loki-алерты по логам «pool timeout»).
- **Парity Redis/SQL/KV**: outbox — Redis-only капабилити (Redis Streams), изменения сосредоточены в redis-пути; семантика мета-операций для SQL/KV не затрагивается.
- **CaseInsensi-резолв имени (`resolveCase`) и транзитивные ACL/счётчик-чтения внутри watch-колбэков** — пре-существующие остатки того же класса nested borrow (`resolveCase` base.go:1356 → `doReaddir`, только CaseInsensi; `m.Access` в `doBatchUnlink` при ACL-родителе → `doGetFacl`/`getACL`; `insertACL`/`incrCounter` в `doSetFacl`/`doStoreToken` → `rdb.IncrBy`) — follow-up change; AST-гвард сознательно их не запрещает (транзитивные `m.*`-хелперы — задокументированная слепая зона) (выявлено на apply 01.12).
- **Деплой-активности** (снятие/возврат outbox-флагов, катание образов, метрики алертинга) — операционный контур, вне change.

## Related Requirements

BRD для agio Drive отсутствует (зафиксировано в `specs/index.md`) — бизнес-документов по надёжности мета-слоя/outbox нет; действующее SoT по публикуемым событиям — `openspec/specs/domain-outbox/spec.md`. SRS-001 (шифрование, `FR-*`/`NFR-*`) к pool-клинчу отношения не имеет. Инцидентная фактура и вердикт архитектора — вне репо (отчёт расследования 01.12 в чате сессии, дайджест `SIGMA_S3GW_POOL_STARVATION_LOGS_20261201.md` в agio-cloud).

## Impact

- **Код**: `pkg/meta/redis_event.go` (вынос реконструкции), `pkg/meta/redis.go` (txn-хелперы, pool config, handleLuaResult), `pkg/vfs/writer.go` (prepareID), `pkg/meta/utils.go` (errno/throttle).
- **Тесты**: новые — AST-гвард + рантайм-репро + zero-cost-disabled + prepareID-budget + throttle (`pkg/meta/`, `pkg/vfs/`); существующие `pkg/meta/base_test.go`, `pkg/meta/redis_event_test.go`, `pkg/vfs/...` — должны остаться зелёными.
- **Совместимость**: публичные API не меняются; URL-параметры пула обратно совместимы (явные значения приоритетнее новых дефолтов); поведение потребителей событий не меняется.
