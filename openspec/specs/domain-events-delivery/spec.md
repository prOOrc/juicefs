# domain-events-delivery Specification

## Purpose

Серверная доставка изменений меты подписчикам WatchEvents: мост из Redis-outbox в server-streaming RPC прокси — кадры, кольцо и курсоры (resume), границы доставки (подписка/сессия/полномочия), сердцебиение, лимиты подписок и защита от медленного потребителя. Гарантии канала; клиентское потребление — capability domain-cfapi-events-consumer.

## Requirements

### Requirement: WatchEvents channel is flag-gated

Мост событий SHALL создаваться в `meta-proxy` только при `--events-enabled=true`. При выключенном флаге RPC `WatchEvents` SHALL возвращать статус `Unimplemented`, совпадающий по коду и сообщению с ответом `pb.UnimplementedMetaServiceServer`, и процесс прокси SHALL NOT иметь горутин и соединений Redis, относящихся к мосту.

#### Scenario: Stub response when disabled

- **WHEN** клиент вызывает `WatchEvents` на `meta-proxy` без `--events-enabled`
- **THEN** стрим завершается со статусом `Unimplemented`, код и сообщение совпадают с ответом заглушки
- **AND** клиент не получает ни одного кадра

#### Scenario: No bridge resources when disabled

- **WHEN** `meta-proxy` запущен без `--events-enabled`
- **THEN** поле моста на `MetaProxyServer` равно nil
- **AND** конструктор моста не вызывается

Verified-by: pkg/meta/events_bridge_server_test.go::TestWatchEventsUnimplementedWhenDisabled

### Requirement: Single reader per process and dedicated Redis pool

При наличии хотя бы одной подписки в процессе прокси SHALL работать ровно одна горутина reader, читающая поток outbox командой `XREAD` с `BLOCK 5000` из отдельного пула Redis моста. Мост SHALL NOT использовать клиент Redis движков. Из своего пула мост SHALL отправлять только команды `XREVRANGE` (однократно при старте reader) и `XREAD`; перепроверку поколения полномочий мост SHALL выполнять через KeyManager (`GetPermissionGeneration`), как `FlushSession`, а не через Redis.

#### Scenario: Several subscriptions — one reader

- **WHEN** открыты три подписки
- **THEN** в процессе прокси работает ровно одна горутина reader
- **AND** все три подписки получают одни и те же события

#### Scenario: Redis command whitelist

- **WHEN** мост работает с активными подписками
- **THEN** среди команд его пула встречаются только `XREVRANGE`, `XREAD`
- **AND** исходный текст `pkg/meta/events_bridge*.go` не содержит вызовов `XAck`, `XReadGroup`, `XGroupCreate`, `XGroupSetID`, `XAutoClaim`, `XPending`, `XDel`, `XTrimMaxLen`, `XAdd`

Verified-by: pkg/meta/events_bridge_test.go::TestEventsBridgeSingleReaderPerProcess
Verified-by: pkg/meta/events_bridge_test.go::TestEventsBridgeSourceHasNoGroupOrAckCommands

### Requirement: Idle bridge issues no Redis commands

Мост SHALL останавливать reader и SHALL NOT отправлять ни одной команды Redis, когда количество активных подписок равно 0.

#### Scenario: Bridge enabled, no subscriptions

- **WHEN** мост создан с `--events-enabled` и подписок не открывали
- **THEN** за период наблюдения пул моста не отправил ни одной команды

#### Scenario: Last subscription closed

- **WHEN** единственный подписчик закрыл стрим
- **THEN** reader останавливается
- **AND** за период наблюдения пул моста не отправил ни одной команды

Verified-by: pkg/meta/events_bridge_test.go::TestEventsBridgeIdleNoRedisCommands

### Requirement: Ring is not smaller than the retained outbox window

Мост SHALL удерживать в памяти кольцо из N последних записей потока, где N равно `TrimMaxLen` при `TrimMaxLen > 0` и 10000 при `TrimMaxLen <= 0`. При старте reader SHALL загружать в кольцо не более N самых новых записей потока.

#### Scenario: Ring size follows TrimMaxLen

- **WHEN** мост создан с `TrimMaxLen = 500`
- **THEN** ёмкость кольца равна 500

