# Proposal: add-redis-pool-metrics

## Why

Prod-инцидент sigma s3-gateway 01.12: nested borrow redis-коннов из watch-колбэков клинчил
пул (PoolSize=10, 873 «redis: connection pool timeout», EIO ~2ч, откат на v1.4.1). Фикс
`fix-redis-pool-clinch` влит (73a526ec8 + интеграция 3f88947ff), но состояние пула
наблюдается только по Loki-логам. Критерий stage-soak T6 «Timeouts==0» требует машинной
проверки: счётчик `Timeouts` go-redis `PoolStats()` — это число таких ошибок в источнике.
Решение владельца 01.12: экспорт `PoolStats()` в prometheus-метрики и алерты — отдельным
change **до** stage-soak/канари. В agio-деплое redis-пулы живут в подах meta-proxy
(stage-gateway ходит через `grpc://…meta.drive.agio.services`), а у meta-proxy нет ни
registry, ни metrics-эндпоинта — без его добавления метрик в кластере не будет.

## What Changes

- Новый коллектор в pkg/meta (`redis_metrics.go`) экспортирует поля go-redis `PoolStats`
  как prometheus-метрики семейства `go_redis_pool_*` (кумулятивные — Counter с `_total`,
  мгновенные — Gauge), on-scrape (без фоновой горутины), единственная переменная метка
  `engine`.
- `redisMeta` получает `RedisPoolStats()` и `InitMetrics` (шаблон `dbMeta.InitMetrics`,
  sql.go:570-576): mount и gateway с прямым redis получают метрики пула без других
  изменений; переопределение вызывает `baseMeta.InitMetrics` первым (не теряются
  `meta_ops_*`/`transaction_*`/mlock/crypto-метрики).
- `juicefs meta-proxy` получает флаг `--metrics` (дефолт `127.0.0.1:9567`, пустое значение —
  выключено); `/metrics` через существующие `exposeMetrics`/`wrapRegister`
  (`mp="meta-proxy"`); registry содержит только коллектор redis-пула.
- `MetaProxyServer` сохраняет ссылку на базовый движок; `enginePool` получает
  `forEachEngine` (под `mu`); снапшот PoolStats всех живых движков: `engine="base"` для
  базового, `engine=<ключ пула>` для каждого chroot-движка; движки без go-redis
  (например grpcMeta) пропускаются.
- docs/en и docs/zh_cn `reference/p8s_metrics.md`: раздел «Redis connection pool» по образцу
  «SQL connection pool».

## Capabilities

### New Capabilities

- `redis-pool-metrics`: экспорт go-redis PoolStats redis-движка мета-слоя в
  prometheus-метрики (семейство `go_redis_pool_*`, метка `engine`).

### Modified Capabilities

- `domain-meta-proxy`: новое требование «Metrics endpoint» — флаг `--metrics` и per-engine
  экспорт статистики redis-пулов всех живых движков прокси.

## Non-goals

- Транзитивные borrows (resolveCase/Access/insertACL/incrCounter) — отдельный follow-up
  change (зафиксирован в fix-redis-pool-clinch).
- Алерты, дашборд, Helm-чарт drive-meta-proxy, stage values, деплой — репо agio-cloud,
  отдельный change `add-drive-redis-pool-monitoring` (PrometheusRule — primary;
  Loki-managed алерты вне цикла, soak-проверка логов вручную LogQL).
- Общие meta-метрики chroot-движков в прокси (`meta_ops_*`, `used_space` и т.п.) и
  per-engine регистрация с Unregister — follow-up; в registry прокси в этом change только
  redis-пул.
- Экспорт нестандартных полей форка `Unusable`/`PubSubStats` — не включаются (не
  upstream-семантика; при потребности — follow-up).
- Изменение дефолтов `--metrics` у mount/gateway и их registry-состава — не делается.
- Prod-деплой, Windows-клиент agio-drive, сборка/релиз образов — вне change.

## Related Requirements

Действующее SoT по мониторингу отсутствует (grep `metric|prometheus` по openspec/specs/ —
только `sts_refresh_failures` в drive-sts-client); juicefs-метрик/алертов в agio-cloud нет
(факт explorer 01.12). Капабилити `domain-outbox` (синк fix-redis-pool-clinch) фиксирует
запрет nested borrow — данный change даёт наблюдаемость того же класса риска через метрики
пула. Инцидентная фактура — `SIGMA_S3GW_POOL_STARVATION_LOGS_20261201.md` (agio-cloud).

## Impact

- **Код**: pkg/meta/redis_metrics.go (новый), pkg/meta/redis.go (RedisPoolStats/InitMetrics),
  pkg/meta/interface.go (если провайдер-интерфейс экспортируется наружу — по решению кодера
  достаточно unexported-проверки), pkg/meta/grpc_server.go (сохранение базового движка),
  pkg/meta/grpc_server_session.go (forEachEngine), cmd/meta_proxy.go (флаг + glue), docs.
- **Тесты**: pkg/meta/redis_metrics_test.go (коллектор: значения/типы/лейблы, after-close,
  InitMetrics-семантика, дубль-регистрация), pkg/meta grpc_server-тест снапшота (base +
  chroot-ключи, пропуск non-go-redis движка, отсутствие дублей).
- **Совместимость**: публичные API не меняются; новый флаг `--metrics` у meta-proxy —
  additively; у mount/gateway поведение не меняется; чарт agio-cloud должен катиться
  **одним релизом с образом** (старый бинарь на чарте с `--metrics` уйдёт в crash-loop).
- **Эксплуатация**: `go_redis_pool_timeouts_total` — прямой машинный критерий soak T6;
  алерты (PrometheusRule) — в agio-cloud change.
