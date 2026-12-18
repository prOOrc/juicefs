# Tasks: add-clouddrive-rm

Все команды — на Windows, из корня ворктри
`C:/Users/iobukhov/github/juicefs.worktrees/feature/fix-cfapi-followups`.

## 1. Скаффолдинг change — основная сессия

- [x] 1.1 Написать артефакты change
  - Файлы: `openspec/changes/add-clouddrive-rm/proposal.md`, `design.md`,
    `tasks.md`, `specs/domain-cfapi-provider/spec.md`
  - Verify: `openspec validate add-clouddrive-rm --strict`

## 2. Characterization-гейт — coder (без продакшен-кода)

- [x] 2.1 Добавить `cmd/clouddrive_rm_test.go` (`//go:build windows`,
  `package main`) с мета-only fixture `newClouddriveRmTestFS(t)`, скопированным
  из паттерна `createTestFS` (pkg/fs/fs_test.go:691): клиент `memkv://`,
  `Format{BlockSize: 4096}`, `Init`, `vfs.Config{Meta: meta.DefaultConf()}`,
  `chunk.NewCachedStore`, `fs.NewFileSystem`. Fixture возвращает fs-ручку и
  сырой мета-клиент для Lookup-ассертов.
- [x] 2.2 Добавить `TestClouddriveRmDelete0Contract`: закрепить errno,
  возвращаемый `fs.Delete` для существующего файла, существующей пустой
  директории, отсутствующего пути и непустой директории. Записать, попадают ли
  удалённый файл и удалённая пустая директория в trash на fixture. Исход
  вписать в design.md D1 (взятая ветка) и D2.
  - Verify: `go test ./cmd/ -run TestClouddriveRmDelete0Contract -count=1 -v`

## 3. Реализация — coder

- [x] 3.1 Зарегистрировать `rm` в списке Subcommands (cmd/clouddrive.go:268-330,
  после `hash`): имя, usage, usage text и args usage по design.md, без
  собственных флагов.
- [x] 3.2 Реализовать per-path логику в cmd/clouddrive.go по code contract из
  design.md. Валидация аргументов — до сборки стека. Внутри
  `withCloudDriveStack`: отказ `..`/корня, `normalizeFsPath`, один `fs.Delete`
  на валидный путь под контекстом `meta.WrapWithCancel`, строки результатов,
  код возврата.
- [x] 3.3 ~~Только если 2.2 показала, что `fs.Delete` возвращает `0` для
  отсутствующего пути: добавить явный existence-lookup перед `Delete`~~ —
  снято сбором (explorer №2): `Delete0` ENOENT не глотает (fs_test.go:234),
  pre-lookup не нужен; design D1 заполнен.
  - Verify (3.1-3.3): `go build ./... && go vet ./cmd/`

## 4. Тесты — coder (имена тестов = Verified-by якоря дельты спеки)

- [x] 4.1 `TestClouddriveRmFile`, `TestClouddriveRmEmptyDir`
- [x] 4.2 `TestClouddriveRmExactCaseTwin`, `TestClouddriveRmWrongCaseENOENT`,
  `TestClouddriveRmMissingENOENT`, `TestClouddriveRmNonEmptyDir`
- [x] 4.3 `TestClouddriveRmRejectsParentTraversal`,
  `TestClouddriveRmRejectsRoot`, `TestClouddriveRmPathNormalization`
- [x] 4.4 `TestClouddriveRmAllRemoved`, `TestClouddriveRmPartialSuccess`,
  `TestClouddriveRmRepeatedPath`, `TestClouddriveRmArgumentValidation`
- [x] 4.5 `TestClouddriveRmFlagSurface`, `TestClouddriveRmRegistered`,
  `TestClouddriveRmUsesFsDelete`, `TestClouddriveRmTrashPlacement`
  - `TestClouddriveRmUsesFsDelete` — recording-обёртка над fs-ручкой fixture.
  - `TestClouddriveRmTrashPlacement`: если fixture держит trash выключенным,
    включить способом существующих trash-тестов pkg/meta. Без продакшен-изменений.
  - `TestClouddriveRmRegistered`: если определение команды `clouddrive` не
    достижимо из тестов — выделить маленький конструктор.
  - Verify: `go test ./cmd/ -run 'TestClouddriveRm' -count=1 -v`

## 5. Definition of Done — coder

- [x] 5.1 `go build ./...`
- [x] 5.2 `go vet ./...`
- [x] 5.3 `go test ./...`
- [x] 5.4 Линт: локально `staticcheck ./...` (есть в ~/go/bin) — golangci-lint
  v2.6 гоняется только CI (verify.yml:45-47, .golangci.yml: run.tests=false,
  govet off); зафиксировать исход в транскрипте
- [x] 5.5 Сборка с релизными тегами и проверка usage:
  `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -buildvcs=false -o <out>/juicefs.exe ./cmd`
  (рецепт: openspec/changes/archive/2026-11-29-implement-cfapi-drive-app/tasks.md:76),
  затем `<out>/juicefs.exe clouddrive rm --help` печатает usage.
- [x] 5.6 `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./cmd/ -run TestClouddriveRm -count=1`
- [x] 5.7 `GOOS=linux go vet ./cmd/` (не-Windows заглушка компилируется)
- [x] 5.8 Коммит на `feature/fix-cfapi-followups`, SHA зафиксирован.

## 6. Продакшен-исполнение — только владелец/оператор

Кодирующий агент эту секцию НЕ исполняет. Предусловия:

- Секция 5 зелёная и закоммичена.
- Бинарник собран из этого коммита.
- GO покрывает ровно два проинспектированных lowercase-пути, вписанных ниже как
  `<twin-1>` и `<twin-2>` перед прогоном.
- `META-URL`, значения `--subdir` и креды не пишутся в этот файл и в
  транскрипт.
- Никакая другая lowercase-запись, найденная `ls`, не удаляется без отдельного
  GO.

- [x] 6.1 Pre-flight тем же бинарником
  - `juicefs.exe clouddrive --subdir "<subdir>" ls "<meta-url>" "<parent>"`
    листит оба lowercase-близнеца точным регистром рядом с живыми
    UPPERCASE-записями и показывает их пустыми.
  - Статус тома показывает trash-ретеншн 1 день.
  - Вывод `juicefs.exe version` зафиксирован.
  - Verify: транскрипт с замаскированным `META-URL`.
- [x] 6.2 Снос из PowerShell или cmd, НЕ Git Bash (риск R5):
  `juicefs.exe clouddrive --subdir "<subdir>" rm "<meta-url>" "<twin-1>" "<twin-2>"`.
  Ожидание: две строки `removed`, сводка `2 of 2`, rc=0.
- [x] 6.3 Пост-чек: `ls <parent>` листит только UPPERCASE-записи.
- [x] 6.4 mac-инспекция (dump + скан коллизий): 0 коллизий, оба lowercase-пути
  отсутствуют.
- [x] 6.5 Контрольный verbatim-walk владельца: 0 скипованных коллайдеров.

Если 6.2 вернул ненулевой rc: стоп и читать построчные результаты.
`ENOTEMPTY` — директория перестала быть пустой. `ENOENT` — неверный регистр
или неверный `--subdir`.

## 7. Архивация — основная сессия

- [ ] 7.1 После 6.5: `openspec archive add-clouddrive-rm --yes`
