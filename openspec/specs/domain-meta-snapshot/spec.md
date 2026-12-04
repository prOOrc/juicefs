# domain-meta-snapshot Specification

## Purpose
TBD - created by archiving change add-snapshot-serve. Update Purpose after archive.

## Requirements

### Requirement: Snapshot command and CLI

The system SHALL provide a `juicefs snapshot` command taking `META-URL ADDRESS` as
positional arguments (the metadata URL from the deployment secret, the gRPC listen address) and
serving one gRPC service `TreeSnapshot` without mounting the filesystem: the command SHALL
initialize the metadata client (`meta.NewClient` → `Load(true)`) and read the tree through it
only. Flags SHALL include `--tls-cert` / `--tls-key` (both REQUIRED: when either is missing the
command SHALL refuse to start; the server SHALL serve TLS with minimum version 1.2),
`--metrics ADDR` (empty = disabled), `--walk-concurrency` (default 16, clamped to ≤ 64),
`--max-walks` (default 8) and `--shutdown-timeout` (default 15s). The gRPC server SHALL install
keepalive enforcement MinTime 10s and the standard health service. On SIGINT/SIGTERM the server
SHALL stop accepting new walks, end in-flight walks with Unavailable (drain-by-cancel), perform
a graceful stop bounded by `--shutdown-timeout` and close metadata sessions.

Verified-by: cmd/snapshot_test.go::TestSnapshotCommand
Verified-by: cmd/snapshot_test.go::TestSnapshotTLSConfig

#### Scenario: TLS listener starts with certificate pair
- **WHEN** `snapshot` запущен с валидной парой `--tls-cert`/`--tls-key`
- **THEN** gRPC-листенер принимает TLS-handshake с минимальной версией 1.2

#### Scenario: Missing TLS flag refuses to start
- **WHEN** один из `--tls-cert`/`--tls-key` не задан
- **THEN** команда завершается на старте с ошибкой, называющей недостающий флаг

#### Scenario: Shutdown drains in-flight walks
- **WHEN** процесс получает SIGTERM при активном walk
- **THEN** новые Walk отклоняются с Unavailable, активный walk отменяется, сервер выполняет
  graceful stop в пределах `--shutdown-timeout` и закрывает meta-сессии

### Requirement: TreeSnapshot.Walk stream

The service SHALL implement `agio.drive.metasnapshot.v1.TreeSnapshot/Walk` (server-streaming):
the request carries facility-level walk roots (1..N) and an informational facility id; the
service SHALL enumerate each root's subtree with bounded concurrency (`--walk-concurrency`
workers over directory reads, each directory read via one metadata `Readdir` with attributes)
and SHALL report every file and directory as an `Entry` in stream order through batches of at
most 1024 entries, fed by a bounded buffer of 4096 entries so that a slow consumer throttles the
traversal and service memory stays bounded. An entry SHALL carry the facility-level path without
a trailing slash, the directory flag, the size and the modification time in Unix microseconds
truncated down; empty directories SHALL be reported as directory entries; the walk root itself
SHALL NOT be reported. The stream SHALL end with a `WalkSummary` whose entry, directory and file
counts equal the actually emitted entries, followed by end-of-stream; a stream that ends with an
error status, a transport failure, an end of stream without a summary, or a summary whose counts
differ SHALL be a failed walk and no entry of that attempt SHALL be usable (self-validating
summary). The client's stream context SHALL cancel the traversal promptly. Status codes:
`InvalidArgument` (no roots), `Unauthenticated` (gateway-key resolution failed), `ResourceExhausted`
(active walks at `--max-walks`), `Unavailable` (metadata store unreachable), `Internal` (traversal
error after the stream started).

Verified-by: pkg/meta/snapshot_server_test.go::TestSnapshotWalkFullStream
Verified-by: pkg/meta/snapshot_server_test.go::TestSnapshotWalkClientCancel

#### Scenario: Streams a complete walk
- **WHEN** авторизованный клиент запрашивает обход корней
- **THEN** сервис отдаёт entries в порядке наблюдения батчами ≤ 1024, завершает стрим summary,
  чьи счётчики равны фактически отправленным entries, и закрывает стрим EOF

#### Scenario: Empty directory is an entry
- **WHEN** в обходе встречается каталог без детей
- **THEN** он отдаётся как entry с is_dir=true (и не порождает детей)

