# Design: add-clouddrive-rm

## Architectural Context

`juicefs clouddrive` (cmd/clouddrive.go, `//go:build windows`, urfave/cli v2)
несёт операторские вербы register, unregister, status, serve, ls, hash, pin,
unpin, cleanup (cmd/clouddrive.go:268-330). Общие флаги, включая `--subdir`
(:134), объявлены на родителе (:93-230).

Короткоживущие мета-вербы `ls` (:1127-1150) и `hash` (:1155-1197) не касаются
маунта. Они идут через `withCloudDriveStack` (:1091) → `buildCloudDriveStack`
(:875-1033):

1. `meta.DefaultConf()` с `Subdir` → `meta.NewClient`
2. `Load(true)`
3. `NewReloadableStorage` → STS-обвязка
4. `Chroot(subdir)` (:990): корневой inode ремапится на subdir; пути не
   префиксируются
5. `NewSession(true)` (:1002)
6. `fs.NewFileSystem(vfsConf, metaCli, store, nil)` (:1014)
7. `Close()` на выходе (:1037-1056)

Пути нормализуются `normalizeFsPath` (:1106-1121). Контекст операции создаётся
`meta.WrapWithCancel` как в hash (:1161).

Примитив удаления. `fs.Delete(ctx, p)` (pkg/fs/fs.go:547) → `Delete0`
(:588-608) резолвит родителя и базовое имя, затем зовёт `Rmdir` для
директории (только пустые; иначе `ENOTEMPTY`) или `Unlink` для файла.
`fs.Unlink` (:540) возвращает `EISDIR` для директории — сам по себе не
покрывает семантику «файл или пустая директория».

Матчинг имён. Стек строится с `CaseInsensi=false` (pkg/meta/config.go:55,73),
поэтому `Lookup` (pkg/meta/base.go:1368-1412) точный; fallback `resolveCase`
(:1356-1366) не берётся.

Wire. Одиночные `Unlink`/`Rmdir` gRPC-клиента
(pkg/meta/grpc_client_fuse.go:407-413) не несут trash-обходного поля
(proto :310-315, читается сервисом в pkg/meta/grpc_server_fuse.go:739-754).
Trash-размещение следует политике тома (`toTrash`, pkg/meta/base.go:3246-3251).

Спека. `openspec/specs/domain-cfapi-provider/spec.md` называет `ls`/`hash`
мета-уровневыми инструментами верификации (:207, :251, :624) и фиксирует
сохранение регистра backend-путей (:1522) и ENOENT-наблюдаемость удаления
(:1580). `rm` — удаляющий член того же семейства инструментов.

## Component Map

| Component | Location | Роль в change | Modified |
|---|---|---|---|
| дерево команд `clouddrive` | cmd/clouddrive.go:268-330 | регистрация `rm` после `hash` | да, одна запись |
| per-path логика `rm` | новый код в cmd/clouddrive.go | планирование, удаление, результаты | новый |
| `withCloudDriveStack` / `buildCloudDriveStack` | :1091 / :875-1033 | сборка стека | нет |
| `normalizeFsPath` | :1106-1121 | нормализация путей | нет |
| `fs.Delete` / `Delete0` | pkg/fs/fs.go:547, :588-608 | примитив удаления | нет |
| gRPC-клиент `Unlink`/`Rmdir` | pkg/meta/grpc_client_fuse.go:407-413 | существующие RPC | нет |
| proto / gRPC-сервер | proto :310-315, pkg/meta/grpc_server_fuse.go:739-754 | без изменений | нет |
| не-Windows заглушка | cmd/clouddrive_other.go:29-41 | без изменений | нет |
| v3-движок | pkg/v3/engine.go:162 | зовёт только `serve` | нет |
| тесты | cmd/clouddrive_rm_test.go (новый, `//go:build windows`) | якоря спеки | новый |

## Execution Flow

1. urfave/cli диспетчеризует `rm`.
2. Валидация аргументов (`parseClouddriveRmArgs`): `META-URL` плюс хотя бы один
   `PATH`; иначе ошибка использования до всякой сборки стека.
3. `withCloudDriveStack(c, fn)` строит стек ровно как для ls/hash. Отказ здесь
   ничего не удаляет и даёт ненулевой rc.