#### Scenario: TrimMaxLen disabled

- **WHEN** мост создан с `TrimMaxLen = 0`
- **THEN** ёмкость кольца равна 10000

#### Scenario: Preload takes the newest entries

- **WHEN** в потоке 30 записей и мост стартует с ёмкостью кольца 10
- **THEN** кольцо содержит записи с 21-й по 30-ю в порядке возрастания курсора
- **AND** выполнена ровно одна команда `XREVRANGE` с `COUNT 10`

Verified-by: pkg/meta/events_bridge_test.go::TestEventsBridgeRingSizeFollowsTrimMaxLen
Verified-by: pkg/meta/events_bridge_test.go::TestEventsBridgePreloadTakesNewestEntries

### Requirement: Bridge does not interfere with the outbox relay

Мост SHALL NOT создавать, изменять или использовать consumer group потока outbox и SHALL NOT подтверждать записи.

#### Scenario: Relay group untouched

- **WHEN** в потоке существует группа релея и мост прочитал новые записи
- **THEN** `last-delivered-id` группы релея не изменился
- **AND** длина потока не изменилась

Verified-by: pkg/meta/events_bridge_test.go::TestEventsBridgeDoesNotTouchRelayGroup

### Requirement: Ordering and cursor-based resume

Каждая подписка SHALL получать события строго по возрастанию курсора потока и SHALL возобновляться после курсора, указанного в запросе. Первым кадром стрима, не отклонённого до его отправки, SHALL быть `WatchStarted`. Курсор кадра `WatchEventBatch` SHALL быть ID последней рассмотренной записи этого батча (отфильтрованные записи учитываются).

#### Scenario: Ordering by cursor

- **WHEN** в поток опубликованы 1000 записей тома сеанса
- **THEN** подписка получает события в порядке возрастания их курсоров
- **AND** курсоры батчей строго возрастают

#### Scenario: Resume after a cursor

- **WHEN** клиент подключается с курсором C, который есть в кольце
- **THEN** клиент получает только записи с курсором больше C
- **AND** первый кадр — `WatchStarted` с курсором C

#### Scenario: Fresh subscription starts at the tail

- **WHEN** клиент подключается с пустым курсором при непустом кольце
- **THEN** клиент не получает записей, добавленных до подписки
- **AND** `WatchStarted` содержит курсор новейшей записи кольца

#### Scenario: Window-start cursor accepted

- **WHEN** клиент подключается с курсором `0-0`
- **THEN** клиент получает всё удерживаемое кольцо с первой записи

Verified-by: pkg/meta/events_bridge_test.go::TestEventsBridgeDeliveryOrder
Verified-by: pkg/meta/events_bridge_test.go::TestEventsBridgeResumeFromCursor
Verified-by: pkg/meta/events_bridge_test.go::TestEventsBridgeFreshSubscriptionStartsAtTail
Verified-by: pkg/meta/events_bridge_test.go::TestEventsBridgeCursorZeroStartAccepted

### Requirement: Explicit cursor rejection

Если курсор из запроса не может быть принят, сервер SHALL отправить кадр `WatchCursorRejected` с причиной и завершить стрим статусом `InvalidArgument` для причины `INVALID` и `OutOfRange` для причины `EXPIRED`. До отказа SHALL NOT отправляться ни одного события. Причина `EXPIRED` SHALL ставиться, когда курсор старше старейшей записи кольца либо кольцо пусто; причина `INVALID` — когда курсор не разбирается, не совпадает ни с одной записью в диапазоне кольца или новее хвоста кольца.

#### Scenario: Cursor beyond the window

- **WHEN** клиент подключается с курсором, старше старейшей записи кольца
- **THEN** клиент получает `WatchCursorRejected` с причиной `EXPIRED`
- **AND** стрим завершается со статусом `OutOfRange`

#### Scenario: Cursor does not parse

- **WHEN** клиент подключается с курсором `abc`
- **THEN** клиент получает `WatchCursorRejected` с причиной `INVALID`
- **AND** стрим завершается со статусом `InvalidArgument`

#### Scenario: Cursor ahead of the tail

- **WHEN** клиент подключается с курсором новее хвоста кольца
- **THEN** клиент получает `WatchCursorRejected` с причиной `INVALID`

