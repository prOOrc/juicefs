# Spec Delta

## Purpose

Жизненный цикл OIDC-токена gRPC-клиента `grpcMeta` (движок V3 `clouddrive serve`, его
CLI-команды и прочие потребители `grpc://…?oidc-*`): проактивное обновление с запасом,
координация процессов через общий кэш, отказ RPC без валидного токена, немедленный
разрыв сессии при «нужен вход», диагностика без секретов. Восстанавливает работу 24/7
после истечения 60-минутного токена (инцидент 19.12.2026: 10-минутный висяк в
browser-auth внутри RPC).

Требование «gRPC metadata client» сокращено до определения драйвера; его пять прежних
сценариев перенесены в MODIFIED-блок дословно (текст — как в текущей спецификации),
добавлен шестой сценарий «Driver creation». Остальные прежние предложения требования
перенесены в требования «Параметры кэша и heartbeat gRPC-клиента», «Параметры OIDC
gRPC-клиента», «TLS gRPC-клиента», «Метаданные аутентификации исходящих запросов»,
«Heartbeat gRPC-клиента», «Сопоставление статусов gRPC с errno» и «Восстановление
соединения после разрыва»: тексты переведены с английского, смысл прежний; сценарии
этих требований — новые, прежние сценарии остаются в MODIFIED-блоке.

Предложение о сбросе дескриптора DirHandler при `EBADF` удалено из текста требования
(решение оркестратора 2026-12-19): кодом HEAD оно не подтверждено — `grpcDirHandler.List`
возвращает errno, не сбрасывая дескриптор (pkg/meta/grpc_client_dir_handler.go:42-56),
тестов нет. Требования «Параметры кэша и heartbeat gRPC-клиента» и «Параметры OIDC
gRPC-клиента» тестами не покрыты — строки `Verified-by` не ставятся.

## MODIFIED Requirements

### Requirement: gRPC metadata client

The system SHALL provide a `grpcMeta` metadata driver (registered as `grpc`, pure proxy
without baseMeta embedding) connecting to `grpc://host:port[/volume?query]`. Driver
parameters, TLS, authentication metadata, heartbeat and status mapping are defined by
separate requirements of this capability.

#### Scenario: Default connection stays plaintext

- **WHEN** a client mounts `grpc://host:port` without the `tls` query parameter
- **THEN** the client SHALL dial the server without transport credentials (backward compatible with existing deployments)
- **Verified-by**: pkg/meta/grpc_client_test.go::TestBuildClientTLSConfig

#### Scenario: TLS connection with custom CA

- **WHEN** a client mounts `grpc://host:port?tls=1&tls-ca=/path/ca.pem&tls-server-name=proxy.example.com`
- **THEN** the client SHALL verify the server certificate against the CA file using the overridden server name
- **Verified-by**: pkg/meta/grpc_client_test.go::TestBuildClientTLSConfig

#### Scenario: Unreadable CA file fails client creation

- **WHEN** a client mounts with `tls=1&tls-ca=/nonexistent/ca.pem`
- **THEN** client creation SHALL fail with an error mentioning the CA file path
- **Verified-by**: pkg/meta/grpc_client_test.go::TestBuildClientTLSConfig
- **Verified-by**: pkg/meta/grpc_client_test.go::TestGRPCMetaTLSQueryParsing

#### Scenario: Concurrent token requests are coalesced

- **WHEN** multiple goroutines need an OIDC token simultaneously while none is cached
- **THEN** exactly one authentication flow SHALL execute and all callers SHALL receive its result
- **Verified-by**: pkg/meta/grpc_client_auth_test.go::TestWithAuthSingleflightCoalescing

#### Scenario: Denied Lookup surfaces as EACCES

- **WHEN** the authz interceptor denies a Lookup and the client translates the status
- **THEN** the client returns `EACCES` (not a generic EIO)
- **Verified-by**: pkg/meta/grpc_client_test.go::TestDeniedLookupMapsToEACCES

#### Scenario: Driver creation

- **WHEN** клиент создаётся для `grpc://host:port` без работающего сервера
- **THEN** создаётся драйвер `grpc` без встраивания baseMeta, и создание клиента не требует доступности сервера
- **Verified-by**: pkg/meta/grpc_client_test.go::TestGRPCMetaCreation

## ADDED Requirements

### Requirement: Параметры кэша и heartbeat gRPC-клиента

Клиент SHALL принимать параметры запроса META-URL со значениями по умолчанию:
`attr-cache-size` (100000), `dir-cache-size` (5000), `attr-cache-ttl` (1s),
`dir-cache-ttl` (1s), `heartbeat-interval` (12s).

#### Scenario: Значения по умолчанию
- **WHEN** клиент создаётся для `grpc://host:port` без параметров кэша и heartbeat
- **THEN** `attr-cache-size` равен 100000, `dir-cache-size` — 5000, `attr-cache-ttl` — 1s, `dir-cache-ttl` — 1s, `heartbeat-interval` — 12s

### Requirement: Параметры OIDC gRPC-клиента

Клиент SHALL принимать параметры OIDC в запросе META-URL: `oidc-issuer`,
`oidc-client-id` (обязателен, когда задан `oidc-issuer`), `oidc-client-secret`,
`oidc-redirect-url`, `oidc-scopes`, `oidc-cache-dir`.