#### Scenario: Slow consumer throttles the traversal
- **WHEN** клиент читает медленнее, чем обход производит entries
- **THEN** обход приостанавливается буфером (4096 entries) и память сервиса остаётся ограниченной

#### Scenario: Client cancels stops the traversal
- **WHEN** клиент отменяет стрим посреди обхода
- **THEN** обход останавливается promptly, слот walk'а освобождается, батчей больше не
  производится

#### Scenario: Walk beyond the limit is rejected
- **WHEN** число активных walk'ов равно `--max-walks`
- **THEN** новый Walk завершается ResourceExhausted до любых действий

### Requirement: Gateway-key authentication

Каждый Walk-запрос SHALL нести `x-access-key` и `x-access-secret` в gRPC metadata. Сервис SHALL
резолвить access key через platform keymanager (`ResolveS3GatewayCredentials`, env-контракт
`AGIO_KEYMANAGER_ADDR` / `AGIO_KEYMANAGER_NODE_CREDENTIAL` / `AGIO_FACILITY_ID` — тот же, что у
S3 gateway в platform-режиме) с process-local кэшем (≤ 4096 записей, positive TTL 60s, negative
TTL 10s) и RPC timeout 10s. Резолв SHALL быть **fail-closed**: недоступность keymanager SHALL
отклонять запрос так же, как отозванный ключ. Сервис SHALL проверять статус ключа (active),
binding facility (`AGIO_FACILITY_ID`) и сверять секрет constant-time; при любом несовпадении —
`Unauthenticated` ДО любых действий (никакого обхода, никакого обращения к meta). Ключи, секреты
и пароль meta SHALL NOT попадать в логи, метрики, трейсы или ошибки ни на одном уровне.

Verified-by: pkg/meta/snapshot_auth_test.go::TestGatewayCredentialResolverFailClosed
Verified-by: pkg/meta/snapshot_auth_test.go::TestGatewayCredentialResolverAcceptsActiveFacilityKey

#### Scenario: Invalid key is rejected fail-closed
- **WHEN** access key не резолвится (ревок/неизвестный) или keymanager недоступен
- **THEN** Walk завершается Unauthenticated и обход не начинается

#### Scenario: Wrong secret is rejected
- **WHEN** x-access-secret не совпадает (constant-time) с секретом резолва
- **THEN** Walk завершается Unauthenticated

#### Scenario: Revocation propagates within the cache window
- **WHEN** платформа ревокует активный ключ facility
- **THEN** новые Walk с этим ключом завершаются Unauthenticated в пределах positive-кэша (≤ 60s)

#### Scenario: No credentials in logs
- **WHEN** выполняется любой walk (успешный или отклонённый)
- **THEN** логи содержат walk-id, facility_id и число roots и не содержат access key, секрета
  или пароля meta

### Requirement: Snapshot observability

Сервис SHALL выставлять `--metrics` listener'ом (паттерн meta-proxy: отдельный Prometheus
registry, `wrapRegister`/`exposeMetrics`) со следующими семействами (без префикса `juicefs_`):
`snapshot_walks_active` (gauge), `snapshot_walk_total{outcome: ok|cancelled|failed|drained}`
(counter), `snapshot_walk_duration_seconds` (histogram), `snapshot_entries_sent_total{kind:
file|dir}` (counter), `snapshot_walk_rejected_total{reason: auth|busy|invalid|meta}` (counter).
Каждый walk SHALL сопровождаться структурной лог-строкой с walk-id (UUID), facility_id и числом
roots.

Verified-by: pkg/meta/snapshot_server_test.go::TestSnapshotWalkRejected
Verified-by: pkg/meta/snapshot_server_test.go::TestSnapshotServerShutdownDrains

#### Scenario: Walk outcomes are counted
- **WHEN** walk завершился (успех, отмена клиента, ошибка обхода, drain при shutdown)
- **THEN** `snapshot_walk_total` инкрементирован соответствующим outcome, duration-гистограмма
  обновлена, `snapshot_entries_sent_total` отражает отправленные kind'ы

#### Scenario: Rejections are counted by reason
- **WHEN** Walk отклонён (auth / busy / invalid / meta)
- **THEN** `snapshot_walk_rejected_total` инкрементирован соответствующей причиной
