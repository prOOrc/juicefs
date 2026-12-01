# Tasks: add-redis-pool-metrics

## 1. Коллектор пула (pkg/meta/redis_metrics.go — новый файл)

- [x] 1.1 Типы `RedisPoolSample{Engine string; Stats *redis.PoolStats}` (nil Stats = skip) и
      `NewRedisPoolCollector(sources func(ctx context.Context) []RedisPoolSample)
      prometheus.Collector`; константа `EngineBase = "base"`; 9 Desc — 6 Counter
      (`go_redis_pool_hits_total`, `go_redis_pool_misses_total`, `go_redis_pool_timeouts_total`,
      `go_redis_pool_wait_count_total`, `go_redis_pool_wait_duration_seconds_total`,
      `go_redis_pool_stale_conns_total`) + 3 Gauge (`go_redis_pool_total_conns`,
      `go_redis_pool_idle_conns`, `go_redis_pool_pending_requests`), все с меткой `engine`;
      `Collect` — ctx-таймаут 5s, без горутин; `WaitDurationNs/1e9`; имена в коде БЕЗ
      `juicefs_`-префикса. Проверка: `go build ./pkg/meta/`
- [x] 1.2 Юнит-тесты с фиксированными `*redis.PoolStats`: значения и типы (Counter/Gauge) всех
      9 метрик, WaitDurationNs→секунды, nil Stats пропущен, пустые sources → ноль метрик,
      имена без `juicefs_`-префикса, при регистрации через
      WrapRegistererWithPrefix("juicefs_") ни одно имя не начинается с `juicefs_juicefs_`.
      Проверка: `go test ./pkg/meta/ -run 'TestRedisPoolCollector' -count=1` —
      Verified-by: pkg/meta/redis_metrics_test.go::TestRedisPoolCollector
- [x] 1.3 Тест after-close: герметичный `redis.NewClient` (без сервера) → `Close()` →
      `Collect` без паники. Проверка: `go test ./pkg/meta/ -run
      'TestRedisPoolCollectorAfterClose' -count=1` —
      Verified-by: pkg/meta/redis_metrics_test.go::TestRedisPoolCollectorAfterClose

## 2. redisMeta: провайдер + InitMetrics

- [x] 2.1 `func (m *redisMeta) RedisPoolStats() *redis.PoolStats` (nil rdb → nil) и
      `func (m *redisMeta) InitMetrics(reg prometheus.Registerer)`: ПЕРВЫМ оператором
      `m.baseMeta.InitMetrics(reg)`, затем `reg.Register(NewRedisPoolCollector(...))` c
      `logger.Warnf` при ошибке (шаблон sql.go:570-576); `reg==nil || m.rdb==nil` — no-op.
      Проверка: `go build ./... && go vet ./pkg/meta/`
- [x] 2.2 Тесты InitMetrics: nil reg/nil rdb — no-op без паники; двойной вызов с одним
      registerer — один коллектор, Warnf, ошибки нет; `InitMetrics` + `InitSharedMetrics`
      с одним registerer — registry содержит `used_space`, `meta_ops_total` И
      `go_redis_pool_timeouts_total` (инвариант «не затенили» базовые метрики).
      Проверка: `go test ./pkg/meta/ -run 'TestRedisMetaInitMetrics' -count=1` —
      Verified-by: pkg/meta/redis_metrics_test.go::TestRedisMetaInitMetrics
- [x] 2.3 Гард префиксов остаётся зелёным: `go test ./pkg/meta/ -run
      'TestMetricsNotDoublePrefixed' -count=1`

## 3. Meta-proxy: перечисление движков и снапшот