#### Scenario: Issuer без client id
- **WHEN** задан `oidc-issuer` без `oidc-client-id`
- **THEN** создание клиента завершается ошибкой `oidc_issuer requires oidc_client_id`

### Requirement: TLS gRPC-клиента

Без `tls=1` соединение SHALL оставаться открытым (plaintext). При `tls=1` клиент SHALL
подключаться по TLS: с `tls-ca` корневой пул сертификатов SHALL загружаться из этого
файла, иначе SHALL использоваться системный пул; `tls-server-name` SHALL подменять имя
сервера для проверки сертификата. Отсутствующий или нечитаемый `tls-ca` SHALL приводить
к отказу создания клиента.

#### Scenario: Наборы параметров TLS
- **WHEN** клиент создаётся с `tls=0`; с `tls=1` без `tls-ca`; с `tls=1`, `tls-ca` (файл CA) и `tls-server-name`; с `tls=1` и несуществующим путём в `tls-ca`
- **THEN** соединение без transport credentials; системный пул сертификатов и TLS не ниже 1.2; корневой пул из файла CA и подменённое имя сервера; ошибка создания клиента с путём к файлу CA
- **Verified-by**: pkg/meta/grpc_client_test.go::TestBuildClientTLSConfig
- **Verified-by**: pkg/meta/grpc_client_test.go::TestGRPCMetaTLSQueryParsing

### Requirement: Метаданные аутентификации исходящих запросов

Исходящие запросы SHALL нести `authorization: Bearer <token>` (приобретение токена
объединяется через singleflight) и `x-session-id`, когда сессия установлена. При
настроенном OIDC и отсутствии валидного токена запрос SHALL NOT покидать процесс
(требование «Отказ RPC без валидного токена»).

#### Scenario: Заголовки запроса при установленной сессии
- **WHEN** сессия установлена и `BearerToken` возвращает `Bearer abc123`, либо OIDC не настроен
- **THEN** в первом случае исходящий контекст несёт `authorization` со значением `Bearer abc123` и `x-session-id` с идентификатором сессии; во втором случае `x-session-id` присутствует, `authorization` отсутствует
- **Verified-by**: pkg/meta/grpc_client_auth_test.go::TestWithAuthWithOIDC
- **Verified-by**: pkg/meta/grpc_client_auth_test.go::TestWithAuthWithoutOIDC

### Requirement: Heartbeat gRPC-клиента

После `NewSession` клиент SHALL отправлять heartbeat каждые `heartbeat-interval` в виде
RPC `FlushSession` с таймаутом 5 секунд. Сама ошибка heartbeat SHALL записываться
только уровнем debug. Heartbeat, на который получен `codes.Unauthenticated`, SHALL
обрабатываться по требованию «Heartbeat получил Unauthenticated от hub».

#### Scenario: Неудачный такт
- **WHEN** heartbeat завершается ошибкой, отличной от `codes.Unauthenticated`
- **THEN** клиент переходит в `HubOfflineConnected`, ошибка heartbeat записывается только уровнем debug
- **Verified-by**: pkg/meta/hub_state_test.go::TestHubStateMachine_ReconnectHook

### Requirement: Сопоставление статусов gRPC с errno

Статусы gRPC SHALL сопоставляться с errno: PermissionDenied и Unauthenticated → EACCES,
NotFound → ENOENT, AlreadyExists → EEXIST, InvalidArgument → EINVAL, прочие → EIO.
Сопоставление SHALL применяться единообразно к Lookup, GetAttr и NewDirHandler: отказ
выглядит как `EACCES`, а не как EIO общего вида.

#### Scenario: Единообразное сопоставление статусов
- **WHEN** Lookup, GetAttr и NewDirHandler получают от сервера статус PermissionDenied либо статус NotFound
- **THEN** каждый из трёх вызовов возвращает соответственно `EACCES` либо `ENOENT`
- **Verified-by**: pkg/meta/grpc_client_test.go::TestDeniedGetAttrMapsToEACCES
- **Verified-by**: pkg/meta/grpc_client_test.go::TestDeniedNewDirHandlerMapsToEACCES
- **Verified-by**: pkg/meta/grpc_client_test.go::TestVanishedInodeMapsToENOENT

### Requirement: Восстановление соединения после разрыва

Когда соединение восстанавливается после разрыва и задан subdir, клиент SHALL повторно
отправить Chroot до воспроизведения журнала отложенной записи.

#### Scenario: Разрыв при заданном subdir
- **WHEN** соединение с hub прервано и восстановлено, а клиент создан с subdir
- **THEN** клиент повторно отправляет Chroot до воспроизведения журнала отложенной записи
- **Verified-by**: pkg/meta/grpc_client_test.go::TestReconnectReissuesChroot

### Requirement: Проактивный refresh OIDC-токена

Токен-менеджер клиента (`pkg/oidc.TokenManager`) SHALL проверять токен в фоновом цикле
каждые 30 секунд и SHALL начинать обновление (вызов `Refresh` клиента SDK), когда до
`exp` ID-токена остаётся не больше запаса обновления (требование «Запас проактивного
refresh»).

#### Scenario: Токен сроком 60 минут
- **WHEN** ID-токен выдан со временем жизни 60 минут
- **THEN** при остатке 16 минут вызов refresh отсутствует, при остатке 15 минут и менее refresh выполняется, новый набор становится текущим
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestTokenManagerProactiveRefreshInsideWindow [НОВЫЙ ТЕСТ]