4. Контекст операции создаётся `meta.WrapWithCancel` (:1161).
5. `clouddriveRmPaths` идёт по списку `PATH` в порядке аргументов. Для каждого:
   - если содержит сегмент `..` или обозначает корень — результат «неверный
     путь», lookup не выполняется;
   - иначе `p := normalizeFsPath(PATH)`, затем один вызов `fs.Delete` для `p`;
   - errno этого вызова записывается как результат для `PATH`.
6. Печать результатов: `<path>: removed` на stdout, `<path>: <причина>` на
   stderr. Код возврата из `clouddriveRmExitCode`: `0` только когда каждый
   результат — удаление, иначе `1`.
7. `withCloudDriveStack` выполняет `Close()` (:1037-1056).

Верб не выполняет lookup после удаления. Пост-верификация — отдельный запуск
`ls`.

## Code contract (только сигнатуры)

Новые идентификаторы в cmd/clouddrive.go; тесты пишутся против них.

- `clouddriveRmResult`: `Path` (нормализованный путь как напечатан) и `Errno`
  (`0` = удалено; `ENOENT`, `ENOTEMPTY`, errno неверного пути или любой другой
  errno = не удалено).
- `parseClouddriveRmArgs(args)`: возвращает мета-URL и список `PATH`, либо
  ошибку при отсутствии `META-URL`/`PATH`.
- `clouddriveRmPaths(ctx, fsys, paths) []clouddriveRmResult`: `ctx` типа,
  принимаемого `fs.Delete`; `fsys` типа, возвращаемого `fs.NewFileSystem`
  (:1014).
- `clouddriveRmExitCode(results) int`.

## Invariants

- **I1 Точный регистр.** Верб не добавляет своей обработки имён: наследует
  `CaseInsensi=false` от `meta.DefaultConf()` и точный `Lookup` стека. Имя,
  отличающееся регистром, не находится.
- **I2 Изоляция корня.** `Chroot(subdir)` ремапит корневой inode на subdir —
  никакой путь не адресует запись выше. Сегменты `..` отвергаются до
  нормализации: путь никогда случайно не реанкорится внутрь корня.
- **I3 Без рекурсии.** Единственный мутирующий вызов — `fs.Delete`. Непустая
  директория отказывает с `ENOTEMPTY`, поддерево сохраняется.
- **I4 Без trash-оверрайда.** У верба нет параметра, доходящего до trash-обходного
  поля wire-протокола.
- **I5 Независимость per-path.** Отказ записывается и цикл продолжается; ни один
  путь не пропускается и не ретраится.
- **I6 ENOENT видим.** Отсутствующий точнорегистровый путь — репортированный
  отказ, форсирует rc=1. Никогда не репортится как `removed`.
- **I7 Без маунта.** Стек мета-уровневый; `rm` никогда не открывает объект.
  Правило `vfs.MODE_MASK_R` из hash (:1163-1165) не применимо: файл не
  открывается, FEK не нужен.

## Decisions & Rationale

- **D1 `fs.Delete` — единственный примитив удаления.**
  - Альтернативы: рекурсивный мета-уровневый `Remove` (отклонён — рекурсивный);
    `Unlink` с последующим `Rmdir` на `EISDIR` (отклонён — использование errno
    как сигнала диспетчеризации и повтор type-классификации, которую `Delete0`
    уже делает).
  - **ENOENT-вопрос закрыт сбором (explorer №2): `Delete0` НЕ глотает ENOENT** —
    ошибка resolve возвращается как есть (прецедент pkg/fs/fs_test.go:234:
    повторный Delete того же файла → `IsNotExist`; errno идёт из fast-path
    `m.Resolve` fs.go:954-967 либо из fallback-lookup fs.go:1019-1022).
    Pre-lookup ветка НЕ нужна; `TestClouddriveRmDelete0Contract` всё равно
    закрепляет контракт (файл/пустая дир/отсутствующий/непустая дир).
- **D2 Trash решает мета-слой.**
  - Верб ничего не передаёт и не печатает суффикс `(trashed)`: на gRPC-пути
    клиент не решает и не наблюдает размещение.
  - **Закрыто сбором: ПУСТЫЕ директории тоже уходят в trash** при
    `TrashDays>0` (`Rmdir` → `doRmdir` → `checkTrash`: sql.go:2315-2321,
    redis.go:2458-2464, toTrash base.go:3246-3251) → оба prod-близнеца
    восстановимы из trash. `TestClouddriveRmDelete0Contract` фиксирует
    trash-поведение на fixture; для прод-прогона (gRPC) решение — на сервере.
