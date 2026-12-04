# Tasks: add-snapshot-serve

Легенда: `[P]` — параллелится в той же секции. Пути относительны корня форка.
Параллельная работа платформенной стороны — agio-platform change `add-consolidation-scan-sources`
(задачи 4R); настоящий change — серверная сторона (D8 v2).

## 1. Proto-зеркало

- [x] 1.1 `pkg/meta/snapshot_pb/snapshot.proto` — копия
  agio-platform `metasnapshot/v1/snapshot.proto` (ревизия 2): `WalkRequest{repeated string
  roots = 1; string facility_id = 2;}`, service/message 1:1; `go_package "./pb"`, шапка «copy of
  agio-platform's … (sync with agio-platform)»; уникальные имена файла и message
  (protoregistry-гвардия).
  - **Verify**: protoc (gen-go v1.36.11 / gen-go-grpc 1.6.2, paths=source_relative) →
    `go build ./...`; повторная генерация — `git status` чист.

## 2. Команда и каркас

- [x] 2.1 `cmd/snapshot.go`: команда `snapshot META-URL ADDRESS` (Category SERVICE,
  регистрация в cmd/main.go по образцу meta-proxy); meta.NewClient → Load(true) БЕЗ маунта;
  `--tls-cert`/`--tls-key` обязательны (fail-fast), `--metrics`, `--walk-concurrency` (16,
  clamp ≤ 64), `--max-walks` (8), `--shutdown-timeout` (15s); gRPC-сервер (serverTLSConfig,
  keepalive MinTime 10s, health), RegisterTreeSnapshotServer; SIGTERM → перестать принимать →
  отменить in-flight → GracefulStop → CloseSessions/meta close по схеме meta_proxy.
  - **Verify**: `go build ./...`; запуск без TLS-флага завершается с ошибкой.

## 3. Обход и стрим

- [x] 3.1 Walker: Lookup корня каждого root (сегментами от RootInode) → конкурентный
  Readdir-спуск (wantattr=1, воркеры `--walk-concurrency`, схема dumpDir: батчи + опережающая
  выборка); entries facility-level путь без хвостового `/`, is_dir, size, mtime µs floor
  (Mtime*1e6 + Mtimensec/1000); пустые каталоги — entries; skip "."/".."; буфер 4096 → один
  sender → батчи ≤ 1024 → `WalkSummary` по фактическим счётчикам; ctx стрима гасит обход;
  ошибки обхода после старта → Internal.
- [x] 3.2 Слоты и shutdown: try-acquire `--max-walks` (ResourceExhausted); in-flight
  регистрируются до первого батча (гонка с shutdown исключена — критическая секция слот+регистр);
  shutdown → in-flight Unavailable (drained).
  - **Verify**: `go test` затронутых пакетов; `go vet ./cmd/... ./pkg/meta/...`.

## 4. Auth

- [x] 4.1 Интерсептор/преамбула Walk: `x-access-key`/`x-access-secret` → резолв через keymanager
  (`ResolveS3GatewayCredentials`, pkg/meta/keymanager_client.go): LRU-кэш 4096 (positive 60s /
  negative 10s), RPC timeout 10s, fail-closed; статус active, facility binding
  (`AGIO_FACILITY_ID`), constant-time сверка секрета; Unauthenticated ДО любых действий;
  InvalidArgument (пустые roots); ключи/секреты не логируются.
  - **Verify**: тесты интерсептора на fake keymanager-клиенте: ревок/неизвестный/ошибка
    keymanager → Unauthenticated; неверный секрет → Unauthenticated; валидная пара проходит.

## 5. Наблюдаемость

- [x] 5.1 `--metrics` (wrapRegister+exposeMetrics): snapshot_walks_active,
  snapshot_walk_total{outcome: ok|cancelled|failed|drained}, snapshot_walk_duration_seconds,
  snapshot_entries_sent_total{kind: file|dir}, snapshot_walk_rejected_total{reason:
  auth|busy|invalid|meta}; лог walk: walk-id, facility_id, число roots — БЕЗ кредов.
  - **Verify**: тест метрик + тест «логи без кредов».

## 6. Тесты и финал

- [x] 6.1 Тесты команды/сервера (паттерн cmd/meta_proxy_service_test.go; fake meta где
  возможно): полный стрим+summary; Unauthenticated (fail-closed keymanager); ResourceExhausted;
  отмена клиента гасит обход; slow consumer ограничен буфером; EOF без summary (fake-стрим;
  серверно структурно невозможен — единственный sender; кейс клиентский, покрыт платформой
  4.14/4.16); shutdown (in-flight Unavailable); TLS fail-fast без пары флагов.
- [x] 6.2 Финал: `go build ./...`, `go vet` затронутых пакетов, тесты зелёные;
  интеграционная проверка с реальным meta — stage-фаза платформенного change (6.8).
