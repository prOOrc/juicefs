# Design: add-cfapi-dehydrate-primitive

Мотивация — proposal.md («Why»), поведенческий контракт —
specs/domain-cfapi-provider/spec.md (примитив) и
specs/clouddrive-dehydrate/spec.md (подкоманда). Здесь — как это устроено.
Все имена, помеченные `[НОВЫЙ]`, вводятся этим change; остальные существуют в
репозитории (сверены по HEAD 86c1b2ba).

## Architectural Context

**Сегодня.** Дегидрация в движке разбросана по шести точкам и всюду вызывает
`CfUpdatePlaceholder` с `CF_UPDATE_FLAG_DEHYDRATE` из процесса serve через
`osStore.Update` → `cfapi.UpdatePlaceholderByPath` (pkg/cfapi/cfapi.go:456-465,
хендл — обычный `CreateFile` GENERIC_READ|GENERIC_WRITE, :373-389):

| Точка | Флаги | Предусловие |
|---|---|---|
| `createEntry`, fallback конвертации (pkg/cfprovider/placeholders.go:315-328) | MARK_IN_SYNC\|DEHYDRATE | запись создана движком |
| `ensureDehydrated`, усыновление walk (:1068-1080) | DEHYDRATE\|MARK_IN_SYNC | freshEqual + `ModifiedDataSize == 0` |
| `revalidatePlaceholder` (pkg/cfprovider/events_apply.go:812-873) | VERIFY_IN_SYNC\|DEHYDRATE | backendNewer; pinned: unpin → Update → re-pin → гидрация |
| `commitHydrationAfterClose` (pkg/cfprovider/ingest.go:1576-1640) | DEHYDRATE\|VERIFY_IN_SYNC или DEHYDRATE\|MARK_IN_SYNC | needsResize |
| `repairAfterGuardRefusal` (:1670-1700), `finalizeDeclaredSize` (:1717-1742) | DEHYDRATE\|MARK_IN_SYNC / DEHYDRATE\|VERIFY_IN_SYNC | гвард / расхождение declared |
| `Repair` (pkg/cfprovider/repair.go:154-241) | `CfConvertToPlaceholder` DEHYDRATE\|MARK_IN_SYNC | деградировавший plain-with-holes, identity из индекса |

Команды `clouddrive dehydrate` в движке нет (cmd/clouddrive.go:407-443 — только
`pin`, `unpin`, `cleanup`, `repair`, `hydrate`). Готовые образцы: `RunHydrate`
(pkg/cfprovider/hydrate_cli.go:120-282) — границы корня, классификация
`filepath.WalkDir` до первой мутации, пул исполнителей, маркеры
`[progress] hydrate-tree:`, предел отсутствия прогресса; `Repair`
(pkg/cfprovider/repair.go) — чистая функция над `RepairOps`, классификация
деградации по атрибутам (:179-184), identity 8 байт LE из индекса (:203-205).

**Факты платформы 26300** (jfs-tmp/dehydrate-investigation/FINDINGS.md, живые
пробы 29.11–30.11 и зонд recprobe `u`):

- `CfDehydratePlaceholder` блокирует вызывающего навсегда — рукопожатие
  NOTIFY_DEHYDRATE на этой сборке не завершается (§7); примитив его не зовёт.
- `CfUpdatePlaceholder(DEHYDRATE)` требует эксклюзивный oplock-хендл:
  `CfOpenFileWithOplock` NONE/WRITE_ACCESS → E_HANDLE; EXCLUSIVE и
  EXCLUSIVE\|WRITE_ACCESS → мгновенная дегидратация (§7, «бисекция E_HANDLE»).
- Exclusive-first: NONE-oplock-открытие в том же процессе до эксклюзивного
  ломает второе (0x80070020); после гидрации эксклюзивное открытие занято до
  минут (§9).
- Но-оп платформы №2: update возвращает S_OK без отброса — интермиттентно
  (§8, §10). SUPERSEDE-плейсхолдер даёт «зомби» (№3).
- `CfUpdatePlaceholder` на plain-файле → ERROR_NOT_A_CLOUD_FILE 0x80070178
  (дефект (c) стенда); на настоящем плейсхолдере — attrs 0x20→0x400020,
  OnDiskDataSize 94→0 (дефект (d)).

**Состояние, доступное вне serve.** Persisted в каталоге состояния: индекс
`placeholders.journal` (inode→путь, pkg/cfprovider/index.go) и журнал операций
`ops.journal` (pkg/cfprovider/journal.go). Только в памяти serve: активные
выгрузки (`uploadPathLock`, `trackUpload` — ingest.go:438), регистр
`needsResize` (needsresize.go:51), реестры собственных мутаций/окон
супрессии (`markSelfEvent`, `markSelfMutation` — ingest.go:952, 1022).

**Реакция serve на чужие мутации.** Классификация close-события читает
STANDARD-состояние и для «плейсхолдер in-sync, ModifiedDataSize == 0»
завершается без действий (ingest.go:1545-1548). Сигнал удаления известного
пути решает реестр собственных мутаций; чужого он не знает — `gateReal` /
`gateUndecided` → `propagateDelete` в backend (ingest.go:2398-2414).

## Goals / Non-Goals

**Goals:**

- Один примитив: классификация цели → гейты до любой мутации → действие →
  верификация; отказ без мутаций при любом недоказанном состоянии.
- Рекурсивная дегидратация с грамматикой `hydrate-tree` и кодами выхода для
  приложения.
- Деградировавшие записи лечатся с доказательством равенства backend, а не
  вслепую.
- CLI-процесс читает состояние движка и ничего в нём не пишет.

**Non-Goals:** см. proposal.md. Главное: без remove/rename/recreate, без
перевода внутренних потребителей, без правок `Journal`, `runIngest`, walk,
fetch-пути; приложение — отдельный change.

## Component Map

