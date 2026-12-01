# redis-pool-metrics Specification

## Purpose
Экспорт статистики пула соединений go-redis redis-движка мета-слоя в Prometheus: клиент-side счётчики/гейджи семейства `go_redis_pool_*` (метка `engine` = base / ключ chroot-движка), собираемые on-scrape, как машинный критерий здоровья пула (инцидент клинча 01.12, критерий soak T6 «Timeouts==0»).

## Requirements


### Requirement: Redis engine exports go-redis pool statistics

The redis meta engine SHALL export the fields of the go-redis `PoolStats` returned by
`PoolStats()` of its `redis.UniversalClient` as Prometheus metrics of the family
`go_redis_pool_*`, one series per exported pool, all carrying the label `engine`. Metric
names in code SHALL NOT carry the `juicefs_` prefix. Кумулятивные поля SHALL экспортироваться
как Counter с суффиксом `_total` (`hits_total`, `misses_total`, `timeouts_total`,
`wait_count_total`, `wait_duration_seconds_total` — из `WaitDurationNs` в секундах,
`stale_conns_total` — монотонные удаления соединений из пула в форке go-redis); мгновенные —
как Gauge (`total_conns`, `idle_conns`, `pending_requests`).

#### Scenario: Counter fields on scrape

- **WHEN** выполняется scrape registry
- **THEN** `go_redis_pool_hits_total`, `go_redis_pool_misses_total`,
  `go_redis_pool_timeouts_total`, `go_redis_pool_wait_count_total`,
  `go_redis_pool_wait_duration_seconds_total`, `go_redis_pool_stale_conns_total` — Counter,
  равные `Hits`, `Misses`, `Timeouts`, `WaitCount`, `WaitDurationNs/1e9`, `StaleConns`

#### Scenario: Gauge fields on scrape

- **WHEN** выполняется scrape registry
- **THEN** `go_redis_pool_total_conns`, `go_redis_pool_idle_conns`,
  `go_redis_pool_pending_requests` — Gauge, равные `TotalConns`, `IdleConns`,
  `PendingRequests`

#### Scenario: Single-engine process

- **WHEN** redis-движок — единственный движок процесса (mount/gateway)
- **THEN** каждая метрика `go_redis_pool_*` несёт `engine="base"`

### Requirement: Pool collector SHALL be registered by InitMetrics

`redisMeta.InitMetrics(reg)` SHALL сначала вызвать `baseMeta.InitMetrics(reg)`, затем
зарегистрировать pool-коллектор через `reg.Register`, логируя warning вместо паники при
ошибке регистрации (включая дубль). При nil registerer или nil клиенте вызов SHALL быть
no-op.

#### Scenario: Nil registerer or nil client

- **WHEN** `InitMetrics` вызван с nil registerer или на движке с nil клиентом
- **THEN** ничего не регистрируется, процесс не паникует

#### Scenario: Duplicate registration

- **WHEN** `InitMetrics` вызван дважды с одним registerer
- **THEN** логируется warning, ошибки нет, registerer сохраняет первый коллектор

#### Scenario: Base engine metrics are preserved

- **WHEN** `InitMetrics` и `InitSharedMetrics` redis-движка вызваны с одним registerer
- **THEN** registry содержит `used_space`, `meta_ops_total` И `go_redis_pool_timeouts_total`
  — переопределение InitMetrics не затенило базовые meta-метрики

### Requirement: Pool statistics SHALL be read on scrape

Коллектор SHALL читать `PoolStats` в момент `Collect` и SHALL NOT создавать фоновые
горутины; один `Collect` SHALL быть ограничен контекстным таймаутом.

#### Scenario: Closed client

- **WHEN** `Collect` выполняется после закрытия клиента
- **THEN** коллектор возвращается без паники

### Requirement: Redis pool metrics SHALL be documented

`docs/en/reference/p8s_metrics.md` и `docs/zh_cn/reference/p8s_metrics.md` SHALL содержать
раздел про redis-пул со всеми девятью метриками `juicefs_go_redis_pool_*`, их типами и
меткой `engine` (значения `base` / ключ chroot-движка).

#### Scenario: Docs present

- **WHEN** выполняется `grep -c juicefs_go_redis_pool_timeouts_total` по обоим файлам docs
- **THEN** в каждом файле счётчик ≥ 1