#### Scenario: No events before rejection

- **WHEN** курсор отклонён
- **THEN** клиент не получает ни одного кадра `WatchEventBatch` и ни одного кадра `WatchStarted`

Verified-by: pkg/meta/events_bridge_test.go::TestEventsBridgeCursorExpired
Verified-by: pkg/meta/events_bridge_test.go::TestEventsBridgeCursorInvalid

### Requirement: Protocol version negotiation

Если `protocol_version` запроса не равен 1, сервер SHALL завершить стрим статусом `FailedPrecondition` с сообщением `events: unsupported protocol_version` и SHALL NOT отправить ни одного кадра.

#### Scenario: Unsupported version

- **WHEN** клиент вызывает `WatchEvents` с `protocol_version = 2`
- **THEN** стрим завершается со статусом `FailedPrecondition` и сообщением `events: unsupported protocol_version`
- **AND** клиент не получает ни одного кадра

Verified-by: pkg/meta/events_bridge_server_test.go::TestWatchEventsProtocolVersionRejected

### Requirement: Subscription rejected without session or root permission

Стрим `WatchEvents` без действительного сеанса SHALL завершаться не-OK статусом до отправки любого кадра. Подписка, для которой `View` на корень маунта запрещён, SHALL завершаться статусом `PermissionDenied` с сообщением `events: mount root not permitted` до отправки любого кадра.

#### Scenario: No session fails closed

- **WHEN** стрим открыт без действительного сеанса
- **THEN** стрим завершается не-OK статусом
- **AND** клиент не получает ни одного кадра

#### Scenario: Root authz denied

- **WHEN** пользователь без `View` на корень маунта открывает `WatchEvents`
- **THEN** стрим завершается со статусом `PermissionDenied` и сообщением `events: mount root not permitted`
- **AND** в пул моста не добавляется подписка

Verified-by: pkg/meta/events_bridge_server_test.go::TestWatchEventsNoSessionFailsClosed
Verified-by: pkg/meta/events_bridge_server_test.go::TestWatchEventsRootAuthzDenied

### Requirement: Delivery scoped to the session subtree

Мост SHALL доставлять только события по путям внутри поддерева сеанса, приводя путь к системе координат сеанса (относительно корня маунта). Путь вне поддерева SHALL NOT раскрываться клиенту.

Записи outbox несут пути (`path`, `old_path`) в системе координат писателя — относительно его
`subdir` (координатный контракт — domain-outbox). Мост SHALL до применения предикатов поддерева
и авторизации приводить `path` и `old_path` каждой записи к объёмным координатам: при непустом
`subdir` — присоединением `subdir` как объёмно-абсолютного префикса к пути писателя с
нормализацией; при пустом `subdir` путь SHALL использоваться без изменений. Пустой путь SHALL
оставаться пустым. Предикаты поддерева и авторизации SHALL вычисляться только над объёмными
координатами. Шаблон кадра, отправляемого подписчику, SHALL строиться из объёмных координат
записи, а не из путей писателя.

#### Scenario: Event inside

- **WHEN** опубликовано событие по пути `/u/1/docs/a.txt`, поддерево сеанса `/u/1`
- **THEN** подписка получает событие с `path = /docs/a.txt`

#### Scenario: Event outside

- **WHEN** опубликовано событие по пути `/u/2/docs/a.txt`, поддерево сеанса `/u/1`
- **THEN** подписка не получает события

#### Scenario: Move out of the subtree synthesizes a deletion

- **WHEN** каталог `/u/1/docs` перенесён в `/u/2/docs`
- **THEN** подписка получает `WATCH_EVENT_TYPE_DIR_DELETED` с `path = /docs`, `old_path = ""`, `parent = 0`, `name = ""`
- **AND** путь `/u/2/docs` отсутствует во всех кадрах

#### Scenario: Move into the subtree synthesizes a creation

- **WHEN** файл `/u/2/a.txt` перенесён в `/u/1/docs/a.txt`
- **THEN** подписка получает `WATCH_EVENT_TYPE_FILE_CREATED` с `path = /docs/a.txt`, `old_path = ""`, `parent` и `name` нового расположения

#### Scenario: Move with both sides outside is dropped