| Компонент | Файл | Роль |
|---|---|---|
| Обёртки гейта | `pkg/cfapi/gate.go` `[НОВЫЙ]` | `PlaceholderStandardInfoByHandle`, `OpenDehydrateGate`, `UpdatePlaceholderDehydrate`, `IsSharingOrInUse` |
| Делегирование по хендлу | `pkg/cfapi/cfapi.go` (правка) | `PlaceholderStandardInfoByPath` = открытие запросного хендла + `PlaceholderStandardInfoByHandle` |
| Примитив | `pkg/cfprovider/dehydrate.go` `[НОВЫЙ]` | `DehydrateOps`, `DehydrateGate`, `DehydrateResult`, `Dehydrate`, `LoadPendingOpPaths`, константы |
| Пакетный запуск | `pkg/cfprovider/dehydrate_cli.go` `[НОВЫЙ]` | `RunDehydrate`, `DehydrateOptions`, `DehydrateFatal`, маркеры |
| Read-only индекс | `pkg/cfprovider/index.go` (правка) | `OpenIndexReadOnly` |
| Подкоманда | `cmd/clouddrive.go` (правка) | `dehydrate` в `Subcommands`, `cloudDriveDehydrate`, `cloudDriveDehydrateOps`, `cloudDriveDehydrateGate` |
| Тесты | `pkg/cfapi/gate_test.go`, `pkg/cfprovider/dehydrate_test.go`, `pkg/cfprovider/dehydrate_cli_test.go`, `pkg/cfprovider/index_test.go` (дополнение), `cmd/clouddrive_dehydrate_test.go` | см. tasks.md |

Не меняются: `hydrate_cli.go`, `repair.go`, `placeholders.go`,
`events_apply.go`, `ingest.go`, `journal.go`, `freshness.go`,
`identity.go`, `needsresize.go`, `cmd/clouddrive_other.go`.

## A. Классификация цели

Авторитет плейсхолдерности — STANDARD-запрос (не атрибуты: у in-sync записей
фильтр чистит спец-атрибуты, U20). «Не плейсхолдер» — определённый ответ
0x80070178 (`cfapi.StandardInfoOfPath` → `(nil, false, nil)`,
pkg/cfapi/identity.go:93-106).

| Класс | Признак | Действие | Исход / маркер |
|---|---|---|---|
| Каталог | `Lstat` → `isDir` (в обходе) | нет | не перечисляется; PATH-каталог без `--recursive` → `error code=is_directory_without_recursive` |
| Символьная ссылка / чужая reparse-запись | `REPARSE_POINT` без `RECALL_ON_DATA_ACCESS` | нет | `skip reason=not_placeholder` (без STANDARD-запроса) |
| Уже дегидратирован | плейсхолдер, размер 0 или `OnDiskDataSize == 0` | нет | `skip reason=already_dehydrated` |
| P — синхронизированный плейсхолдер | плейсхолдер, `OnDiskDataSize > 0`, размер > 0 | гейт → unpin при необходимости → Update → проверка | `file state=ok` |
| P-dirty | на гейт-хендле не in-sync или `ModifiedDataSize > 0` | нет | `failed code=not_synced` |
| P-pinned | `PinState == PINNED`, гейты пройдены | unpin на гейт-хендле → Update | `file state=ok` |
| P-чужой | identity не 8 байт или ≠ inode индекса | нет | `failed code=unknown` |
| P-неизвестный | пути нет в индексе | нет | `failed code=not_in_index` |
| P-транзит | ожидающая операция в `ops.journal` | нет | `failed code=not_synced` |
| P-занят | гейт не открывается за бюджет | нет | `failed code=busy` |
| G — деградировавший, синхронизирован | не плейсхолдер; `RECALL_ON_DATA_ACCESS` без `PINNED\|UNPINNED`; есть в индексе; строго равен backend | Convert(DEHYDRATE\|MARK_IN_SYNC) → проверка | `file state=ok` |
| G-расхождение | backend-запись отсутствует или не равна строго | нет | `failed code=backend_mismatch` |
| Hub недоступен | листинг backend вернул ошибку | нет | `failed code=hub_unavailable` |
| N — обычный файл | не плейсхолдер, без признака деградации | нет | `skip reason=not_placeholder` |
| N-выгрузка | не плейсхолдер, ожидающая выгрузка в `ops.journal` | нет | `skip reason=not_uploaded` |
| U — состояние не прочитано | иная ошибка `Lstat`/STANDARD-запроса | нет | `failed code=unknown` |

Порядок проверок для plain-записей: ожидающая выгрузка → признак деградации →
индекс. Для плейсхолдеров индекс обязателен всегда (source identity для
сверки).

```go
// degradedAttrs — признак деградации тот же, что в Repair (repair.go:179-184):
// RECALL_ON_DATA_ACCESS без pin-битов (деградация стирает pin-биты).
func degradedAttrs(attrs uint32) bool {
	return attrs&windows.FILE_ATTRIBUTE_RECALL_ON_DATA_ACCESS != 0 &&
		attrs&(fileAttrPinned|fileAttrUnpinned) == 0
}
```

## B. Гейт безопасности

Правило: **недоказанное состояние = отказ без мутаций**. Проверки выполняются
в порядке возрастания стоимости; любая неудача — возврат до первого
мутирующего вызова.

| # | Проверка | Источник | Для класса | Недоказано → |
|---|---|---|---|---|
| 1 | Путь строго внутри `--root` | `repairPathInsideRoot` | все | `error code=outside_root` |
| 2 | Запись — файл, не символическая ссылка | `Lstat` (GetFileAttributesEx) | все | skip |
| 3 | Плейсхолдерность | STANDARD по пути | все | см. таблицу A |
| 4 | Запись известна индексу, identity = inode индекса (8 байт LE) | `placeholders.journal` → `Index.LookupPath` / `Index.Path` | P, G | `not_in_index` / `unknown` |
| 5 | In-sync и `ModifiedDataSize == 0` | STANDARD **на гейт-хендле** | P | `not_synced` |
| 6 | Нет ожидающей операции по пути | `ops.journal` (только чтение) | P | `not_synced` |
| 7 | Цель не занята другим хендлом | эксклюзивный oplock-хендл открывается | P | `busy` / `open_failed` |
| 8 | Backend хранит ту же версию | листинг родителя, строгое равенство размера и mtime (сек + нс) | G | `backend_mismatch` / `hub_unavailable` |
| 9 | Запись не изменилась с классификации | повторный `Lstat`: атрибуты, размер, mtime | G | `unknown` |

