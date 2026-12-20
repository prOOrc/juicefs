# Spec Delta

## Purpose

Реакция провайдера `clouddrive serve` и hub-команд CLI на состояние «нужен вход»:
наблюдаемый приложением маркер, единственный разрешённый интерактивный вход (на старте
serve), цикл подключения в этом состоянии, быстрый отказ команд без мутаций при
сохранении прежнего первого старта без кэша. Механика токена — capability
`domain-meta-proxy` (change fix-cfapi-oidc-token-refresh).

## ADDED Requirements

### Requirement: Маркер «нужен вход» в serve

`clouddrive serve` SHALL выводить строку `[progress] auth: state=login_required` уровнем
INFO, одной строкой, без кавычек и путей, ровно один раз на каждый переход в состояние
«нужен вход» — как при определении состояния на старте (до попытки интерактивного
входа), так и в работающем процессе.

#### Scenario: Маркер на старте
- **WHEN** serve на старте определяет «нужен вход», затем попытки подключения повторяют это состояние
- **THEN** строка `[progress] auth: state=login_required` выведена ровно один раз, до начала попытки интерактивного входа; строка `OK, <том> is ready` не выводится
- **Verified-by**: cmd/clouddrive_auth_test.go::TestCloudDriveAuthStateAnnouncer [НОВЫЙ ТЕСТ]
- **Verified-by**: cmd/clouddrive_auth_test.go::TestClouddriveAuthMarkerGolden [НОВЫЙ ТЕСТ]

### Requirement: Перевооружение маркера «нужен вход»

Повторные определения того же состояния SHALL NOT выводить строку; успешное приобретение
токена SHALL перевооружить вывод: следующий переход снова выводит строку. Прочие виды
маркеров SHALL оставаться прежними.

#### Scenario: Повтор после восстановления
- **WHEN** состояние «нужен вход» снялось приобретением токена, а затем определено снова
- **THEN** строка выведена второй раз
- **Verified-by**: cmd/clouddrive_auth_test.go::TestCloudDriveAuthStateAnnouncer [НОВЫЙ ТЕСТ]

### Requirement: Политика интерактивного входа стека serve

`clouddrive serve` SHALL создавать стек hub с политикой `InteractiveUntilFirstToken` и
SHALL передавать в стек hook состояния входа (объявитель маркера). Политика и hook SHALL
устанавливаться на клиенте меты до его первого RPC.

#### Scenario: Политика стека serve
- **WHEN** построены опции стека для serve
- **THEN** опции несут `InteractiveUntilFirstToken` и переданный hook
- **Verified-by**: cmd/clouddrive_auth_test.go::TestCloudDriveStackOptionsPolicies [НОВЫЙ ТЕСТ]

### Requirement: Политика интерактивного входа hub-команд CLI

Hub-команды CLI (`ls`, `hash`, `rm`, `dehydrate`, строка `Hub:` команды
`status <путь> <META-URL>`) SHALL создавать стек с политикой `InteractiveOnlyWithoutCache`
и без hook. Политика SHALL устанавливаться на клиенте меты до его первого RPC.

#### Scenario: Политика стека CLI
- **WHEN** построены опции стека для hub-команд CLI
- **THEN** опции несут `InteractiveOnlyWithoutCache` и пустой hook
- **Verified-by**: cmd/clouddrive_auth_test.go::TestCloudDriveStackOptionsPolicies [НОВЫЙ ТЕСТ]

### Requirement: Цикл подключения serve в состоянии «нужен вход»

Пока `clouddrive serve` не подключён к hub и последняя попытка завершилась отказом «нужен
вход», цикл подключения SHALL: не запускать новый интерактивный вход; продолжать попытки
с задержкой от 2 до 30 секунд до завершения процесса; записывать Warn о неудачной
попытке один раз на переход в состояние, далее — не чаще одного раза в 10 минут; не
выводить маркер готовности.

