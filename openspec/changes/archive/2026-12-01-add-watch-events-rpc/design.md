# Design — add-watch-events-rpc

## Architectural Context

- Слой: `pkg/meta/pb` (package `pb`, `go_package "./pb"`, `meta.proto:24-25`), сервис `MetaService`
  (`meta.proto:36`). Генерация ручная (protoc), без make-таргета и `go:generate`; следов команды в
  CI/docs/Makefile нет — команда воспроизводится по шапкам сгенерированных файлов.
- Версии по шапкам (`pkg/meta/pb/meta.pb.go:16-19`): protoc v7.35.1, protoc-gen-go v1.36.11,
  protoc-gen-go-grpc v1.6.2. Модуль: `github.com/juicedata/juicefs` (`go.mod:1`), import path
  пакета pb — `github.com/juicedata/juicefs/pkg/meta/pb`.
- `MetaProxyServer` встраивает `pb.UnimplementedMetaServiceServer` (`pkg/meta/grpc_server.go:50`):
  новый RPC без реализации автоматически даёт `UNIMPLEMENTED`. Других реализаций
  `pb.MetaServiceServer` в репозитории нет (grep).
- Шаблон server-streaming в этом файле — `ScanChangelog` (`meta.proto:127`), сообщения `:144-158`.

## Component Map

| Компонент | Файл | Изменение |
|---|---|---|
| Контракт | `pkg/meta/pb/meta.proto` | rpc + 7 сообщений + 2 enum (добавление) |
| Сгенерированный код | `pkg/meta/pb/meta.pb.go`, `pkg/meta/pb/meta_grpc.pb.go` | только генерация |
| Тесты | `pkg/meta/grpc_server_watch_events_test.go`, `pkg/meta/pb/meta_contract_test.go` | новые |

`MetaProxyServer`, перехватчики (`cmd/meta_proxy.go:406-412`), флаги и Redis не меняются.

## Proto-фрагмент (вставляется в meta.proto)

В `service MetaService` после `ScanChangelog` (`meta.proto:127`):

```proto
  // Push-канал событий outbox для одного сеанса (одного маунта).
  // Не более одного активного стрима на сеанс: новый стрим того же сеанса
  // замещает прежний. Отвечает UNIMPLEMENTED, пока мост не включён флагом.
  rpc WatchEvents(WatchEventsRequest) returns (stream WatchEventsResponse);
```

В конец файла:

```proto
// =============================================================================
// AGIO Drive v3, phase B: live events channel (outbox -> meta-proxy -> client).
// Additive to MetaService; wire-compatible with existing clients.
// =============================================================================

// File-system event taken from the outbox. `path` is always expressed in the
// session's coordinate system: it starts with "/" and is relative to the
// mount root (the session chroot).
message WatchEvent {
  WatchEventType type = 1;
  // Inode of the file or directory (after the operation).
  uint64 inode = 2;
  // Parent inode and name in the new location; 0 and "" for a synthesized deletion.
  uint64 parent = 3;
  string name = 4;
  // Path in the session's coordinate system.
  string path = 5;
  // Previous path; set only for a rename/move fully inside the session subtree.
  string old_path = 6;
  uint64 size = 7;
  int64 mtime_ns = 8;
  // st_mode: file type bits and permission bits.
  uint32 mode = 9;
  // Deduplication key; carries the outbox event uuid verbatim.
  string uuid = 10;
  // Only the xattrs allowed by the producer whitelist.
  map<string, bytes> xattrs = 11;
}

enum WatchEventType {
  // Reserved. This server version never sends it; clients MUST ignore such events.
  WATCH_EVENT_TYPE_UNKNOWN = 0;
  WATCH_EVENT_TYPE_FILE_CREATED = 1;
  WATCH_EVENT_TYPE_DIR_CREATED = 2;
  WATCH_EVENT_TYPE_FILE_DELETED = 3;
  WATCH_EVENT_TYPE_DIR_DELETED = 4;
  WATCH_EVENT_TYPE_FILE_RENAMED = 5;
  WATCH_EVENT_TYPE_DIR_MOVED = 6;
  WATCH_EVENT_TYPE_FILE_WRITTEN = 7;
}

message WatchEventsRequest {
  // Protocol version spoken by the client. The only version supported by this
  // server is 1.
  uint32 protocol_version = 1;
  // Opaque cursor from the last WatchStarted / WatchEventBatch / WatchHeartbeat
  // frame. Empty bytes: start at the tail (new events only).
  bytes cursor = 2;
}

message WatchStarted {
  // Resume point: the id of the newest retained record, or "0-0" when none.
  bytes cursor = 1;
  // Server heartbeat period; the client treats the channel as broken after
  // three missed frames.
  uint32 heartbeat_interval_ms = 2;
}

message WatchEventBatch {
  repeated WatchEvent events = 1;
  // Id of the last CONSIDERED stream record of this batch, filtered ones included.
  bytes cursor = 2;
}

enum WatchCursorRejectReason {
  WATCH_CURSOR_REJECT_REASON_UNSPECIFIED = 0;
  // The cursor is older than the start of the retained window: replay data is gone.
  WATCH_CURSOR_REJECT_REASON_EXPIRED = 1;
  // The cursor does not parse, does not exist in the stream, or is ahead of its tail.
  WATCH_CURSOR_REJECT_REASON_INVALID = 2;
}

message WatchCursorRejected {
  WatchCursorRejectReason reason = 1;
}

message WatchHeartbeat {
  // Id of the last considered stream record at the moment of the frame.
  bytes cursor = 1;
}

message WatchEventsResponse {
  oneof frame {
    WatchStarted started = 1;
    WatchEventBatch events = 2;
    WatchCursorRejected cursor_rejected = 3;
    WatchHeartbeat heartbeat = 4;
  }
}
```