### Requirement: Запас проактивного refresh

Запас SHALL равняться `(exp − iat) / 4`, ограниченному снизу 2 минутами и сверху 15
минутами; при отсутствии `iat` или при `iat >= exp` запас SHALL равняться 10 минутам.
Токен SHALL считаться валидным, пока до `exp` остаётся более 30 секунд.

#### Scenario: Границы запаса
- **WHEN** время жизни токена равно 4 часам, 10 минутам, 1 минуте, либо `iat` отсутствует
- **THEN** запас равен 15 минутам, 2 минутам 30 секундам, 2 минутам, 10 минутам соответственно
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestRefreshMarginForLifetime [НОВЫЙ ТЕСТ]

### Requirement: Токен вне окна обновления подаётся без refresh

Пока токен валиден и до `exp` остаётся больше запаса обновления, запросы SHALL получать
текущий токен без вызова refresh.

#### Scenario: Вне окна обновления
- **WHEN** до `exp` остаётся больше запаса обновления и вызывается `BearerToken`
- **THEN** возвращается текущий токен, вызов refresh отсутствует
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestTokenManagerProactiveRefreshInsideWindow [НОВЫЙ ТЕСТ]

### Requirement: Ретраи refresh с нарастающей паузой

При транзиентном отказе refresh (любой отказ, кроме клиентских ошибок RFC 6749 §5.2)
менеджер SHALL повторять попытки, пока токен не истёк: пауза после n-й подряд неудачи
равна `min(15с << (n−1), 120с)` — 15 с, 30 с, 60 с, далее каждые 120 с.

#### Scenario: IdP временно недоступен
- **WHEN** refresh в окне запаса трижды завершается транзиентной ошибкой
- **THEN** попытки выполняются в моменты t, t+15с, t+45с, t+105с; на каждую неудачу записана строка Warn `OIDC_TOKEN event=refresh_failed`
- **AND** после успеха на четвёртой попытке новый набор подаётся в запросы, счётчик неудач сброшен
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestTokenManagerTransientFailureBackoffAndGraceToken [НОВЫЙ ТЕСТ]

### Requirement: Прежний токен подаётся во время ретраев

Пока прежний токен валиден, он SHALL подаваться в запросы. После истечения токена
`BearerToken` SHALL возвращать ошибку, удовлетворяющую
`errors.Is(err, oidc.ErrTokenUnavailable)`.

#### Scenario: Запросы между попытками
- **WHEN** транзиентные отказы refresh продолжаются, а остаток токена больше 30 секунд
- **THEN** запросы получают прежний токен
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestTokenManagerTransientFailureBackoffAndGraceToken [НОВЫЙ ТЕСТ]

#### Scenario: Токен истёк во время ретраев
- **WHEN** транзиентные отказы продолжаются до истечения прежнего токена
- **THEN** `BearerToken` возвращает ошибку, удовлетворяющую `errors.Is(err, oidc.ErrTokenUnavailable)`, и не удовлетворяющую `errors.Is(err, oidc.ErrLoginRequired)`
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestTokenManagerTransientFailureBackoffAndGraceToken [НОВЫЙ ТЕСТ]

### Requirement: Постоянный отказ refresh означает «нужен вход»

WHEN refresh отвечает клиентской ошибкой RFC 6749 §5.2 THEN менеджер SHALL перейти в
состояние «нужен вход» до конца жизни экземпляра, SHALL NOT вызывать refresh повторно и
`BearerToken` SHALL возвращать ошибку, удовлетворяющую
`errors.Is(err, oidc.ErrLoginRequired)`, с текстом `oidc: login required (<код ошибки>)`.

#### Scenario: Refresh-токен отозван
- **WHEN** refresh отвечает одним из кодов `invalid_grant`, `invalid_client`, `unauthorized_client`, `invalid_request`, `unsupported_grant_type`, `invalid_scope`
- **THEN** `BearerToken` возвращает `ErrLoginRequired`, записана Warn-строка `OIDC_TOKEN event=login_required reason=<код ошибки>`, при последующих вызовах `BearerToken` refresh не вызывается
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestTokenManagerPermanentRejectionIsLoginRequired [НОВЫЙ ТЕСТ]

#### Scenario: Классификация ошибок
- **WHEN** refresh возвращает `*oauth2.RetrieveError` с кодом из перечня клиентских ошибок, с кодом `temporarily_unavailable` или `server_error`, без кода при HTTP-статусе 503, ошибку таймаута, ошибку сети
- **THEN** причина и признак постоянства равны соответственно `<код>, true`; `oauth2_<код>, false`; `http_503, false`; `timeout, false`; `network, false`
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestClassifyRefreshError [НОВЫЙ ТЕСТ]

#### Scenario: Реальный ответ IdP
- **WHEN** httptest-провайдер отвечает на refresh HTTP 400 с `{"error":"invalid_grant"}`
- **THEN** `BearerToken` возвращает `ErrLoginRequired`, Warn-строка содержит `OIDC_TOKEN event=login_required reason=invalid_grant`
- **Verified-by**: pkg/oidc/token_manager_wiring_test.go::TestTokenManagerWiringInvalidGrantIsLoginRequired [НОВЫЙ ТЕСТ]

### Requirement: Отвергнутый refresh-токен не отправляется повторно