#### Scenario: Старт с непригодным кэшем без пользователя
- **WHEN** serve стартует с непригодным кэшем, и интерактивный вход не завершается 30 минут
- **THEN** за всё время выполняется не более одной попытки интерактивного входа; строка `[progress] auth: state=login_required` выводится ровно один раз; маркер `OK, <том> is ready` не выводится; процесс serve жив
- **AND** строка Warn `connecting to the volume (attempt N)` записана при переходе в состояние и далее не более одной за 10 минут
- **Verified-by**: cmd/clouddrive_auth_test.go::TestConnectWarnPolicyLoginRequiredQuiet [НОВЫЙ ТЕСТ]
- **Verified-by**: cmd/clouddrive_auth_test.go::TestCloudDriveAuthStateAnnouncer [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/oidc/token_interactive_test.go::TestInteractiveGateOncePerProcess [НОВЫЙ ТЕСТ]

#### Scenario: Иная причина недоступности
- **WHEN** после состояния «нужен вход» попытка подключения завершается ошибкой, не связанной со входом
- **THEN** Warn о неудачной попытке записывается на каждой такой попытке; следующий отказ «нужен вход» снова записывается Warn
- **Verified-by**: cmd/clouddrive_auth_test.go::TestConnectWarnPolicyLoginRequiredQuiet [НОВЫЙ ТЕСТ]

#### Scenario: Токен появился в кэше
- **WHEN** в кэше токенов появился валидный набор, записанный другим процессом
- **THEN** очередной экземпляр токен-менеджера принимает набор из файла кэша без вызова refresh, попытка подключения завершается успехом без интерактивного входа
- **Verified-by**: pkg/oidc/token_manager_wiring_test.go::TestTokenManagerWiringAdoptsFromSharedCache [НОВЫЙ ТЕСТ]

### Requirement: Hub-команды CLI завершаются с «нужен вход» без интерактивного входа

WHEN в кэше токенов есть набор, refresh которого отвергнут, THEN `clouddrive ls`, `hash`,
`rm`, `dehydrate` и `status <путь> <META-URL>` SHALL завершиться без интерактивного входа
с ненулевым кодом выхода и ошибкой, текст которой содержит `oidc: login required`; ни
одна мутация файловой системы, индекса и журнала не выполняется.

#### Scenario: Ограниченная политика для команд
- **WHEN** hub-команда CLI обращается за токеном при непригодном кэше
- **THEN** интерактивный вход не запускается, `BearerToken` возвращает `ErrLoginRequired` (requirement «Политика интерактивного входа» capability `domain-meta-proxy`)
- **Verified-by**: pkg/oidc/token_interactive_test.go::TestInteractiveRestrictedPolicyDeniesUnusableCache [НОВЫЙ ТЕСТ]

### Requirement: Причина «нужен вход» после errno-слоёв и дегидратация

Если ошибка команды прошла через errno-слои файловой системы, команда SHALL вернуть
текст «нужен вход» по последней ошибке менеджера токена. `dehydrate` SHALL сохранить
строку цели `error code=hub_unavailable`, а причину вывести в stderr.

#### Scenario: Причина восстановлена после errno-слоёв
- **WHEN** операция стека вернула ошибку, а последняя ошибка менеджера токена удовлетворяет `errors.Is(err, oidc.ErrLoginRequired)`
- **THEN** команда возвращает ошибку, текст которой содержит `oidc: login required`
- **AND** при иной последней ошибке менеджера возвращается исходная ошибка
- **Verified-by**: cmd/clouddrive_auth_test.go::TestClouddriveLoginRequiredCLIError [НОВЫЙ ТЕСТ]

### Requirement: Первый старт без кэша сохраняет интерактивный вход

WHEN в кэше токенов нет набора THEN `clouddrive serve` и hub-команды CLI SHALL сохранить
прежнее поведение первого старта: может быть запущен интерактивный вход в браузере (не
более одной попытки на процесс по требованию «Одна попытка интерактивного входа на
процесс»), после успешного входа команда завершается обычным образом.

#### Scenario: Вход при пустом кэше
- **WHEN** кэш токенов пуст и команда обращается за токеном
- **THEN** вход запускается, его результат сохраняется в кэш и используется командой
- **Verified-by**: pkg/oidc/token_interactive_test.go::TestInteractiveAllowedWhenCacheEmpty [НОВЫЙ ТЕСТ]
