# Proposal: add-snapshot-serve

## Why

Консолидация drive-реестра платформы (agio-platform change `add-consolidation-scan-sources`,
design D8 ревизия 2) упирается в WAN: полный обход дерева meta facility из центрального региона
(vk → HK, RTT 170–220 мс) занимает 10–50 минут. Решение владельца — сервер снимка дерева живёт
в ФОРКЕ: команда `juicefs snapshot serve` рядом с meta Redis facility локально обходит дерево
(Lookup/Readdir) и gRPC-стримом отдаёт entries удалённому worker'у платформы, где исполняется
весь скан-конвейер. Без этого change'а снапшот-источник платформы не имеет сервера; meta-proxy
для этой роли отклонён (mount critical path, платформо-связанный — каждый снапшот-эксперимент
стал бы mount-affecting rollout'ом).

Auth — **те же статические S3-ключи gateway**, что использует сам juicefs: worker платформы уже
держит ключи facility (`FacilityGatewayCredentialsProvider`), rot/revoke платформы автоматически
закрывает и snapshot-доступ. Отдельный bearer-токен рассмотрен и отклонён владельцем. Запрос не
несёт meta_url/пароль — meta-URL подаётся аргументом команды из секрета деплоя (паттерн
meta-proxy chart), пароль meta вообще не покидает регион facility.

## What Changes

- **Команда `snapshot serve META-URL ADDRESS`** (cmd/, по образцу `meta-proxy`): urfave/cli v2,
  meta.NewClient → Load(true) БЕЗ маунта; gRPC-сервер grpc-go с **обязательным TLS**
  (`--tls-cert`/`--tls-key`, plaintext не предусмотрен), keepalive enforcement MinTime 10s,
  health, graceful stop (SIGTERM → перестать принимать → отменить in-flight → GracefulStop →
  CloseSessions); флаги `--metrics`, `--walk-concurrency` (16, clamp ≤ 64), `--max-walks` (8),
  `--shutdown-timeout` (15s).
- **Сервис `TreeSnapshot.Walk`** — proto-зеркало `pkg/meta/snapshot_pb/snapshot.proto` (копия
  agio-platform `metasnapshot/v1/snapshot.proto`, wire-контракт — полное имя метода
  `agio.drive.metasnapshot.v1.TreeSnapshot/Walk`; шапка «copy of agio-platform's …»; уникальные
  имена файла и message — protoregistry-гвардия). Server-streaming: батчи ≤ 1024 entries из
  буфера 4096 (slow consumer троттлит обход), финальный self-validating `WalkSummary`
  (entry/dir/file counts по фактически отправленным) затем EOF; любой другой конец стрима —
  failed walk, частичного успеха нет.
- **Обход дерева без маунта**: Lookup корня каждого root → конкурентный Readdir-спуск
  (воркеры `--walk-concurrency`, Readdir с wantattr); entries facility-level путь без хвостового
  `/`, is_dir, size, mtime Unix µs floor; пустые каталоги — entries; ctx стрима гасит обход.
- **Auth gateway-ключами**: интерсептор `x-access-key`/`x-access-secret` → резолв через platform
  keymanager `DriveKeyManagerService.ResolveS3GatewayCredentials` (клиент `keymanager_client.go`
  уже в форке): LRU-кэш 4096 (positive 60s / negative 10s), RPC timeout 10s, **fail-closed**
  (ошибка keymanager = отказ, как ревок), facility binding по `AGIO_FACILITY_ID`, constant-time
  сверка секрета; env-контракт как у gateway (`AGIO_KEYMANAGER_ADDR` /
  `AGIO_KEYMANAGER_NODE_CREDENTIAL` / `AGIO_FACILITY_ID`). Коды: Unauthenticated, InvalidArgument
  (пустые roots), ResourceExhausted (лимит walk'ов), Unavailable (meta недоступен), Internal
  (после старта).
- **Наблюдаемость**: `--metrics` (wrapRegister+exposeMetrics): `snapshot_walks_active`,
  `snapshot_walk_total{outcome}`, `snapshot_walk_duration_seconds`,
  `snapshot_entries_sent_total{kind}`, `snapshot_walk_rejected_total{reason}`; лог каждого walk —
  walk-id, facility_id, число roots, БЕЗ ключей/секретов/пароля meta.

### Non-goals

- Worker-сторона платформы (клиент/адаптер/резолвер) — agio-platform change
  `add-consolidation-scan-sources` (задачи 4R).
- Деплой в HK рядом с meta — agio-cloud companion (тот же образ juicefs, что у гейтвеев).
- Bearer/service-identity auth — рассмотрено и отклонено владельцем (ключи gateway).
- meta-proxy, gateway, outbox, events — не затрагиваются.

## Capabilities

### New Capabilities
- `domain-meta-snapshot`: команда `snapshot serve`, gRPC-сервис TreeSnapshot.Walk, обход без
  маунта, auth gateway-ключами, наблюдаемость.
