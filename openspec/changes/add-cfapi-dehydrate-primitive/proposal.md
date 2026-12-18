# Proposal: add-cfapi-dehydrate-primitive

## Why

Дегидрация сломана на всех путях (стенд, Windows 26300, движок линии 86c1b2ba):
(a) «филтр-деградировавший» файл (plain-with-holes после смерти провайдера в
транзите гидрации) для `CfUpdatePlaceholder` — не плейсхолдер (0x80070178), app-CLI
отвечает «not a cloud placeholder» и не меняет ничего; (b) app-CLI на полностью
гидратированном валидированном файле печатает «OK», но данные не отбрасываются;
(c) прямой `CfUpdatePlaceholder` на plain-файлах даёт ERROR_NOT_A_CLOUD_FILE;
(d) прямой `CfUpdatePlaceholder(DEHYDRATE|MARK_IN_SYNC)` на настоящих плейсхолдерах
работает мгновенно (attrs 0x20→0x400020, OnDiskDataSize 94→0).

Единственный рабочий механизм сегодня живёт в приложении и не знает состояния
движка: его гейт читает только InSyncState и не читает ModifiedDataSize
(pkg/v3/placeholder_dehydrate.go:124 приложения) — залипший in-sync при грязных
байтах даёт молчаливый отброс (кейс владельца: отброшены локальные 413 МБ при
слайсе 64 МБ с 1/16 блоков). В движке команды `clouddrive dehydrate` нет (только
`pin`/`unpin`/`hydrate`/`repair`, cmd/clouddrive.go:407-443); деградировавшие файлы
чинит лишь поштучный `repair`, который отбрасывает локальные данные без
доказательства совпадения с backend (pkg/cfprovider/repair.go:154-241).

## What Changes

- **Примитив дегидратации в движке** (`pkg/cfprovider`, новый файл
  `dehydrate.go`): чистая функция над интерфейсом операций `DehydrateOps` —
  классификация цели, гейты безопасности ДО любой мутации («недоказанное
  состояние = отказ»), одно из двух действий (обновление плейсхолдера или
  конвертация деградировавшей записи), верификация эффекта после мутации.
- **Подкоманда** `juicefs clouddrive dehydrate META-URL PATH [--recursive]`
  (cmd/clouddrive.go): файл или поддерево, маркеры
  `[progress] dehydrate-tree: …` грамматики `hydrate-tree`, исполнители
  (дефолт 2), предел отсутствия прогресса, коды выхода — зеркало `hydrate`
  (pkg/cfprovider/hydrate_cli.go:120-282). Доказательство «полная версия в
  backend» строится по-разному: для настоящего in-sync плейсхолдера с
  `ModifiedDataSize == 0` достаточно аттестации фильтра на эксклюзивном
  хендле (сетевого round-trip на файл нет); для деградировавшей записи нужно
  строгое равенство размера и mtime с записью backend — листинг родительского
  каталога тем же стеком, что `ls`/`hash`/`rm`, один раз на каталог за прогон.
  Отказ fail-closed: недоступный hub или неопределённое состояние — цель не
  мутируется, код выхода ненулевой.
- **Чтение состояния движка из CLI-процесса**: индекс `placeholders.journal`
  (inode и канонический путь записи) и журнал операций `ops.journal`
  (ожидающая выгрузка) — только чтение, без записей в каталог состояния.
- **Новые обёртки pkg/cfapi** (новый файл `gate.go`): STANDARD-запрос на
  переданном хендле, предикат «занято» для HRESULT, открытие эксклюзивного
  oplock-хендла, обновление с дегидратацией на хендле.
- Не меняется: `pin`/`unpin`/`hydrate`/`repair`, serve, walk, ingest,
  форматы журналов состояния, формат маркеров `hydrate-tree:`/`hydrate:`/
  `repair:`.

## Non-goals

- НЕ вызывать `CfDehydratePlaceholder` (рукопожатие NOTIFY_DEHYDRATE на 26300
  блокирует вызывающего), `CfRevertPlaceholder` (provider-only, 0x8007018b),
  `CfCreatePlaceholders` и `CfHydratePlaceholder` в примитиве.
