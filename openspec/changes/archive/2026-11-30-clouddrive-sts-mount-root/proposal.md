# clouddrive-sts-mount-root — CFV3-движок: STS адресуется путём маунта (адаптация к update-sts-credentials-path-resolved-company)

## Why

Платформа (agio-platform, change `update-sts-credentials-path-resolved-company`, деплой stage master-2891 30.11) перевела `GetSTSCredentials` на адресацию путём: `GetSTSCredentialsRequest{path=3, volume_name=4}`, `company_id` зарезервирован на wire, компания резолвится серверно из `path=/companies/<code>`; переходного периода нет (деплой платформы первым). Клиентская адаптация V2-линии в форке — коммит `41ba385cd` (`feat(meta): update-sts-proxy-path-request`, ветка `agio-drive-v2`; JUICEFS_PIN из заметки деплоя платформы). CFV3-ветка `feature/fix-cfapi-followups` отпочкована от общего предка `dc5fdde4` и этой адаптации не содержит → на stage каждый `GetSTSCredentials` cfapi-движка отклоняется с InvalidArgument «path is required», маунты V3 не подключаются (ретраи; плейсхолдеры/иконки не задеты). Вердикт владельца 30.11: переделать Drive V3 под новый контракт.

**FACT-BASIS (30.11):**

- Дифф `41ba385cd`: 17 файлов, 931+/240-; `go.mod`/`go.sum` НЕ тронуты; `cmd/sts_refresher.go:66-74` — `platformSTSProvider`: поле `companyID` → `mountRoot`, запрос `StsCredentialsRequest{Path: p.mountRoot}`; `cmd/mount.go:846-855` — хелпер `stsMountRoot(subdir)`: пустой subdir → fail-fast `--subdir is required with --sts-enabled: the company is derived from the mount path`, иначе `path.Clean("/" + subdir)`; `cmd/mount_unix.go:503-512` — `--company-id` удалён из mountFlags; `pkg/meta/grpc_server_sts.go:46-49` — пасс-тру `{UserId, VolumeName, Path: req.GetPath()}`; `pkg/meta/pb/sts_proxy.proto:36-39` — `reserved 1; string path = 2`; `pkg/meta/keymanager_pb/` — синк с платформенным proto + регенерация; тесты (mount_test, mount_unix_test новый +40, sts_refresher_test, grpc_server_sts_test, authz_interceptor_test, encrypt_integration_test). `cmd/storage_helper.go` и `openspec/specs/` НЕ тронуты; с cherry-pick приедет чужой `openspec/changes/update-sts-proxy-path-request/tasks.md` (книжки V2-линии).
- У cfapi-движка своя копия STS-обвязки: `cmd/clouddrive.go` `buildCloudDriveStack` (:789 — subdir уже параметр, chroot :867-877) со старой логикой: :838-841 проверка «--company-id is required with --sts-enabled», :862-865 `platformSTSProvider{companyID: sts.companyID}`. После cherry-pick поле переименовано → без правки **compile error**; с механическим игнором — wire продолжал бы нести company_id. `cmd/storage_helper.go:78-101` `stsNodeOptions{companyID,...}` + `nodeSTSFlags()` :37-58 (флаг `--company-id`) appended к `clouddrive serve` (clouddrive.go:211); тот же хелпер использует render-ветка (enable_encryption/reencrypt, KEK-RPC — платформой НЕ менялись). Команда `mount` в cfapi-сборке отключена (`cmd/mount_windows_cfapionly.go:39-40`, errNotInCfapiBuild) — значима только clouddrive-обвязка.
- Проба merge-tree (read-only): единственный конфликт cherry-pick — add/add `cmd/mount_unix_test.go` (+40 у v2, +49 у engine); `cmd/mount_test.go` и `go.mod` auto-merge.
- Ошибка «path is required» на машине владельца шла из `cmd/sts_refresher.go:72-76` (обёртка `sts: GetSTSCredentials:`).
- Спека форка `openspec/specs/drive-sts-client/spec.md` (на engine-ветке): требование «Working directory ensure on company mounts» триггером упоминает `--company-id` (:10); «Refresh cadence follows…» и «Fail-safe semantics…» форму запроса не задевают. V2-ветка уже несёт целевой текст требования «STS request is addressed by the mount path» — заголовок переиспользуем дословно (консистентность линий), тело адаптируем под политику флага serve.
- Гейт `domain-cfapi-provider` «Механизмы доступа не изменены» (`git diff agio-drive-v2 -- pkg/meta pkg/chunk cmd/sts_refresher.go` пуст, :377-383) после cherry-pick остаётся зелёным — ветки выровняются по этим путям (проверить фактической командой после apply).
- Машина владельца: одна строка маунта в реестре, `company_code='home-john-doe'` непустой → subdir `companies/home-john-doe` → путь `/companies/home-john-doe` резолвится в ту же компанию; легаси-строк с пустым кодом нет.

