# Design: update-sts-proxy-path-request

## Architectural Context

Юзерский путь STS: движок (mount + `platformSTSProvider`, cmd/sts_refresher.go) → Meta Proxy (`StsProxyService`, pkg/meta/grpc_server_sts.go) → agio-platform (`KeyManagerService.GetSTSCredentials`). Прокси — пасс-тру без бизнес-логики: identity из OIDC (extractUserIDFromOIDC), компании не знает. Изменение — только адресация запроса: идентификатор → путь корня маунта. Синхронно с платформенным change `update-sts-credentials-path-resolved-company` и клиентским `remove-company-id-mount-flag`.

## Component Map

- `pkg/meta/pb/sts_proxy.proto` — wire-контракт движок→прокси (`StsCredentialsRequest`).
- `pkg/meta/keymanager_pb/` — копия платформенного proto + сгенерированный код (прокси→платформа); синк вручную (NOTE в key_manager.proto:11-13), buf/скрипта нет.
- `pkg/meta/grpc_server_sts.go` — пасс-тру; `MetaProxyServer.volumeName` (grpc_server.go:84, сеттер `SetVolumeName` :147-150) — тот же источник volume_name, что у authz-клиента (`platformAuthzClient.volumeName`, authz_client.go:35,46).
- `cmd/sts_refresher.go` — `platformSTSProvider` (:59-98), `Start(ctx)` (:237-247) — первый запрос, повторные с 30s таймаутом (:296-298).
- `cmd/mount.go` — sts-ветка (:748-794); `metaConf.Subdir` (:355, использование :803 Chroot).
- `cmd/mount_unix.go` — объявление флагов (:503-515).

## Execution Flow

1. Клиент запускает `juicefs mount --sts-enabled --subdir companies/acme …` (без `--company-id` — флага больше нет).
2. `mount()`: sts-ветка проверяет `metaConf.Subdir != ""` — пустой → ошибка до `refresher.Start` (fail-fast; раньше здесь стояла проверка `--company-id`).
3. `platformSTSProvider{stsProxy, mountRoot: path.Clean("/" + subdir)}`; каждый запрос (первый в `Start`, далее по cadence) — `StsCredentialsRequest{Path: p.mountRoot}`.
4. Прокси: `extractUserIDFromOIDC` → `kmpb.GetSTSCredentialsRequest{UserId: subject, VolumeName: s.volumeName, Path: req.GetPath()}`.
5. Ответ (AK/SK/session/expiration/working_dir) возвращается движку без изменений; `working_dir` продолжает питать `ensureCompanyWorkingDir` (cmd/mount.go:793, :856-873) — без изменений.

## Invariants

- Прокси остаётся пасс-тру: компании не резолвит, путь не валидирует и не меняет; identity — только из OIDC-сессии (в запросе движка identity нет и не появляется).
- Fail-safe семантика рефрешера (drive-sts-client «Fail-safe semantics are preserved») и cadence — без изменений: меняется только содержимое запроса.
- `ensureCompanyWorkingDir` не зависит от идентификатора компании — только от поля `working_dir` ответа.
- Parity движков Redis/SQL/KV не затрагивается: изменения на proxy-слое (grpc_server_sts.go, cmd/), семантика meta-бэкендов не меняется.
- AAD FEK-крипто (FekAAD.CompanyID) и команды reencrypt/enable-encryption/render-mount не трогаются.

## Decisions & Rationale

- **Номер поля: `reserved 1`, `path = 2`** (не переиспользование 1 под новое имя): строка-на-строке с новой семантикой ломает кэши/логи старых бинарей при откате; паттерн повторяет платформенный file-scoped стиль (`reserved 2; // company_id — removed`, key_manager.proto:128). Движок и прокси собираются из одного коммита форка, так что ломать совместимость внутри пары не страшно — но откат бинаря движка на старый тег не должен молча получить путь в поле company_id.
- **Источники `mountRoot` = `metaConf.Subdir`**, а не отдельный флаг: chroot (:803) и STS-запрос должны адресовать один и тот же корень — единственный источник истины `--subdir` исключает расхождение; `path.Clean("/"+subdir)` даёт абсолютный путь тома (`/companies/acme`), который прокси хранит как `sess.root` (grpc_server_session.go:389-396) — формат совпадает с путями authz.
- **`VolumeName` из `s.volumeName` (SetVolumeName)**: поле уже есть и питает authz-клиент; нового состояния прокси не появляется. Если сервер запущен без имени тома (пустая строка) — платформа вернёт ошибку резолва префикса; отдельно валидировать не нужно (fail-closed на платформе).
- **Fail-fast «--sts-enabled требует --subdir» в mount() до refresher.Start**: без пути платформа не может резолвить компанию — ранний отказ с внятным сообщением вместо gRPC-ошибки при первом запросе.
- **Без переходного dual-field** (решение владельца 30.11): stage-only контур, единственный вызывающий — agio-drive; версии клиент+движок движутся парой (пин JUICEFS_PIN в CI клиента).

## Integration Points

- agio-platform change `update-sts-credentials-path-resolved-company` — источник нового `key_manager.proto` (синк в keymanager_pb, только go_package отличается).
- agio-drive change `remove-company-id-mount-flag` — клиент перестаёт передавать `--company-id`; релизная пара клиент+движок через JUICEFS_PIN (agio-drive/.gitlab-ci.yml:26-27).
- Порядок деплоя: платформа → прокси → клиент с движком (новый движок против старого прокси и старый движок против новой платформы падают читаемой ошибкой — проверить на stage намеренно).

## Risks / Trade-offs

- Окно «платформа задеплоена, прокси ещё нет»: старый прокси шлёт только company_id → платформа отвечает InvalidArgument → маунты не стартуют до редеплоя прокси. Stage-only, управляемое окно.
- Новый движок + старый прокси: прокси собирает запрос к платформе из старых полей — path теряется → InvalidArgument от платформы; ошибка не самая очевидная, но контур stage-only и порядок деплоя исключает продуктивную эксплуатацию сочетания.

## Open Questions

- Нет: входные решения зафиксированы владельцем 30.11 (transition не нужен; других вызывающих `StsProxyService`, кроме agio-drive, нет).
