## MODIFIED Requirements

### Requirement: Bridge observability without secrets

Мост SHALL экспортировать метрики `juicefs_events_subscriptions`, `juicefs_events_subscriptions_total{result}`, `juicefs_events_subscriptions_closed_total{reason}`, `juicefs_events_stream_entries_total`, `juicefs_events_delivered_total`, `juicefs_events_filtered_total{reason}`, `juicefs_events_reader_errors_total` и `juicefs_events_reader_idle_windows_total`. Метрики моста SHALL быть видимы в выдаче `/metrics` команды meta-proxy с `--metrics` — в том же registry, что обслуживает `go_redis_pool_*`; регистрация исключительно в реестре по умолчанию prometheus, недоступном выдаче команды, этому не соответствует. Метки пользовательских и сеансовых идентификаторов, путей и имён файлов SHALL NOT использоваться. Логи моста SHALL NOT содержать пути, имена файлов, токены и URL meta-backend. Остановка reader'а отменой контекста (закрытие последней подписки, Close моста) SHALL NOT считаться ошибкой reader'а: без инкремента `juicefs_events_reader_errors_total` и без WARNING в логе.

#### Scenario: Filter reason counters

- **WHEN** запись отброшена по причине `authz`
- **THEN** `juicefs_events_filtered_total{reason="authz"}` увеличивается на 1

#### Scenario: No paths or secrets in logs

- **WHEN** мост отработал сценарии отказа, отзыва прав и медленного подписчика
- **THEN** ни одна строка лога моста не содержит путь события, имя файла, токен или URL meta-backend

#### Scenario: Quiet cycles counted

- **WHEN** reader работает при отсутствии новых записей потока
- **THEN** `juicefs_events_reader_idle_windows_total` увеличивается с каждым тихим блок-окном `XREAD`
- **AND** зависший reader виден по замороженному счётчику при скрейпе

#### Scenario: Metrics visible on the command metrics endpoint

- **WHEN** meta-proxy запущен с `--events-enabled` и `--metrics` и мост принял хотя бы одну подписку
- **THEN** выдача `/metrics` содержит семейства `juicefs_events_subscriptions` и `juicefs_events_reader_idle_windows_total`
- **AND** каждая точка данных несёт общие метки команды (`mp`, `vol_name`)

#### Scenario: Cancellation is not an error

- **WHEN** единственный подписчик закрыл стрим и reader отменён посреди блокирующего `XREAD`
- **THEN** `juicefs_events_reader_errors_total` не изменяется
- **AND** в логе моста нет WARNING об ошибке reader'а

Verified-by: pkg/meta/events_bridge_test.go::TestEventsBridgeMetrics
Verified-by: pkg/meta/events_bridge_test.go::TestEventsBridgeMetricsExposeThroughRegisterer
Verified-by: pkg/meta/events_bridge_test.go::TestEventsBridgeReaderCancelSilent
Verified-by: pkg/meta/events_bridge_server_test.go::TestWatchEventsLogsContainNoPathsOrSecrets

Проверка: интеграционная на stage — 600 подписок на прокси при всплесках 100 событий/с на том
(NFR-SCL-001); 0 подписчиков — 0 новых запросов к meta-backend; `/metrics` прокси показывает
семейства `juicefs_events_*` после скрейпа при активной подписке.