Что из serve-состояния недоступно и чем закрыто:

| Состояние serve | Доступ из CLI | Чем закрыто |
|---|---|---|
| активная выгрузка (хендл чтения локального файла, ingest.go:3193-3196) | нет | проверка 7: exclusive-открытие с WRITE_ACCESS несовместимо с живым хендлом чтения → `busy`; плюс проверка 5: выгружаемый файл имеет `ModifiedDataSize > 0` |
| регистр `needsResize` (in-memory) | нет | риска отброса нет: запись in-sync без правки; расхождение declared размера лечится существующим fetch-commit |
| окна супрессии / реестр собственных мутаций | нет (запись в них невозможна) | примитив не порождает сигналов удаления/переименования; close-события после его мутаций классифицируются «in sync → ignore» (ingest.go:1545-1548) |
| `progress.ingestActive` | нет | покрытие проверками 5 и 7 |

Чтение из CLI-процесса — только чтение:

- **Индекс**: `OpenIndexReadOnly(stateDir)` `[НОВЫЙ]` — загружает
  `placeholders.journal` в память без открытия файла на append (существующий
  `NewIndex` открывает журнал на запись, index.go:95 — для CLI это лишнее).
  Отсутствие журнала → `fs.ErrNotExist`. Поиск: `LookupPath` (lower-ключ) →
  inode → `Path(ino)` — канонический путь в стиле fs (`"/a/b"`, регистр
  backend), он же — адрес записи в backend.
- **Журнал операций**: `LoadPendingOpPaths(stateDir)` `[НОВЫЙ]` — читает
  `ops.journal` через `os.Open`, разбирает `JournalOp` (формат journal.go:83-90),
  ключ — `strings.ToLower(op.Path)`; отсутствует файл → пустой набор; оборванная
  последняя строка пропускается (та же терпимость, что `Journal.load`,
  journal.go:161-200). `Journal` не инстанцируется: `NewJournal` создаёт каталог
  и открывает файл на append (journal.go:138-156).

## C. Верификация эффекта и молчаливый но-оп

Успех — только по пост-снимку **по пути** (новый запросный хендл
`PlaceholderStandardInfoByPath`, не гейт-хендл): плейсхолдер, in sync,
`OnDiskDataSize == 0`. Для конвертации дополнительно: identity равна inode
индекса, логический размер не изменился.

Но-оп платформы №2 (update вернул S_OK, данные остались): примитив закрывает
хендл, открывает новый и повторяет весь путь гейтов и обновление **один раз**.
Повторное отсутствие эффекта → `failed code=no_effect`; файл остаётся
гидратированным, pin остаётся снятым. Удаление, переименование, пересоздание
и конвертация поверх плейсхолдера не применяются (D6).

## D. Рекурсивный режим

- **Обход.** `filepath.WalkDir` от PATH в лексическом порядке, цели — только
  файлы; каталоги не мутируются (pin-состояние каталогов примитив не трогает);
  записи, которые WalkDir подал как файлы, но `Lstat` показал каталоги,
  пропускаются без строки (как в `RunHydrate`, hydrate_cli.go:174-182).
  `index` записи — её позиция в обходе, включая пропущенные. PATH, равный
  `--root`, — вне корня (`repairPathInsideRoot` строго внутри), как у hydrate.
- **Сначала классификация — потом мутации.** Весь обход и все by-path чтения
  завершаются до первой мутации; `begin files=<N> bytes=<B>` печатается по
  списку целей, затем `skip`-строки.
- **Параллельность.** Не более `Parallel` (дефолт 2) целей одновременно, по
  одной цели на исполнителя; внутри цели вызовы строго последовательны.
  Отказ цели не влияет на соседние. Печать сериализована.
- **Маркеры.** `begin`, `skip`, `progress` (по одной на завершённую цель),
  `file`, `done`, `error` — D9 и Integration Points.
- **Stall-предел.** `DehydrateStallTimeout = 60 с` без завершившейся цели →
  `error code=stall path=<PATH>`, код 1; процесс завершается — застрявший
  syscall прерывается выходом (приём `RunHydrate`/`Repair`).
- **Отмена.** `ctx` проверяется перед каждой целью; отменённый контекст —
  останов без строк `done`/`error`, код 1.
- **Коды выхода.** 0 — все цели ok или skip (включая пустой список); 1 — любой
  `state=failed`, любая `error …`, stall.

## Execution Flow

```
cloudDriveDehydrate (cmd)
  setup(c, 2); PATH = abs | join(--root, PATH)
  state-dir: --state-dir | DefaultStateDir(--volume-name)
  пусто            -> [progress] dehydrate-tree: error code=no_state_dir        (exit 1)
  OpenIndexReadOnly -> err: [progress] dehydrate-tree: error code=state_dir_unavailable (exit 1)
  LoadPendingOpPaths
  withCloudDriveStack(META-URL) -> err: error code=hub_unavailable             (exit 1)
  RunDehydrate(ctx, cloudDriveDehydrateOps{root, idx, pending, NewBackendFS(stack.fsys)}, opt)

RunDehydrate (pkg/cfprovider/dehydrate_cli.go)
  1. repairPathInsideRoot(Path, Root)      иначе error code=outside_root
  2. Lstat(Path): нет -> not_found; каталог без Recursive -> is_directory_without_recursive
  3. Классификация: filepath.WalkDir, файлы; по пути — Lstat + StandardInfo
       skip-lines / classify-failed / список целей (index = позиция в обходе)
  4. begin files=<N> bytes=<B>; skip-строки; classify-failed как file state=failed code=unknown
  5. Пул Parallel исполнителей: Dehydrate(ops, target) на цель
       по завершении: progress index= done= size= ; file index= state=ok|failed
  6. Цикл ожидания: allDone -> done-строка (код 0|1); ctx.Done -> код 1 без итога;
       Stall без завершившейся цели -> error code=stall (код 1)

Dehydrate (pkg/cfprovider/dehydrate.go), класс P (плейсхолдер)
  for attempt in 1..DehydrateUpdateAttempts:
    gate := openGateWithRetry (busy-бюджет 10 x 3 с)
    snap := gate.Snapshot()                     -- STANDARD на гейт-хендле
    identity == inode индекса (8 байт LE)        иначе unknown
    in sync && ModifiedDataSize == 0             иначе not_synced
    HasPendingOp(fsPath)                         иначе not_synced
    if PinState == PINNED: gate.SetUnpinned()    иначе unpin_failed
    gate.UpdateDehydrate()                       иначе update_failed
    gate.Close()
    post := StandardInfo(path): in sync && OnDisk == 0 -> ok
  no_effect

Dehydrate (pkg/cfprovider/dehydrate.go), класс G (деградировавший)
  Lstat(path) == наблюдение классификации       иначе unknown
  be := backendEntry(fsPath)  [листинг родителя, кэш на прогон]
       ошибка -> hub_unavailable; нет -> backend_mismatch; не строго равен -> backend_mismatch
  Lstat(path) == наблюдение классификации (повторно, сразу перед мутацией)  иначе unknown
  Convert(path, LE64(inode индекса), ConvertFlagDehydrate|ConvertFlagMarkInSync)   иначе convert_failed
  пост-снимок: плейсхолдер, in sync, OnDisk == 0, identity == inode, размер тот же  иначе verify_failed

Общий шаг Dehydrate, до гейтов (D11, стык без реализации)
  ops реализует dehydrateBlocker и Blocked(fsPath) -> failed code=<reason>, операции цели не вызываются
```