Refresh-токен, постоянно отвергнутый IdP в этом процессе, SHALL NOT отправляться в IdP
повторно ни одним экземпляром `TokenManager` этого процесса: результат — `ErrLoginRequired`
с той же причиной, без сетевого вызова. Набор с другим refresh-токеном SHALL
обрабатываться по общим правилам.

#### Scenario: Второй экземпляр в том же процессе
- **WHEN** первый экземпляр `TokenManager` получил `invalid_grant` для refresh-токена R1 и создан второй экземпляр с набором, содержащим R1
- **THEN** `BearerToken` второго экземпляра возвращает `ErrLoginRequired` с причиной `invalid_grant`, вызов refresh отсутствует
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestTokenManagerRejectedTokenNotResentBySecondInstance [НОВЫЙ ТЕСТ]

#### Scenario: Другой refresh-токен
- **WHEN** второй экземпляр `TokenManager` создан с набором, содержащим refresh-токен R2, отличный от отвергнутого R1
- **THEN** refresh вызывается с токеном R2
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestTokenManagerRejectedTokenNotResentBySecondInstance [НОВЫЙ ТЕСТ]

### Requirement: Перечитывание кэша под межпроцессной блокировкой

Перед каждым вызовом refresh менеджер SHALL захватить блокировку репозитория SDK
(`Repository.Lock`, файл `<oidc-cache-dir>/<sha256>.lock`) с ожиданием не более 30 секунд
и под блокировкой SHALL перечитать файл кэша. Refresh-токен для вызова SHALL браться у
набора с более поздним `exp` из пары (диск, память).

#### Scenario: Порядок под блокировкой
- **WHEN** выполняется критическая секция refresh
- **THEN** блокировка захвачена до чтения файла и освобождена после записи; refresh вызван ровно один раз, пока блокировка удерживается
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestTokenManagerRefreshUnderCacheLock [НОВЫЙ ТЕСТ]

#### Scenario: Диск старее памяти
- **WHEN** в памяти набор с более поздним `exp`, чем на диске, и оба набора находятся в окне обновления
- **THEN** refresh вызывается с refresh-токеном набора из памяти
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestTokenManagerKeepsNewerInMemoryTokenWhenDiskIsStale [НОВЫЙ ТЕСТ]

### Requirement: Приём набора, ротированного другим процессом

Если на диске лежит набор с более поздним `exp`, валидный и вне окна обновления,
менеджер SHALL принять его без вызова refresh. После постоянного отказа refresh менеджер
SHALL перечитать файл ещё раз и SHALL принять другой валидный набор, если он появился.

#### Scenario: Другой процесс ротировал токен
- **WHEN** в памяти набор с `exp` = T+10 минут и refresh-токеном R1, а на диске — валидный набор с `exp` = T+55 минут и refresh-токеном R2
- **THEN** `BearerToken` возвращает bearer набора с диска, вызов refresh отсутствует, строка `OIDC_TOKEN event=adopted` записана
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestTokenManagerAdoptsTokenRotatedByAnotherProcess [НОВЫЙ ТЕСТ]

#### Scenario: Набор появился после отказа
- **WHEN** refresh отвечает `invalid_grant`, а повторное чтение под блокировкой возвращает другой валидный набор
- **THEN** этот набор принимается, `ErrLoginRequired` не возвращается
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestTokenManagerRereadsAfterRejectedRefresh [НОВЫЙ ТЕСТ]

#### Scenario: Общий кэш на реальном SDK
- **WHEN** первый менеджер на httptest-провайдере записал обновлённый набор, а второй менеджер с тем же `oidc-cache-dir` обращается за токеном
- **THEN** второй менеджер принимает набор из файла кэша SDK и не вызывает refresh
- **Verified-by**: pkg/oidc/token_manager_wiring_test.go::TestTokenManagerWiringAdoptsFromSharedCache [НОВЫЙ ТЕСТ]

### Requirement: Ожидание блокировки кэша

Блокировка кэша SHALL NOT удерживаться во время discovery и интерактивного входа. Если
блокировка не получена за 30 секунд, refresh SHALL NOT выполняться: результат — прежний
токен, пока он валиден, иначе `oidc.ErrTokenUnavailable` (не `ErrLoginRequired`).

#### Scenario: Блокировка занята другим процессом
- **WHEN** блокировка кэша не освобождается в течение 30 секунд
- **THEN** refresh не вызывается, состояние login required не вводится, записана Warn-строка `OIDC_TOKEN event=refresh_skipped reason=lock_timeout`
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestTokenManagerCacheLockTimeoutIsTransient [НОВЫЙ ТЕСТ]

### Requirement: Обновлённый набор сохраняется до использования

После успешного refresh и после успешного интерактивного входа новый набор SHALL быть
записан в кэш (`Repository.Save`, до 3 попыток с паузой 100 мс) до возврата токена
вызывающему. Неудача всех попыток записи SHALL отмечаться Warn
`OIDC_TOKEN event=save_failed attempts=3`; набор в памяти при этом SHALL использоваться.

#### Scenario: Сохранение перед возвратом
- **WHEN** refresh вернул новый набор
- **THEN** на момент возврата `BearerToken` набор записан в кэш; при двух неудачных и одной успешной записи `Save` вызван трижды
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestTokenManagerRotatedTokenSavedBeforeUse [НОВЫЙ ТЕСТ]

