# add-watch-events-rpc — RPC WatchEvents в pb.MetaService: контракт живого канала событий (F0)

## Why

Фаза B AGIO Drive v3 требует живого канала «meta-backend → drive-meta-proxy → клиент»: вместо
периодического re-walk клиент получает поток изменений из outbox. Канал невозможен без контракта:
в `pb` сегодня нет ни RPC, ни proto-сообщений для событий — события существуют только как
JSON-структура `JuiceFsEvent` (`pkg/meta/events.go:39-61`). Этот change вводит только контракт:
RPC, кадры и сообщение события. Реализация (мост) — отдельный change `add-meta-events-bridge`.

RPC добавляется аддитивно в существующий `pb.MetaService` (`pkg/meta/pb/meta.proto:36`), поэтому
старый движок с новым прокси работает без изменений (NFR-CMP-001). Новый RPC на прокси без моста
отвечает `UNIMPLEMENTED` — это встроенное поведение заглушки `pb.UnimplementedMetaServiceServer`,
которую уже встраивает `MetaProxyServer` (`pkg/meta/grpc_server.go:50`). По `UNIMPLEMENTED` клиент
деградирует к прежнему поведению (FR-SUB-005, FR-DEG-001).

## What Changes

- В `pb.MetaService` добавляется server-streaming RPC
  `WatchEvents(WatchEventsRequest) returns (stream WatchEventsResponse)`.
- Добавляются сообщения `WatchEventsRequest`, `WatchEventsResponse` (oneof из четырёх кадров:
  `WatchStarted`, `WatchEventBatch`, `WatchCursorRejected`, `WatchHeartbeat`), `WatchEvent`
  и перечисления `WatchEventType`, `WatchCursorRejectReason`.
- Перегенерируются `pkg/meta/pb/meta.pb.go` и `pkg/meta/pb/meta_grpc.pb.go` теми же версиями
  инструментария, что указаны в шапках файлов (protoc-gen-go v1.36.11, protoc-gen-go-grpc v1.6.2).
- Поведение сервера не меняется: `WatchEvents` отвечает `UNIMPLEMENTED`, пока мост не реализован
  в `add-meta-events-bridge`.

## Non-goals

Исполнитель читает этот раздел как запрет.

- Не реализовывать мост, читающий outbox, и не менять `MetaProxyServer`: никаких горутин,
  Redis-клиентов и флагов — это `add-meta-events-bridge`.
- Не реализовывать клиентскую подписку в `grpcMeta` / `meta.Engine` (клиентская фаза).
- Не менять существующие RPC, сообщения, номера полей и имена proto-пакетов
  (`Makefile:22-29`, `protoregistry.conflictPolicy=ignore`).
- Не править сгенерированные файлы руками (NFR-CMP-002).
- Не добавлять gRPC keepalive.
- Не добавлять зависимости в `go.mod`.

## Capabilities

### Added Capabilities

(нет)

### Modified Capabilities

- `domain-meta-proxy` — только ADDED-требования: `MetaService` экспортирует `WatchEvents`;
  контракт кадров. Существующие требования не переписываются.

### Skip Specs

- `domain-outbox` — поток outbox и его формат не меняются.
- `domain-events-delivery` — создаётся в `add-meta-events-bridge`.

## Impact

- `pkg/meta/pb/meta.proto`, `pkg/meta/pb/meta.pb.go`, `pkg/meta/pb/meta_grpc.pb.go` (генерация).
- Новые тестовые файлы `pkg/meta/grpc_server_watch_events_test.go`, `pkg/meta/pb/meta_contract_test.go`.
- Влияния на `cmd/`, движок, rclone, WinFsp, CfAPI нет. Новых секретов нет (FR-AUTH-005).

## Related Requirements

- B0 (внешний источник требований): `agio-drive/docs/v3-server-events-requirements.md` v0.2 —
  приложение A (эскиз proto), FR-SUB-012, FR-SUB-005, FR-DEG-001, NFR-CMP-001, NFR-CMP-002.
- ADR-002 форка (`specs/decisions/ADR-002-outbox-child-events.md`, draft) — модель событий outbox:
  события по дочерним объектам при move/rename/delete директории, основа `WatchEvent`.
- ADR-001 форка (`specs/decisions/ADR-001-hybrid-spec-workflow.md`, accepted) — гибридный
  spec-driven workflow: процесс propose → apply → archive, раскладка артефактов.
- Отсутствие BRD: в форке нет BRD для agio Drive (`specs/index.md`, «BRD для agio Drive
  отсутствует»). Форк — инфраструктурный репозиторий; требования на AGIO Drive ведутся в
  репозитории agio-drive, источником требований для этого change служит внешний документ B0
  (указан выше), связывающий фазу B с ADR форка.