- [x] 3.1 `enginePool.forEachEngine(fn func(key string, e Engine))` под `p.mu.Lock()`
      (plain Mutex, grpc_server_session.go:83); `NewMetaProxyServer` сохраняет базовый
      движок в новое поле `baseEngine Meta`; `MetaProxyServer.RedisPoolSamples(ctx)
      []RedisPoolSample` — base (type assert провайдера) + все chroot-entries (assert по
      каждому; non-go-redis движки молча пропускаются; ключ "" → `engine="base"` НЕ
      дублируется — chroot-ключ "" корневого entry входит как `"base"` только если
      baseEngine не реализует провайдера; правило: baseEngine → "base", chroot-ключи как
      есть, дубли ключей не допускаются). Проверка: `go build ./... && go vet ./pkg/meta/`
- [x] 3.2 Тест снапшота на локальном redis (skip без redis, как pool_clinch_test):
      сервер с базовым движком + два chroot-ключа → сэмплы содержат `base` и оба ключа;
      memkv-движок в роли chroot пропущен; два вызова подряд дают одинаковый набор ключей;
      после удаления entry ключ исчезает. Проверка: `go test ./pkg/meta/ -run
      'TestMetaProxyServerRedisPoolSamples|TestEnginePoolForEachEngine' -count=1` —
      Verified-by: pkg/meta/redis_metrics_test.go::TestMetaProxyServerRedisPoolSamples
      Verified-by: pkg/meta/redis_metrics_test.go::TestEnginePoolForEachEngine

## 4. Meta-proxy: --metrics эндпоинт

- [x] 4.1 Флаг `metrics` (StringFlag, дефолт `127.0.0.1:9567`) в cmdMetaProxy после
      `max-sessions`; пустое значение — выключено. Проверка: `go build ./cmd/`
- [x] 4.2 Glue после создания server (meta_proxy.go:294), до Serve: если адрес непуст —
      `registerer, registry := wrapRegister(c, "meta-proxy", c.String("authz-volume-name"))`,
      `Register(meta.NewRedisPoolCollector(server.RedisPoolSamples))` c Warnf при ошибке,
      `exposeMetrics(c, registerer, registry)`; `m.InitMetrics` в прокси НЕ вызывать
      (инвариант 5). Проверка: `go build ./... && go vet ./cmd/...`
- [x] 4.3 Гард: `grep -rn 'juicefs_go_redis_pool' pkg/ cmd/` — пусто (префикс только от
      wrapRegister)

## 5. Документация

- [x] 5.1 `### Redis connection pool` в docs/en/reference/p8s_metrics.md после SQL-раздела
      и `### Redis 连接池` в docs/zh_cn/reference/p8s_metrics.md: вводный абзац (client-side,
      метка `engine` = base / ключ chroot, семантика stale_conns = удаления коннов в форке),
      таблица 9 метрик (Name/Type/Description), абзац про rate()/increase(); формат — как
      SQL-раздел. Проверка: `grep -c juicefs_go_redis_pool_timeouts_total
      docs/en/reference/p8s_metrics.md docs/zh_cn/reference/p8s_metrics.md` — ≥1 в каждом

## 6. DoD

- [x] 6.1 `go build ./...` rc=0; `go vet ./pkg/meta/... ./cmd/...` rc=0 (полный ./... —
      пре-существенные средовые падения sdk/java+mockey, вне change)
- [x] 6.2 `go test ./pkg/meta/ -run 'TestRedisPool|TestRedisMetaInitMetrics|TestMetaProxy|TestEnginePool|TestMetricsNotDoublePrefixed' -count=1` — ok (локальный redis 6379)
- [x] 6.3 `golangci-lint run pkg/meta/... cmd/...` — новых issue в файлах диффа нет
      (базлайн шума форка байт-в-байт с feature/fix-cfapi-followups@3f88947ff)
- [x] 6.4 `openspec validate add-redis-pool-metrics --strict` — valid
- [ ] 6.5 Сквозной smoke (после сборки образа, на stage): `curl /metrics` пода meta-proxy
      содержит `juicefs_go_redis_pool_total_conns{engine="base"` и chroot-ключи; под при
      `--metrics=0.0.0.0:9567` не рестартует — приёмка на stage-деплое (вне задач кода)
