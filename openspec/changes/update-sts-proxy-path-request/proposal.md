# Proposal: update-sts-proxy-path-request

## Why

STS-запрос движка адресуется идентификатором компании (`--company-id` → `StsCredentialsRequest.company_id`), хотя JuiceFS работает путями: идентификатор — артефакт «здесь и сейчас» проверки выдачи поверх статических per-company ключей (ADR-004). Платформа (change `update-sts-credentials-path-resolved-company`) переводит `GetSTSCredentials` на резолв компании из пути — тем же механизмом, что authz и file-scoped RPC; единственный вызывающий `StsProxyService` — клиент agio-drive (владелец 30.11.2026), переходный период не нужен (stage-only контур).

## What Changes

- **BREAKING** (деплой строго после платформенного change, вместе с клиентским `remove-company-id-mount-flag`): `StsCredentialsRequest` несёт `path` — абсолютный путь корня маунта в томе (`path.Clean("/" + --subdir)`, например `/companies/<code>`); поле `company_id` удалено, номер зарезервирован.
- `platformSTSProvider` (cmd/sts_refresher.go) хранит корень маунта вместо companyID и шлёт только `path`.
- **BREAKING** для CLI движка: `--company-id` удалён; `--sts-enabled` требует `--subdir` (fail-fast до старта сессии — компании без пути резолвить не из чего).
- Пасс-тру прокси (pkg/meta/grpc_server_sts.go) пересылает `path` без изменений и подставляет `volume_name` из `MetaProxyServer.volumeName` (SetVolumeName, grpc_server.go:147-150 — тот же источник, что authz-клиент); прокси компании не резолвит.
- Синк `pkg/meta/keymanager_pb/key_manager.proto` с платформенным proto (вручную, по NOTE в заголовке) + регенерация.

## Capabilities

### New Capabilities

### Modified Capabilities

- `drive-sts-client`: MODIFIED «Working directory ensure on company mounts» (триггер без `--company-id`); ADDED «STS request is addressed by the mount path» (см. delta `specs/drive-sts-client/spec.md`).
- `domain-meta-proxy`: ADDED «STS credential pass-through» — поверхность `StsProxyService` не была заспекана (см. delta `specs/domain-meta-proxy/spec.md`).

## Related Requirements

- SRS-001#FR-REV-3 — аутентифицированная authz-gated выдача, аудит, fail-fast (требования сохраняются в редакции ADR-004).
- ADR-004 (specs/decisions/ADR-004-static-per-company-s3-keys-selectel.md) — действующая модель креденшелов (статические per-company ключи); change меняет адресацию запроса, не модель кредов.
- ADR-003 — superseded, исторический контекст platform-issued STS.
- BRD для agio Drive отсутствует (specs/index.md:41) — бизнес-контекст живёт в SRS-001/ADR.

## Impact

- `pkg/meta/pb/sts_proxy.proto` — `StsCredentialsRequest`: `reserved 1; // company_id — removed: company is derived server-side from the path`, `string path = 2;`; регенерация pb (protoc, protoc-gen-go v1.36.11).
- `pkg/meta/keymanager_pb/key_manager.proto` — ручной синк с `agio-platform/src/application/authz/proto/key_manager.proto` (только go_package отличается — NOTE в заголовке :11-13) + регенерация `key_manager.pb.go`/`key_manager_grpc.pb.go`.
- `pkg/meta/grpc_server_sts.go` — пасс-тру: `Path: req.GetPath()`, `VolumeName: s.volumeName`; поле `CompanyId` в запросе к платформе больше не заполняется (зарезервировано).
- `cmd/sts_refresher.go` — `platformSTSProvider`: `mountRoot string` вместо `companyID`; запрос `{Path: p.mountRoot}`.
- `cmd/mount.go` (:752-754) — вместо проверки company-id: `--sts-enabled` требует непустой `--subdir` (metaConf.Subdir, :355).
- `cmd/mount_unix.go` (:511-514) — флаг `--company-id` удалён (в mount-пути единственный потребитель — sts-ветка mount.go:752; остальные `--company-id` — команды reencrypt/enable-encryption/render-mount, не затрагиваются).
- Совместимость: движок и прокси собираются из одного коммита форка; порядок деплоя: платформа → прокси → клиент с движком. Новый движок против старого прокси (path теряется при пересборке запроса) и старый движок против новой платформы (company_id отклонён) — падают читаемой ошибкой; stage-only контур.

## Non-goals

- Команды `reencrypt`, `enable-encryption`, `render-mount`: их `--company-id` остаётся — node/ops-ветки вне скоупа, companyID — компонент AAD FEK-крипто (render_meta.go, fek_crypto.go, reencrypt_worker.go).
- FekAAD и layout ключей — без изменений.
- Cadence рефреша и fail-safe семантика (drive-sts-client «Refresh cadence», «Fail-safe semantics») — без изменений.
- Платформенный резолв пути (`GetSTSCredentials`) — change agio-platform, не форк.
- Метки/логи, не содержащие company-id в mount-пути.