#### Scenario: Реальный файл кэша SDK
- **WHEN** менеджер на httptest-провайдере выполняет refresh
- **THEN** файл кэша в `oidc-cache-dir` содержит новый refresh-токен и новый ID-токен
- **Verified-by**: pkg/oidc/token_manager_wiring_test.go::TestTokenManagerWiringRefreshPersistsRotatedToken [НОВЫЙ ТЕСТ]

### Requirement: Жизненным циклом токена владеет обёртка

`TokenManager` SHALL NOT вызывать методы `GetToken`, `GetCachedToken`, `Authenticate` и
`StartRefresher` SDK `sdk.Manager`; фоновый цикл обновления — собственный, с периодом
30 секунд. `Stop()` SHALL останавливать фоновый цикл, отменять выполняющийся
интерактивный вход и SHALL быть идемпотентной.

#### Scenario: Остановка
- **WHEN** выполнен `Stop()`
- **THEN** фоновый цикл завершается, новых вызов refresh нет; повторный `Stop()` без паники
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestTokenManagerRefresherLoopStops [НОВЫЙ ТЕСТ], pkg/oidc/token_interactive_test.go::TestInteractiveLoginNotStartedOrCanceledByStop [НОВЫЙ ТЕСТ]

### Requirement: Неблокирующая проба токена

`CachedBearerToken` и `Subject` SHALL читать только состояние в памяти: без discovery,
без refresh, без ожидания мьютекса refresh. `CachedBearerToken` SHALL возвращать пустую
строку, если токен отсутствует или до `exp` остаётся 30 секунд или менее. При идущем
refresh оба метода SHALL завершаться не позднее 100 миллисекунд.

#### Scenario: Refresh в момент пробы
- **WHEN** refresh выполняется (вызов `Refresh` заблокирован), а `CachedBearerToken` и `Subject` вызываются из другой горутины
- **THEN** оба вызова завершаются менее чем за 100 миллисекунд и возвращают bearer и `sub` прежнего токена
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestTokenManagerCachedBearerAndSubjectNeverBlock [НОВЫЙ ТЕСТ]

#### Scenario: Токен почти истёк
- **WHEN** до `exp` остаётся 30 секунд или менее
- **THEN** `CachedBearerToken` возвращает пустую строку
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestTokenManagerCachedBearerAndSubjectNeverBlock [НОВЫЙ ТЕСТ]

### Requirement: Запрос не ждёт идущий refresh

WHEN токен валиден и находится в окне обновления, а критическая секция refresh уже
выполняется в другой горутине THEN `BearerToken` для RPC SHALL вернуть текущий токен
без ожидания завершения refresh (не позднее 100 миллисекунд). Если токен невалиден,
`BearerToken` SHALL дождаться завершения идущей критической секции.

#### Scenario: Валидный токен во время refresh
- **WHEN** refresh выполняется (вызов `Refresh` заблокирован) и `BearerToken` вызывается из другой горутины
- **THEN** вызов завершается менее чем за 100 миллисекунд и возвращает прежний валидный токен
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestTokenManagerDoesNotWaitWhenRefreshInFlight [НОВЫЙ ТЕСТ]

### Requirement: Принудительный refresh

`ForceRefresh(ctx)` SHALL выполнять критическую секцию refresh независимо от
валидальности текущего токена и календаря попыток: успех — новый набор сохранён и
возвращён `nil`; постоянный отказ или отсутствие refresh-токена — `ErrLoginRequired`
(причина `no_refresh_token`); транзиентный отказ — `ErrTokenUnavailable` без перевода в
состояние «нужен вход». В состоянии «нужен вход» SHALL возвращаться `ErrLoginRequired`
без I/O.

#### Scenario: Токен локально валиден
- **WHEN** `ForceRefresh` вызван для валидного токена вне окна обновления
- **THEN** refresh вызван ровно один раз, новый набор сохранён в кэш, возвращён `nil`
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestTokenManagerForceRefresh [НОВЫЙ ТЕСТ]

### Requirement: Отказ RPC без валидного токена

WHEN OIDC настроен и `BearerToken` вернул ошибку THEN запрос (unary или stream) SHALL
завершиться локально статусом `codes.Unauthenticated` с текстом ошибки токен-менеджера
(`oidc: login required (…)` либо `oidc: token unavailable (…)`) без сетевого вызова.
Заголовок `authorization` в этом случае SHALL отсутствовать.

#### Scenario: Unary RPC
- **WHEN** `BearerToken` возвращает `ErrLoginRequired` и выполняется `Load`
- **THEN** `Load` возвращает ошибку со статусом `Unauthenticated` и сообщением, начинающимся с `oidc: login required`, менее чем за 1 секунду без сервера
- **Verified-by**: pkg/meta/grpc_client_auth_test.go::TestGRPCMetaRPCFailsLocallyOnLoginRequired [НОВЫЙ ТЕСТ]

#### Scenario: Stream RPC
- **WHEN** `BearerToken` возвращает `ErrTokenUnavailable` и открывается `OpenWatchEvents`
- **THEN** поток не открывается, ошибка имеет статус `Unauthenticated` и сообщение, начинающееся с `oidc: token unavailable`
- **Verified-by**: pkg/meta/grpc_client_auth_test.go::TestGRPCMetaStreamFailsLocallyOnLoginRequired [НОВЫЙ ТЕСТ]

#### Scenario: Метаданные без токена
- **WHEN** `BearerToken` возвращает пустой токен или ошибку
- **THEN** исходящий контекст не содержит `authorization`, `x-session-id` сохраняется
- **Verified-by**: pkg/meta/grpc_client_auth_test.go::TestWithAuthTokenUnavailableFailsLocally [НОВЫЙ ТЕСТ]

