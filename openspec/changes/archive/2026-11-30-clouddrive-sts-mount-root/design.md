# Design — clouddrive-sts-mount-root

## Context

Факты — в proposal.md (FACT-BASIS). Ключевые точки: `cmd/clouddrive.go:789` (subdir уже в сигнатуре `buildCloudDriveStack`), :838-841/:862-865 (старая STS-ветка), :223,226 (doc-примеры), `cmd/storage_helper.go:37-58/:78-101` (nodeSTSFlags/stsNodeOptions — НЕ трогаются), `cmd/mount.go:846-855` v2 (`stsMountRoot` — хелпер-источник), `cmd/mount_unix_test.go` (add/add), спека `drive-sts-client` (триггер :10 + целевой текст v2), гейт `domain-cfapi-provider:377-383`.

## Decisions

- **D1. Cherry-pick `-x 41ba385cd` + отдельный коммит адаптации.** Merge `agio-drive-v2` тянет v2-хвост после `dc5fdde4` и go.mod auto-merge; rebase переписывает 41 коммит (новые SHA, потеря ссылки на `342c8c4d`). Коммит A один не собирается под cfapi-тегами — осознанно; альтернатива `cherry-pick -n` одним коммитом отклонена (теряется провenance v2-адаптации).
- **D2. Правка `buildCloudDriveStack` через общий хелпер `stsMountRoot`.** Единый источник текста ошибки и нормализации пути; пустой subdir → fail-fast до старта сессии; `platformSTSProvider` получает `mountRoot`. `stsNodeOptions`/`nodeSTSFlags` не трогаются.
- **D3. Флаг `--company-id` на serve: оставить и игнорировать (warning).** Плюсы: render-ветка KEK не тронута вообще; старый app + новый движок совместимы → движок публикуется (и может быть подменён на машине владельца) до релиза app, lockstep не нужен. Минус: `serve --help` показывает неактивный флаг — гигиенический follow-up, когда ни один вызывающий не передаёт флаг.
- **D4. Спека `drive-sts-client`:** MODIFIED «Working directory ensure on company mounts» (триггер `--company-id` → `--sts-enabled` (the company addressed by `--subdir`), остальное дословно) + ADDED «STS request is addressed by the mount path» (заголовок дословно из целевого текста v2-ветки; тело адаптировано: mount без флага как на v2, serve хранит+игнорирует с warning). «Refresh cadence follows…»/«Fail-safe semantics…» — без изменений. `domain-cfapi-provider` — без дельты (гейт diff-vs-v2 остаётся зелёным; фактическая проверка после apply).
- **D5. Чужой change-каталог `update-sts-proxy-path-request` (только tasks.md, приезжает с cherry-pick) — удалить** в коммите B: книжки другой линии, полу-change портит картину валидации.
- **D6. Legacy-строки (пустой code): fail-closed без миграции.** Движок fail-fast задан v2-адаптацией; guard «процесс не создаётся» — на стороне приложения (парный change `engine-argv-sts-mount-root`); загрузка реестра не блокируется.

## Technical approach

- Коммит A: `git cherry-pick -x 41ba385cd`; конфликт `cmd/mount_unix_test.go` — объединить оба набора (v2: `TestMountFlags_NoCompanyIDFlag`, STS-тесты mount; engine: cfapi-набор). Дубли имён/импортов на Windows-хосте невидимы → кросс-вет `GOOS=linux`.
- Коммит B: `buildCloudDriveStack` — `mountRoot, err := stsMountRoot(subdir)` (ошибка → наверх, fail-fast), `platformSTSProvider{stsProxy: ..., mountRoot: mountRoot}`; при `sts.companyID != ""` — warning `--company-id is ignored on clouddrive serve; the company is derived from --subdir`; doc :223,226; тесты serve; `rm -r openspec/changes/update-sts-proxy-path-request`; дельта спеки.

Гейты (прецедент 9.9: cfapi-теги; полный `./...` форка на Windows-бейслайне не зелёный пре-существенно — скоуп не расширяем):

- `CGO_ENABLED=0 go build -tags "cfapionly,nosqlite,nogspt,nogateway,nowebdav" ./cmd/...` rc=0
- `go vet -tags "cfapionly,nosqlite,nogspt,nogateway,nowebdav" ./cmd/...` rc=0
- `go test -tags "cfapionly,nosqlite,nogspt,nogateway,nowebdav" -run "TestCloudDrive" ./cmd/` PASS
- `GOOS=linux go vet -tags nosqlite ./cmd/` rc=0 (объединённый mount_unix_test.go невидим Windows-хосту)
- `git diff agio-drive-v2 -- pkg/meta pkg/chunk cmd/sts_refresher.go` — пуст
- `git diff fdd12f6c..HEAD -- go.mod go.sum cmd/storage_helper.go` — пуст
- `git log --oneline 342c8c4d..fdd12f6c` — зафиксировать состав, входящий в релиз сверх установленного движка
- grep: `--company-id` в `cmd/clouddrive.go` — только объявление флага (через nodeSTSFlags) и warning

## Definition of Done

Гейты зелёные; reviewer APPROVED; коммиты A+B в `feature/fix-cfapi-followups` и на remote; `openspec validate clouddrive-sts-mount-root --strict` valid; архив — после релизной фазы v3.0.8 (парный app change `engine-argv-sts-mount-root`).
