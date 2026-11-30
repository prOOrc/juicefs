# Tasks: update-sts-proxy-path-request

## 1. Proto-контракты

- [ ] 1.1 `pkg/meta/pb/sts_proxy.proto` — `StsCredentialsRequest`: `reserved 1; // company_id — removed: company is derived server-side from the path`, `string path = 2;` (абсолютный путь корня маунта, `/companies/<code>`); комментарий к rpc обновить (path вместо company_id). Проверка: `protoc -I=pkg/meta/pb --go_out=/tmp --go_opt=paths=source_relative pkg/meta/pb/sts_proxy.proto` — компилируется.
- [ ] 1.2 Регенерация `pkg/meta/pb/*.pb.go` штатным тулом форка (protoc, protoc-gen-go v1.36.11 — сверить с заголовком существующего key_manager.pb.go:15-16). Проверка: `git diff` — только сгенерированные файлы, правки руками отсутствуют.
- [ ] 1.3 Синк `pkg/meta/keymanager_pb/key_manager.proto` с `agio-platform/src/application/authz/proto/key_manager.proto` (ветка change `update-sts-credentials-path-resolved-company`): новый `GetSTSCredentialsRequest` (path/volume_name, reserved company_id), go_package оставить форковый (`github.com/juicedata/juicefs/pkg/meta/keymanager_pb` — NOTE :11-13). Регенерация `key_manager.pb.go`/`key_manager_grpc.pb.go`. Проверка: `diff <(grep -A6 'message GetSTSCredentialsRequest' pkg/meta/keymanager_pb/key_manager.proto) <(grep -A6 'message GetSTSCredentialsRequest' <platform>/src/application/authz/proto/key_manager.proto)` — расхождение только в go_package.

## 2. Пасс-тру прокси

- [ ] 2.1 `pkg/meta/grpc_server_sts.go` — запрос к платформе: `UserId: subject, VolumeName: s.volumeName, Path: req.GetPath()`; поле `CompanyId` не заполняется; комментарий хендлера обновить (path pass-through). Проверка: `go build ./pkg/meta/...`.
- [ ] 2.2 Тесты `pkg/meta/grpc_server_sts_test.go` — файл существует (`TestStsProxyPassThrough` :36, `TestStsProxyRequiresSession` :55, `TestStsProxyRequiresKeyManager` :75): переименовать/обновить под имена из дельты (`TestProxySTS_ForwardsPathAndVolumeName`, `TestProxySTS_Unauthenticated`, `TestProxySTS_KeyManagerNotConfigured`) и добавить в первый кейс проверку пересылки `path` + `volume_name`; не дублировать новыми тестами. Проверка: `go test ./pkg/meta/ -run TestProxySTS -count=1`.

## 3. Движок

- [ ] 3.1 `cmd/sts_refresher.go` — `platformSTSProvider`: поле `mountRoot string` вместо `companyID`, запрос `{Path: p.mountRoot}`; комментарий структуры (:59-62) обновить. Проверка: `go build ./cmd/...`.
- [ ] 3.2 `cmd/mount.go` (:752-754) — заменить проверку `--company-id` на `metaConf.Subdir == "" → return fmt.Errorf("--subdir is required with --sts-enabled: the company is derived from the mount path")`; в `platformSTSProvider{...}` передавать `mountRoot: path.Clean("/" + metaConf.Subdir)`; комментарий у `ensureCompanyWorkingDir`-вызова (:787-791) — убрать упоминание `--company-id`. Проверка: `go build ./cmd/...`.
- [ ] 3.3 `cmd/mount_unix.go` (:511-514) — удалить флаг `--company-id`. Проверка: `grep -rn '"company-id"' cmd/mount.go cmd/mount_unix.go cmd/sts_refresher.go` — пусто (reencrypt/enable_encryption/render_mount не затрагиваются).
- [ ] 3.4 Тесты: `cmd/sts_refresher_test.go::TestPlatformSTSProvider_SendsMountRootPath` (запрос несёт очищенный путь, без company id), `cmd/mount_test.go::TestMount_STSEnabledRequiresSubdir` (fail-fast), `cmd/mount_unix_test.go` — файл создать — `TestMountFlags_NoCompanyIDFlag` (флаг не объявлен). Проверка: `go test ./cmd/ -run 'TestPlatformSTSProvider_SendsMountRootPath|TestMount_STSEnabledRequiresSubdir|TestMountFlags_NoCompanyIDFlag' -count=1`.

## 4. Спека

- [ ] 4.1 Дельты `specs/drive-sts-client/spec.md` и `specs/domain-meta-proxy/spec.md` записаны. Проверка: `openspec validate update-sts-proxy-path-request --strict`.

## Definition of Done

- `go build ./...`, `go vet ./...` — зелёные.
- `go test ./pkg/meta/... ./cmd/...` — зелёные (при доступности раннера: `make test.meta.core`).
- `golangci-lint run pkg/meta/... cmd/...` — без новых замечаний.
- `openspec validate update-sts-proxy-path-request --strict` — без ошибок.
- Совместимость проверена на stage: новый движок против старого прокси даёт читаемую ошибку (намеренная проверка перед деплоем прокси).
