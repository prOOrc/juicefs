## ADDED Requirements

### Requirement: Meta-proxy events bridge flags

Команда `meta-proxy` SHALL регистрировать флаги `--events-enabled` (bool, по умолчанию `false`) и `--events-max-subscriptions` (int, по умолчанию `600`) через отдельный регистратор `eventsFlags()`. Эти флаги SHALL NOT регистрироваться в остальных командах. При `--events-max-subscriptions < 1` команда `meta-proxy` SHALL завершаться с ошибкой до начала обслуживания соединений.

#### Scenario: Defaults

- **WHEN** `meta-proxy` запущен без флагов моста
- **THEN** `events-enabled` равен false, `events-max-subscriptions` равен 600

#### Scenario: Flags scoped to meta-proxy

- **WHEN** прочитаны наборы флагов команд `outbox`, `mount`, `format`
- **THEN** ни один из них не содержит `events-enabled` и `events-max-subscriptions`

#### Scenario: Non-positive limit rejected

- **WHEN** `meta-proxy` запущен с `--events-max-subscriptions 0`
- **THEN** команда завершается с ошибкой до начала обслуживания соединений

Verified-by: cmd/flags_events_test.go::TestEventsFlagsDefaultsAndScope
Verified-by: cmd/meta_proxy_events_test.go::TestMetaProxyEventsRejectsNonPositiveMaxSubscriptions

### Requirement: Events channel failure does not affect other proxy RPCs

Если мост включён и чтение потока завершается ошибкой, процесс прокси SHALL продолжать работу и SHALL отвечать на прочие RPC сеанса как раньше.

#### Scenario: Stream unavailable

- **WHEN** Redis возвращает ошибку на `XREAD` моста
- **THEN** RPC `Readdir` и `FlushSession` того же прокси отвечают успешно
- **AND** процесс прокси не завершается

Verified-by: pkg/meta/events_bridge_server_test.go::TestWatchEventsReaderErrorDoesNotAffectOtherRPCs

### Requirement: Rollback by disabling the flag

Если `meta-proxy` перезапущен без `--events-enabled`, все RPC, кроме `WatchEvents`, SHALL отвечать так же, как прокси до этого change, а `WatchEvents` SHALL отвечать `Unimplemented`.

#### Scenario: v2 regression with the flag off

- **WHEN** прокси без `--events-enabled` обслуживает движок прежней версии
- **THEN** все существующие RPC отвечают без изменений
- **AND** ответ `WatchEvents` — `Unimplemented`

Verified-by: pkg/meta/events_bridge_server_test.go::TestWatchEventsUnimplementedWhenDisabled