Сгенерированные имена (protoc-gen-go-grpc v1.6.2): `MetaService_WatchEventsServer`,
`MetaService_WatchEventsClient`, обёртки `WatchEventsResponse_Started`,
`WatchEventsResponse_Events`, `WatchEventsResponse_CursorRejected`,
`WatchEventsResponse_Heartbeat`.

### Маппинг типов событий (подтверждён фактурой)

Источник — `type EventType string` (`pkg/meta/events.go:23-32`), строковые значения совпадают с
именами констант. Точки эмита (`pkg/meta/redis.go`): create `:1612-1614` (`publishDirCreatedToPipe`/
`publishFileCreatedToPipe`), delete `:1927`/`:2316` (`publishFileDeletedToPipe`, вторая — батч),
rename `:2793-2795` (`publishDirMovedToPipe`/`publishFileMovedToPipe`), write `:3232`
(`publishFileWrittenToPipe`). Маппинг:

| `EventType` (строка) | `WatchEventType` (номер) |
|---|---|
| `FileCreated` | `WATCH_EVENT_TYPE_FILE_CREATED` (1) |
| `DirCreated` | `WATCH_EVENT_TYPE_DIR_CREATED` (2) |
| `FileDeleted` | `WATCH_EVENT_TYPE_FILE_DELETED` (3) |
| `DirDeleted` | `WATCH_EVENT_TYPE_DIR_DELETED` (4) |
| `FileMoved` | `WATCH_EVENT_TYPE_FILE_RENAMED` (5) |
| `DirMoved` | `WATCH_EVENT_TYPE_DIR_MOVED` (6) |
| `FileWritten` | `WATCH_EVENT_TYPE_FILE_WRITTEN` (7) |

Маппинг выполняет мост (`add-meta-events-bridge`); `Mtime` источника — Unix nanoseconds
(`redis_event.go:59-63`), `mtime_ns` переносится без пересчёта; `Uuid` источника — строка
(`uuid.New().String()`), поэтому поле `uuid` объявлено `string`.

## Команда генерации

Из корня репозитория (проверена на apply 30.11; proto_path — каталог `pkg/meta/pb`, как
в оригинале — по шапке `source: meta.proto`; M-флаги НЕ нужны: `go_package "./pb"` у всех
файлов каталога, а явный M-флаг порождает посторонний импорт `pb "./pb"` и квалификацию
`*pb.MetaContext` по всему файлу):

```sh
go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.11
go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.6.2
PATH="$(go env GOPATH)/bin:$PATH" protoc \
  -I pkg/meta/pb \
  --go_out=pkg/meta/pb --go_opt=paths=source_relative \
  --go-grpc_out=pkg/meta/pb --go-grpc_opt=paths=source_relative \
  meta.proto
```