- **WHEN** файл `/u/2/a.txt` перенесён в `/u/3/a.txt`
- **THEN** подписка не получает события

#### Scenario: Mount root moved away

- **WHEN** каталог `/u/1` (корень маунта) перенесён в `/u/9`
- **THEN** подписка получает `WATCH_EVENT_TYPE_DIR_DELETED` с `path = /`

#### Scenario: Empty path dropped

- **WHEN** запись outbox имеет пустой `path`, либо перенос имеет пустой `old_path`
- **THEN** запись не доставляется ни одной подпиской

#### Scenario: Other volume dropped

- **WHEN** мосту задан том `V` и запись имеет `volume != V`
- **THEN** запись не доставляется ни одной подпиской

#### Scenario: Writer subdir rebased to volume coordinates

- **WHEN** запись outbox содержит `subdir` = «/u/1» и `path` = «/docs/a.txt» (писатель с корнем «/u/1»)
- **THEN** мост трактует путь как объёмный «/u/1/docs/a.txt» до предикатов поддерева и авторизации
- **AND** подписчик сеанса с корнем «/u/1» получает событие с путём «/docs/a.txt»

#### Scenario: Writer subdir outside the session subtree

- **WHEN** запись outbox содержит `subdir` = «/u/2» и `path` = «/docs/a.txt»
- **AND** подписчик имеет корень «/u/1»
- **THEN** событие отбрасывается как вне поддерева
- **AND** клиенту ничего не отправляется, путь «/u/2/docs/a.txt» не раскрывается

#### Scenario: Writer subdir on a move

- **WHEN** запись перемещения содержит `subdir` = «/u/1», `old_path` = «/a.txt», `path` = «/docs/a.txt»
- **THEN** мост классифицирует перемещение по объёмным координатам «/u/1/a.txt» → «/u/1/docs/a.txt» так же, как запись с объёмными `old_path`/`path` от писателя в корне тома

#### Scenario: Writer subdir with empty path

- **WHEN** запись содержит `subdir` = «/u/1» и пустой `path`
- **THEN** путь остаётся пустым и запись отбрасывается по сценарию «Empty path dropped»

#### Scenario: Volume-root writer unchanged

- **WHEN** запись содержит пустой `subdir` и `path` = «/u/1/docs/a.txt»
- **THEN** мост использует путь без изменений

Verified-by: pkg/meta/events_bridge_filter_test.go::TestEventsBridgeFilterInsideSubtree
Verified-by: pkg/meta/events_bridge_filter_test.go::TestEventsBridgeFilterOutsideSubtree
Verified-by: pkg/meta/events_bridge_filter_test.go::TestEventsBridgeFilterMoveOutSynthesizesDelete
Verified-by: pkg/meta/events_bridge_filter_test.go::TestEventsBridgeFilterMoveInSynthesizesCreate
Verified-by: pkg/meta/events_bridge_filter_test.go::TestEventsBridgeFilterMoveBothOutsideDropped
Verified-by: pkg/meta/events_bridge_filter_test.go::TestEventsBridgeFilterMountRootMovedAway
Verified-by: pkg/meta/events_bridge_filter_test.go::TestEventsBridgeFilterEmptyPathDropped
Verified-by: pkg/meta/events_bridge_filter_test.go::TestEventsBridgeFilterOtherVolumeDropped
Verified-by: pkg/meta/events_bridge_filter_test.go::TestEventsBridgeFilterNoOutsidePathLeak
Verified-by: pkg/meta/events_bridge_reader_test.go::TestVolumeEventPath
Verified-by: pkg/meta/events_bridge_reader_test.go::TestDecodeRebasesWriterSubdir
Verified-by: pkg/meta/events_bridge_server_test.go::TestWatchEventsChrootedWriterCoordinates

### Requirement: Delivery scoped to user permissions

Мост SHALL доставлять событие по пути P только когда общий с пост-фильтром `Readdir` (`filterEntriesByAuthz`) предикат видимости возвращает «разрешено» для пользователя сеанса и пути P. При ошибке предиката событие SHALL NOT доставляться. Для сеансов сервисной идентичности и при выключенном authz фильтрация по правам SHALL быть пропущена, как в `Readdir`.

#### Scenario: Invisible path dropped

