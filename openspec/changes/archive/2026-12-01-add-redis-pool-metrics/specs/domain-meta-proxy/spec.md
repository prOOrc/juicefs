## ADDED Requirements

### Requirement: Meta proxy SHALL provide a metrics endpoint

`juicefs meta-proxy` SHALL принимать флаг `--metrics` с дефолтом `127.0.0.1:9567`; пустое
значение SHALL выключать эндпоинт (никакого listener'а). Непустое значение SHALL обслуживать
`/metrics` на указанном адресе через существующие `exposeMetrics` и `wrapRegister` с
`mp="meta-proxy"`; registry прокси SHALL содержать только коллектор статистики redis-пулов
(общие meta-метрики chroot-движков — вне скоупа, follow-up).

#### Scenario: Metrics endpoint serves pool metrics

- **WHEN** meta-proxy запущен с непустым `--metrics` и скрейпится `GET /metrics`
- **THEN** ответ содержит серии `juicefs_go_redis_pool_total_conns` с `mp="meta-proxy"` и
  непустым набором значений `engine`

#### Scenario: Disabled

- **WHEN** meta-proxy запущен с `--metrics=`
- **THEN** listener на указанном порту не создаётся, gRPC-обслуживание работает как прежде

### Requirement: Meta proxy SHALL export pool statistics of every live engine

Прокси SHALL экспортировать одну серию на каждый живой мета-движок: `engine="base"` для
базового движка и `engine=<ключ пула>` для каждого chroot-движка engine pool. Снапшот SHALL
собираться при скрейпе: перечисление движков — под мьютексом пула, чтение `PoolStats` — в
том же критическом участке; движки, не реализующие провайдера go-redis PoolStats, SHALL
пропускаться; значения `engine` SHALL NOT дублироваться.

#### Scenario: Chroot engine appears

- **WHEN** chroot-движок добавлен в пул (создана сессия с новым subdir)
- **THEN** следующий scrape содержит серии `juicefs_go_redis_pool_*{engine="<ключ пула>"}`

#### Scenario: Chroot engine removed

- **WHEN** chroot-движок удалён из пула (refs==0 и teardown)
- **THEN** следующий scrape не содержит его значения `engine`

#### Scenario: Non-go-redis engines are skipped

- **WHEN** в пуле/базовым движком является движок без go-redis бэкенда (например grpcMeta)
- **THEN** он не порождает серий и не вызывает ошибок скрейпа

#### Scenario: No duplicate engine series

- **WHEN** выполняется scrape прокси с несколькими движками
- **THEN** никакие две серии одного инстанса не имеют одинакового значения `engine`
