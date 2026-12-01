# Design: add-redis-pool-metrics

## Architectural Context

redisMeta (pkg/meta/redis.go:92-100) держит `rdb redis.UniversalClient` (импорт
`github.com/redis/go-redis/v9`, replace на prOOrc v9.18.1 — go.mod:372; PoolStats() есть у
интерфейса UniversalClient, prOOrc universal.go:356, **без ctx**). У `redisMeta` нет
собственного `InitMetrics` — используется унаследованный `baseMeta.InitMetrics`
(base.go:639: txDist/txRestart/opDist/opCount/opDuration + mlock/crypto);
`InitSharedMetrics` (base.go:578) регистрирует used_space/квоты/bgjob. Шаблон пула —
`dbMeta.InitMetrics` (sql.go:570-576): `m.baseMeta.InitMetrics(reg)` затем
`reg.Register(collectors.NewDBStatsCollector(...))` с Warnf при ошибке. Метрики регистрируются
в cmd-слое через `wrapRegister(c, mp, name)` (cmd/mount.go:145-169): префикс `juicefs_` +
commonLabels `mp/vol_name/juicefs_version/instance`; svcType подставляется в лейбл `mp`
(gateway: `mp="s3gateway"`, gateway.go:310). Экспортер — `exposeMetrics(c, registerer,
registry)` (mount.go:89), флаг `metrics` дефолт `127.0.0.1:9567` (flags.go:400-403).
meta-proxy: registry/эндпоинта нет; `MetaProxyServer` (grpc_server.go:44-108) **не хранит**
базовый движок (уходит в pathResolver, grpc_server.go:76-80); пул `enginePool`
(grpc_server_session.go:80-86): `mu sync.Mutex` (plain, не RWMutex), `entries
map[string]*poolEntry`, `poolEntry.engine` = `Meta` (= alias `Engine`, :45), teardown при
refs==0 (`release` :209 → goroutine `teardown` :226, безусловный `shutdownOnce.Do(Shutdown)`
:244). Флаги прокси — urfave/cli (cmd/meta_proxy.go:91-242), prometheus-импортов нет.

