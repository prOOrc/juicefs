# Tasks — clouddrive-sts-mount-root

## 0. Propose
- [x] 0.1 Артефакты записаны (proposal/design/tasks/дельта drive-sts-client), `openspec validate clouddrive-sts-mount-root --strict` — valid
- [ ] 0.2 [OWNER-GATE] GO владельца на apply (вместе с парным app change `engine-argv-sts-mount-root`)

## 1. Форк (ветка feature/fix-cfapi-followups)
- [ ] 1.1 Состояние ветки зафиксировано: HEAD 342c8c4d (не запушен, origin tip fdd12f6c — предок); состав `git log --oneline 342c8c4d..fdd12f6c` пуст (342c8c4d впереди), в релиз сверх установленного движка войдёт 342c8c4d + новые коммиты
- [ ] 1.2 `git cherry-pick -x 41ba385cd`; конфликт ТОЛЬКО add/add `cmd/mount_unix_test.go` — объединить оба набора тестов; иные конфликты — стоп и эскалация
- [ ] 1.3 Коммит B (дифф от A — только `cmd/clouddrive.go`, его тесты, openspec): `buildCloudDriveStack` через `stsMountRoot(subdir)` + `platformSTSProvider{mountRoot}`; warning при заданном `--company-id`; doc-примеры :223,226 → `--subdir companies/<code>`; тесты serve (пустой subdir → точный текст и ноль STS-запросов; `companies/<code>` → `path == "/companies/<code>"`; `--company-id <любое>` не влияет на запрос); удалён чужой `openspec/changes/update-sts-proxy-path-request/`
- [ ] 1.4 Тесты: `TestCloudDrive*` зелёные (плюс новые serve-сценарии)
- [ ] 1.5 Гейты (design, Technical approach): cfapi build/vet/test rc=0/PASS; `GOOS=linux go vet -tags nosqlite ./cmd/`; `git diff agio-drive-v2 -- pkg/meta pkg/chunk cmd/sts_refresher.go` пуст; `git diff fdd12f6c..HEAD -- go.mod go.sum cmd/storage_helper.go` пуст; grep `--company-id` — только объявление флага и warning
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