- **D3 Код возврата.** `0` только когда удалён каждый `PATH`, иначе `1`
  (включая отказ стека или ошибку использования). Консистентно с CLI-чтением
  Deletion ENOENT Observability (spec.md:1580).
- **D4 Сегменты `..` и корень отвергаются.**
  - Сбор подтвердил: `normalizeFsPath` НЕ делает Clean и НЕ обрабатывает `..`
    (cmd/clouddrive.go:1106-1121 — только TrimSpace/ToSlash/ведущий слеш/
    TrimRight); путь с `..` ушёл бы в fallback-resolve `doResolve`
    (fs.go:1002-1012), который `..` исполняет. Chroot гарантирует, что выше
    subdir не уйти, но лексическое сворачивание `..` у корня реанкорило бы путь
    внутрь subdir. Деструктивный верб репортит двусмысленность вместо её
    разрешения.
- **D5 Общий стек переиспользуется без изменений.**
  - Следствие: `rm` требует доступности метасервиса и storage/STS-конфигурации,
    как ls/hash. Без них верб отказывает до всякого удаления.
  - Отдельный meta-only стек — вне скоупа.
- **D6 Потоки вывода.** Строки успеха per-path — на stdout, строки отказов — на
  stderr. Сводка — на stdout при rc=0, иначе на stderr.
- **D7 Повторные аргументы `PATH` не схлопываются.** Чистая per-path
  независимость; повтор пути даёт `ENOENT` на позднем вхождении.
- **D8 Без проверок бит прав.** Слой pkg/fs не энфорсит mode-биты; `rm` —
  операторский инструмент уровня доверия `rmr`.
- **D9 Тесты живут в cmd/clouddrive_rm_test.go под `//go:build windows`** с
  fixture, скопированным из паттерна `createTestFS` (pkg/fs/fs_test.go:691).
  Хелпер неэкспортирован в pkg/fs — импортировать нельзя. Windows-CI гоняет
  только pkg/winfsp-тесты (wintest.yml:152) — cmd-тесты выполняются локально.
- **D10 Без dry-run.** `ls` на том же стеке даёт точнорегистровый
  pre-inspection.
- **D11 golangci-lint — CI-инструмент** (.github/workflows/verify.yml:45-47,
  v2.6; в Makefile цели нет; .golangci.yml: run.tests=false, govet off).
  Локальный DoD: `go build/vet/test` + `staticcheck ./...` (есть в ~/go/bin);
  golangci-lint прогонится CI-веткой.

## Integration Points

- **CLI.** urfave/cli v2 subcommand, без собственных флагов, флаги родителя
  наследуются.
- **Метасервис.** Существующие RPC `Unlink`/`Rmdir`
  (pkg/meta/grpc_client_fuse.go:407-413). Без изменения proto, без редеплоя.
- **Object storage / STS.** Нужны только для сборки общего стека.
- **Приложение v3.** pkg/v3/engine.go:162 продолжает звать только `serve`.
- **OpenSpec.** Дельта спеки domain-cfapi-provider, ADDED requirements.

## pkg/meta engine parity (Redis / SQL / KV)

Не применимо: pkg/meta не изменяется. `Unlink`, `Rmdir` и trash-политика —
существующий код, достигаемый через `fs.Delete`.

## Open Questions

- **OQ1 Смысл `Load(true)` для прямого движка — ЗАКРЫТ сбором:** флаг = `CheckVersion` (compat версии клиент/сервер, grpc_client_lifecycle.go:48-66, base.go:782-786), к trash отношения не имеет. Стек принимает любые схемы `metaDrivers` (grpc/redis/mysql/postgres/sqlite3/memkv/…, interface.go:719-723); `--sts-enabled` требует только gRPC (clouddrive.go:940-944). Trash решается: на gRPC — сервером, на прямом движке — in-process по формату тома (toTrash). Prod-стек — gRPC.
- **OQ2 Пропагация ENOENT в `Delete0` — ЗАКРЫТ сбором:** ENOENT не глотается (см. D1); characterization-тест остаётся как регрессионный якорь.
- **OQ3 Обработка обратных слешей в `normalizeFsPath`.** ЗАКРЫТ сбором: `filepath.ToSlash` конвертирует `\` → `/`; корень → `/`; специка верба фиксирует относительные пути и хвостовые разделители — семантика следует ls/hash.
- Нюанс стека (без действий): `Load(true)` у grpc-клиента сам открывает сессию (`NewSession(false)`), после чего стек вызывает `NewSession(true)` (:1002) — существующее поведение, наследуется как есть.