### Requirement: Login required разрывает сессию немедленно

WHEN клиент с установленной сессией (`sid != 0`) получает из `BearerToken` ошибку,
удовлетворяющую `errors.Is(err, oidc.ErrLoginRequired)`, THEN в том же вызове `withAuth`
клиент SHALL перейти в состояние `HubDisconnected` с причиной `oidc login required`
(строка Warn `hub disconnected (oidc login required): wiping keys`), ключи SHALL быть
стёрты, hook `onWipe` SHALL быть вызван. Переход SHALL занимать не более 1 секунды.

#### Scenario: Отказ в работающем клиенте
- **WHEN** `BearerToken` клиента с `sid = 7` возвращает `ErrLoginRequired`
- **THEN** `HubState()` равен `HubDisconnected`, `onWipe` вызван один раз, FEK-кэш пуст, прошедшее время менее 1 секунды
- **AND** переход выполнен без изменения `offline-timeout` (окно offline не используется)
- **Verified-by**: pkg/meta/grpc_client_auth_test.go::TestWithAuthLoginRequiredDisconnectsImmediately [НОВЫЙ ТЕСТ]

### Requirement: Запросы после разрыва и до установки сессии

После разрыва последующие запросы SHALL завершаться сразу без RPC. До `NewSession`
(`sid == 0`) состояние hub SHALL оставаться `HubOnline`, запрос завершается локальным
`Unauthenticated` и строка `hub disconnected` не записывается.

#### Scenario: Запросы после разрыва
- **WHEN** клиент разорван по login required и вызывается `withAuth`
- **THEN** возвращённый контекст отменён
- **Verified-by**: pkg/meta/grpc_client_auth_test.go::TestWithAuthAfterLoginRequiredFailsFast [НОВЫЙ ТЕСТ]

#### Scenario: До установки сессии
- **WHEN** `BearerToken` клиента с `sid = 0` возвращает `ErrLoginRequired`
- **THEN** `HubState()` равен `HubOnline`, строка `hub disconnected` не записана, контекст несёт отметку отказа
- **Verified-by**: pkg/meta/grpc_client_auth_test.go::TestWithAuthLoginRequiredDisconnectsImmediately [НОВЫЙ ТЕСТ]

### Requirement: Heartbeat получил Unauthenticated от hub

WHEN heartbeat (`FlushSession`) завершается ошибкой со статусом
`codes.Unauthenticated` THEN клиент SHALL действовать по правилам: состояние
`HubDisconnected` — ничего не делать; токен-менеджер не настроен — обычный неудачный такт
(`markHubOffline`, `checkOfflineTimeout`); in-memory токен невалиден —
`disconnect("oidc token expired or revoked")` немедленно.

#### Scenario: Токен истёк локально
- **WHEN** heartbeat получает `Unauthenticated`, а `CachedBearerToken` возвращает пустую строку
- **THEN** клиент сразу переходит в `HubDisconnected` с причиной `oidc token expired or revoked`
- **Verified-by**: pkg/meta/hub_state_test.go::TestHeartbeatUnauthenticatedExpiredTokenDisconnectsNow [НОВЫЙ ТЕСТ]

### Requirement: Принудительный refresh после отвержения токена hub

Если in-memory токен валиден успешный принудительный refresh выполнялся успешно менее 2 минут назад (транзиентная неудача лимит не фиксирует),
клиент SHALL выполнить `disconnect("oidc login required")`; иначе клиент SHALL сделать
один вызов `ForceRefresh` (ограничение 25 секунд): при `ErrLoginRequired` — тот же
disconnect; при успехе или транзиентной ошибке — обычный неудачный такт.

#### Scenario: Локально валидный токен отвергнут
- **WHEN** heartbeat получает `Unauthenticated`, `CachedBearerToken` непуст, `ForceRefresh` завершается успехом
- **THEN** `ForceRefresh` вызван один раз, клиент переходит в `HubOfflineConnected`, следующее успешное сердцебиение возвращает `HubOnline`
- **Verified-by**: pkg/meta/hub_state_test.go::TestHeartbeatUnauthenticatedForcesRefresh [НОВЫЙ ТЕСТ]

#### Scenario: Свежевыпущенный токен снова отвергнут
- **WHEN** второй heartbeat подряд получает `Unauthenticated` менее чем через 2 минуты после успешного `ForceRefresh`
- **THEN** клиент переходит в `HubDisconnected` с причиной `oidc login required`, `ForceRefresh` повторно не вызывается
- **AND** `ForceRefresh`, вернувший `ErrLoginRequired`, даёт тот же переход при первом отвержении
- **Verified-by**: pkg/meta/hub_state_test.go::TestHeartbeatUnauthenticatedRejectedFreshTokenDisconnects [НОВЫЙ ТЕСТ], pkg/meta/hub_state_test.go::TestHeartbeatUnauthenticatedTransientRetriesAndRejectionFiresHook [НОВЫЙ ТЕСТ]

#### Scenario: Транзиентная неудача refresh
- **WHEN** `ForceRefresh` возвращает транзиентную ошибку
- **THEN** клиент остаётся в `HubOfflineConnected`, `onWipe` не вызван
- **Verified-by**: pkg/meta/hub_state_test.go::TestHeartbeatUnauthenticatedTransientStaysOffline [НОВЫЙ ТЕСТ], pkg/meta/hub_state_test.go::TestHeartbeatUnauthenticatedTransientRetriesAndRejectionFiresHook [НОВЫЙ ТЕСТ]