Поля PrOOrc `PoolStats` (internal/pool Stats, pool.go:228-241): кумулятивные `Hits, Misses,
Timeouts, WaitCount, Unusable uint32`, `WaitDurationNs int64` (нс), `StaleConns uint32`
(**монотонный** — `atomic.AddUint32` в `removeConn` на каждое удаление конна, pool.go:1228);
мгновенные `TotalConns, IdleConns, PendingRequests uint32` (Len/IdleLen живьём);
нестандартные форка: `Unusable`, `PendingRequests`, `PubSubStats`. `ClusterClient.PoolStats`
(osscluster.go:1440) суммирует Masters+Slaves и **не переносит** WaitCount/WaitDurationNs/
PendingRequests; топология stage — одиночный master (redis://, explorer 01.12).

## Component Map

| Компонент | Файл | Роль в change |
|---|---|---|
| pool-коллектор | pkg/meta/redis_metrics.go (новый) | on-scrape экспорт PoolStats → `go_redis_pool_*` |
| `redisMeta.RedisPoolStats` / `InitMetrics` | pkg/meta/redis.go | провайдер снапшота + регистрация (шаблон sql.go) |
| `MetaProxyServer.baseEngine` | pkg/meta/grpc_server.go | сохранить ссылку на базовый движок при конструировании |
| `enginePool.forEachEngine` | pkg/meta/grpc_server_session.go | перечисление живых движков под `mu` |
| `MetaProxyServer.RedisPoolSamples` | pkg/meta/grpc_server.go | снапшот base+chroot для мульти-коллектора |
| `--metrics` + glue | cmd/meta_proxy.go | флаг, wrapRegister(mp="meta-proxy"), exposeMetrics |
| docs | docs/{en,zh_cn}/reference/p8s_metrics.md | раздел «Redis connection pool» |

## Execution Flow

```
scrape GET /metrics (meta-proxy pod, :9567)
  → promhttp → registry(wrapRegister: juicefs_ + mp="meta-proxy")
  → redisPoolCollector.Collect (ctx timeout 5s)
  → MetaProxyServer.RedisPoolSamples(ctx)
      ├─ baseEngine type-assert → sample{engine:"base"}
      └─ pool.forEachEngine (под mu): type-assert каждого engine → sample{engine:<key>}
  → по сэмплу: 6 Counter + 3 Gauge go_redis_pool_*{engine}
```

mount/gateway: `m.InitMetrics(registerer)` (уже вызывается, mount.go:444/gateway) →
`redisMeta.InitMetrics` → `baseMeta.InitMetrics(reg)` + Register(single-collector,
`engine="base"`).

## Invariants

1. Имена в коде без префикса `juicefs_` (даёт wrapRegister); гард `TestMetricsNotDoublePrefixed`
   остаётся зелёным.
2. On-scrape только: коллектор не создаёт горутин; `Collect` ограничен ctx-таймаутом 5s.
3. `redisMeta.InitMetrics` всегда вызывает `baseMeta.InitMetrics(reg)` первым — состав
   meta-метрик redis-движка не меняется.
4. Nil-безопасность: `InitMetrics(nil)` / nil `rdb` — no-op; `Collect` после `Close()`
   клиента — без паники.
5. В прокси базовый движок НЕ регистрируется через `m.InitMetrics` (дублирование Desc с
   мульти-коллектором) — только через снапшот `RedisPoolSamples`.
6. Снапшот движков читается под `mu` пула; `fn` не блокируется и не зовёт пул.
7. Движки, не реализующие провайдера PoolStats (grpcMeta, memkv), пропускаются молча.
8. Формат событий/поведение мета-операций не меняются; change наблюдаемости.

## Decisions & Rationale

**D1. Имена, типы, метка.** Семейство `go_redis_pool_*` — симметрично `juicefs_go_sql_*`
(upstream 1dd8856af); `go_`-префикс отличает клиентский пул Go-драйвера от redis-exporter.
Кумулятивные — Counter с `_total`: `hits_total, misses_total, timeouts_total,
wait_count_total, wait_duration_seconds_total` (WaitDurationNs/1e9 → базовые единицы),
`stale_conns_total` (PrOOrc инкрементит в `removeConn` на каждое удаление — монотонный, вопреки
«гейдж-гипотезе» из первого эскиза). Мгновенные — Gauge: `total_conns, idle_conns,
pending_requests` (полезен для насыщения; нестандартное поле форка, в design зафиксировано).
`Unusable`/`PubSubStats` не экспортируются. Одна переменная метка `engine` (`"base"` для
базового движка процесса, `<ключ пула>` = нормализованный subdir для chroot); кардинальность
= число живых движков (ограничено refcount/refusal политикой пула). Алерты на
`increase()`/`max_over_time()` — счётчики обнуляются при пересоздании движка.

**D2. Один коллектор, on-scrape, источник — callback.**
`NewRedisPoolCollector(sources func(ctx) []RedisPoolSample)`; для mount/gateway источник
возвращает один сэмпл `engine="base"`, для прокси — снапшот всех движков. Desc статичны
(одна метка) — нет расхождения Describe/Collect и AlreadyRegisteredError между движками.
On-scrape вместо тикера: PoolStats — атомарные чтения (как used_space GaugeFunc,
base.go:424; UpdateMetrics pkg/metric/metrics.go:36-64); лишняя горутина на N движков
не нужна. `Collect` ограничен ctx 5s (ClusterClient может дойти до reloadState через
state.Get).

**D3. Регистрация — по шаблону sql.go.** `redisMeta.InitMetrics(reg)`:
`m.baseMeta.InitMetrics(reg)` затем `reg.Register(single-коллектор)` c Warnf при ошибке
(дубль-регистрация — AlreadyRegisteredError, не паника); `reg==nil || rdb==nil` — no-op.
Провайдер-интерфейс `RedisPoolStatsProvider` (unexported-проверка через type assertion) —
только `*redisMeta` реализует; grpcMeta/memkv пропускаются.

**D4. Прокси: мульти-коллектор, без per-engine регистрации.** Per-engine InitMetrics с
WrapRegistererWith(labels{engine:key}) требует Unregister при Shutdown; при повторном
использовании ключа новый движок падает с AlreadyRegisteredError, пока старый не снят.
Один коллектор над снапшотом снимает обе проблемы. `NewMetaProxyServer` дополнительно
сохраняет базовый движок в новое поле (`baseEngine Meta`) — раньше он жил только в
pathResolver; в registry прокси вызывается ТОЛЬКО `Register(NewRedisPoolCollector(
server.RedisPoolSamples))` — `m.InitMetrics` в прокси не зовётся (инвариант 5).

**D5. Снапшот под `mu` пула.** `forEachEngine(fn)` под `p.mu.Lock()`: `release` удаляет
entry из map и гонит teardown в goroutine — чтение под тем же локом исключает чтение Stats
закрытого движка в момент удаления. PoolStats — микросекундные атомарные чтения, блокировка
горячего пути RPC незаметна; `fn` без блокировок/колбэков в пул. Базовый движок прокси
шатдаунится только при полном завершении сервера (meta_proxy.go:533) — гонки со скрейпом
практически нет, страховка — ctx-таймаут и тест after-close.

**D6. Флаг и glue в cmd/meta_proxy.go.** Флаг `metrics` (StringFlag, дефолт
`127.0.0.1:9567`) в набор флагов прокси (рядом с `max-sessions`); пустое значение —
эндпоинт выключен (glue не вызывает exposeMetrics). Glue после создания server (meta_proxy.go:294),
до grpcServer.Serve: `registerer, registry := wrapRegister(c, "meta-proxy", volumeName)`
(volumeName = `c.String("authz-volume-name")` → лейбл vol_name), `Register(collector)` c
Warnf, `exposeMetrics(c, registerer, registry)`. wrapRegister/exposeMetrics не выносятся —
тот же пакет main (прецедент gateway.go:310,352). Дефолт 127.0.0.1 безопасен; k8s-скрейп
делает чарт значением по образцу s3gw (NODE_IP или 0.0.0.0 — сторона agio-cloud change).

**D7. Документация.** Раздел `### Redis connection pool` после `### SQL connection pool`
(docs/en/reference/p8s_metrics.md:76) и зеркально `### Redis 连接池` в zh_cn: вводный абзац
(client-side статистика, метка engine = base/ключ chroot, Counter vs Gauge), таблица
9 метрик, закрывающий абзац про rate()/increase() — формат как у SQL-раздела.

## Risks / Trade-offs

- **Затенение InitMetrics**: новый метод перекрывает унаследованный — без явного вызова
  `baseMeta.InitMetrics` теряются meta_ops_*/transaction_*/mlock/crypto. Закрыто инвариантом 3
  и тестом (registry содержит и `used_space`/`meta_ops_total`, и `go_redis_pool_timeouts_total`).
- **Чтение под plain Mutex пула**: скрейп при сотнях движков → микросекунды×N под локом
  acquire/release; stage — единицы движков. Приемлемо; альтернатива (снапшот вне лока)
  открывает гонку с закрытием.
- **ClusterClient**: WaitCount/WaitDurationNs/PendingRequests не агрегируются форком —
  на cluster-топологии часть метрик обнулится; stage сегодня — одиночный master; в docs
  отмечено.
- **uint32 wraparound** Hits/Timeouts при гигантских аптаймах — теоретический;increase()
  алертов устойчив (переполнение uint32 даёт разовый артефакт).
- **StaleConns семантика**: в PrOOrc это «удаления коннов вообще», не только протухшие —
  help-текст метрики отражает фактическую семантику («connections removed from the pool»).
- **Скрейп-поверхность**: слушатель 0.0.0.0:9567/NODE_IP без auth — та же модель, что уже
  принята для stage-гейтвеев (podAnnotations 9567); NetworkPolicy-решение — сторона agio-cloud.
- **Порядок релиза**: чарт с `--metrics` на старый образ — crash-loop; только одновременный
  релиз (зафиксировано в proposal/agio-cloud change).

## Integration Points

- mount/gateway: `m.InitMetrics` уже вызывается (mount.go:444) — redis-движки получают
  метрики пула автоматически; состав их registry дополняется, ничего не убывает.
- meta-proxy chart (agio-cloud `add-drive-redis-pool-monitoring`): `--metrics` arg,
  metricsPort, pod-аннотации scrape по образцу drive-s3-gateway (podAnnotations 9567,
  NODE_IP downward API) — additionalScrapeConfigs job `kubernetes-pods` подхватит
  (target_label namespace/pod есть, kube-prom-stack.yaml:124-139).
- PrometheusRule/дашборд/stage-values — agio-cloud change; запросы soak T6 зафиксированы в
  вердикте архитектора (increase(juicefs_go_redis_pool_timeouts_total)==0 за окно, p99 по
  `juicefs_sdk_ops_durations_histogram_seconds`).
- Существующие тесты pkg/meta (включая гарды fix-redis-pool-clinch) — зелёные без правок.

## Open Questions

_(все решены на базе фактуры explorer 01.12)_

1. ✅ Экспорт `Unusable`/`PubSubStats` — нет (не upstream-семантика, non-goals).
2. ✅ `StaleConns` — Counter `_total` (монотонность доказана кодом пула PrOOrc pool.go:1228).
3. ✅ Адрес скрейпа в k8s — решение agio-cloud change по образцу s3gw (NODE_IP downward API).