- НЕ удалять, НЕ переименовывать и НЕ пересоздавать записи: запрет на
  remove+createEntry и на recreate-фолбэк «temp-плейсхолдер + rename поверх
  цели» (R-RN). Сигнал удаления известного пути из чужого процесса serve
  трактует как реальное удаление и передаёт в backend
  (pkg/cfprovider/ingest.go:2398-2414).
- НЕ переводить внутренних потребителей на примитив и не менять их код:
  `ensureDehydrated` (pkg/cfprovider/placeholders.go:1068-1080),
  `createEntry` (:252-332), `revalidatePlaceholder`
  (pkg/cfprovider/events_apply.go:812-873), `commitHydrationAfterClose` /
  `repairAfterGuardRefusal` / `finalizeDeclaredSize`
  (pkg/cfprovider/ingest.go:1576-1742), `Repair` (pkg/cfprovider/repair.go).
- НЕ менять `Journal` (journal.go — change fix-cfapi-replay-idempotency),
  `runIngest`, walk-классификацию, fetch-путь (fix-cfapi-fetch-fail-fast),
  write-путь (fix-cfapi-write-meta-create).
- НЕ писать в каталог состояния; НЕ менять форматы `placeholders.journal` и
  `ops.journal`.
- НЕ помечать in-sync запись, которая не была in-sync до гейтов:
  `MARK_IN_SYNC` только после доказанных гейтов на хендле цели (плейсхолдер)
  или после доказательства равенства с backend (конвертация).
- НЕ читать содержимое файлов и НЕ обращаться к object storage (только
  meta-листинг через `BackendFS.List`).
- НЕ добавлять IPC, НЕ менять supervision-контракт (argv + stdout-маркеры +
  завершение дочернего процесса), НЕ требовать остановленного serve.
- НЕ менять флаги `--recursive`/`--pin`/`--state-dir` и тексты usage
  существующих подкоманд.
- App-часть (переход `PlaceholderService.Dehydrate` на дочерний процесс
  движка, отключение app-дегидратора и его R-RN-фолбэка) — отдельный change в
  репозитории приложения.
- НЕ переводить `status` и `repair` на новый read-only загрузчик индекса и не
  менять их код.
- Инсталлятор, релиз, рецепты сборки — вне change.

## Related Requirements

BRD для agio Drive отсутствует — зафиксировано в `specs/index.md` («Замечания»:
бизнес-контекст живёт в архитектурном плане v13, changes ссылаются на SRS-001 и
ADR напрямую). SRS-001 (шифрование) к дегидратации отношения не имеет.

| Requirement | Якорь | Связь |
|---|---|---|
| ADR-005 Windows-транспорт V3 — провайдер Cloud Files API на Go | specs/decisions/ADR-005-cfapi-provider-windows-transport.md | Нативные плейсхолдеры, pin/hydrate и устойчивость к офлайну — примитив закрывает четвёртое действие (dehydrate) на стороне движка |
| Дегидратация по API-пути (NOTIFY_DEHYDRATE) | openspec/specs/domain-cfapi-provider/spec.md:897 | Примитив этот путь НЕ использует (update-путь без рукопожатия); требование не меняется |
| Pin и unpin | spec.md:235 | Примитив снимает pin только после гейтов; поведение команд pin/unpin не меняется |
| Выгрузка новых и изменённых файлов | spec.md:255 | Инвариант «к моменту in-sync контент в backend» — основа гейта; не меняется |
| Гвардия in-sync при финализации выгрузки | spec.md:291 | Тот же принцип «помечать/дегидрировать только доказанно синхронизированное»; не меняется |
| Пропуск выгрузки известного неизменённого файла при ответе „не плейсхолдер“ | spec.md:355 | Правило «известен индексу + размер и mtime равны строго» переиспользуется как доказательство для конвертации |
| Локальные файлы не перезаписываются | spec.md:193 | Примитив действует только на плейсхолдеры и на деградировавшие записи с доказательством; обычные файлы не трогает |
| Признак нетрекнутой локальной правки / Обнаружение нетрекнутой локальной правки | spec.md:1391, spec.md:1407 | `ModifiedDataSize > 0` — обязательный отказ; предикат `isUntrackedLocalEdit` переиспользуется |
| Выгрузка дефидрированного плейсхолдера запрещена | spec.md:2113 | Тот же консерватизм «недоказанное состояние = отказ» |
| Walk восстанавливает stale-записи движковой эры | spec.md:2082 | Примитив не конкурирует с walk: не удаляет и не пересоздаёт записи |