### Requirement: Условия запуска интерактивного входа

Интерактивный вход SHALL запускаться только приобретением токена для RPC и только после
того, как неинтерактивное приобретение вернуло `ErrLoginRequired`. После первого
приобретённого в процессе токена вход SHALL NOT запускаться ни при какой политике.

#### Scenario: После первого токена — никогда
- **WHEN** процесс уже приобрёл токен (из кэша или refresh) и позднее refresh отвергнут
- **THEN** вход не запускается при любой политике
- **Verified-by**: pkg/oidc/token_interactive_test.go::TestInteractiveNeverAfterFirstToken [НОВЫЙ ТЕСТ]

### Requirement: Политика интерактивного входа

Политика `InteractiveUntilFirstToken` (по умолчанию) SHALL разрешать вход, пока процесс
не приобрёл токен; политика `InteractiveOnlyWithoutCache` SHALL разрешать вход только при
отсутствии набора токенов в кэше и в памяти.

#### Scenario: Пустой кэш — первый старт
- **WHEN** кэш и память не содержат набора токенов и политика `InteractiveOnlyWithoutCache`
- **THEN** вход запускается, его результат сохраняется в кэш и подаётся в запросы
- **Verified-by**: pkg/oidc/token_interactive_test.go::TestInteractiveAllowedWhenCacheEmpty [НОВЫЙ ТЕСТ]

#### Scenario: Непригодный кэш в ограниченном режиме
- **WHEN** в кэше есть набор, refresh которого отвергнут, и политика `InteractiveOnlyWithoutCache`
- **THEN** вход не запускается, `BearerToken` возвращает `ErrLoginRequired`
- **Verified-by**: pkg/oidc/token_interactive_test.go::TestInteractiveRestrictedPolicyDeniesUnusableCache [НОВЫЙ ТЕСТ]

#### Scenario: Стартовый режим до первого токена
- **WHEN** в кэше непригодный набор и политика `InteractiveUntilFirstToken`
- **THEN** вход запускается; после успешного входа повторный отказ refresh приводит к `ErrLoginRequired` без нового входа
- **Verified-by**: pkg/oidc/token_interactive_test.go::TestInteractiveStartupPolicyUntilFirstToken [НОВЫЙ ТЕСТ]

### Requirement: Параметры интерактивного входа

Интерактивный вход (browser authorization-code flow SDK) SHALL быть ограничен 10
минутами и SHALL NOT использовать keyboard-фолбэк SDK. `CachedBearerToken` и `Subject`
SHALL NOT запускать вход.

#### Scenario: Проба не запускает вход
- **WHEN** кэш пуст или непригоден и вызываются `CachedBearerToken` и `Subject`
- **THEN** вход не запускается, `CachedBearerToken` возвращает пустую строку, `Subject` возвращает пустую строку
- **Verified-by**: pkg/oidc/token_interactive_test.go::TestInteractiveProbesNeverLogin [НОВЫЙ ТЕСТ]

### Requirement: Одна попытка интерактивного входа на процесс

За время жизни процесса SHALL выполняться не более одной попытки интерактивного входа
независимо от числа экземпляров `TokenManager`. Неудачная попытка (таймаут, отмена,
ошибка flow) SHALL оставлять состояние «нужен вход»: `BearerToken` возвращает
`oidc: login required (timeout|canceled|failed)`, Warn `OIDC_TOKEN event=login_failed`.

#### Scenario: Второй менеджер в том же процессе
- **WHEN** первый экземпляр `TokenManager` выполнил попытку входа и создан второй экземпляр с непригодным кэшем
- **THEN** во втором экземпляре вход не запускается, `BearerToken` сразу возвращает `ErrLoginRequired`
- **Verified-by**: pkg/oidc/token_interactive_test.go::TestInteractiveGateOncePerProcess [НОВЫЙ ТЕСТ]

#### Scenario: Таймаут входа
- **WHEN** вход не завершается за 10 минут
- **THEN** `BearerToken` возвращает `ErrLoginRequired` с текстом `oidc: login required (timeout)`, состояние «нужен вход» сохраняется
- **Verified-by**: pkg/oidc/token_interactive_test.go::TestInteractiveFailureKeepsLoginRequired [НОВЫЙ ТЕСТ]

### Requirement: Журнал событий токена

Менеджер SHALL записывать строками с префиксом `OIDC_TOKEN event=`: неудачу refresh,
`lock_timeout`, переход в «нужен вход», неудачу входа и неудачу сохранения — уровнем
Warn; успешный refresh, приём набора из кэша и успешный вход — уровнем Info.

