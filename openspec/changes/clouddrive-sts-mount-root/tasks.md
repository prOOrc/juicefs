# Tasks — clouddrive-sts-mount-root

## 0. Propose
- [x] 0.1 Артефакты записаны (proposal/design/tasks/дельта drive-sts-client), `openspec validate clouddrive-sts-mount-root --strict` — valid
- [ ] 0.2 [OWNER-GATE] GO владельца на apply (вместе с парным app change `engine-argv-sts-mount-root`)

## 1. Форк (ветка feature/fix-cfapi-followups)
- [x] 1.1 Состояние ветки зафиксировано: на старте HEAD e459fdad (propose) поверх 342c8c4d (342c8c4d не запушен, origin tip fdd12f6c — предок); в релиз сверх установленного движка (342c8c4d) войдут e459fdad + коммит A (cherry-pick 41ba385cd) + коммит B
- [x] 1.2 `git cherry-pick -x 41ba385cd` → 2b17dd74. Конфликт add/add `cmd/mount_unix_test.go` — объединены оба набора (v2: TestMountFlags_NoCompanyIDFlag; engine: TestParseUIDGID; общий тег `!windows` — объединённый файл невидим Windows-хосту, кросс-вет GOOS=linux). Фактический второй конфликт (в merge-tree-пробе не числился): modify/delete чужого `openspec/changes/update-sts-proxy-path-request/tasks.md` (v2 правит файл — у HEAD-линии каталога нет); содержательной развилки нет, разрешён по D5: файл оставлен в A (как приехал с cherry-pick), каталог удалён в B — чтобы удаление вошло в дифф B, как в плане
- [x] 1.3 Коммит B (дифф от A — только `cmd/clouddrive.go`, его тесты, openspec): `buildCloudDriveStack` через `stsMountRoot(subdir)` (ошибка без обёртки — точный текст, до старта сессии) + `platformSTSProvider{mountRoot}`; warning при заданном `--company-id` — хелпер `warnIgnoredCompanyID` (logrus Warn); doc-примеры serve → `--subdir companies/<code>` (без `--company-id`); тесты: кросс-платформенный `cmd/clouddrive_test.go` (пустой subdir → точный текст, ноль STS-запросов; `companies/acme` → `path == "/companies/acme"`; buildCloudDriveStack windows-only — тестируется шов stsMountRoot+provider, проводка фиксируется компиляцией и смоком 2.1) + windows-тест warning в `cmd/clouddrive_windows_test.go`; чужой `openspec/changes/update-sts-proxy-path-request/` удалён
- [x] 1.4 Тесты: `TestCloudDrive*` 10/10 PASS (7 пре-существующих + TestCloudDriveServe_STSIgnoresCompanyID, TestCloudDriveServe_STSEnabledRequiresSubdir, TestCloudDriveServe_IgnoresCompanyIDWarning)
- [x] 1.5 Гейты (design, Technical approach): cfapi build/vet rc=0, `go test -run TestCloudDrive` PASS; `GOOS=linux go vet` — rc=0 при `CGO_ENABLED=0 -tags nosqlite,nogspt` (чистый `-tags nosqlite` с Windows-хоста требует linux-cgo: gspt не собирается под CGO_ENABLED=0; nogspt — тег рецепта cfapi-сборки, к change не относится; объединённый mount_unix_test.go и кросс-платформенный clouddrive_test.go linux-ветят). `git diff agio-drive-v2 -- pkg/meta pkg/chunk cmd/sts_refresher.go` — НЕ пуст: пре-существенные engine-дельты (windows-константы flockWRLCK/RDLCK/UNLCK в тестах pkg/meta, SKIP_NON_CORE-скипы, рефактор pkg/chunk cek→pkg/agio/cek), были и на e459fdad до cherry-pick — скоуп не расширялся; STS-поверхность (pkg/meta/pb, pkg/meta/keymanager_pb, grpc_server_sts*, cmd/sts_refresher*) vs origin/agio-drive-v2 (49a7710c, линия с адаптацией) — пусто. `git diff fdd12f6c..HEAD -- go.mod go.sum cmd/storage_helper.go` — пуст. grep `--company-id` в cmd/clouddrive.go — только warning-сайт (комментарий D3 + текст warning); объявление флага — через `nodeSTSFlags()` (литерал в storage_helper.go)
- [ ] 1.6 reviewer APPROVED → push origin (342c8c4d + A + B вместе)

## 2. Релиз и верификация (совместно с app change engine-argv-sts-mount-root)
- [ ] 2.1 Сборка движка с мержа (рецепт v3: CGO_ENABLED=0, теги `cfapionly,nosqlite,nogspt,nogateway,nowebdav`, ldflags revision); смоук: fail-fast на пустом subdir воспроизводится, `serve --help` без `--company-id` в примерах
- [ ] 2.2 Канал `drive-v3-engine/<ver>/` (exe+manifest, SHA-сверка), затем копия в `latest/` — ПОСЛЕ этого тег app (engine-fetch-v3 берёт latest)
- [ ] 2.3 (опция по GO владельца) engine-only своп на машине владельца до тега app + ручная строка `cfapi_engine_binary` в config.toml
- [ ] 2.4 Тег v3.0.8 app → пайплайн 7/7; артефакт несёт ENGINE_VERSION == `<ver>`
- [ ] 2.5 Установка на машине владельца; `cfapi_engine_binary` валиден (иначе ручная строка — штатный шаг v3.0.8); Connect живьём — в журнале нет «path is required»; чтение+запись
- [ ] 2.6 G4-хвост `fix-sync-root-shell-registration` (повторный Connect идемпотентен, WARN нет) → archive; архивы обоих change (форк + app); propose follow-up про инсталлер/резолвер `cfapi_engine_binary`

## Definition of Done
Гейты зелёные в форке; app build/vet/test зелёные (парный change); движок в канале; v3.0.8 собран и установлен; маунт V3 коннектится к stage, чтение/запись живьём; архивы валидны.