Неархивированные change'ы этой ветки, чьи контракты соблюдаются без правок:
`add-fetch-worker-release-antihang` (capability `clouddrive-hydrate`, грамматика
`[progress] hydrate-tree:`) и `add-clouddrive-repair` (capability
`clouddrive-repair`).

## Capabilities

### New Capabilities

- `clouddrive-dehydrate`: контракт подкоманды `juicefs clouddrive dehydrate
  META-URL PATH [--recursive]` — аргументы и границы цели, требования к каталогу
  состояния и hub, классификация записей до изменения, маркеры
  `[progress] dehydrate-tree:`, параллельная обработка, коды выхода, предел
  отсутствия прогресса.

### Modified Capabilities

- `domain-cfapi-provider`: дельта только `## ADDED Requirements` (8 требований
  примитива дегидратации: отказ без мутаций при недоказанной синхронности,
  перечитывание состояния на эксклюзивном хендле, обновление плейсхолдера,
  снятие pin после гейтов, конвертация деградировавшей записи, верификация
  эффекта, запрет удаления и переименования, чтение состояния движка из
  CLI-процесса). Ни одно существующее требование не модифицируется и не
  удаляется.

## Impact

- Код: `pkg/cfapi/gate.go` (новый) и `pkg/cfapi/gate_test.go` (новый);
  `pkg/cfapi/cfapi.go` — только делегирование тела
  `PlaceholderStandardInfoByPath` новой функции по хендлу (поведение без
  изменений); `pkg/cfprovider/dehydrate.go`, `pkg/cfprovider/dehydrate_cli.go`,
  `pkg/cfprovider/dehydrate_test.go`, `pkg/cfprovider/dehydrate_cli_test.go`
  (новые); `pkg/cfprovider/index.go` — новая функция `OpenIndexReadOnly`
  (существующие функции без изменений) и её тест; `cmd/clouddrive.go`
  (подкоманда `dehydrate`, реальные `DehydrateOps`),
  `cmd/clouddrive_dehydrate_test.go` (новый).
- Переиспользуется без изменений: `isUntrackedLocalEdit`
  (pkg/cfprovider/freshness.go:55-57), `BackendEntry`/`backendLister`/
  `NewBackendFS` (pkg/cfprovider/placeholders.go:56-72, 385),
  `repairPathInsideRoot` (pkg/cfprovider/repair.go:246), `JournalOp`
  (pkg/cfprovider/journal.go:83), `withCloudDriveStack`
  (cmd/clouddrive.go:1461), `DefaultStateDir` (pkg/cfprovider/index.go:71),
  `cfapi.StandardInfoOfPath` (pkg/cfapi/identity.go:93). Правило
  деградации ремонта (repair.go:179-184) и строгое равенство с backend
  (`sameAsBackendEntry`, ingest.go:2008-2016) воспроизводятся в примитиве
  новыми хелперами без правки repair.go и ingest.go (design D5).
- Контракт для приложения: argv (`clouddrive dehydrate META-URL PATH
  --recursive --root <root> --state-dir <dir>` + те же `--subdir`/STS-флаги,
  что у serve) и маркеры `[progress] dehydrate-tree:` (design.md,
  «Integration Points»). Изменение приложения — отдельный change.
- Стенд (Windows 26300): живые гейты G1–G6 в tasks.md — эксклюзивный хендл
  после by-path классификации, реальный отброс данных, отказы на грязных и
  занятых целях, конвертация деградировавшей записи, отсутствие побочных
  выгрузок/удалений в логе serve, каталог состояния без изменений.
- `pkg/meta`, `pkg/fs`, `pkg/chunk`, gRPC-контракты, метасервис — не меняются.
