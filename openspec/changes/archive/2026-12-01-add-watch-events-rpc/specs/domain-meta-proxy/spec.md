## ADDED Requirements

### Requirement: MetaService exports WatchEvents

`pb.MetaService` SHALL экспортировать server-streaming RPC `WatchEvents(WatchEventsRequest) returns (stream WatchEventsResponse)`. `MetaProxyServer` SHALL отвечать на него статусом `Unimplemented` до реализации моста: код и сообщение ответа SHALL совпадать с ответом встроенной заглушки `pb.UnimplementedMetaServiceServer`.

#### Scenario: Unimplemented by default

- **WHEN** клиент открывает `WatchEvents` на `MetaProxyServer` без моста
- **THEN** стрим завершается со статусом `Unimplemented`
- **AND** сообщение статуса совпадает с сообщением `pb.UnimplementedMetaServiceServer` для `WatchEvents`
- **AND** клиент не получает ни одного кадра

#### Scenario: Existing methods preserved

- **WHEN** прочитан дескриптор `pb.MetaService` после изменения
- **THEN** множество имён методов содержит все методы, существовавшие до изменения
- **AND** добавлен ровно один метод `WatchEvents` с `ServerStreams = true` и `ClientStreams = false`

#### Scenario: Generated files change only via codegen

- **WHEN** выполняется генерация после правки `meta.proto`
- **THEN** `git diff` `pkg/meta/pb/meta.pb.go` и `pkg/meta/pb/meta_grpc.pb.go` содержит только добавления с префиксом `WatchEvents` / `WatchEvent` / `WatchStarted` / `WatchHeartbeat` / `WatchCursorRejected`

Verified-by: pkg/meta/grpc_server_watch_events_test.go::TestWatchEventsUnimplementedByDefault
Verified-by: pkg/meta/pb/meta_contract_test.go::TestMetaServiceExistingMethodsPreserved

### Requirement: WatchEvents frame contract

`WatchEventsRequest` SHALL содержать поле `uint32 protocol_version = 1` и поле `bytes cursor = 2`. `WatchEventsResponse` SHALL содержать ровно один `oneof frame` с четырьмя ветвями: `WatchStarted started = 1`, `WatchEventBatch events = 2`, `WatchCursorRejected cursor_rejected = 3`, `WatchHeartbeat heartbeat = 4`. `WatchEventType` SHALL содержать нулевое значение `WATCH_EVENT_TYPE_UNKNOWN = 0` и ровно семь значений с номерами 1–7. `WatchEvent` SHALL содержать поля `type`, `inode`, `parent`, `name`, `path`, `old_path`, `size`, `mtime_ns`, `mode`, `uuid`, `xattrs`. Исходником SHALL быть только `pkg/meta/pb/meta.proto`; версия протокола 1 SHALL определять форму всех кадров и `WatchEvent`.

#### Scenario: Contract shape

- **WHEN** тест читает дескрипторы `WatchEventsRequest`, `WatchEventsResponse`, `WatchEvent`, `WatchEventType`
- **THEN** имена, номера и типы полей совпадают с design-блоком «Proto-фрагмент»
- **AND** `WatchEventsResponse` содержит ровно четыре ветви oneof

Verified-by: pkg/meta/pb/meta_contract_test.go::TestWatchEventsContractShape