#### Scenario: Уровни событий
- **WHEN** менеджер выполняет успешный refresh, неудачный refresh, принимает набор из кэша, получает постоянный отказ refresh, не может записать кэш, не получает блокировку кэша и завершает вход с ошибкой
- **THEN** строки `OIDC_TOKEN event=refresh_ok` и `OIDC_TOKEN event=adopted` записаны уровнем Info; строки `refresh_failed`, `login_required`, `save_failed`, `refresh_skipped`, `login_failed` — уровнем Warn
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestTokenManagerProactiveRefreshInsideWindow [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestTokenManagerTransientFailureBackoffAndGraceToken [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestTokenManagerAdoptsTokenRotatedByAnotherProcess [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestTokenManagerPermanentRejectionIsLoginRequired [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestTokenManagerRotatedTokenSavedBeforeUse [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestTokenManagerCacheLockTimeoutIsTransient [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/oidc/token_interactive_test.go::TestInteractiveFailureKeepsLoginRequired [НОВЫЙ ТЕСТ]

### Requirement: Повторный переход в «нужен вход» не спамит Warn

Повторный переход в состояние «нужен вход» с той же причиной в том же процессе — новый
экземпляр `TokenManager` в течение 10 минут после Warn-строки о первом переходе — SHALL
записываться той же строкой `OIDC_TOKEN event=login_required` уровнем debug.

#### Scenario: Вторая попытка подключения
- **WHEN** первый экземпляр `TokenManager` записал Warn `OIDC_TOKEN event=login_required reason=<причина>`, и через 30 секунд второй экземпляр в том же процессе входит в «нужен вход» с той же причиной
- **THEN** строка второго экземпляра записана уровнем debug; переход через 10 минут и более после Warn-строки снова записан уровнем Warn
- **Verified-by**: pkg/oidc/token_interactive_test.go::TestTokenManagerRepeatedLoginRequiredIsQuiet [НОВЫЙ ТЕСТ]

### Requirement: Закрытый словарь причин диагностики токена

Причина в строках `OIDC_TOKEN` SHALL выбираться из закрытого словаря: коды клиентских
ошибок RFC 6749 §5.2, `oauth2_<код>`, `oauth2_error`, `http_<статус>`, `timeout`,
`canceled`, `network`, `tls`, `verify_failed`, `no_token`, `no_refresh_token`,
`lock_timeout`, `backoff`, `discovery`.

#### Scenario: Причина из словаря
- **WHEN** refresh завершается ошибкой каждого класса (клиентская ошибка, иной код OAuth, HTTP-статус без кода, таймаут, отмена, сеть, TLS, отказ верификации)
- **THEN** причина в строке `OIDC_TOKEN` равна значению из словаря, соответствующему классу ошибки
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestClassifyRefreshError [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestTokenManagerCacheLockTimeoutIsTransient [НОВЫЙ ТЕСТ]

### Requirement: Диагностика токена без секретов

Значения access-, ID- и refresh-токенов и сырой текст ошибок SDK SHALL NOT попадать в
лог. Поле `desc=` допускается только после фильтра: печатный ASCII, до 120 символов,
серии из 24 и более символов `[A-Za-z0-9_./+=-]` заменяются на `<redacted>`.

#### Scenario: Ошибка SDK с токенами в тексте
- **WHEN** refresh возвращает ошибку, текст и описание которой содержат значения access-, ID- и refresh-токенов
- **THEN** ни одна записанная строка лога не содержит ни одного из этих значений, строка `OIDC_TOKEN event=refresh_failed` записана
- **Verified-by**: pkg/oidc/token_refresh_test.go::TestTokenManagerLogsNoSecrets [НОВЫЙ ТЕСТ]

### Requirement: Hook состояния входа

Клиент SHALL предоставлять hook `SetOnOIDCLoginRequired(func(loginRequired bool))`. Он
SHALL вызываться со значением `true` при переходе менеджера в состояние «нужен вход» (до
попытки интерактивного входа) и со значением `false` после каждого успешного
приобретения токена.

#### Scenario: Фронты состояния
- **WHEN** менеджер дважды входит в «нужен вход», затем приобретает токен и снова входит в «нужен вход»
- **THEN** hook получает последовательность `true, false, true`
- **Verified-by**: pkg/oidc/token_interactive_test.go::TestTokenManagerAuthStateHook [НОВЫЙ ТЕСТ]

#### Scenario: Проброс hook через клиента
- **WHEN** на `grpcMeta` вызван `SetOnOIDCLoginRequired`
- **THEN** менеджер токена получил тот же hook
- **Verified-by**: pkg/meta/grpc_client_auth_test.go::TestGRPCMetaPassesOIDCPolicyAndHook [НОВЫЙ ТЕСТ]

### Requirement: Доступ к ошибке и политике входа

Клиент SHALL предоставлять: `OIDCAuthError()` — последняя ошибка приобретения токена;
`SetOIDCInteractivePolicy` — передача политики менеджеру токена; `IsLoginRequired(err)` —
распознавание сентинела `oidc.ErrLoginRequired` и локального статуса `Unauthenticated` с
сообщением, начинающимся с `oidc: login required`.

#### Scenario: Проброс политики через клиента
- **WHEN** на `grpcMeta` вызван `SetOIDCInteractivePolicy`
- **THEN** менеджер токена получил ту же политику
- **Verified-by**: pkg/meta/grpc_client_auth_test.go::TestGRPCMetaPassesOIDCPolicyAndHook [НОВЫЙ ТЕСТ]

#### Scenario: Распознавание отказа
- **WHEN** `IsLoginRequired` вызван с сентинелом, с локальным статусом `Unauthenticated` и сообщением `oidc: login required (invalid_grant)`, со статусом `Unauthenticated` и иным сообщением
- **THEN** результат равен `true, true, false`
- **Verified-by**: pkg/meta/grpc_client_auth_test.go::TestIsLoginRequired [НОВЫЙ ТЕСТ]