- **WHEN** пользователь не имеет `View` на путь события внутри поддерева
- **THEN** подписка не получает события

#### Scenario: Rename to an invisible location synthesizes a deletion

- **WHEN** файл перенесён из видимого пути `/u/1/a.txt` в невидимый `/u/1/hidden/a.txt`
- **THEN** подписка получает `WATCH_EVENT_TYPE_FILE_DELETED` с `path = /a.txt`, `old_path = ""`
- **AND** путь `/hidden/a.txt` отсутствует во всех кадрах

#### Scenario: Rename from an invisible location synthesizes a creation

- **WHEN** файл перенесён из невидимого `/u/1/hidden/a.txt` в видимый `/u/1/b.txt`
- **THEN** подписка получает `WATCH_EVENT_TYPE_FILE_CREATED` с `path = /b.txt`, `old_path = ""`

#### Scenario: Both sides invisible dropped

- **WHEN** обе стороны переноса не видны пользователю
- **THEN** подписка не получает события

#### Scenario: Predicate error fails closed

- **WHEN** обращение к authz-клиенту для пути события завершилось ошибкой
- **THEN** событие не доставляется
- **AND** счётчик `juicefs_events_filtered_total{reason="authz_error"}` увеличивается

Verified-by: pkg/meta/events_bridge_filter_test.go::TestEventsBridgeFilterAuthzInvisibleDropped
Verified-by: pkg/meta/events_bridge_filter_test.go::TestEventsBridgeFilterAuthzRenameSynthesizesDelete
Verified-by: pkg/meta/events_bridge_filter_test.go::TestEventsBridgeFilterAuthzErrorFailClosed

### Requirement: Permission generation recheck

Для подписки с включённой авторизацией мост SHALL не реже чем каждые 60 с запрашивать поколение полномочий пользователя через KeyManager RPC `GetPermissionGeneration` (тот же источник, что у `FlushSession`). Если полученное значение отличается от зафиксированного при подписке, стрим SHALL закрываться статусом `PermissionDenied` с сообщением `events: permission revoked`. Для сеансов без авторизации по правам вызов `GetPermissionGeneration` SHALL NOT выполняться.

#### Scenario: Permission revoked

- **WHEN** поколение полномочий пользователя изменилось после подписки
- **THEN** не позже чем за 60 с и время ответа KeyManager стрим закрывается со статусом `PermissionDenied` и сообщением `events: permission revoked`

#### Scenario: Permissions unchanged

- **WHEN** поколение полномочий не менялось в течение двух интервалов перепроверки
- **THEN** стрим остаётся открытым

#### Scenario: No authz — no generation reads

- **WHEN** подписка открыта сеансом сервисной идентичности
- **THEN** мост не вызывает `GetPermissionGeneration` за всё время жизни подписки

Verified-by: pkg/meta/events_bridge_server_test.go::TestWatchEventsPermissionRevoked

### Requirement: Channel heartbeat

Если в течение 30 с на стрим не отправлено ни одного кадра, сервер SHALL отправить `WatchHeartbeat` с курсором последней рассмотренной записи (курсором `WatchStarted`, если записей не было).

#### Scenario: Silence

- **WHEN** по стриму 30 с не отправлялось кадров
- **THEN** клиент получает `WatchHeartbeat`

#### Scenario: Events flowing

- **WHEN** батчи событий отправляются чаще чем раз в 30 с
- **THEN** клиент не получает `WatchHeartbeat`

#### Scenario: Cursor advances without events

- **WHEN** подписчик получает только отфильтрованные записи
- **THEN** курсор `WatchHeartbeat` равен ID последней рассмотренной записи

Verified-by: pkg/meta/events_bridge_server_test.go::TestWatchEventsHeartbeat

### Requirement: Subscription limit and one stream per session

`meta-proxy` SHALL ограничивать число активных подписок значением `--events-max-subscriptions`. При достигнутом лимите и новом запросе `WatchEvents` стрим SHALL завершаться статусом `ResourceExhausted` с сообщением `events: subscription limit reached`. На сеанс SHALL быть не более одного активного стрима: новый стрим того же сеанса, прошедший авторизацию, SHALL замещать прежний, который закрывается статусом `Aborted` с сообщением `events: superseded by a newer stream`.