Исходная команда protoc v7.35.1 нигде не зафиксирована (CI/docs/Makefile — grep пуст); версия
protoc берётся локально доступная ≥ совместимой. Критерий приёмки (уточнён по факту apply
30.11): в `meta.proto` — только добавленные строки; в сгенерированных файлах — все новые
объявления с префиксом `Watch*`, переименований/удалений объявлений нет; кроме того
допустима механическая перезапись protoc при любом аддитивном изменении: байтовый блоб
`file_meta_proto_rawDesc` (сдвиг дескрипторов) и перенумерация внутренних индексов таблиц
(`msgTypes`, `type_name` импортированных типов, `Streams[i]` клиента из-за позиции вставки
rpc) — wire-имена `/pb.MetaService/*`, номера полей и семантика существующих методов не
меняются. Шапки обновляются теми же версиями плагинов (`protoc-gen-go v1.36.11`,
`protoc-gen-go-grpc v1.6.2`).

## Execution Flow

1. Клиент вызывает `WatchEvents` на соединении сеанса.
2. Проходит та же цепочка стрим-перехватчиков: `SessionStreamInterceptor`
   (`pkg/meta/grpc_server_session.go:520-527`) → `ServiceIdentity.StreamInterceptor`
   (`pkg/meta/service_identity.go:176`) → OIDC strict stream
   (`cmd/meta_proxy.go:345-346`, тело `pkg/oidc/interceptor.go:212-236`).
3. Метод не реализован → встроенная заглушка возвращает `Unimplemented`.
4. Клиент по `Unimplemented` деградирует (клиентская фаза).

## Invariants

- I1. Существующие сообщения и методы не переименовываются и не перенумеровываются.
- I2. `MetaProxyServer` не получает полей, горутин и зависимостей.
- I3. Сгенерированные файлы меняются только командой генерации.

## Decisions & Rationale

- **D-01 Server-streaming, не bidi.** Клиент после запроса ничего не отправляет; клиентская
  сторона канала обнаруживает обрыв по трём пропущенным кадрам. Прецедент — `ScanChangelog`
  (`meta.proto:127`).
- **D-02 Префикс `Watch*`.** Пакет `pb` плоский, переименование пакетов запрещено
  (`Makefile:22-29`, `protoregistry.conflictPolicy=ignore`); голые `Event`/`Heartbeat`/`Started`
  конфликтуют с будущими сообщениями upstream.
- **D-03 Курсор — `bytes`.** Непрозрачен для клиента; интерпретацию знает только мост.
- **D-04 `oneof frame`.** Ровно один кадр в сообщении; клиент переключается по типу.
- **D-05 Нулевое значение enum зарезервировано.** `proto3` требует нулевое значение; сервер этой
  версии его не отправляет, клиент обязан игнорировать (FR-SUB-012).
- **D-06 Поля `WatchEvent`.** Относительно эскиза приложения A добавлен только `mode`: применитель
  создаёт placeholder с типом файла и правами (`Size`/`Mode` есть в `JuiceFsEvent`,
  `events.go:39-61`). `volume` исключён — том сеанса фиксирован, мост фильтрует по тому;
  `subdir` исключён — поддерево уже в `proxySession.root`; `uid`/`gid`/`timestamp` исключены:
  применитель берёт атрибуты через `GetAttr`. При необходимости поля добавляются аддитивно без
  новой версии протокола. `uuid` — `string` (источник — строка), `xattrs` — whitelist s3-meta
  (`redis_event.go:60-72`).
- **D-07 `heartbeat_interval_ms` в `WatchStarted`.** Клиент считает таймаут по данным сервера, а
  не по зашитой константе; при 0 клиент использует 30000.
- **D-08 `WatchCursorRejected` без свободного текста.** Только enum причины: текст не попадает в
  статус и логи (FR-AUTH-006).
- **D-09 Реализации нет.** `UNIMPLEMENTED` получен бесплатно встраиванием
  (`pkg/meta/grpc_server.go:50`); реализация — `add-meta-events-bridge`.
- **D-10 Курсор батча — последняя рассмотренная запись.** События фильтруются per-subscriber;
  возобновление «после рассмотренного» не теряет и не дублирует учётные записи.

## Integration Points

- Потребители сгенерированного клиента: `add-meta-events-bridge` (сервер), тестовый клиент
  `tools/events-probe`, клиентская фаза (подписчик в grpcMeta).
- Перехватчики не меняются; их поведение для долгоживущего стрима проверяется в
  `add-meta-events-bridge` (тела без блокировок и allowlist'ов — `grpc_server_session.go:520-527`,
  `pkg/oidc/interceptor.go:212-236`).

## Open Questions

Нет — все вопросы закрыты фактурой (маппинг типов, команды генерации, реализаций сервера).
