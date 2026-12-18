## ADDED Requirements

### Requirement: Конфигурируемый таймаут fetch-watchdog

Провайдер SHALL поддерживать конфигурируемый таймаут fetch-watchdog —
максимальную длительность одиночного fetch-job гидрации до отмены watchdog'ом.
Дефолт SHALL равняться экспортируемой константе `DefaultFetchWatchdogTimeout`
(60 секундам). Опция `WithFetchWatchdogTimeout(d)` SHALL устанавливать таймаут;
`d <= 0` SHALL выбирать дефолт без отключения watchdog и без ошибки.

#### Scenario: Дефолт без использования опции
- **WHEN** провайдер построен `New` без `WithFetchWatchdogTimeout`
- **THEN** таймаут watchdog равен `DefaultFetchWatchdogTimeout`
- **Verified-by**: pkg/cfprovider/fetch_test.go::TestNewUsesDefaultFetchWatchdogTimeout [НОВЫЙ ТЕСТ]

#### Scenario: Неположительные значения выбирают дефолт
- **WHEN** `WithFetchWatchdogTimeout` вызван с `0` или отрицательной длительностью
- **THEN** таймаут watchdog равен `DefaultFetchWatchdogTimeout`
- **Verified-by**: pkg/cfprovider/fetch_test.go::TestWithFetchWatchdogTimeout [НОВЫЙ ТЕСТ]

#### Scenario: Настроенное значение исполняется
- **WHEN** таймаут настроен значением ниже 60 секунд и fetch-job не доставляет данные
- **THEN** watchdog фиксирует предупреждение `fetch-watchdog` по истечении настроенной длительности, вызов завершается, и ровно одно предупреждение залогировано
- **Verified-by**: pkg/cfprovider/fetch_test.go::TestFetchWatchdogKillsStalledFetch [НОВЫЙ ТЕСТ]

### Requirement: Флаг fetch-watchdog-timeout команды clouddrive

Команда `clouddrive` SHALL предоставлять duration-флаг `--fetch-watchdog-timeout`
со значением по умолчанию 60 секунд; serve-экшен SHALL передавать значение флага
провайдеру через `WithFetchWatchdogTimeout`. Провайдер SHALL логировать
эффективное значение таймаута при старте (подстрока `fetch watchdog timeout`,
без токена `fetch-watchdog`).

#### Scenario: Флаг зарегистрирован на родителе
- **WHEN** построена команда `clouddrive`
- **THEN** среди её флагов есть DurationFlag `--fetch-watchdog-timeout` со значением по умолчанию 60 секунд
- **Verified-by**: cmd/clouddrive_flag_test.go::TestFetchWatchdogTimeoutFlagRegistered [НОВЫЙ ТЕСТ]

#### Scenario: Значение флага доходит до провайдера
- **WHEN** serve-экшен прочитал `--fetch-watchdog-timeout 15m`
- **THEN** провайдер построен с `WithFetchWatchdogTimeout(15m)` и лог старта показывает эффективный fetch watchdog timeout `15m0s`
- **Verified-by**: pkg/cfprovider/fetch_test.go::TestWithFetchWatchdogTimeout [НОВЫЙ ТЕСТ]; лог-строка старта — гейт G1 (tasks 5)