#### Scenario: Limit reached

- **WHEN** активно 2 подписки при лимите 2 и третий сеанс открывает `WatchEvents`
- **THEN** стрим третьего закрывается со статусом `ResourceExhausted` и сообщением `events: subscription limit reached`

#### Scenario: Newer stream supersedes the old one

- **WHEN** сеанс с активным стримом открывает второй, прошедший авторизацию
- **THEN** первый стрим закрывается со статусом `Aborted` и сообщением `events: superseded by a newer stream`
- **AND** число активных подписок не увеличивается

#### Scenario: Slot released

- **WHEN** подписка закрыта по любой причине
- **THEN** число активных подписок уменьшается на 1

Verified-by: pkg/meta/events_bridge_server_test.go::TestWatchEventsSubscriptionLimit
Verified-by: pkg/meta/events_bridge_server_test.go::TestWatchEventsSupersedesOldStream

### Requirement: Slow consumer does not affect the channel

Reader SHALL NOT блокироваться подписчиками. Подписка SHALL закрываться статусом `ResourceExhausted` с сообщением `events: slow consumer`, когда число записей, добавленных после её регистрации и ещё не рассмотренных ею, превышает 1024, либо когда нужная ей запись уже перезаписана в кольце. Прочие подписки SHALL продолжать получать все свои события.

#### Scenario: Lag exceeded

- **WHEN** подписчик не читает кольцо, а после его регистрации добавлено более 1024 записей
- **THEN** подписка закрывается со статусом `ResourceExhausted` и сообщением `events: slow consumer`

#### Scenario: Reader not blocked

- **WHEN** один подписчик остановлен в отправке, а в поток публикуются записи
- **THEN** reader продолжает добавлять записи в кольцо
- **AND** второй подписчик получает все записи

Verified-by: pkg/meta/events_bridge_test.go::TestEventsBridgeSlowConsumerDropped
Verified-by: pkg/meta/events_bridge_test.go::TestEventsBridgeReaderNotBlockedBySlowSubscriber

### Requirement: Catch-up pacing

Если подписка доставляет записи, накопленные до её регистрации, и живое отставание не превышает 512, между последовательными батчами SHALL выдерживаться пауза 50 мс, и один батч SHALL содержать не более 64 рассмотренных записей.

#### Scenario: Catch-up is paced

- **WHEN** подписка возобновляется с курсором на 300 записей назад при отсутствии новых записей
- **THEN** доставка занимает не менее 200 мс
- **AND** ни один батч не содержит более 64 рассмотренных записей

#### Scenario: Live lag disables pacing

- **WHEN** во время дозаполнения живое отставание превысило 512
- **THEN** пауза между батчами не выдерживается

Verified-by: pkg/meta/events_bridge_test.go::TestEventsBridgeCatchupPacing

### Requirement: Unknown and malformed entries do not break the channel

Мост SHALL пропускать запись потока, чей тип не распознан, и запись, не декодируемую в событие outbox, с увеличением соответствующего счётчика; тип `WATCH_EVENT_TYPE_UNKNOWN` SHALL NOT отправляться клиентам. При ошибке чтения потока reader SHALL повторять чтение с экспоненциальной паузой от 1 с до 30 с, не завершая процесс прокси и не закрывая подписки.

#### Scenario: Unknown type ignored

- **WHEN** в поток добавлена запись с типом, которого мост не знает
- **THEN** запись не доставляется
- **AND** последующие записи доставляются

#### Scenario: Malformed entry ignored

- **WHEN** запись потока не декодируется в событие outbox
- **THEN** запись не доставляется
- **AND** последующие записи доставляются

#### Scenario: Reader error retried

- **WHEN** `XREAD` вернул ошибку
- **THEN** reader повторяет чтение через паузу не менее 1 с
- **AND** процесс прокси продолжает отвечать на прочие RPC

Verified-by: pkg/meta/events_bridge_test.go::TestEventsBridgeUnknownTypeIgnored
Verified-by: pkg/meta/events_bridge_test.go::TestEventsBridgeMalformedEntryIgnored
Verified-by: pkg/meta/events_bridge_server_test.go::TestWatchEventsReaderErrorDoesNotAffectOtherRPCs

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