## Decisions & Rationale

### D1. Примитив — чистая функция над `DehydrateOps` в `pkg/cfprovider`

Как `Repair` над `RepairOps` и `RunHydrate` над `HydrateOps`: логика
тестируется на фейках без `cldapi.dll` (инвариант «Движок проверяется без
CfAPI»). Альтернатива — реализовать в `placeholderStore`/`osStore` (совет
explorer'а «тестируемая через fakeStore») отклонена: `placeholderStore`
(placeholders.go:75-143) не имеет гейт-хендла, индекса, backend-листинга и
raw-атрибутов, а его расширение затронуло бы все существующие фейки.

```go
// DehydrateOps — операции примитива дегидратации (точка подмены в тестах;
// реальная реализация — cloudDriveDehydrateOps в cmd/clouddrive.go).
type DehydrateOps interface {
	// Lstat — атрибуты (GetFileAttributesEx), логический размер, mtime и тип
	// записи без открытия файла (FILE_READ_ATTRIBUTES проходит и на
	// деградировавшей записи).
	Lstat(path string) (attrs uint32, size int64, mtime time.Time, isDir bool, err error)
	// StandardInfo — STANDARD-запрос по пути; определённое «не плейсхолдер»
	// даёт (nil, false, nil) (семантика cfapi.StandardInfoOfPath).
	StandardInfo(path string) (info *cfapi.CFPlaceholderStandardInfo, isPlaceholder bool, err error)
	// LookupIndex — inode и канонический путь (стиль fs) записи индекса;
	// ok == false — записи нет, err — индекс недоступен.
	LookupIndex(path string) (ino uint64, fsPath string, ok bool, err error)
	// HasPendingOp — журнал операций содержит неисполненную операцию по пути.
	HasPendingOp(fsPath string) bool
	// BackendList — листинг каталога backend (совпадает с backendLister,
	// placeholders.go:68-72: реализация — cfprovider.NewBackendFS).
	BackendList(ctx context.Context, dir string) ([]BackendEntry, error)
	// OpenGate — эксклюзивный oplock-хендл цели (EXCLUSIVE|WRITE_ACCESS).
	OpenGate(path string) (DehydrateGate, error)
	// Convert — CfConvertToPlaceholder по пути (файлы).
	Convert(path string, identity []byte, flags uint32) error
}

// DehydrateGate — диапазон жизни одного открытия цели: чтение состояния,
// снятие pin и обновление выполняются на одном хендле.
type DehydrateGate interface {
	Snapshot() (*cfapi.CFPlaceholderStandardInfo, error)
	SetUnpinned() error
	UpdateDehydrate() error
	Close()
}

// DehydrateTarget — цель из классификации: путь, класс (placeholder | degraded)
// и наблюдение по пути (атрибуты, размер, mtime, fs-путь от корня); inode и
// канонический путь записи индекса примитив перечитывает сам через
// DehydrateOps.LookupIndex — авторитетно состояние на момент мутации.
// DehydrateResult — исход: DehydrateOk | DehydrateSkipDehydrated |
// DehydrateSkipNotPlaceholder | DehydrateSkipNotUploaded | DehydrateFailed,
// Code — причина отказа, Size — логический размер цели.
func Dehydrate(ctx context.Context, ops DehydrateOps, target DehydrateTarget) DehydrateResult
```

### D2. Эксклюзивный oplock-хендл — все чтения и мутации плейсхолдера на нём

`CfOpenFileWithOplock(EXCLUSIVE|WRITE_ACCESS)` (flags 0x3) — единственный
открытый хендл цели в процессе на время попытки. Причины: (1) бисекция E_HANDLE
— update с DEHYDRATE на иных хендлах не работает из чужого процесса; (2) TOCTOU
— пока хендл держится, конфликтующие открытия других процессов блокируются
разрывом oplock, поэтому значения, прочитанные `Snapshot`, действуют в момент
`UpdateDehydrate`; (3) рабочие рецепты приложения и зонда используют ровно этот
набор. Занятость (ERROR_SHARING_VIOLATION 32, ERROR_CLOUD_FILE_IN_USE 391) —
повтор до `DehydrateGateAttempts` (10) с паузой `DehydrateGateDelay` (3 с):
после гидрации exclusive-открытие занято до минут. Иные ошибки повтора не
получают.

Альтернатива «`UpdatePlaceholderByPath` (обычный CreateFile RW)» — работает
только из процесса serve (провайдера), из CLI на 26300 даёт E_HANDLE.

### D3. Флаги `DEHYDRATE|MARK_IN_SYNC`, без метаданных и диапазонов

Единственная комбинация, доказанная на стенде из чужого процесса (дефект (d),
recprobe `u`, приложение). `MARK_IN_SYNC` здесь не «присваивает»
синхронность: гейт уже доказал in-sync и `ModifiedDataSize == 0` на том же
хендле. `VERIFY_IN_SYNC` (как в `revalidatePlaceholder`) на эксклюзивном
хендле из чужого процесса не проверялся — Open Question O1.

### D4. Доказательство синхронности: аттестация фильтра для P, hub для G

- **P (настоящий плейсхолдер).** In-sync ставится движком только после
  подтверждённого `Flush` (ingest.go:3175-3179, спека «Гвардия in-sync при
  финализации выгрузки»), `ModifiedDataSize` отслеживает грязные байты вопреки
  залипшему in-sync (спека «Признак нетрекнутой локальной правки»). Этого
  достаточно и для существующих решений движка без обращения к backend:
  классификация close-события (ingest.go:1545-1548) и ACK NOTIFY_DEHYDRATE
  (pkg/cfapi/operations.go:234-250). Листинг backend на плейсхолдер не
  выполняется — сетевого round-trip на файл нет.
- **G (деградировавшая запись).** Плейсхолдерности и in-sync нет, грязные
  байты не отслеживаются — единственное доказательство та же запись backend.
  Берётся правило движка «известен + размер и mtime равны строго»
  (`sameAsBackendEntry`, ingest.go:2008-2016) — консервативнее допуска
  `freshMtimeSlack`. Листинг родительского каталога кэшируется на прогон:
  один вызов на каталог.

Отклонено — требовать равенства с backend и для P (черновой вариант): после
выгрузки изменённого плейсхолдера backend-запись получает mtime движка meta, а
не локальной записи: `runIngest` вызывает только `Pwrite`/`Truncate`/`Flush`
(ingest.go:3126-3179) и mtime не выставляет (вызовов `Utime`/`Utime2` в
`pkg/cfprovider` нет), mtime записи ставит `Truncate` движка meta при
изменении длины (redis.go:1345-1351, sql.go:1754-1759), а плейсхолдер хранит
локальное время правки. Поэтому `sameVersionStrict` дал бы ложные
`backend_mismatch` на каждом файле, изменённом и выгруженном с этой машины.
Защиту данных это не добавляло: in-sync без правки отбрасывает только уже
синхронизированный контент.

```go
// sameVersionStrict — строгое равенство версии записи backend (размер,
// секунды и наносекунды mtime), как sameAsBackendEntry (ingest.go:2008).
func sameVersionStrict(size int64, mtime time.Time, be BackendEntry) bool {
	return !be.IsDir && size == be.Size &&
		mtime.Unix() == be.MtimeSec && uint32(mtime.Nanosecond()) == be.MtimeNsec
}
```

### D5. Общие проверки безопасности — переиспользование, а не миграция

Примитив напрямую использует `isUntrackedLocalEdit` (freshness.go:55-57) и
`repairPathInsideRoot` (repair.go:246). Правило деградации и строгое равенство
воспроизведены хелперами `degradedAttrs`/`sameVersionStrict` в новом файле:
правка `repair.go`/`ingest.go` ради выделения общего кода конфликтует с
параллельными change'ами (fix-cfapi-replay-idempotency владеет `runIngest`).
Внутренние потребители (`ensureDehydrated`, `commitHydrationAfterClose`,
`revalidatePlaceholder`, `Repair`) не переводятся: они выполняются в serve с
окнами супрессии и другим типом хендла, а миграция — риск без изменения
поведения. Возможный follow-up — Open Question O3.

### D6. Но-оп: один повтор, затем честный отказ; без recreate

R-RN приложения («temp-плейсхолдер + rename поверх цели») и remove+createEntry
в примитив движка не переносятся. Оба порождают для старой записи сигнал
удаления; `deletePlaceholderCore` решает по реестру собственных мутаций serve,
а чужую мутацию трактует как реальное удаление и передаёт в backend
(ingest.go:2398-2414, `propagateDelete`). «Remote не удаляется» было
проверено 29.11 на e427ee1d — до ветки CLOSE_COMPLETION-Deleted
(handleCloseCompletionDeleted). Но-оп оставляет данные на месте, поэтому отказ
`no_effect` безопасен; повтор на новом хендле покрывает транзиентный случай.

### D7. Деградировшая запись — без гейт-хендла

На деградировавшей записи `CfOpenFileWithOplock` и `CreateFile GENERIC_READ`
висят, проходит только `FILE_READ_ATTRIBUTES` (repair.go:20-39, proposal
add-clouddrive-repair). Поэтому класс G не открывает гейт: конвертация идёт
`ConvertToPlaceholderByPath` (как `Repair`), а зависание покрывает предел
отсутствия прогресса. TOCTOU для G закрыт повторным `Lstat` перед конвертацией
и строгим равенством с backend.

### D8. CLI: обязательный META-URL, стек up-front, fail-closed

`dehydrate META-URL PATH [--recursive]` — стек тот же, что у `ls`/`hash`/`rm`
(`withCloudDriveStack`, cmd/clouddrive.go:1461-1472; флаги `--subdir` и STS —
родительские). Отклонённое точное зеркало `hydrate` без META-URL: для класса G
нет иного доказательства, а правило владельца сильнее симметрии. Решение
оркестратора: hub недоступен → `error code=hub_unavailable`, код 1, ни одна
цель не мутируется. Листинг на плейсхолдеры не тратится (D4). Альтернатива
«ленивое подключение к hub» отклонена: up-front даёт один детерминированный
fail-closed исход вместо пофайловых.

### D9. Грамматика и исходы

Префикс `[progress] dehydrate-tree: ` (не пересекается с семейством serve
`[progress] hydrate:`, с `hydrate-tree:` и `repair:`). Два класса исходов без
мутаций: `skip` — запись не является целью (код выхода не портит), `failed` —
цель есть запись движка, но безопасность не доказана или платформа не
выполнила (код выхода 1). Закрытые перечни:

- skip: `already_dehydrated`, `not_placeholder`, `not_uploaded`;
- failed: `not_in_index`, `not_synced`, `backend_mismatch`, `hub_unavailable`,
  `unknown`, `busy`, `open_failed`, `unpin_failed`, `update_failed`,
  `no_effect`, `convert_failed`, `verify_failed`;
- error (команда): `outside_root`, `not_found`, `is_directory_without_recursive`,
  `walk_failed`, `no_state_dir`, `state_dir_unavailable`, `hub_unavailable`,
  `stall`.

Поздние skip-исходы примитива (дрейф состояния цели после классификации —
например, цель дегидратирована параллельным процессом до её обработки)
печатаются строкой `skip index=<i> reason=<причина>` с реальной причиной,
входят в `skipped=` итоговой строки и код выхода не портят: данных на диске
нет — задача дегидратации для записи исчерпана. Строка `progress` для такой
цели не печатается (обработки не было).

### D10. Бюджеты

`DefaultDehydrateParallel = 2`, `DehydrateStallTimeout = 60 с` (у hydrate 2 мин
из-за передачи данных; здесь вызовы локальные плюс busy-бюджет 27 с),
`DehydrateGateAttempts = 10`, `DehydrateGateDelay = 3 с` (бюджет приложения,
E2E 30.11), `DehydrateUpdateAttempts = 2`.

### D11. Расширяемое место под маркер «битого» плейсхолдера

Change fix-cfapi-fetch-fail-fast проектирует persistent-маркер плейсхолдера,
чья гидрация сломана. Пока маркера нет, вводится только стык: если `ops`
удовлетворяет необязательному интерфейсу, примитив отказывает для
помеченного пути до любой мутации. Место проверки — начало `Dehydrate`, до
гейтов: при `blocked` примитив возвращает отказ `failed` с кодом `reason` без
вызовов операций цели. Перечень кодов D9 этим change не расширяется: код для
маркера битого плейсхолдера введёт fix-cfapi-fetch-fail-fast вместе с
реализацией стыка. В этом change стык проведён сквозь обёртку прогона:
`RunDehydrate` заворачивает ops в `backendListCache`, у обёртки есть
делегирующий `Blocked`, поэтому assertion в `Dehydrate` видит блокер
внутренних ops; сквозное покрытие моделью блокера —
`TestRunDehydrateBlockerRefusedThroughWrapper`; production-реализацию
(чтение маркера) подключит кодер change fix-cfapi-fetch-fail-fast.
`fsPath` на момент проверки — путь, выведенный классификацией от корня
(регистр как на диске), а не канонический путь индекса: реализация блокера
ОБЯЗАНА сравнивать путь регистронезависимо (Windows-семантика) и вносит это
в группу 9 своего change.

```go
// dehydrateBlocker — необязательный стык: источник запрета дегидратации по
// пути (например, persistent-маркер битого плейсхолдера). Реализации пока нет.
type dehydrateBlocker interface {
	Blocked(fsPath string) (reason string, blocked bool)
}
```

## Invariants

- **I1.** Ни одна мутация цели не выполняется, пока все проверки класса не
  прошли. Мутирующие вызовы только четыре: `SetUnpinned`, `UpdateDehydrate`,
  `Convert` (и `Close` гейта).
- **I2.** `MARK_IN_SYNC` применяется только к записи, доказанно in-sync с
  `ModifiedDataSize == 0` на том же хендле (P), либо строго равной backend (G).
- **I3.** Примитив не удаляет, не переименовывает и не создаёт записи: в
  `DehydrateOps` нет соответствующих методов.
- **I4.** `CfDehydratePlaceholder`, `CfRevertPlaceholder`,
  `CfCreatePlaceholders`, `CfHydratePlaceholder` в примитиве не вызываются.
- **I5.** CLI-процесс не пишет в каталог состояния: индекс открыт только на
  чтение, `ops.journal` читается через `os.Open`.
- **I6.** Успех (`state=ok`) печатается только после пост-снимка по пути с
  `OnDiskDataSize == 0` (и in sync).
- **I7.** Для класса P листинг backend не выполняется; для класса G — не более
  одного листинга на каталог за прогон.
- **I8.** Один поток печати: строки маркеров сериализованы (`dehydrateOut`
  с мьютексом, как `hydrateOut`), `path=` — последний ключ, значение занимает
  остаток строки.
- **I9.** Существующие пути serve (walk, ingest, events, repair, hydrate) не
  изменяются ни строкой кода, кроме делегирования
  `PlaceholderStandardInfoByPath` без изменения поведения.
- **I10.** Fail-closed: любая неопределённость (ошибка чтения состояния, hub
  недоступен, identity не доказана, цель изменилась) — исход с явной причиной
  и кодом выхода 1.

## Integration Points

### Приложение agio Drive (потребитель; отдельный change в репозитории приложения)

Вызов — короткоживущий дочерний процесс движка, как `runHydrateTree`
(pkg/v3/folder_hydrate_windows.go:182-217 приложения):

```
<engine> clouddrive dehydrate <MetaURL> <dir> --recursive --root <root> --state-dir <stateDir>
          [--subdir <subdir>] [--sts-enabled ...]
```

- `MetaURL` — тот же, что передаётся в `clouddrive serve` (EngineSpec.MetaURL
  приложения); `--root`, `--state-dir`, `--subdir`, STS-флаги — те же, что у
  serve. Для одиночного файла — путь файла без `--recursive`.
- stdout — только маркеры; диагностика — через логгер движка в stderr. Маркеры
  ищутся по вхождению префикса (как `parseHydrateTreeLine`,
  folder_hydrate_windows.go:29-70): `[progress] dehydrate-tree: `.
- Отмены IPC нет: завершение дочернего процесса = остановка (движок печатает
  `error code=stall` при зависании, 60 с).

Грамматика (те же ключи, что у `hydrate-tree`; `path=` — остаток строки):

```
[progress] dehydrate-tree: begin files=<N> bytes=<B> path=<PATH>
[progress] dehydrate-tree: skip index=<i> reason=<already_dehydrated|not_placeholder|not_uploaded> path=<FILE>
[progress] dehydrate-tree: progress index=<i> done=<D> size=<S> path=<FILE>
[progress] dehydrate-tree: file index=<i> state=ok size=<S> path=<FILE>
[progress] dehydrate-tree: file index=<i> state=failed code=<CODE> size=<S> path=<FILE>
[progress] dehydrate-tree: done files=<N> ok=<A> skipped=<K> failed=<F> bytes=<B> path=<PATH>
[progress] dehydrate-tree: error code=<CODE> path=<PATH>
```

- `files`/`bytes` — по списку целей (что предстоит дегидратировать);
  `done=<D>` в `progress` — сумма логических размеров обработанных целей.
- `skipped` — записи, пропущенные при классификации, плюс цели, пропущенные
  при обработке (поздний skip после `begin` — строка `skip` без
  `progress`/`file` этой цели); равенства `files = ok + skipped + failed`
  нет (пример: `done files=1 ok=1 skipped=0 failed=1`).
- Коды выхода: 0 — все цели ok или skip; 1 — есть `state=failed`, `error …`,
  stall, usage.
- Решение принимает последняя строка `done`/`error` (как у hydrate-tree):
  `done … failed=0` — успех, даже при ненулевом коде процесса.

Построчные исходы и их смысл для UI:

| Исход | Смысл | Рекомендация пользователю |
|---|---|---|
| `skip reason=already_dehydrated` | данных на диске нет | — |
| `skip reason=not_placeholder` | обычный файл, облачной копии нет | — |
| `skip reason=not_uploaded` | выгрузка ожидает hub | дождаться синхронизации |
| `failed code=not_synced` | есть незагруженные правки | дождаться выгрузки, повторить |
| `failed code=busy` | файл открыт другим процессом | закрыть файл, повторить |
| `failed code=backend_mismatch` | деградировавшая запись расходится с backend | `clouddrive repair` (отбрасывает без доказательства) |
| `failed code=hub_unavailable` | hub недоступен | повторить позже |
| `failed code=no_effect` | платформа не отбросила данные | повторить позже |
| `failed code=not_in_index` / `unknown` / `open_failed` / `unpin_failed` / `update_failed` / `convert_failed` / `verify_failed` | состояние не доказано либо отказ платформы | повторить; при повторе — диагностика |

### Реальные операции (cmd/clouddrive.go)

```go
// cloudDriveDehydrateOps — реальные DehydrateOps.
type cloudDriveDehydrateOps struct {
	root    string
	idx     *cfprovider.Index        // OpenIndexReadOnly
	pending map[string]bool          // LoadPendingOpPaths
	backend backendLister            // cfprovider.NewBackendFS(stack.fsys)
}

// cloudDriveDehydrateGate — DehydrateGate над хендлом cfapi.OpenDehydrateGate.
type cloudDriveDehydrateGate struct{ h syscall.Handle }
```

- `Lstat` — `GetFileAttributesEx`, как `cloudDriveRepairOps.Lstat`
  (cmd/clouddrive.go:826-837), плюс `mtime` из `fd.LastWriteTime`.
- `StandardInfo` — `cfapi.StandardInfoOfPath`.
- `LookupIndex` — `"/" + filepath.ToSlash(filepath.Rel(root, path))` →
  `idx.LookupPath` → `idx.Path` (как `cloudDriveRepairOps.Lookup`, :845-870).
- `OpenGate` → `cfapi.OpenDehydrateGate`; `Snapshot` →
  `cfapi.PlaceholderStandardInfoByHandle`; `SetUnpinned` →
  `cfapi.CfSetPinState(h, cfapi.PinStateUnpinned, cfapi.SetPinFlagNone, 0)`;
  `UpdateDehydrate` → `cfapi.UpdatePlaceholderDehydrate(h,
  cfapi.UpdateFlagDehydrate|cfapi.UpdateFlagMarkInSync)`.
- `Convert` — `cfapi.ConvertToPlaceholderByPath(path, false, identity, flags)`.

### pkg/cfapi/gate.go `[НОВЫЙ]`

```go
// PlaceholderStandardInfoByHandle — CF_PLACEHOLDER_STANDARD_INFO на переданном
// хендле (буфер с запасом под хвост FileIdentity — как PlaceholderStandardInfoByPath).
func PlaceholderStandardInfoByHandle(h syscall.Handle) (*CFPlaceholderStandardInfo, error)

// OpenDehydrateGate — CfOpenFileWithOplock(EXCLUSIVE|WRITE_ACCESS).
func OpenDehydrateGate(path string) (syscall.Handle, error)

// UpdatePlaceholderDehydrate — CfUpdatePlaceholder(h, nil, nil, 0, nil, 0, flags, nil, 0).
func UpdatePlaceholderDehydrate(h syscall.Handle, updateFlags uint32) error

// IsSharingOrInUse — HRESULT_FROM_WIN32(ERROR_SHARING_VIOLATION=32) или
// HRESULT_FROM_WIN32(ERROR_CLOUD_FILE_IN_USE=391): цель занята другим хендлом.
func IsSharingOrInUse(err error) bool
```

`PlaceholderStandardInfoByPath` (pkg/cfapi/cfapi.go:475-496) после правки =
`openPlaceholderQueryHandle` + `PlaceholderStandardInfoByHandle`; тело чтения
буфера существует в одном экземпляре.

## Risks / Trade-offs

| Риск | Митигация |
|---|---|
| Exclusive-first: by-path STANDARD-запрос перед эксклюзивным открытием может ломать второе (проверено только для NONE-oplock, не для CreateFile FILE_READ_ATTRIBUTES) | Стенд-гейт G1 до приёмки; contingency — классификация только по `GetFileAttributesEx`, полная классификация на гейт-хендле (вариант B); юниты от этого не меняются |
| Busy-окно после гидрации: до 27 с на файл, затем `busy` | Осознанный бюджет (как у приложения); повторный запуск; документ в Integration Points |
| G строго равен backend, без допуска: расхождение mtime у деградировавшего возможно только после локальной правки (в том числе уже выгруженной), после правки записи с другой машины (запись backend новее либо отсутствует) либо при неполном событийном прошлом. Основание: плейсхолдер от walk хранит mtime записи backend (`createEntry`, placeholders.go:288/308); плейсхолдер от `recreateUploaded` — локальное время правки (ingest.go:3434-3436); выгрузка mtime записи backend не выставляет — его ставит движок meta в `Truncate` (redis.go:1345-1351, sql.go:1754-1759) | Всё, что не равно строго, — не доказано: остаются `failed code=backend_mismatch`; лечение — `repair` (решение владельца, отброс без доказательства) |
| `CfOpenFileWithOplock`/`ConvertToPlaceholderByPath` зависает на деградировавшей записи | Гейт для G не открывается (D7); зависание покрывает `error code=stall`, процесс завершается |
| Но-оп платформы №2 повторяется и на втором хендле | `failed code=no_effect`, данные не тронуты; повторный запуск |
| R-RN приложения на движке HEAD: сигнал удаления известного пути → `propagateDelete` | В примитив не перенесён (D6); риск вынесен оркестратору для app-стороны |
| Второй meta-сеанс CLI (стек как у `ls`) | Та же цена, что у существующих команд; только meta-листинг |
| Каталог состояния открыт вторым процессом | Индекс — только чтение (`OpenIndexReadOnly`), append-хендлов CLI не держит |
| Ложный `unknown` при STANDARD sharing violation (файл открыт без совместного доступа) | Явная причина в строке; повторный запуск |
| Слепая зона: `ModifiedDataSize == 0` при сломанном трекинге грязных байтов | Независимая защита — exclusive-гейт: активная выгрузка держит хендл чтения → `busy` |

## Migration Plan

Миграции нет: новая подкоманда и новый файл, существующие пути не меняются.
Откат — удалить подкоманду; состояние backend и каталога состояния не затронуто.
Включение в приложение — отдельным change после стенд-гейтов G1–G6.

## Open Questions

- **O1.** Заменить ли `MARK_IN_SYNC` на `VERIFY_IN_SYNC` на эксклюзивном
  хендле (атомарная аттестация фильтром): нужна живая проба на 26300; спеку,
  подход и задачи не меняет.
- **O2.** Значение `DehydrateStallTimeout` (60 с) — уточнить после стендов.
- **O3.** Перевод внутренних потребителей (`ensureDehydrated`, fetch-commit) на
  общий примитив — отдельный change.
- **O4.** Использовать ли `OpenIndexReadOnly` в `status`/`repair` — отдельный
  change.

## Стенд-гейты

Условия прогонов: Windows 26300, живой serve приложения, sync root — в исключении
Defender real-time protection (иначе каждое data-открытие даёт AV-stall ~121 с —
корень, доказанный 19.12, change `fix-cfapi-av-scan-stall`); CLI — тот же
двоичный файл, что serve, с теми `--root`/`--state-dir`/META-URL. Скрипты прогонов —
`Temp\jfs-build\gates-dehydrate-g1g2.ps1`, `gates-dehydrate-g3g4.ps1`,
`journal-attrib.ps1`, `journal-attrib2.ps1` (стенд, вне репозитория).

| Гейт | Исход (линия 311d27d4, 19.12 06:34–07:08) | Исход (integration-сборка) |
|---|---|---|
| G1 exclusive после by-path | PASS: гидратированный in-sync плейсхолдер прочитан приложением (16 МиБ, 41 мс) → `file index=0 state=ok` | — |
| G2 реальный отброс | PASS: до — `placeholder, hydrated (in-sync)`, alloc == размер; после — `dehydrated (in-sync)`, RECALL_ON_DATA_ACCESS, alloc 0; чтение открыло окно агрегатора для inode (FETCH), SHA-256 == исходнику; `hash` совпал | — |
| G3 отказы без мутаций | PASS: a1 открытый writer → `failed code=busy`, данные на месте; a2 читатель без совместного доступа → `busy` за 30 с, данные на месте; a3 свежий plain → `skip reason=not_placeholder`, код 0; a5 правка в месте БЕЗ усечения (файл остаётся плейсхолдером, 192 МиБ, T+3 с после close, выгрузка идёт) → `failed code=not_synced`, данные на месте. Дополнение a4: rewrite С усечением — платформа превращает запись в plain (serve: `not-a-cloud-file gate … -> upload`), CLI отвечает `skip reason=not_placeholder`, данные на месте, правка выгружена | — |
| G4 рекурсия | PASS: каталог из 10 записей (3 гидратированных в подкаталоге, 5 дегидрированных, 1 pinned+гидратированный, 1 plain с открытым writer) → `done files=4 ok=4 skipped=6 failed=0`, код 0; pinned снят (UNPINNED) и дегидрирован; повторный прогон — 10× `already_dehydrated` | — |
| G5 деградировавшая запись | не выполнялся: нужен kill serve в транзите гидрации — совмещён с заменой движка | — |
| G6 нет побочных эффектов | PASS: `placeholders.journal` (размер, mtime, содержимое) и `ops.journal` не изменены ни через один прогон (снимки содержимого до/после; контрольные интервалы без CLI — тоже без изменений); лог serve за окно прогонов — без повторных `uploaded`, без `delete … outcome=propagated`, без отказов FETCH | — |

Наблюдения стенда (вне критериев гейтов):

- Новые файлы после выгрузки сразу дегидратированы (auto-dehydrate serve); для
  «гидратированного» предусловия используется `clouddrive hydrate`.
- `pin` дегидрированного плейсхолдера ставит PINNED без гидратации (данные на диск
  не пишутся) — pinned+дегидрированный классифицируется как `already_dehydrated`
  (пропуск, pin не трогается); pinned+гидратированный — unpin на гейт-хендле и
  дегидратация (`state=ok`).
- После правки существующего плейсхолдера serve держит запись занятой (Restart
  Manager: pid serve) ≥ 10 минут → `dehydrate` отвечает `busy`. Вероятная причина
  (анализ кода, проверяется на integration-сборке) — незакрытый protected-хендл
  `CfOpenFileWithOplock` в `SetInSyncStateByPath` (закрывается только
  `CfCloseHandle`); правка — change `fix-cfapi-av-scan-stall`.
- `clouddrive status` не печатает `OnDiskDataSize` отдельной строкой — размер
  данных на диске снят пробой выделения (`alloc=`) той же записи.
