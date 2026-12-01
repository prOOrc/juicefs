# add-meta-events-bridge — мост outbox → WatchEvents: один reader, кольцо, fan-out и авторизация (F1)

## Why

Контракт `WatchEvents` вводится в `add-watch-events-rpc`, но некому его обслуживать: события
остаются в потоке `juicefs:outbox` и доходят только до релея `juicefs outbox` с consumer group
(`cmd/outbox.go`). Мост — единственный читатель на процесс прокси, который читает поток, не вступая
в группу и не подтверждая записи (FR-DLV-010), раздаёт события подпискам сеансов и применяет те же
правила доступа, что и `Readdir` (FR-AUTH-002, FR-AUTH-003).

Ключевые свойства (вердикты D1–D13 прогона архитектора 30.11 обязательны):

- один reader-горутина на процесс, `XREAD BLOCK 5s`, кольцо в памяти не уже окна outbox;
- отдельный пул Redis (не общий клиент движков);
- курсор = ID записи стрима, непрозрачные байты для клиента;
- авторизация пост-фильтром по прецеденту `Readdir` и перепроверка поколений прав каждые 60 с;
- флаг выключен по умолчанию — поведение прокси байт-в-байт прежнее.

Зазор «веб-мутации platform API не видны живьём» принят в MVP (Outbox=0 у платформенного
мета-клиента; закрывается отдельным change'ом agio-platform, вне скоупа фазы B).

## What Changes

- Новые файлы `pkg/meta/events_bridge*.go`: кольцо, reader, fan-out, фильтры, серверный клей,
  словарь статусов, метрики.
- `MetaProxyServer`: поле моста (nil при выключенном флаге) и реализация `WatchEvents`;
  из `filterEntriesByAuthz` выделяется общий предикат видимости пути `pathsVisibleByAuthz`.
- Флаги `--events-enabled`, `--events-max-subscriptions` (регистратор `eventsFlags()`).
- Серверные метрики `juicefs_events_*` и логи без секретов и путей.
- Тестовый gRPC-клиент `tools/events-probe` (не поставляется).
- Договор о values чарта `drive-meta-proxy` — только в design; сам чарт — компаньон-change
  `add-drive-meta-proxy-events-bridge` в agio-cloud (фаза B2).

## Non-goals

Исполнитель читает этот раздел как запрет.

- Не реализовывать клиентскую часть: подписчик в `grpcMeta`, применитель, очередь 4096, дедуп LRU,
  R-A/R-B (клиентская фаза).
- Не менять re-walk, `pkg/cfprovider`, WinFsp, CfAPI, rclone, инсталлятор.
- Не вступать в consumer group релея, не отправлять `XACK`, `XREADGROUP`, `XGROUP*`, `XDEL`,
  `XTRIM`, `XADD` (FR-DLV-010).
- Не менять релей `juicefs outbox`, формат записи outbox, продюсер.
- Не включать Outbox у платформенного клиента — отдельный change в agio-platform.
- Не добавлять gRPC keepalive.
- Не добавлять временно́е окно по `MINID` (P13, волна 3).
- Не резолвить пути событий с пустым `path` через meta-backend.
- Не проверять живость сеанса внутри цикла подписки (клиентская фаза, heartbeats клиента).
- Не добавлять новые секреты (FR-AUTH-005), новые зависимости `go.mod`, порты, NetworkPolicy, RBAC.
- Не править сгенерированные файлы `pkg/meta/pb`.
- Не менять группу флагов команды `juicefs outbox` и остальных команд.
- Не включать мост по умолчанию и не менять дефолты существующих флагов.

## Capabilities

### Added Capabilities

- `domain-events-delivery`

### Modified Capabilities

- `domain-meta-proxy` — ADDED-требования: флаги моста, изоляция ошибок канала, откат флагом.

### Skip Specs

- `domain-outbox` — продюсер и формат потока не меняются.

## Impact

- `pkg/meta`: `events_bridge.go`, `events_bridge_ring.go`, `events_bridge_reader.go`,
  `events_bridge_filter.go`, `events_bridge_server.go`, `events_bridge_status.go`,
  `events_bridge_metrics.go` и тесты; `grpc_server.go` (одно поле); `grpc_server_fuse.go`
  (выделение предиката без изменения поведения).
- `cmd/flags.go` (`eventsFlags()`), `cmd/meta_proxy.go` (флаги, создание и остановка моста).
- `tools/events-probe/main.go` — новый тестовый бинарь.
- Чарт `drive-meta-proxy` (agio-cloud 0.1.8) — договор в design; изменение отдельным change.
- Влияния на движок, клиента, rclone, WinFsp, CfAPI нет. Новых секретов нет.

## Related Requirements

- B0 (внешний источник требований): `agio-drive/docs/v3-server-events-requirements.md` v0.2 —
  FR-AUTH-001…006, FR-DLV-003, FR-DLV-005, FR-DLV-006, FR-DLV-010, FR-SUB-012, FR-SUB-005,
  FR-DEG-001, FR-DEG-007, NFR-SCL-001, NFR-SCL-003, NFR-LOAD-001, NFR-CMP-001, NFR-CMP-002,
  NFR-ROLL-001, NFR-ROLL-002, NFR-OBS, P2, P12, P13.
- ADR-002 форка (`specs/decisions/ADR-002-outbox-child-events.md`, draft) — модель событий outbox.
- ADR-001 форка (`specs/decisions/ADR-001-hybrid-spec-workflow.md`, accepted) — гибридный
  spec-driven workflow.
- Отсутствие BRD: в форке нет BRD для agio Drive (`specs/index.md`); источником требований служит
  внешний документ B0 (см. выше).
- Отклонение от B0 §7.3: имя новой capability — `domain-events-delivery` (B0 предлагал
  `server-events-delivery`); префикс `domain-` выровнен по конвенции форка (config.yaml).
  Подтверждено владельцем при ревью propose 30.11.