## What Changes

Форк, ветка `feature/fix-cfapi-followups`, два коммита поверх текущего состояния (342c8c4d, не запушен — уйдёт вместе с новыми):

- **Коммит A**: `git cherry-pick -x 41ba385cd`; конфликт add/add `cmd/mount_unix_test.go` — объединить оба набора тестов; иные конфликты — стоп и эскалация. Сам по себе под cfapi-тегами не собирается — осознанно, в паре с коммитом B.
- **Коммит B** (адаптация cfapi-обвязки; дифф от A — только `cmd/clouddrive.go`, его тесты, openspec):
  - `buildCloudDriveStack`: проверка `--company-id` (:838-841) заменяется вызовом общего хелпера `stsMountRoot(subdir)` — единый источник текста и нормализации; пустой subdir → fail-fast с точным текстом до старта сессии; `platformSTSProvider{mountRoot: <результат>}` (:862-865). Если хелпер окажется вне cfapi-сборки — перенести в файл, общий для обеих сборок, без дублирования текста.
  - Legacy-совместимость: флаг `--company-id` на `clouddrive serve` остаётся зарегистрированным, значение игнорируется с warning в журнал — argv текущего приложения (v3.0.7) остаётся валидным, движок можно опубликовать и подменить на машине владельца до релиза app; render-ветка KEK не тронута.
  - Doc-примеры `--company-id` (:223,226) → `--subdir companies/<code>`.
  - Тесты serve-обвязки: пустой subdir → точный текст и ноль STS-запросов; `companies/<code>` → `path == "/companies/<code>"`; `--company-id <любое>` не влияет на запрос.
  - Удаление чужого `openspec/changes/update-sts-proxy-path-request/` (приехал с cherry-pick).
  - Дельта спеки `drive-sts-client` (MODIFIED триггера + ADDED форма запроса).

`pkg/cfprovider`, `pkg/cfapi`, реестр/shell-ключи, MSIX/инсталлер — не задеты. Приложение получает argv-правки в парном change `engine-argv-sts-mount-root` (app-репо, ветка `feature/implement-cfapi-drive-app`).

## Non-goals

- Не merge/rebase на `agio-drive-v2` (тянет v2-хвост и повторную верификацию всей линии).
- Не трогать `nodeSTSFlags`/`stsNodeOptionsFrom`/render-ветку (enable_encryption/reencrypt, KEK-RPC не менялись).
- Не удалять флаг `--company-id` из `clouddrive serve` (чистый help — гигиенический follow-up, когда ни один вызывающий не передаёт флаг).
- Не править `go.mod`/`go.sum` и сгенерированные `pkg/meta/keymanager_pb/` (регенерация уже в `41ba385cd`).
- Не мигрировать legacy-строки с пустым кодом компании — fail-closed осознанный; guard на стороне приложения (парный change).
- Не чинить дефект `cfapi_engine_binary` при апгрейде (отдельный follow-up change в app-репо).

## Capabilities

### Modified Capabilities
- `drive-sts-client`: STS-запрос адресуется mount root из `--subdir`; fail-fast при пустом subdir; `clouddrive serve` хранит и игнорирует legacy `--company-id` (warning); триггер working-dir-требования переформулирован.

## Impact

- Форк (ветка `feature/fix-cfapi-followups`): `cmd/clouddrive.go` + тесты, объединение `cmd/mount_unix_test.go`, удаление чужого change-каталога, `openspec/specs/drive-sts-client/spec.md` (дельта). В релиз сверх установленного движка (342c8c4d) дополнительно войдут коммиты `342c8c4d..fdd12f6c` (архив openspec fix-cfapi-followups) — зафиксировать списком.
- Совместимость: новый движок совместим со старым argv приложения (`--company-id` игнорируется); обратной совместимости со старым прокси нет (`sts_proxy.proto path=2`, платформа уже на stage).
- Пользовательский поток: движок в канале `drive-v3-engine` → тег app v3.0.8 → инсталлер → маунты коннектятся; до тега возможен engine-only своп на машине владельца (решение на GO).
