# Design: fix-cfapi-av-scan-stall

## Architectural Context

Линия `311d27d4`; порядок влития — `add-cfapi-dehydrate-primitive` →
`fix-cfapi-dehydrate-lazy-open` → этот change. Действующие компоненты (проверено
по коду worktree):

- `pkg/cfapi` — биндинг cldapi.dll: `procCfOpenFileWithOplock`
  (cfapi.go:56), `CfOpenFileWithOplock` (operations.go:273), обёртки
  `SetInSyncStateByPath` (:422-434), `SetPinStateByPath` (:457-469),
  `HydrateRangeByPath` (:478-490) — все «закрывают» защищённый хендл через
  `windows.CloseHandle`; гейт дегидратации `OpenDehydrateGate` (gate.go:77-83).
- `pkg/cfprovider/fetch.go` — `serveFetchJob` (:484-790): приём джобы, сеанс
  явной гидратации `p.hydration.lookup(job.FileKey, job.RequiredOffset)` (:567),
  ответ фильтру `p.store.TransferData` (:720), терминальная запись (:729-763).
- `pkg/cfprovider/fetch_diagnostics.go` — `fetchDiag`, `fetchTerm`
  (`hresult`, `hrFail`), `fetchInitiatorOf`, `fetchJobText`, `logFetchJob`,
  константа `hresultCancelResponseRejected = 0x8007018e` (:48), запись
  `FETCH_CANCEL_REJECTED` (:249-253).
- `pkg/cfprovider/progress.go` — маркеры `[progress] hydrate:` /
  `[progress] ingest:` / `[progress] queue:`: `formatProgress`, эмиссия
  `logger.Info`, контракт «фиксированный порядок ключей, key=value через пробел,
  без путей и кавычек».
- `pkg/cfprovider/hydration.go` — `defaultHydrateRange` (:504-516):
  `CfOpenFileWithOplock` → `CfHydratePlaceholder` → `windows.CloseHandle`.
- `pkg/cfprovider/dehydrate.go`, `hydrate_cli.go` (`RunHydrate`, `HydrateChunk`
  8 МиБ), `repair.go` (`RepairOps`, `repairPathInsideRoot`, `RepairResult.Line`
  — образец строки-итога `[progress] repair: …`), `broken_cli.go`
  (`BrokenStatusLine` — образец строки состояния для `status`).
- `cmd/clouddrive.go` — `cloudDriveStatus` (:684-751), `cloudDriveStatusPath`
  (:757-848), `cloudDriveRepair` (:1004-1054), `cloudDriveHydrateOps` (:1064),
  `cloudDriveHash` (:1977-2019: SHA-256 файла backend через `fsys.Open`/`Pread`),
  `cloudDriveDehydrateOps` (:1248), `cloudDriveDehydrateGate` (:1366-1393),
  `currentUserSIDStr` (:2251); прометея в cmd нет (:1608).
- Follow-up-1 (свой worktree, коммит fbb5a924): требование «Примитив
  дегидратации перечитывает состояние на эксклюзивном хендле» и его сценарий
  «Закрытие гейта» предписывают kernel `CloseHandle` и запрет `CfCloseHandle`
  (design.md D2, gate.go:87-91).
- Итерация 3 (дерево `9afb487c`; гидратация требования «весь файл» — V2 change
  `fix-cfapi-write-cold-placeholder` — влита в линию). Строки — по этому
  дереву:
  - `pkg/cfprovider/avstall.go` — `avScanSeen` (:94-99), `avScanClassify`
    (:116-127), `avScanWatch` (:146-156), `noteAVScan` (:226-285), `evictSeen`
    (:301-319), `reset` (:323-332), `avScanStallText` (:351-354).
  - `pkg/cfprovider/fetch.go` — `serveFetchJob` (:496-894): постановка задачи
    V2 (:821-824), наблюдение детектора (:831-833); `startFetchPool`
    (:123-192; `startWholeFileHydrators` :186).
  - `pkg/cfprovider/fetch_wholefile.go` — `wholeFileSettlePoll` (:49),
    `wholeFileSettleMax` (:54), `scheduleWholeFileHydration` (:105-129),
    `wholeFileOnDisk` (:199-205), `runWholeFileHydrate` (:213-232; ветка
    `result=err` :227-230), `fetchWholeFileDropText` (:250-252).
  - `pkg/cfprovider/provider.go` — `wholeFileCh` (:117), `clock ingestClock`
    (:204), `avScan *avScanWatch` (:286), `Start` (:772; `p.avScan.reset()`
    :828), `Stop` (:875; закрытие `p.stop` :893-896, `awaitWorkers` :898).
  - `pkg/cfprovider/ingest.go` — `ingestTimer` (:392-396), `ingestClock`
    (:413-416); `pkg/cfprovider/placeholders.go` — `StandardInfoOf` (:138),
    `StatOf` (:142), `osStore.StandardInfoOf` (:569-571).
  - Тестовый харнесс: `fakeClock` (ingest_test.go:642-671),
    `newFetchTestProvider` (fetch_test.go:137-152), `fetchJob` (:124-133),
    `fakeStore.StandardInfoOf` (placeholders_test.go:382-401),
    `standardOfCallsSnapshot` (fetch_onthefly_test.go:86-90), `wholeFileJob` /
    `wholeFileStoreSet` / `wholeFileOnDiskSet` (fetch_wholefile_test.go:51-81).

## Root Cause (факты стенда F22–F27)

| Условие | Холодный серверный плейсхолдер | Update-дегидрированный |
|---|---|---|
| Defender RTP активен на root | open 120.5–121.3 с, каждое открытие (5/5 файлов; движки exp3/exp2/line; регистрации Progressive+0x2, +0xE, Partial+0, 0xA) | open ~121 с |
| Путь sync root в `ExclusionPath` | open 11 мс, чтение 64 КиБ 0.8 с, alloc=0 | open 11–12 мс, 3/3; self-recall 0/3 |

Уточнение итерации 2 (стенд 2026-12-19, Defender исключён): тот же stall
воспроизводится без антивируса — при открытии холодного файла на запись и при
создании секции после `FILE_FLAG_SEQUENTIAL_SCAN` (60–121 с, ошибка, `alloc=0`).
Причина — не Defender, а требование платформы «весь файл», не удовлетворённое на
диске; антивирус — самый частый инициатор того же требования. Классификация,
тексты записи и runbook уточнены в разделе «Итерация 2».

Механизм (F22, по трассе): AV-скан при открытии → cldflt требует ВЕСЬ файл
(`RequiredLength == FileSize`, инициатор — opener, через ~1,5 с) → движок
отдаёт < 1,5 с (`status=0x0 hresult=0x0`) → при `STREAMING_ALLOWED` данные не
сохраняются (alloc остаётся 0) → «гидратация не завершена» → 2 × 60 с
таймауты → ranged-запрос `off=65536 len=4096` с `0x8007018e` → открытие
возвращается. Без Defender ядро сразу шлёт ranged-запросы.

Что из этого следует для дизайна:

- Движок отвечает правильно (H-C прежнего анализа опровергнута и по F22):
  монолит отдан успешно, отбрасывает его сторона платформы.
- Состояние плейсхолдера не при чём: stall идёт и на никогда не
  дегидрированных файлах; «ленивость только у createEntry» — артефакт пробы
  (F27).
- Модификатор 0x8 не помогает, 0xA не помогает, отключение Streaming меняет
  stall на полную гидратацию за ~12 с (F23).
- `CfOpenFileWithOplock` возвращает ProtectedHandle: kernel `CloseHandle` —
  no-op с ERROR_INVALID_HANDLE (F25). Все защищённые хендлы движка живут до
  выхода процесса.

## Rejected Contours

| Контур прежнего дизайна | Вердикт | Почему — по F22–F26 |
|---|---|---|
| Пересоздание плейсхолдера через `createEntry` в serve (удаление + создание) | Отвергнут | Лечит не причину: под Defender stall идёт и на никогда не дегидрированных плейсхолдерах (F22), а «ленивость createEntry» — артефакт (F27). Без Defender update-дегидратация работает (F26) |
| Канал управления serve (named pipe, NDJSON) | Отвергнут | Нужен был только транспортом пересоздания; без пересоздания применять не к чему |
| `CfDehydratePlaceholder` с connection key провайдера | Отвергнут окончательно | Легаси-прототип: без 0x4 блокируется и падает, с 0xE блокируется > 9 мин, NOTIFY_DEHYDRATE до движка не доходит (F24) |
| Удержание oplock-гейта «до успокоения» | Отвергнут | Дефект не в жизненном цикле гейта: stall воспроизводится на холодных плейсхолдерах без всякого гейта (F22), а «мёртвый CloseHandle» — свойство ProtectedHandle (F25), лечится `CfCloseHandle` |
| Перевод дегидратации на pin → unpinned | Отвергнут | Не относится к причине; PINNED гидратирует файл целиком |
| Модификатор регистрации 0x8 / 0x4 | Отвергнут | F23: 0xA под Defender даёт тот же stall |
| Отключение Streaming (модификатор 0x0) | Отвергнут | F23: открыт за 12,2 с, но файл полностью гидратирован — неприемлемо для больших файлов |
| Fail-fast ответ движка на «монолитный» FETCH | Отвергнут | Пользовательский процесс получил бы ошибку чтения; легальные whole-file запросы (mmap-секции) неотличимы по одному запросу |
| Автоматическая настройка Defender из движка | Вне change | Нужны права администратора; решение за инсталлятором/приложением (Open Questions O5) |

Что добавлено сверх запрошенного объёма: закрытие `CfCloseHandle` не только
гейта дегидратации, но и остальных четырёх мест, где значение
`CfOpenFileWithOplock` «закрывалось» kernel `CloseHandle` (см. Component Map) —
тот же дефект F25, та же правка; в долгоживущем serve это накопление
защищённых хендлов на каждую финализацию выгрузки (`SetInSyncStateByPath`) и
каждый диапазон явной гидратации (`defaultHydrateRange`). Группа задач 3
может быть вырезана оркестратором без ущерба для остального (Open Questions
O4).

## Component Map

| Файл | Тип / функция | Статус | Роль |
|---|---|---|---|
| pkg/cfprovider/avstall.go | `AVScanMonolithFloor`, `AVScanPairWindow`, `AVScanWarnInterval`, `AVScanWatchLimit`, `AVScanStateName`, `avScanCandidate`, `avScanClass`, `avScanClassify`, `avScanState`, `avScanWatch`, `Provider.WithAVScanStateFile`, `Provider.avScanCandidateOf`, `Provider.noteAVScan`, `avScanStallText`, `formatAVScanMarker`, `AVScanStateText`, `ParseAVScanState`, `AVScanStatusLine` | `[НОВЫЙ]` | Детектор, счётчики, запись состояния, тексты |
| pkg/cfprovider/fetch.go | два вызова детектора в `serveFetchJob` | изменён | Наблюдение, поведение не меняется |
| pkg/cfprovider/provider.go | поле `avScan *avScanWatch`; сброс и запись состояния в `Start` | изменён | — |
| pkg/cfapi/cfapi.go | `procCfCloseHandle` | `[НОВЫЙ]` | Биндинг |
| pkg/cfapi/operations.go | `CfCloseHandle`, `FileAllocationSize`, `fileStandardInformation`; правка `SetInSyncStateByPath`, `SetPinStateByPath`, `HydrateRangeByPath` | `[НОВЫЙ]` / изменён | Освобождение защищённых хендлов; размер выделения |
| pkg/cfapi/gate.go | комментарий `OpenDehydrateGate` | изменён | Снятие запрета `CfCloseHandle` |
| pkg/cfprovider/hydration.go | `defaultHydrateRange` | изменён | `cfapi.CfCloseHandle` |
| pkg/cfprovider/inconsistent_cli.go | `InconsistentAllocFloor`, `IsInconsistentPlaceholder`, `InconsistentOps`, `InconsistentRequest`, `InconsistentResult`, `RepairInconsistent`, `InconsistentResult.Line` | `[НОВЫЙ]` | Класс «рассогласованный плейсхолдер» и команда ремонта |
| cmd/clouddrive.go | `cloudDriveDehydrateGate.Close`; строка `AV stall:` в `cloudDriveStatus`; подкоманда `repair-inconsistent`; `cloudDriveInconsistentOps`, `cloudDriveBackendSHA256`, `cloudDriveRepairInconsistent` | изменён / `[НОВЫЙ]` | CLI |
| docs/en/deployment/agio-drive-antivirus-exclusion.md | runbook | `[НОВЫЙ]` | Условие развёртывания |
| pkg/cfprovider/avstall_test.go, inconsistent_cli_test.go, cmd/clouddrive_repair_inconsistent_test.go | тесты | `[НОВЫЙ]` | — |
| pkg/cfprovider/avstall.go (итерация 3) | `AVScanLandPoll`, `AVScanLandGrace`, `AVScanLandMaxAge`, `AVScanLandWatchLimit`, `avScanBasisPair`, `avScanBasisNoLanding`, `avScanBasisHydrateFailed`, `avScanLand`, `avScanLandSample`, `avScanLandClass` (`avScanLandWait`, `avScanLandProgress`, `avScanLandDone`, `avScanLandDrop`, `avScanLandExpired`, `avScanLandStall`), `avScanLandClassify`, `avScanEmission`, `avScanStallRecord`, `avScanNotePair`, `avScanNoteNoLanding`, `avScanNoteHydrateFailed`, `avScanRemedy`, `avScanHydrateAbortCodes`, `avScanHResultOf`, `avScanHydrateAborted`; поля `avScanWatch.land`, `avScanWatch.landStop`; `(*avScanWatch).watchAVScanLandingLocked`, `(*avScanWatch).accountStallLocked`, `(*avScanWatch).stopLanding`, `Provider.ensureAVScanLandLoopLocked`, `Provider.avScanLandLoop`, `Provider.avScanLandTick`, `Provider.noteAVScanHydrateFailed`, `Provider.emitAVScanStall`; `avScanStallText` — аргумент `avScanStallRecord` | `[НОВЫЙ]` / изменён | Наблюдение посадки, основы «нет посадки» и «неудачная гидратация», единый текст записи |
| pkg/cfprovider/fetch_wholefile.go (итерация 3) | гвард `wholeFileHydrationEnabled()` в `scheduleWholeFileHydration`; вызов `noteAVScanHydrateFailed` в ветке `result=err` `runWholeFileHydrate`; `fetchWholeFileDropText` с аргументом `reason` | изменён | Хук исхода гидратации требования; отказ постановки в тест-сборке |
| pkg/cfprovider/fetch_wholefile_on.go, pkg/cfprovider/fetch_wholefile_off.go | `wholeFileHydrationEnabled` | `[НОВЫЙ]` | Переключатель тега сборки `nowholefile` (только тест-сборка гейта S10) |
| pkg/cfprovider/provider.go (итерация 3) | `Stop`: `p.avScan.stopLanding()` до `p.awaitWorkers()` | изменён | Остановка цикла наблюдения |
| pkg/cfprovider/avstall_land_test.go | тесты итерации 3 | `[НОВЫЙ]` | `// mutate_test_job_number: 62` |
| pkg/cfprovider/avstall.go (итерация 4) | поле `avScanLandSample.gone`, поле `avScanLand.failNoted`, `avScanLandGone`, `avScanPathGone`; правки `avScanLandClassify` (первая проверка `gone`; Stall — только при `measured`) и `avScanLandTick` (поле `probe.err`, ветка `avScanLandGone`, Debug-записи снятия и первого отказа замера) | изменён | Файл исчез из-под наблюдения — снятие без события; событие B — только по успешному замеру тика решения (раздел «Итерация 4») |
| pkg/cfprovider/avstall_land_test.go (итерация 4) | `landNotFoundErrors`, `TestAVScanPathGone`, `TestAVScanLandFileGone`, `TestAVScanLandMeasureUnavailable`; правки `TestAVScanLandClassify`, `TestAVScanLandProgressQuiet` | изменён | — |
| pkg/cfprovider/avstall.go (итерация 5) | `avScanFileState` (`avScanFilePresent`, `avScanFileGone`, `avScanFileReplaced`, `avScanFileUnknown`), `avScanClassifyFile`, `(*Provider).avScanMeasureOf` (потолок `stateQueryTimeout`); `noteAVScanHydrateFailed` — две фазы со свежей проверкой пути снимка; в `avScanLandTick` — замер через `avScanMeasureOf`, пометка `probe.replaced` и Debug-запись `file replaced` | изменён | Основа C при исчезновении файла наблюдения — без события; «файл на месте» — по идентичности; замер и проверка пути — с потолком времени (раздел «Итерация 5»); по ревью — проверка `stop` в фазе замеров (D25) и поле `applied` — счётчик завершённых тиков для тестов (D26) |
| pkg/cfprovider/avstall_land_test.go, pkg/cfprovider/avstall_test.go (итерация 5) | `landSetIdentity`, `landBlockingPathStore`, `TestAVScanHydrateFailedFileGone`, `TestAVScanMeasureTimeout`, `TestAVScanClassifyFile`; подтесты «по пути другой плейсхолдер» и «тот же плейсхолдер» в `TestAVScanLandFileGone`; по ревью — `landApplied`, `landTickDone`, `landTicks(t, p, …)` с ожиданием завершения тика, подтест «тик: останов между замерами» | изменён | — |

## Execution Flow

### Детектор AV-stall (pkg/cfprovider/avstall.go)

> Устарело — см. «Итерацию 2»: классификатор без гварда и поля `initiator`
> (этюд ниже — итерация 1).

Наблюдаемые движком факты одной FETCH_DATA-джобы: `RequiredOffset`,
`RequiredLength`, `FileID`, `Flags`, `ConnectionKey` (→ `initiatorOf`:
`self|foreign|unknown`), сеанс явной гидратации (`p.hydration.lookup`), ответ
(`status`) и исход `CfExecute` (`term.hresult`, `term.hrFail`), признак
`CANCEL_FETCH_DATA` (`diag.cancel`). Движок не видит процесс-сканёр и видит
только диапазон запроса ядра (F20) — поэтому паттерн строится из двух джоб
одного файла.

```go
// Константы детектора.
const (
	// AVScanMonolithFloor — минимальный логический размер файла, для которого
	// запрос «весь файл» учитывается (файлы меньше читаются целиком штатно).
	AVScanMonolithFloor int64 = 64 << 10
	// AVScanPairWindow — окно связи «целевой запрос отвечен → поздняя джоба
	// файла отвергнута фильтром».
	AVScanPairWindow = 10 * time.Minute
	// AVScanWarnInterval — минимальный интервал между Warn-записями и
	// маркерами (счётчики учитывают каждое событие).
	AVScanWarnInterval = 10 * time.Minute
	// AVScanWatchLimit — не более N файлов в реестре ожидания.
	AVScanWatchLimit = 4096
	// AVScanStateName — файл состояния в каталоге состояния.
	AVScanStateName = "av-stall.txt"
)

// avScanCandidate — факты одной завершённой джобы для классификатора.
type avScanCandidate struct {
	fileID    uint64
	off, leng int64
	fileSize  int64 // -1 — размер неизвестен
	sizeKnown bool
	initiator string // self|foreign|unknown
	explicit  bool   // флаг CallbackFetchDataFlagExplicitHydration
	inSession bool   // джоба принадлежит сеансу явной гидратации
	status    cfapi.NTStatus
	hrFail    bool
	hresult   uint32
	cancelled bool // CANCEL_FETCH_DATA дошёл до джобы
}

type avScanClass int

const (
	avScanNone     avScanClass = iota // джоба вне паттерна
	avScanMonolith                    // «весь файл» от чужого инициатора, отвечен успешно
	avScanStall                       // после такого ответа поздняя джоба файла отвергнута
)

// avScanClassify — чистая функция: решение по джобе и моменту прошлого
// успешного целевого ответа того же файла (zero — его не было).
func avScanClassify(c avScanCandidate, seenAt, now time.Time) avScanClass {
	if c.hrFail && c.hresult == hresultCancelResponseRejected && !c.cancelled &&
		!seenAt.IsZero() && now.Sub(seenAt) <= AVScanPairWindow {
		return avScanStall
	}
	if c.sizeKnown && c.off == 0 && c.leng == c.fileSize && c.fileSize >= AVScanMonolithFloor &&
		c.initiator != "self" && !c.explicit && !c.inSession &&
		c.status == cfapi.StatusSuccess && !c.hrFail {
		return avScanMonolith
	}
	return avScanNone
}
```

Событие — только пара: (1) монолитная джоба от чужого инициатора отвечена
успешно и без отказа `CfExecute`; (2) в течение `AVScanPairWindow` другая
джоба того же `FileID` отвергнута фильтром с `0x8007018e` без предшествовавшего
`CANCEL_FETCH_DATA`. Повторяемость (каждое открытие повторяет пару) видна в
счётчиках `events`/`files`.

Честность детектора:

- Явная гидратация исключается тремя независимыми признаками: флаг
  `CallbackFetchDataFlagExplicitHydration` колбэка, сеанс
  `p.hydration.lookup(...)`, инициатор `self`.
- Легальный whole-file запрос (mmap-секция приложения без Defender) даёт
  только первую половину пары: данные сохраняются, таймаута нет — событием не
  считается. Только по одной джобе отличить AV-скан от mmap невозможно, и
  запись `FETCH_AV_STALL` говорит это прямо (`basis=` и `note=`).
- Медленный движок (монолит не успел, отменён сторожем → сам получил
  `0x8007018e`) не образует пары: первая джоба не отвечает успешно.
- Отмена самим запросчиком (`CANCEL_FETCH_DATA` дошёл до джобы) не образует
  пары (`cancelled`).
- AV × отсутствие Streaming (модификатор 0x0): монолит завершается полной
  гидратацией за ~12 с, таймаута нет — детектор такой случай не отмечает; это
  ограничение указано в runbook.

Точки встраивания в `serveFetchJob` (fetch.go):

```go
	// после lookup сеанса (:567) и до обслуживания:
	av := p.avScanCandidateOf(job, sess != nil)
	...
	// после построения term (:729-750), рядом с logFetchJob (:754):
	av.status, av.hrFail, av.hresult = status, term.hrFail, term.hresult
	av.cancelled = diag.cancel.Load()
	p.noteAVScan(av)
```

`avScanCandidateOf` читает логический размер файла `p.store.StatOf` (os.Lstat,
без data-доступа) по локальному пути из индекса `p.idx.Path(job.FileID)` и
`localJoin` — только для джоб с `RequiredOffset == 0`,
`RequiredLength >= AVScanMonolithFloor`, иначе `sizeKnown = false`.

`noteAVScan` (мьютекс `avScanWatch`): `avScanMonolith` → запомнить время ответа
по `FileID` (вытеснение старше окна, потолок `AVScanWatchLimit`); `avScanStall`
→ `events++`, `files[FileID]`, `last = now`, (`first` при первом событии),
записать файл состояния и, если с прошлой эмиссии прошло
`AVScanWarnInterval`, эмитировать Warn и маркер.

### Эмиссия

> Устарело — см. «Итерацию 2», «Тексты записи»: новые `note=`/`remedy=`
> (текст ниже — итерация 1).

```go
// avScanStallText — Warn-запись (чистая функция; тесты сверяют текст).
func avScanStallText(fileID uint64, fsPath string, size, monolithLen, timeoutOff, timeoutLen int64, elapsed time.Duration, events int64, files int, root string) string {
	return fmt.Sprintf("FETCH_AV_STALL fileID=%d path=%s size=%d monolith_off=0 monolith_len=%d timeout_off=%d timeout_len=%d elapsed=%ds events=%d files=%d basis=whole-file-fetch-answered-then-request-timeout note=\"the engine sees the kernel request range only; whole-file requests also come from memory-mapped sections\" remedy=\"real-time antivirus scan of the sync root: add a Defender exclusion for %s\"",
		fileID, fsPath, size, monolithLen, timeoutOff, timeoutLen, int(elapsed.Seconds()), events, files, root)
}

// formatAVScanMarker — маркер приложения (контракт [progress]: фиксированный
// порядок ключей, без путей и кавычек).
func formatAVScanMarker(events int64, files int, last int64) string {
	return fmt.Sprintf("[progress] av-stall: events=%d files=%d last=%d", events, files, last)
}
```

Warn — `logger.Warnf`, маркер — `logger.Info` (как прочие маркеры), оба не чаще
1 раза в `AVScanWarnInterval`; первое событие — немедленно. `elapsed` — время
между ответом монолита и отказом.

Файл состояния `<state-dir>/av-stall.txt` — одна JSON-строка
`{"events":N,"files":K,"first":"RFC3339","last":"RFC3339"}`; записывается
(tmp + rename) при старте serve (нули) и на каждое событие. Путь передаётся из
cmd: `cfprovider.WithAVScanStateFile(filepath.Join(stateDir, cfprovider.AVScanStateName))`
— по образцу `WithNeedsResizeFile` (provider.go:506). Счётчики — с момента
запуска serve.

`clouddrive status` (без аргументов) дополняется последней строкой:

```go
fmt.Printf("AV stall:   %s\n", cfprovider.AVScanStatusLine(stateDir))
```

`AVScanStatusLine(stateDir)` → `n/a (pass --state-dir or --volume-name to look
up)` при пустом `stateDir`; `none` при отсутствии файла или `events == 0`; `corrupt` при
файле, который не разобран (Warn с путём и причиной, счётчики с нулями молча не подставляются); иначе
`events=<N> files=<K> first=<RFC3339> last=<RFC3339>`. Каталог состояния
разрешается как в `cloudDriveStatusPath` (`--state-dir`, дефолт по
`--volume-name`).

### Освобождение защищённых хендлов (F25)

```go
// pkg/cfapi/cfapi.go
procCfCloseHandle = modcldapi.NewProc("CfCloseHandle")

// pkg/cfapi/operations.go
// CfCloseHandle закрывает защищённый хендл, полученный из CfOpenFileWithOplock
// (cfapi.h: ProtectedHandle). Kernel CloseHandle к такому значению неприменим —
// ERROR_INVALID_HANDLE; «закрытие» им ничего не освобождало (стенд 19.12, F25).
func CfCloseHandle(handle syscall.Handle) error {
	r, _, _ := procCfCloseHandle.Call(uintptr(handle))
	return hresult(r, "CfCloseHandle")
}

// pkg/cfapi/cfapi.go — размер выделения записи (FILE_STANDARD_INFORMATION).
type fileStandardInformation struct {
	AllocationSize int64
	EndOfFile      int64
	NumberOfLinks  uint32
	DeletePending  bool
	Directory      bool
}

func FileAllocationSize(path string) (int64, error) {
	h, err := openPlaceholderQueryHandle(path, false)
	if err != nil {
		return 0, err
	}
	defer func() { _ = windows.CloseHandle(windows.Handle(h)) }()
	var info fileStandardInformation
	if err := windows.GetFileInformationByHandleEx(windows.Handle(h), windows.FileStandardInfo,
		(*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		return 0, fmt.Errorf("file standard info %s: %w", path, err)
	}
	return info.AllocationSize, nil
}
```

Замены (`defer`-закрытие после `CfOpenFileWithOplock`):

| Место | Было | Станет |
|---|---|---|
| `SetInSyncStateByPath` (operations.go:427-429) | `windows.CloseHandle(h)` | `_ = CfCloseHandle(h)` |
| `SetPinStateByPath` (:462-464) | то же | то же |
| `HydrateRangeByPath` (:483-485) | то же | то же |
| `defaultHydrateRange` (pkg/cfprovider/hydration.go:509-511) | то же | `_ = cfapi.CfCloseHandle(h)` |
| `cloudDriveDehydrateGate.Close` (cmd/clouddrive.go:1387-1393; в follow-up-1 — с полем `path`) | `windows.CloseHandle(g.h)` | `cfapi.CfCloseHandle(g.h)`; отказ — Warn с путём цели, исход цели не меняет |

Комментарий `OpenDehydrateGate` (gate.go:87-91 в follow-up-1: «CfCloseHandle не
используется») переписывается: premis'а «CfCloseHandle даёт monolith-вид» снята
F22/F26. Хендлы, открытые обычным `windows.CreateFile`
(`openPlaceholderHandle`, `openPlaceholderQueryHandle`, `openRevertHandle`),
закрываются `windows.CloseHandle` как прежде — они не защищённые.

### Команда `clouddrive repair-inconsistent`

```go
// pkg/cfprovider/inconsistent_cli.go [НОВЫЙ]
// InconsistentAllocFloor — порог: дегидратированный по STANDARD-ответу
// плейсхолдер (OnDiskDataSize == 0) логического размера и размера выделения не
// меньше порога — рассогласован: фильтр считает данные отсутствующими, диск их
// держит. Здоровый дегидрированный плейсхолдер такого размера имеет выделение 0.
const InconsistentAllocFloor int64 = 64 << 10

func IsInconsistentPlaceholder(size, onDisk, alloc int64) bool {
	return size >= InconsistentAllocFloor && onDisk == 0 && alloc >= InconsistentAllocFloor
}

type InconsistentOps interface {
	Lstat(path string) (attrs uint32, size int64, isDir bool, err error)
	StandardInfo(path string) (info *cfapi.CFPlaceholderStandardInfo, isPlaceholder bool, err error)
	AllocSize(path string) (int64, error)
	LookupIndex(path string) (ino uint64, fsPath string, ok bool, err error)
	BackendList(ctx context.Context, dir string) ([]BackendEntry, error)
	HydrateRange(path string, off, length int64) error // cfapi.HydrateRangeByPath
	BackendSHA256(ctx context.Context, fsPath string) (string, error)
	LocalSHA256(path string) (string, error)
	Dehydrate(ctx context.Context, target DehydrateTarget) DehydrateResult
}

type InconsistentRequest struct {
	Path         string
	Root         string
	Apply        bool
	KeepHydrated bool
}

type InconsistentResult struct {
	Verb         string // report | skipped | ok | error
	Code         string
	Reason       string
	Size         int64
	OnDisk       int64
	Alloc        int64
	HashVerified bool
}
```

`RepairInconsistent(ctx, ops, req)` — чистая функция над `InconsistentOps`:

1. PATH строго внутри `--root` (`repairPathInsideRoot`), иначе `outside_root`;
   `Lstat` — файл, иначе `not_found` / `is_directory`.
2. STANDARD-запрос: плейсхолдер, иначе `not_placeholder`; `AllocSize`;
   `IsInconsistentPlaceholder` ложно → `skipped reason=consistent`.
3. Индекс (чтение): запись и канонический путь (`not_in_index`); identity
   равна inode (`unknown`).
4. In sync и `ModifiedDataSize == 0` (`isUntrackedLocalEdit`), иначе
   `not_synced`.
5. Запись backend родительского каталога: файл того же inode и размера, иначе
   `backend_mismatch`; ошибка листинга — `hub_unavailable`.
6. Без `--apply` → `report` (код выхода 0), ни одной мутации.
7. `--apply`: явная гидратация диапазонами `HydrateChunk` по порядку
   (`ops.HydrateRange`), отказ → `hydrate_failed`.
8. `OnDiskDataSize == size`, иначе `verify_failed`.
9. `ops.BackendSHA256(fsPath)` равен `ops.LocalSHA256(path)`, иначе
   `hash_mismatch` (файл остаётся гидратированным — данные на диске).
10. Без `--keep-hydrated`: `ops.Dehydrate(ctx, DehydrateTarget{Class:
    DehydrateClassPlaceholder, …})` с исходом ok, иначе `dehydrate_failed`
    (файл остаётся гидратированным и сверенным).
11. Пост-состояние: `OnDiskDataSize == 0` и размер выделения 0, иначе
    `verify_failed`; иначе `ok`.

Коды ошибки (закрытый перечень): `outside_root`, `not_found`, `is_directory`,
`not_placeholder`, `not_in_index`, `not_synced`, `backend_mismatch`,
`hub_unavailable`, `unknown`, `hydrate_failed`, `verify_failed`,
`hash_mismatch`, `dehydrate_failed`; fail-closed до первой мутации —
`no_state_dir` (каталог состояния не задан) и `state_dir_unavailable`
(каталог состояния недоступен для чтения: индекс, реестр меток или журнал
операций не открылись), оба — `InconsistentFatal` по образцу `DehydrateFatal`.

```go
// Line — итоговая строка (path — последний токен, остаток строки).
func (r InconsistentResult) Line(path string) string {
	switch r.Verb {
	case "ok":
		return fmt.Sprintf("[progress] repair-inconsistent: ok size=%d on_disk=%d alloc=%d sha256=verified path=%s", r.Size, r.OnDisk, r.Alloc, path)
	case "report":
		return fmt.Sprintf("[progress] repair-inconsistent: report size=%d on_disk=%d alloc=%d path=%s", r.Size, r.OnDisk, r.Alloc, path)
	case "skipped":
		return fmt.Sprintf("[progress] repair-inconsistent: skipped reason=%s path=%s", r.Reason, path)
	default:
		return fmt.Sprintf("[progress] repair-inconsistent: error code=%s hydrated=%t path=%s", r.Code, r.HashVerified, path)
	}
}
```

CLI (`cmd/clouddrive.go`): подкоманда `repair-inconsistent`, `ArgsUsage:
"META-URL PATH [--apply] [--keep-hydrated]"`, флаги `--apply`,
`--keep-hydrated`; `setup(c, 2)`; `cloudDriveInconsistentOps` `[НОВЫЙ]` собирёт
чтения из `cloudDriveDehydrateOps`-подобных реализаций, `Dehydrate` — через
`cfprovider.Dehydrate`, `BackendSHA256` — `cloudDriveBackendSHA256` `[НОВЫЙ]`
(вынос тела `cloudDriveHash`, cmd/clouddrive.go:1980-2015), `LocalSHA256` —
чтение гидратированного файла потоком. Коды выхода: `report`, `ok`, `skipped` —
0; `error` — 1. Зависший `CfHydratePlaceholder` прерывается только выходом
процесса — как у `repair`/`hydrate` (repair.go:145-153).

## Invariants

- **I1 — наблюдение, не вмешательство.** Детектор не меняет статус, данные,
  бюджеты и порядок ответов FETCH_DATA; `noteAVScan` вызывается после
  построения `term` и не влияет на возвращаемое `serveFetchJob` значение.
  Итерация 3: замеры посадки выполняет только цикл наблюдения вне пула FETCH
  и вне пути ответа; детектор не вызывает `Hydrate`, не ставит флаг отмены и
  не меняет постановку задачи V2 (в сборке без тега `nowholefile`).
- **I2 — одно требование — одно событие.** Монолитная explicit- и сеансная
  джоба не образует события ни по одной основе (обе исключаются из первой
  половины пары и не ставятся на наблюдение посадки). Событие по любой основе
  снимает ожидания того же `FileID` по остальным основам. Инициатор в
  классификации не участвует (итерация 2: все колбэки приходят на подключение
  движка).
- **I3 — честная запись.** `FETCH_AV_STALL` несёт `basis=`, `note=` и
  `remedy=` с путём корня; маркер и `status` несут только счётчики.
- **I4 — дедупликация только эмиссии.** Warn и маркер — не чаще 1/10 мин;
  `events` растёт на каждое событие; файл состояния записывается на каждом.
- **I5 — защищённый хендл закрывается `CfCloseHandle`.** После change ни одно
  значение, возвращённое `CfOpenFileWithOplock`, не передаётся
  `windows.CloseHandle` (grep по `pkg/` и `cmd/`).

Уточнение Integration #2 (19.12.2026): `CfCloseHandle` объявлен в SDK как
`STDAPI_(VOID)` (cfapi.h:786-789) — регистр возврата не является HRESULT (на
стенде после успешного закрытия он равен `0x00000001`), поэтому «отказ
закрытия — Warn» был ложным предупреждением в stderr CLI. Сценарий «Отказ
закрытия гейта» заменён change'м `fix-cfapi-cancel-key-aliasing` (решение D12,
«коммит 3») сценарием «Закрытие без результата»; инвариант I5 (ровно один
`CfCloseHandle` на каждое значение `CfOpenFileWithOplock`) не меняется.
- **I6 — обычные хендлы не тронуты.** Хендлы `windows.CreateFile` закрываются
  `windows.CloseHandle`, как прежде.
- **I7 — repair-inconsistent без `--apply` ничего не меняет.** С `--apply`:
  ничего не отбрасывается — сначала полная гидратация и сверка SHA-256, только
  затем дегидратация тем же примитивом; записи backend не изменяются.
- **I8 — каталог состояния из `repair-inconsistent` только читается**, кроме
  файла `av-stall.txt`, который пишет serve.

## Decisions & Rationale

| # | Решение | Обоснование | Альтернатива, отклонённая |
|---|---|---|---|
| D1 | Диагностика вместо обхода в движке | F22: причина — Defender на sync root; обойти из движка нельзя (F23), отказывать FETCH — ошибка у пользователя | fail-fast ответ; смена модификаторов |
| D2 | Паттерн из двух джоб одного файла (монолит отвечен → поздний запрос отвергнут `0x8007018e`) | Сигнатура, отделяющая AV-stall от mmap (данные сохраняются, таймаута нет) и от медленного движка (монолит не отвечен). Итерация 3: пара — одна из трёх основ события; на движке без гидратации требования вторая джоба может не прийти вовсе (гейт S10), поэтому добавлены «нет посадки» и «неудачная гидратация» (D9–D12 раздела «Итерация 3») | Детект по одной джобе — ложные срабатывания на mmap |
| D3 | Warn + маркер + `status`, без Prometheus | cmd не передаёт реестр метрик (cmd/clouddrive.go:1608); маркер `[progress]` — существующий канал приложение↔движок | Новая метрика — была бы мёртвой |
| D4 | Дедупликация эмиссии 1/10 мин, счётчики без дедупликации | Каждое открытие под Defender даёт пару — без дедупликации лог захлебнётся; `events` сохраняет частоту | Дедупликация счётчиков — потеря масштаба |
| D5 | `CfCloseHandle` для всех защищённых хендлов | F25 относится к API, не к гейту; в serve это утечка на каждую финализацию выгрузки | Только гейт — остаётся утечка в serve |
| D6 | Ремонт «зомби» — отдельная команда, dry-run по умолчанию | Указание оркестратора (Q7); «зомби» редки, ремонт качает файл | Ремонт в `dehydrate` по умолчанию |
| D7 | Процедура ремонта: гидратация → сверка SHA-256 → дегидратация | Каждый шаг доказан: явная гидратация работает, update-дегидратация гидратированного файла даёт alloc=0 (F26); ничего не отбрасывается до сверки | Принудительный update над «зомби» — не доказано, что освобождает выделение; нет сверки |
| D8 | Runbook в `docs/en/deployment/` | Там уже живёт AGIO-документация (`outbox.md`) | ADR — каталог `specs/decisions` вне прав записи агента |

## Integration Points

- **Контракт приложения.** Новые строки: serve → `[progress] av-stall:
  events=<N> files=<K> last=<unix>` (INFO, та же грамматика, что `[progress]
  hydrate:`); команда ремонта → `[progress] repair-inconsistent: …`. Существующие
  argv, маркеры и коды выхода не меняются. Разбор нового вида маркера —
  app-сторона (вне change).
- **`clouddrive status`.** Новая последняя строка `AV stall:`; прежние строки
  без изменений. `status PATH` не меняется.
- **Follow-up-1.** MODIFIED «…перечитывает состояние на эксклюзивном хендле»:
  способ закрытия гейта. Его стенд-гейты S1–S6 выполняются на стенде с
  исключением Defender (F26); premis'а о `CfCloseHandle` снята.
- **Fetch-диагностика.** `FETCH_AV_STALL` не заменяет `FETCH_JOB`,
  `FETCH_CANCEL_REJECTED` (спека «fetch-job-diagnostics» не меняется).
- **Каталог состояния.** Новый файл `av-stall.txt`; прочие журналы не меняются;
  `ResetStateIfViewChanged` его не трогает.
- **Условие развёртывания.** Исключение sync root из real-time антивируса
  рекомендуется (SHOULD, итерация 2 — не обязательное условие): без него
  каждое открытие плейсхолдера с доступом к данным оборачивается требованием
  «весь файл» — гидратацией движком или stall; дегидратация без исключения не
  держится (сканер ре-гидратирует файл). Кто и когда его применяет — решение
  владельца (O5).

## Stand Gates

Стенд: Windows build 26300, движок линии с change (после влития follow-up-1).
S1–S2 написаны под движок без гидратации требования; для финальной сборки
линии (с V2) и для тест-сборки без V2 они разделены — design.md «Итерация 3»,
«Одно окно Defender активен».

| # | Проверка | Порог |
|---|---|---|
| S1 | Defender активен на root; чужой процесс открывает холодный плейсхолдер дважды с паузой 1 мин (движок без гидратации требования) | ровно одна Warn `FETCH_AV_STALL` с `remedy="the engine must hydrate whole-file requirements itself (FETCH_WHOLE_FILE in the serve log); if the events persist, add a Defender exclusion for <root>"` (текст итерации 3 — до неё действовал текст итерации 1/2) и один маркер `[progress] av-stall: events=1 files=1 last=…`; после второго открытия новых Warn/маркера нет, `status` показывает `events=2 files=1`. На финальной сборке с V2 вместо S1–S2 действуют S1V/S2V (событий нет) |
| S2 | Та же пара событий с паузой > 10 мин | вторая Warn и второй маркер |
| S3 | `clouddrive hydrate PATH` и pin-revalidate под активным Defender | `FETCH_AV_STALL` нет, `events=0` |
| S4 | Defender исключён; чужой процесс открывает файл через mmap (whole-file FETCH отвечен, alloc = размер) | `FETCH_AV_STALL` нет |
| S5 | `clouddrive status` при остановленном serve и без файла состояния | `AV stall:   none` |
| S6 | Защищённые хендлы: 100 выгрузок в serve | `HandleCount` процесса serve растёт не более чем на единицы (замер до/после) |
| S7 | Гейт дегидратации: после `state=ok` цели другой процесс открывает её сразу (без ожидания выхода CLI), Defender исключён | открытие ≤ 2 с; в логе нет ошибок закрытия гейта |
| S8 | `repair-inconsistent META PATH` на 7 «зомби» integrity-скана и на здоровом плейсхолдере | `report size=<размер> on_disk=0 alloc=<выделение>`; здоровый — `skipped reason=consistent`; STANDARD и выделение неизменны |
| S9 | `repair-inconsistent … --apply` на «зомби» (Defender исключён) | `ok size=… on_disk=0 alloc=0 sha256=verified`; SHA-256 гидратированной копии равен `clouddrive hash`; открытие ≤ 2 с; integrity-скан относит запись к `placeholder-dehydrated` |

## Risks

| # | Риск | Митигация |
|---|---|---|
| R1 | Ложная пара: mmap приложения + в течение 10 мин несвязанный отказ `0x8007018e` по тому же файлу | Требуются успешный монолит и отказ без `CANCEL_FETCH_DATA`; `note=` в Warn говорит о неразличимости; частоту показывает `events` |
| R2 | Под AV без Streaming детектор молчит (полная гидратация без таймаута) | Ограничение задокументировано в runbook; симптом виден по росту alloc при первом открытии |
| R3 | `CfCloseHandle` меняет момент освобождения oplock в горячих путях (`SetInSyncStateByPath`) | Документированное использование API; стенд-гейт S6; группа задач 3 отделима (O4) |
| R4 | `status` показывает счётчики прошлого запуска serve после его остановки | Строка содержит `first`/`last` — момент события читается однозначно |
| R5 | Ремонт «зомби» качает файл целиком (до единиц ГиБ) | Команда админская, dry-run по умолчанию; `--keep-hydrated` |
| R6 | `CfHydratePlaceholder` на «зомби» может зависнуть в фильтре | Прерывается выходом процесса (как `repair`/`hydrate`); стенд-гейт S9 |
| R7 | Условие пары `!cancelled` — предположение по описанию трассы F22 (отвергнутая джоба `off=65536 len=4096`): если перед ней фильтр присылает CANCEL_FETCH_DATA, детектор событие не зафиксирует | Стенд-гейт S1 проверяет это напрямую; при провале условие `cancelled` снимается (детектор остаётся корректным: для отмены запросчиком пара невозможна без успешного монолита в окне). Итерация 3: риск не блокирующий — stall фиксируется и основой «нет посадки», не зависящей от второй джобы |

## Open Questions

- **O1 — имя и флаги команды ремонта** (`repair-inconsistent`, `--apply`,
  `--keep-hydrated`) — подтверждение.
- **O2 — грамматика маркера** `[progress] av-stall: events= files= last=` и
  название строки `AV stall:` в `status` — согласование с app-стороной.
- **O3 — repair-inconsistent как новая capability** `clouddrive-repair-inconsistent`
  (у `repair` в SoT своей capability нет) — подтверждение раскладки.
- **O4 — освобождение защищённых хендлов во всех пяти местах** в этом change
  или вынести отдельным change (группа задач 3).
- **O5 — кто применяет исключение Defender:** владелец вручную (runbook),
  инсталлятор/приложение с elevation — решение вне change.
- **O6 — проверены только Defender и path-исключение;** иные AV и
  process-исключения не проверялись — в runbook сказано прямо.
- **O7 — приходит ли CANCEL_FETCH_DATA перед отвергнутой джобой в AV-stall**
  (из трассы F22 не видно): от этого зависит условие `!cancelled` в паре
  (R7); проверить по логу стенда до кодирования. Снят итерацией 3: парная
  основа больше не единственная — stall без второй джобы фиксирует основа
  «нет посадки»; условие `!cancelled` остаётся как есть.
- **O8 — minor-замечания ревью (итерация 2, APPROVED; не блокируют, закрываются
  вместе со следующим заходом в эти файлы — change `fix-cfapi-write-cold-placeholder`
  правит тот же монолитный путь FETCH):**
  1. `TestAVScanStateResetOnStart` вызывает `reset`/`writeStateFile` напрямую, а не через
     `Provider.Start` — мутант «из `Start` убраны оба вызова» выживает.
  2. `TestByPathPlainHandlesClosed` не заметит утечку хендла `PlaceholderStandardInfoByPath`
     (`FILE_READ_ATTRIBUTES` не мешает эксклюзивному открытию); надёжнее считать хендлы процесса.
  3. `repair-inconsistent`: `dehydrate_failed` всегда печатает `hydrated=true`, в том числе при
     skip (`already_dehydrated`, `not_placeholder`) и `verify_failed` — звать `hydrationMeasured`.
  4. `hydrated=false` при недоступном STANDARD-ответе — состояние не измерено (нужна третье
     значение или оговорка в спеке).
  5. Неточности спек: кто пишет Warn `FETCH_AV_STALL` (процесс `status`, не serve); `path=` в
     `repair-inconsistent` — абсолютный путь; grep-паттерн закрытия хендлов.
  6. design/tasks отстали от кода (`avScanProbeSize`, `stateMu`, `cloudDriveRepairExitCode`,
     `hydrationMeasured`, новые тесты); устаревшие комментарии в трёх местах.
  7. Warn об ошибке записи файла состояния — без дедупликации (D4).
  8. Guard-probe не проверяет `status`/`hrFail` джобы (Lstat и для неуспешных).
  9. Любая ошибка чтения файла состояния даёт `none`, включая access denied.
  10. Связка «error → `cli.Exit("", 1)`» в `cmd/clouddrive.go` не покрыта (мутант с `return nil` выживает).

## Итерация 2 — гвард инициатора и честность текстов

Follow-up по change `fix-cfapi-write-cold-placeholder` (его design.md,
Integration Points и O6). Меняет только детектор, его тексты, дельту спеки и
runbook; защищённые хендлы, `repair-inconsistent` и `status` не затронуты.
Задачи — tasks.md, группа 9.

### Факты (стенд 2026-12-19, Defender исключён, движок линии с итерацией 1)

| Факт | Вывод для детектора |
|---|---|
| `initiator=self` во всех строках трассы `FETCH_JOB` — правка, sequential-отображение, рабочее mmap, явная гидратация | Все колбэки приходят на подключение движка (`ownConnKey`, provider.go:805): класс `foreign` в проде не возникает. Гвард `c.initiator != "self"` в `avScanClassify` и ранний выход `avScanProbeSize` по инициатору делали детектор инертным — оба сняты задачей 9.1 (номера строк итерации 1 не актуальны) |
| Правка холодного файла: `Flush` 60.5–121.3 с → ошибка, `alloc=0`, правка теряется — с исключённым Defender | Stall не зависит от антивируса: это требование платформы «весь файл», не удовлетворённое на диске |
| `FILE_FLAG_SEQUENTIAL_SCAN` + `CreateFileMapping` → 120.9 с, ошибка 426; ReadFile под тем же флагом — 808 мс и 226 мс, `alloc=0` | Второй источник того же требования — создание секции, а не открытие с флагом |
| Явная гидратация при sequential-отображении: 8 МиБ сели → `CANCEL_FETCH_DATA` → джоба `[8 МиБ, 4 КиБ)` отвергнута `0x8007018e`, `CreateFileMapping` — ошибка 398 | Пара «монолит отвечен → поздняя джоба отвергнута» возникает и без антивируса |

### Классификатор

```go
func avScanClassify(c avScanCandidate, seenAt, now time.Time) avScanClass {
	if c.hrFail && c.hresult == hresultCancelResponseRejected && !c.cancelled &&
		!seenAt.IsZero() && now.Sub(seenAt) <= AVScanPairWindow {
		return avScanStall
	}
	if c.sizeKnown && c.off == 0 && c.leng == c.fileSize && c.fileSize >= AVScanMonolithFloor &&
		!c.explicit && !c.inSession &&
		c.status == cfapi.StatusSuccess && !c.hrFail {
		return avScanMonolith
	}
	return avScanNone
}

// avScanProbeSize — ранний выход без операнда инициатора:
	if p.idx == nil || p.store == nil || av.sizeKnown ||
		av.explicit || av.inSession ||
		av.off != 0 || av.leng < AVScanMonolithFloor {
		return
	}
```

Поле `initiator` структуры `avScanCandidate` и его заполнение в
`avScanCandidateOf` удаляются: после снятия гварда поле не читается.

Почему снятие безопасно. Явная гидратация по-прежнему исключается двумя
независимыми признаками — флагом `CallbackFetchDataFlagExplicitHydration` и
сеансом `p.hydration.lookup`. Self-fetch запиненного файла идёт в сеансе
(`inSession`). После влития `fix-cfapi-write-cold-placeholder` пара на здоровом
движке не возникает: данные требования сажает движок. Риск R1 (рабочее mmap +
несвязанный отказ в окне) не меняется.

### Тексты записи

> Уточнено итерацией 3 («Формат записи»): `remedy` оканчивается «if the events
> persist» (пара — не единственная основа), запись получила `on_disk=`, а
> `avScanStallText` принимает `avScanStallRecord`. Текст ниже — итерация 2.

```go
func avScanStallText(fileID uint64, fsPath string, size, monolithLen, timeoutOff, timeoutLen int64, elapsed time.Duration, events int64, files int, root string) string {
	return fmt.Sprintf("FETCH_AV_STALL fileID=%d path=%s size=%d monolith_off=0 monolith_len=%d timeout_off=%d timeout_len=%d elapsed=%ds events=%d files=%d basis=whole-file-fetch-answered-then-request-timeout note=\"the engine sees the kernel request range only; the pair comes from opening a cold file for write, from section mapping after FILE_FLAG_SEQUENTIAL_SCAN and from real-time antivirus scans\" remedy=\"the engine must hydrate whole-file requirements itself (FETCH_WHOLE_FILE in the serve log); if the pair persists, add a Defender exclusion for %s\"",
		fileID, fsPath, size, monolithLen, timeoutOff, timeoutLen, int(elapsed.Seconds()), events, files, root)
}
```

Не меняются — контракт приложения и коды выхода: маркер
`[progress] av-stall: events=… files=… last=…`, строка `AV stall:` в `status`,
файл состояния `av-stall.txt`, счётчики и дедупликация, имя записи
`FETCH_AV_STALL` (приложение разбирает его по имени).

### Дельта спеки

Правка собственных ADDED-требований (change не архивирован, MODIFIED не
требуется): «Детектор AV-stall распознаёт паттерн по данным фильтра» (без
инициатора; сценарий «Self-fetch» → «Инициатор не влияет»), «Запись
FETCH_AV_STALL и дедупликация» (тексты), «Ленивая гидратация требует исключения
sync root из real-time антивируса» → «Исключение sync root из real-time
антивируса рекомендуется»; добавлено «Stall требования весь файл не зависит от
антивируса». Тексты — в specs/domain-cfapi-provider/spec.md.

### Runbook

> Дополнено итерацией 3 («Runbook итерации 3»): механизм пополнен случаем
> «тишина 120 с без второй джобы», запись `FETCH_AV_STALL` описана по трём
> основам, текст `remedy` — «if the events persist». Текст ниже — итерация 2.

Текст замены docs/en/deployment/agio-drive-antivirus-exclusion.md (команда
`Add-MpPreference` и раздел «Related repair» — без изменений; абзац про
`<sync root>` — изменено последнее предложение, «per user profile»):

> Agio Drive serves files as Cloud Files API placeholders. Two behaviors look
> alike on a machine with a real-time antivirus scanner active on the sync
> root, but only one of them is caused by the scanner:
>
> - **Unsatisfied whole-file request** (does not depend on the antivirus).
>   Opening a cold (dehydrated) file for writing, or creating a memory-mapped
>   section for it after `FILE_FLAG_SEQUENTIAL_SCAN`, makes the Cloud Files
>   filter request the whole file. With
>   `CF_HYDRATION_POLICY_MODIFIER_STREAMING_ALLOWED` the platform streams the
>   engine's answer and keeps no data on disk; the operation waits out two
>   60-second timeouts and fails (60–121 s, error 426). This reproduces with
>   the antivirus excluded. It is fixed in the engine: the engine hydrates the
>   whole-file request itself (`FETCH_WHOLE_FILE` in the serve log).
> - **Antivirus scan on open** (caused by the scanner). With real-time scanning
>   active on the sync root, every open of a placeholder triggers a scan that
>   issues the same whole-file request. **Exclude the sync root path from
>   real-time scanning** to avoid it.

**Symptom**

> - Opening a cold file for writing (an editor saves a change) or mapping a
>   section of a cold file after `FILE_FLAG_SEQUENTIAL_SCAN` (property handlers,
>   thumbnails, search indexer, players) blocks for 60–121 seconds and fails; on
>   engine builds without the whole-file fix the change is lost. Reproduces with
>   the antivirus excluded.
> - With real-time protection active on the sync root, every open with data
>   access is slow: about 120 s on engine builds without the whole-file fix; on
>   builds with it — the time the engine needs to hydrate the file, and the file
>   ends up fully hydrated.
> - `clouddrive dehydrate` has no lasting effect while the scanner re-hydrates
>   each opened file.
> - The engine log contains `FETCH_AV_STALL` and the application log contains
>   `[progress] av-stall: events=<N> files=<K> last=<unix>`; `clouddrive status`
>   prints a non-zero `AV stall:` line.

**Root cause**

> The stall does not depend on the antivirus. Verified on Windows build 26300
> with Defender excluded (2026-12-19): opening a cold file for write and section
> mapping after `FILE_FLAG_SEQUENTIAL_SCAN` take 60–121 s and fail with
> allocation 0; a plain `ReadFile` under the same flag is streamed without a
> stall.
>
> Mechanism (engine trace): the filter requests the whole file
> (`RequiredLength == FileSize`). The engine delivers it in under 1.5 s
> (`status=0x0 hresult=0x0`), but with
> `CF_HYDRATION_POLICY_MODIFIER_STREAMING_ALLOWED` the platform keeps no data
> for these two consumers (allocation stays 0). The platform treats the
> hydration as unfinished, waits out two 60-second timeouts, then issues a
> small ranged request that is rejected with `0x8007018e`. Only then does the
> operation return.
>
> The engine cannot see the consumer: it sees the kernel request range only.
> The pair "whole-file request answered → later request of the same file
> rejected" therefore means that a whole-file request was not satisfied within
> the window. The engine reports it as `FETCH_AV_STALL` (the name is kept for
> compatibility) and names all known sources in the record.
>
> With a real-time scanner on the sync root the same whole-file request is
> issued by the scan on every open, which makes the scanner the most frequent
> source. With Defender active on the root, an open takes 120.5–121.3 s; with
> the path in `ExclusionPath` it takes 11 ms (engine build without the fix).

**Recommended configuration** (вместо «Required configuration»)

> Add the sync root path to the antivirus exclusion list. …
>
> The exclusion is recommended for two reasons:
>
> - on engine builds that hydrate whole-file requests, every scanned open
>   would otherwise end with a full hydration of the file (disk space and time);
> - on engine builds without it, every scanned open stalls for about 121 s.

**How to verify**

> 1. `clouddrive status` — the last line must read `AV stall:   none` (or
>    events must stop growing after the exclusion is applied).
> 2. Open a never-opened placeholder with a reader process (no write, no
>    section mapping): it must open within 2 seconds.
> 3. Edit a cold file and map a section of a cold file after
>    `FILE_FLAG_SEQUENTIAL_SCAN`: both must complete within 10 seconds, and the
>    serve log must contain `FETCH_WHOLE_FILE` for the file.
> 4. The engine log must not contain new `FETCH_AV_STALL` records. The record
>    carries the remedy text:
>    `remedy="the engine must hydrate whole-file requirements itself (FETCH_WHOLE_FILE in the serve log); if the pair persists, add a Defender exclusion for <root>"`.

**What does not help** — первая строка таблицы:

> | Antivirus exclusion alone | Does not fix opening a cold file for write or section mapping after `FILE_FLAG_SEQUENTIAL_SCAN`: both stall with Defender excluded |

**Limits** — дополнительный пункт:

> - The record `FETCH_AV_STALL` does not identify which consumer issued the
>   whole-file request; it lists all known sources.

### Порядок влития и гейты итерации 2

Тексты записи ссылаются на `FETCH_WHOLE_FILE`. Порядок: задачи 9.1–9.6 и
стенд-гейт S10 выполняются ДО влития `fix-cfapi-write-cold-placeholder`
(сборка с этого коммита до влития содержит в текстах записи ссылку на ещё
несуществующий `FETCH_WHOLE_FILE` — известное временное расхождение);
S11 — после влития.

| # | Проверка | Порог |
|---|---|---|
| S10 | Defender исключён; движок без гидратации требования; чужой процесс создаёт секцию холодных 16 МиБ после `FILE_FLAG_SEQUENTIAL_SCAN` (или правит холодный 4 МиБ) | Warn `FETCH_AV_STALL` с новыми текстами, маркер, `status` — `events=1`. **Провален 2026-12-19 (0/5):** парной основы в этих условиях нет — вторая джоба не приходит. Заменён редакцией итерации 3 («Гейты итерации 3») |
| S11 | После влития гидратации требования: правка холодного файла, рабочее mmap, `clouddrive hydrate`, pin-revalidate | событий нет (`AV stall:   none`); событие — только при неудачной гидратации (`FETCH_WHOLE_FILE … result=err`). Уточнён редакцией итерации 3 («Гейты итерации 3»: добавлены seq-mmap, файл 1 ГиБ, отсутствие прогресса) |

## Итерация 3 — основа «нет посадки данных»

Follow-up по гейту S10 итерации 2 (Integration #2, этап A, 2026-12-19). Меняет
детектор (`pkg/cfprovider/avstall.go`), добавляет две точки соприкосновения с
гидратацией требования «весь файл» (хук исхода и переключатель тега сборки в
`pkg/cfprovider/fetch_wholefile.go`), остановку цикла наблюдения в
`Provider.Stop`, текст записи, дельту спеки и runbook. Защищённые хендлы,
`repair-inconsistent`, формат маркера, строка `AV stall:` и файл состояния
не затронуты. Задачи — tasks.md, группа 10.

### Факты (стенд 2026-12-19, Integration #2, этап A; Defender исключён)

Сборка `int2a-bdc9a5f3` — линия + коммиты 1/2 change
`fix-cfapi-cancel-key-aliasing`, БЕЗ V2; лог движка `serve-int2a.log.err`.

| Факт | Вывод для детектора |
|---|---|
| S10, 0/5: seq-mmap холодных 16 МиБ (`mm-105151/m16.bin`, 10:52:08) — один FETCH_DATA `off=0 len=16777216 flags=0x0`, отвечен за 1.68 с (`status=0x0`, `hresult=0x0`); далее по файлу ни одного колбэка — ни второй джобы, ни CANCEL (в том числе `class=timeout`), ни отказа `0x8007018e`. Потребитель: `map failed 426`, 120 430 мс, `alloc=0` | Пары «монолит → отвергнутая джоба» нет: детектор итерации 2 в этих условиях слеп |
| Write-open холодного 4 МиБ (`wh-085918/e.bin`, 08:59:27): монолит отвечен → 120 с тишины → тот же запрос повторён и отвечен успехом | Повторный монолит — то же требование платформы; отдельного сигнала stall нет |
| За сессию `int-d063b628` (08:50–09:17) все 8 отказов `0x8007018e` шли после CANCEL (регрессия CLI с хендлом на диапазон); пары «монолит → отказ без отмены» — ни разу | Без Defender парная основа не возникает; под активным Defender она описана трассой F22 (гейты S1–S2 не пройдены) |
| V2 (влита в линию): после монолитного ответа движок сам сажает данные (наблюдение `OnDiskDataSize` ≤ 1.25 с → `osStore.Hydrate`): seq-mmap 16 МиБ 4.7–6.3 с, 256 МиБ 71.8 с; правка 4 МиБ `Flush` 2.5 с | Посадка данных — единственный наблюдаемый движком признак того, что требование «весь файл» удовлетворено; его отсутствие — единственный признак stall без второй джобы |

### Вердикт: итерация 3, а не пересмотр S10

Путь (b) — переписать S10 и DoD под измеренную причину — означал бы признать
детектор бесполезным в обоих исполнениях движка: без V2 он слеп к stall
(гейт S10), с V2 парная основа не возникает никогда, и отказ самой
гидратации (`FETCH_WHOLE_FILE … result=err`: отказ backend, нехватка места;
отмена гидратации потребителем событием не считается — D16) остался бы без
записи `FETCH_AV_STALL`, а маркер и
`status` — нулевыми при реально потерянных правках. Путь (a) даёт детектору
самостоятельную основу — посадку данных — которая работает в обоих
исполнениях и стоит малым объёмом: реестр наблюдения, один цикл на
провайдера, чистая функция классификации, один хук исхода гидратации.

### Основы события

| Основа | `basis=` | Условие | Момент | Снимает |
|---|---|---|---|---|
| A — пара (итерация 2, сохранена) | `whole-file-fetch-answered-then-request-timeout` | Монолит отвечен успешно; в течение `AVScanPairWindow` другая джоба того же файла отвергнута `0x8007018e` без CANCEL_FETCH_DATA до неё | Приход отвергнутой джобы | `seen` и `land` того же `FileID` |
| B — нет посадки | `whole-file-fetch-answered-no-landing` | Монолит отвечен успешно; с последнего признака прогресса прошло не меньше `AVScanLandGrace`, замер тика решения успешен, посадка не завершена | Не позднее `AVScanLandGrace` + `AVScanLandPoll` после последнего прогресса (при успешных замерах) | то же |
| C — неудачная гидратация | `whole-file-hydration-failed` | Монолит отвечен успешно, наблюдение живо; `FETCH_WHOLE_FILE … result=err` того же `FileID`, кроме отмены гидратации (предикат `avScanHydrateAborted`, раздел «Отмена гидратации — не событие») | Сразу при `result=err`; отмена — без события | то же |

Признаки прогресса посадки (обновляют `lastProgress` наблюдения): момент
успешного ответа монолита; рост `OnDiskDataSize` между замерами; успешная
explicit-джоба того же файла (`Flags &
cfapi.CallbackFetchDataFlagExplicitHydration`, `status ==
cfapi.StatusSuccess`, без отказа `CfExecute`) — гидратация требования идёт
(задача V2, `clouddrive hydrate`, pin).

Смысл основ в двух исполнениях движка:

| Исполнение | A | B | C |
|---|---|---|---|
| С V2 (финальная сборка линии) | не возникает: данные сажает движок, отвергнутой джобы нет | только если посадка не идёт ≥ 30 с: задача V2 не поставлена (`result=drop reason=queue-full`), исполнители заняты, `Hydrate` завис | `Hydrate` вернул ошибку, кроме отмены потребителем |
| Без V2 (тест-сборка `nowholefile`) | только без наблюдения посадки (путь не раскрыт, потолок): иначе B раньше (30 с < 121 с) и снимает ожидание пары | каждое требование без самостоятельной посадки: правка холодного файла, секция после `FILE_FLAG_SEQUENTIAL_SCAN`, скан антивируса | не возникает (хука нет) |

### Состояние

```go
// Константы итерации 3 (pkg/cfprovider/avstall.go).
const (
	// AVScanLandPoll — период замеров посадки циклом наблюдения.
	AVScanLandPoll = time.Second
	// AVScanLandGrace — льготный период: время без признаков прогресса
	// посадки, по истечении которого фиксируется основа «нет посадки».
	AVScanLandGrace = 30 * time.Second
	// AVScanLandMaxAge — потолок возраста одного наблюдения.
	AVScanLandMaxAge = 10 * time.Minute
	// AVScanLandWatchLimit — не более N файлов под наблюдением посадки.
	AVScanLandWatchLimit = 256
)

// Основы события — значение поля basis= записи FETCH_AV_STALL.
const (
	avScanBasisPair          = "whole-file-fetch-answered-then-request-timeout"
	avScanBasisNoLanding     = "whole-file-fetch-answered-no-landing"
	avScanBasisHydrateFailed = "whole-file-hydration-failed"
)

// avScanLand — наблюдение посадки одного файла (итерация 3): снимок монолита
// (путь и размер для записи), последний замер и момент последнего прогресса
// (ответ монолита, рост OnDiskDataSize, успешная explicit-джоба).
type avScanLand struct {
	seen         avScanSeen
	onDisk       int64     // последний замер; -1 — замера не было
	lastProgress time.Time // последний признак прогресса посадки
	failNoted    bool      // первый отказ замера иного рода уже записан в Debug (итерация 4)
}

// avScanWatch — новые поля (остальные — итерации 1–2):
	land     map[uint64]*avScanLand // файлы под наблюдением посадки
	landStop chan struct{}          // остановка цикла наблюдения; nil — цикл не запущен
```

Правила реестра `land` (все операции — под `avScanWatch.mu`):

- ставится только основой A-монолита (`avScanMonolith`) с раскрытым путём и
  размером не ниже `AVScanMonolithFloor`; повторный монолит того же файла
  заменяет запись (новое требование — новое наблюдение, `onDisk = -1`,
  `lastProgress = now`);
- при `len(land) >= AVScanLandWatchLimit` новое наблюдение не ставится
  (файл сверх потолка остаётся только на парной основе); вытеснения нет;
- снимается без события: посадка завершена (`OnDiskDataSize >= size`),
  запись перестала быть плейсхолдером, путь файла перестал существовать
  (`avScanPathGone`, итерация 4), возраст достиг `AVScanLandMaxAge`;
- остановка serve: `stopLanding` завершает цикл (события не фиксируются),
  оставшиеся записи очищает `reset()` в `Start`;
- снимается событием: класс `avScanLandStall` (основа B), основа C, основа A
  того же `FileID`.

Первая постановка запускает цикл наблюдения, если он не запущен
(`landStop == nil`): `p.wg.Add(1)` и горутина `avScanLandLoop`. При пустом
реестре на тике цикл выходит и сбрасывает `landStop`; следующая постановка
запускает его заново.

```go
// avScanLandLoop — единственная горутина наблюдения на провайдера, вне пула
// FETCH. Часы — p.clock (ingestClock, injectable): тик каждые AVScanLandPoll.
func (p *Provider) avScanLandLoop(stop <-chan struct{}) {
	defer p.wg.Done()
	timer := p.clock.NewTimer(AVScanLandPoll)
	defer timer.Stop()
	for {
		select {
		case <-stop:
			return
		case <-timer.Fired():
		}
		if !p.avScanLandTick(stop) {
			return // реестр пуст — до следующей постановки
		}
		timer.Reset(AVScanLandPoll)
	}
}

// stopLanding — остановка цикла (Provider.Stop, до awaitWorkers).
func (w *avScanWatch) stopLanding() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.landStop != nil {
		close(w.landStop)
		w.landStop = nil
	}
}
```

### Чистая функция классификации

```go
// avScanLandSample — один замер посадки для классификатора.
type avScanLandSample struct {
	placeholder bool          // STANDARD-запрос отвечал и запись — плейсхолдер
	measured    bool          // OnDiskDataSize известен (placeholder == true)
	onDisk      int64         // замер
	sinceProg   time.Duration // с последнего признака прогресса
	age         time.Duration // с ответа монолита
}

type avScanLandClass int

const (
	avScanLandWait     avScanLandClass = iota // наблюдение продолжается
	avScanLandProgress                        // OnDiskDataSize растёт
	avScanLandDone                            // посадка завершена — снять без события
	avScanLandDrop                            // не плейсхолдер — снять без события
	avScanLandExpired                         // возраст достиг AVScanLandMaxAge — снять без события
	avScanLandStall                           // прогресса нет дольше AVScanLandGrace — событие
)

// avScanLandClassify — решение по замеру; prevOnDisk < 0 — замер первый
// (роста судить не по чему). «Нет посадки» — отсутствие ПРОГРЕССА, а не
// «меньше размера»: гидратация крупного файла идёт минутами, и событие
// возникает только когда прогресса нет дольше AVScanLandGrace.
func avScanLandClassify(size, prevOnDisk int64, s avScanLandSample) avScanLandClass {
	switch {
	case !s.placeholder:
		return avScanLandDrop
	case s.measured && s.onDisk >= size:
		return avScanLandDone
	case s.age >= AVScanLandMaxAge:
		return avScanLandExpired
	case s.measured && prevOnDisk >= 0 && s.onDisk > prevOnDisk:
		return avScanLandProgress
	case s.sinceProg >= AVScanLandGrace:
		return avScanLandStall
	}
	return avScanLandWait
}
```

Порядок проверок существенен: завершённая посадка снимает наблюдение даже
при истёкшей льготе; запись старше потолка снимается без события даже при
отсутствии прогресса; отказ `StandardInfoOf` — не прогресс и не
доказательство (`placeholder = false` только при `err == nil && !
isPlaceholder`; при `err != nil` — `placeholder = true, measured = false`).

### Один тик цикла

```go
// avScanLandTick — один проход реестра: снимок под mu, I/O вне мьютекса,
// применение под mu с проверкой, что запись не снята и не заменена.
// false — реестр пуст (цикл завершается, landStop сбрасывается).
func (p *Provider) avScanLandTick(stop <-chan struct{}) bool {
	w := p.avScan
	w.mu.Lock()
	if len(w.land) == 0 {
		if w.landStop == stop {
			w.landStop = nil
		}
		w.mu.Unlock()
		return false
	}
	type probe struct {
		id         uint64
		ptr        *avScanLand
		fsPath     string
		size       int64
		prevOnDisk int64
		sample     avScanLandSample
	}
	now := p.clock.Now()
	probes := make([]probe, 0, len(w.land))
	for id, l := range w.land {
		pr := probe{id: id, ptr: l, fsPath: l.seen.fsPath, size: l.seen.fileSize, prevOnDisk: l.onDisk}
		pr.sample.placeholder = true
		pr.sample.sinceProg = now.Sub(l.lastProgress)
		pr.sample.age = now.Sub(l.seen.at)
		probes = append(probes, pr)
	}
	w.mu.Unlock()
	for i := range probes {
		pr := &probes[i]
		info, isPlaceholder, err := p.store.StandardInfoOf(pr.fsPath)
		if err != nil {
			continue // замера нет: placeholder=true, measured=false — не прогресс и не доказательство
		}
		pr.sample.placeholder = isPlaceholder
		pr.sample.measured = isPlaceholder
		pr.sample.onDisk = info.OnDiskDataSize
	}
	w.mu.Lock()
	var emissions []avScanEmission
	for i := range probes {
		pr := &probes[i]
		l, ok := w.land[pr.id]
		if !ok || l != pr.ptr {
			continue // снято или заменено (повторный монолит) во время замера
		}
		if pr.sample.measured {
			l.onDisk = pr.sample.onDisk // последний замер — в запись события (on_disk=)
		}
		switch avScanLandClassify(pr.size, pr.prevOnDisk, pr.sample) {
		case avScanLandWait:
		case avScanLandProgress:
			l.lastProgress = now
		case avScanLandDone, avScanLandDrop, avScanLandExpired:
			delete(w.land, pr.id)
		case avScanLandStall:
			rec := avScanStallRecord{fileID: pr.id, fsPath: l.seen.fsPath, size: l.seen.fileSize,
				monolithLen: l.seen.length, timeoutOff: -1, timeoutLen: -1, onDisk: l.onDisk,
				elapsed: now.Sub(l.seen.at), basis: avScanBasisNoLanding, note: avScanNoteNoLanding, root: p.root}
			delete(w.land, pr.id)
			delete(w.seen, pr.id)
			state, emit := w.accountStallLocked(pr.id, now)
			rec.events, rec.files = state.Events, state.Files
			emissions = append(emissions, avScanEmission{rec: rec, emit: emit})
		}
	}
	w.mu.Unlock()
	for _, e := range emissions {
		p.emitAVScanStall(e.rec, e.emit) // Warn + маркер — только при emit
	}
	return true // реестр мог опустеть — цикл проверит это под mu на следующем тике
}
```

Общие для трёх основ части (выносятся из ветки `avScanStall` `noteAVScan`):

```go
// avScanEmission — событие к эмиссии: запись и решение дедупликации.
type avScanEmission struct {
	rec  avScanStallRecord
	emit bool
}

// accountStallLocked — учёт события под mu (счётчики events/files, first/last,
// дедупликация эмиссии по AVScanWarnInterval) — тело прежней ветки avScanStall.
func (w *avScanWatch) accountStallLocked(fileID uint64, now time.Time) (avScanState, bool)

// emitAVScanStall — вне mu: запись файла состояния (stateMu → mu, снимок),
// при emit — Warn FETCH_AV_STALL и маркер [progress] av-stall:.
func (p *Provider) emitAVScanStall(rec avScanStallRecord, emit bool)
```

### Точки встраивания

`serveFetchJob` (fetch.go) не меняется: `noteAVScan` уже вызывается после
ответа и `finish()` (:831-833), на каждой джобе файла.

```go
// noteAVScan — изменённые ветки (pkg/cfprovider/avstall.go).
	switch avScanClassify(av, seenAt, now) {
	case avScanMonolith:
		w.evictSeen(now)
		s := avScanSeen{at: now, length: av.leng, fsPath: av.fsPath, fileSize: av.fileSize}
		w.seen[av.fileID] = s
		if w.watchAVScanLandingLocked(av.fileID, s, now) {
			p.ensureAVScanLandLoopLocked()
		}
		w.mu.Unlock()
	case avScanStall:
		elapsed := now.Sub(seenAt)
		delete(w.seen, av.fileID) // одно требование — одно событие (I2)
		delete(w.land, av.fileID)
		// … учёт accountStallLocked и эмиссия — как прежде (основа A,
		// timeout_off/timeout_len — отвергнутая джоба, on_disk = -1)
	default:
		// Итерация 3: успешная explicit-джоба файла под наблюдением — признак
		// прогресса (гидратация требования идёт).
		if av.explicit && av.status == cfapi.StatusSuccess && !av.hrFail {
			if l, ok := w.land[av.fileID]; ok {
				l.lastProgress = now
			}
		}
		w.mu.Unlock()
	}

// noteAVScanHydrateFailed — основа C: FETCH_WHOLE_FILE … result=err при живом
// наблюдении — событие сразу; отмена гидратации (avScanHydrateAborted) и
// отсутствие наблюдения — без события.
func (p *Provider) noteAVScanHydrateFailed(fileID uint64, err error) {
	w := p.avScan
	if w == nil || fileID == 0 {
		return
	}
	w.mu.Lock()
	l, ok := w.land[fileID]
	if !ok {
		w.mu.Unlock()
		return
	}
	if avScanHydrateAborted(err) {
		// Отмена потребителем или другим процессом: требование снято —
		// наблюдение и запомненный ответ монолита (`seen`, половина пары)
		// снимаются без события, новая пара не образуется. Ожидающая пара
		// подтверждения (реестр `pair`, итерация 6) не снимается — O19.
		delete(w.land, fileID)
		delete(w.seen, fileID)
		w.mu.Unlock()
		logger.Debugf("av-stall: whole-file hydration canceled, event suppressed fileID=%d hresult=%#x", fileID, avScanHResultOf(err))
		return
	}
	now := p.clock.Now()
	rec := avScanStallRecord{fileID: fileID, fsPath: l.seen.fsPath, size: l.seen.fileSize,
		monolithLen: l.seen.length, timeoutOff: -1, timeoutLen: -1, onDisk: l.onDisk,
		elapsed: now.Sub(l.seen.at), basis: avScanBasisHydrateFailed, note: avScanNoteHydrateFailed, root: p.root}
	delete(w.land, fileID)
	delete(w.seen, fileID)
	var emit bool
	rec.events, rec.files, emit = w.accountStallLocked(fileID, now)
	w.mu.Unlock()
	p.emitAVScanStall(rec, emit)
}
```

Хук V2 (`runWholeFileHydrate`, fetch_wholefile.go:227-230) — после записи
`FETCH_WHOLE_FILE … result=err`, чтобы ссылка в `note=` на «предшествующую
запись» была верной:

```go
	if err != nil {
		logger.Warnf("%s", fetchWholeFileText(t.fileID, t.path, t.size, "err", waited, dur, err.Error()))
		p.noteAVScanHydrateFailed(t.fileID, err) // change fix-cfapi-av-scan-stall, итерация 3
		return
	}
```

`Provider.Stop` (provider.go:893-898) — до `p.awaitWorkers()`:

```go
	p.avScan.stopLanding()
```

### Отмена гидратации — не событие (предикат по коду ошибки)

Основа C не различает отказ гидратации и её отмену: `osStore.Hydrate`
завершается ошибкой в обоих случаях — W5 design.md V2 исходит из того, что
закрытие редактора во время гидратации даёт `result=err`. Если при этом
требование платформы снято (потребитель ушёл, никто не ждёт посадки),
событие ложно (R9 прежней редакции).

Различитель строится по самой ошибке. `defaultHydrateRange`
(pkg/cfprovider/hydration.go:512-513) заворачивает отказ
`CfHydratePlaceholder` через `%w`, `hydrateRanges` (:439) — ещё раз через
`%w`, поэтому до хука доходит исходный `*cfapi.HRESULTError` с кодом
возврата cldapi.dll (pkg/cfapi/cfapi.go:67-74; `hresult`, :77-82). Существующий
`cfapi.ClassifyFilterError` (pkg/cfapi/errorclass.go:119-156) среди HRESULT
распознаёт только `0x80070057` и «не плейсхолдер», остальное относя к
`internal`, — поэтому предикат свой, в `avstall.go`; `pkg/cfapi` не меняется.

```go
// avScanHydrateAbortCodes — коды возврата операции гидратации (младшие 32
// бита HRESULT), означающие отмену потребителем или другим процессом, а не
// отказ гидратации. Формы: HRESULT_FROM_WIN32(code) = 0x80070000 | code;
// HRESULT_FROM_NT(status) = status | FACILITY_NT_BIT (0x10000000).
var avScanHydrateAbortCodes = map[uint32]bool{
	hresultCancelResponseRejected: true, // 0x8007018E — ERROR_CLOUD_FILE_REQUEST_CANCELED (398) ← STATUS_CLOUD_FILE_REQUEST_CANCELED
	0x80070189:                    true, // ERROR_CLOUD_FILE_REQUEST_ABORTED (393) ← STATUS_CLOUD_FILE_REQUEST_ABORTED
	0x800703E3:                    true, // ERROR_OPERATION_ABORTED (995) ← STATUS_CANCELLED
	0x800704D3:                    true, // ERROR_REQUEST_ABORTED (1235)
	0xD0000120:                    true, // HRESULT_FROM_NT(STATUS_CANCELLED 0xC0000120)
	0xD000CF16:                    true, // HRESULT_FROM_NT(STATUS_CLOUD_FILE_REQUEST_ABORTED 0xC000CF16)
	0xD000CF1B:                    true, // HRESULT_FROM_NT(STATUS_CLOUD_FILE_REQUEST_CANCELED 0xC000CF1B)
}

// avScanHResultOf — код HRESULT ошибки; 0 — в цепочке нет *cfapi.HRESULTError.
func avScanHResultOf(err error) uint32 {
	var hr *cfapi.HRESULTError
	if errors.As(err, &hr) {
		return uint32(hr.Code)
	}
	return 0
}

// avScanHydrateAborted — чистый предикат: ошибка Hydrate означает отмену
// потребителем или другим процессом, а не отказ гидратации.
func avScanHydrateAborted(err error) bool {
	return avScanHydrateAbortCodes[avScanHResultOf(err)]
}
```

`hresultCancelResponseRejected` (fetch_diagnostics.go:48, `0x8007018e`) —
тот же код в другой роли: им `CfExecute` отвергает ответ-отмена; в таблице он
означает ERROR_CLOUD_FILE_REQUEST_CANCELED как код завершения
`CfHydratePlaceholder`. NT-формы включены на случай, если cldapi.dll
возвращает `HRESULT_FROM_NT`, а не `HRESULT_FROM_WIN32`. Значения сверены с
Windows SDK 10.0.26100.0 — той же версией, что у `pkg/cfapi/status.go`
(`shared/winerror.h`: 2856 — REQUEST_ABORTED 393, 2901 — REQUEST_CANCELED
398, 6515 — OPERATION_ABORTED 995, 8022 — REQUEST_ABORTED 1235;
`shared/ntstatus.h`: 4737, 12808, 12853). `ERROR_CANCELLED` (1223) и
`ERROR_CONNECTION_ABORTED` (1236) в таблицу не входят — для cldapi.dll не
документированы; появление в замере — основание дополнить таблицу (O12).

Решение по отмене (`noteAVScanHydrateFailed`): наблюдение посадки и ожидание
пары того же `FileID` снимаются без события, счётчики не меняются; Debug-
запись `av-stall: whole-file hydration canceled, event suppressed
fileID=<d> hresult=<код>` (без имени `FETCH_AV_STALL` — его ищут по имени).
Warn `FETCH_WHOLE_FILE … result=err` остаётся уровнем Warn, как в V2
(уровень сверяет `TestFetchWholeFileHydrateErrorReleases`); запись и уровень
change `fix-cfapi-write-cold-placeholder` не меняются.

Проверки (pkg/cfprovider/avstall_land_test.go): `TestAVScanHydrateAborted` —
таблица-тест предиката; ключи таблицы сверяются с оракулами: Win32 —
`0x80070000|398`, `0x80070000|393`, `0x80070000|995`, `0x80070000|1235`,
NTSTATUS — `uint32(cfapi.StatusCancelled)|0x10000000` и родственные;
каждая ошибка — голая и завёрнутая дважды
через `%w`, как hydration.go:513 и :439; случаи «отмена — события нет» — в
`TestAVScanLandHydrateFailed` и `TestRunWholeFileHydrateErrNotifiesAVScan`.
Ошибки в тестах задаются преобразованием переменной
(`cfapi.HRESULT(int32(code))`): константа `cfapi.HRESULT(0x800703E3)` не
компилируется — переполнение int32.

Что отменой не считается и даёт событие C, как прежде:

| Код / ошибка | Класс | Почему событие остаётся |
|---|---|---|
| `0x80070020` — ERROR_SHARING_VIOLATION при `CfOpenFileWithOplock` (файл открыт другим процессом) | занятость | Требование платформы не снято: потребитель ждёт посадки и через ~120 с получает ошибку — это и есть неудовлетворённое требование |
| `0x800701AA` — ERROR_CLOUD_FILE_REQUEST_TIMEOUT (426; им завершается операция потребителя в S10 — «map failed 426»), `0xD000CF1F` — HRESULT_FROM_NT(STATUS_CLOUD_FILE_REQUEST_TIMEOUT `0xC000CF1F`) и прочие коды таймаута | платформа не дождалась | Гидратация не завершена вовремя (файл крупнее платформенного ожидания) |
| отказ backend, `Lstat`, «не плейсхолдер», неизвестный HRESULT | отказ | Предикат консервативен: событие подавляется только для опознанных кодов отмены |

Ограничения:

- Код, которым `CfHydratePlaceholder` завершается при закрытии редактора во
  время гидратации, на стенде не измерен: записи `FETCH_WHOLE_FILE …
  result=err err=…` в собранных трассах нет. Таблица построена по заголовкам
  SDK, а не по замеру: какие из её кодов cldapi.dll возвращает для отмены и
  в какой форме (Win32 или NT) — не проверено; полнота проверяется замером
  в S11 (W5) — код вне таблицы дополняет её (O12).
- Один и тот же код может означать и отмену потребителем, и отмену фильтром
  по собственному таймауту: во втором случае событие пропускается (R14).
- Второй сигнал — «explicit-джоба файла отменена фильтром», видимый
  `noteAVScan`, — отклонён: `noteAVScanHydrateFailed` может прийти раньше,
  чем воркер явной джобы дойдёт до `noteAVScan` (гонка по порядку).

### Льготный период: значения и связь с платформой и V2

| Константа | Значение | Обоснование |
|---|---|---|
| `AVScanLandPoll` | 1 с | Замер — один `StandardInfoOf` (запросный хендл без data-доступа). Читатель через кэш сажает данные к первому замеру (design.md V2: E5 — `alloc` = размер на +297 мс; P5 — `skip` на 250 мс для 256 МиБ): здоровое наблюдение живёт один тик |
| `AVScanLandGrace` | 30 с | Снизу ограничено здоровой задержкой до первого прогресса после ответа монолита на движке с V2: `wholeFileSettleMax` 1 с + такт 250 мс + открытие `CfOpenFileWithOplock` + первая explicit-джоба (16 МиБ читаются из backend за 1.7 с — трасса S10), то есть единицами секунд; 30 с — запас порядка 10× и 30× к `wholeFileSettleMax`. Сверху — платформенным ожиданием после ответа 2 × 60 с (F22; S10 — 120.4 с до ошибки 426): событие должно попасть в журнал до ошибки потребителя, поэтому `AVScanLandGrace + AVScanLandPoll < 60 с` (половина ожидания). Не 10 с: под нагрузкой (32 исполнителя V2, очередь задач) старт гидратации откладывается — ложные события. Не 60/120 с: Warn совпал бы с ошибкой потребителя и не помогал локализации |
| `AVScanLandMaxAge` | 10 мин (= `AVScanPairWindow`) | Потолок возраста наблюдения: гидратация 1 ГиБ с ответом ≈ 310 с (оценка раздела «Follow-up» design.md V2); с прогрессом наблюдение живёт до завершения, без прогресса событие не позднее 31 с; старше потолка — без события |
| `AVScanLandWatchLimit` | 256 | Потолок одновременных наблюдений: не более 256 `StandardInfoOf` в секунду в худшем случае (шторм требований на движке без V2) |

«Нет посадки» означает отсутствие ПРОГРЕССА, а не «меньше размера»:
гидратация 1 ГиБ идёт минуты, посадка крупного файла идёт шагами по
готовности диапазонов (P6 design.md V2), поэтому критерий B следит за
`lastProgress`, а не за `OnDiskDataSize < size`, а explicit-джобы
гидратации и каждый шаг посадки продлевают льготу.

### Формат записи FETCH_AV_STALL

Единый набор ключей для всех основ (приложение разбирает запись по имени;
порядок ключей и типы значений прежние, добавлен один ключ `on_disk=`):

```go
// avScanStallRecord — поля Warn-записи FETCH_AV_STALL (все основы события).
type avScanStallRecord struct {
	fileID                 uint64
	fsPath                 string
	size, monolithLen      int64
	timeoutOff, timeoutLen int64 // отвергнутая джоба основы A; -1 — её нет
	onDisk                 int64 // последний замер посадки; -1 — замера не было
	elapsed                time.Duration
	events                 int64
	files                  int
	basis, note            string
	root                   string
}

const (
	avScanNotePair = "the engine sees the kernel request range only; the pair comes from opening a cold file for write, from section mapping after FILE_FLAG_SEQUENTIAL_SCAN and from real-time antivirus scans"
	avScanNoteNoLanding = "the engine sees the kernel request range and the on-disk data size only; a whole-file request answered with no new on-disk data also comes from opening a cold file for write, from section mapping after FILE_FLAG_SEQUENTIAL_SCAN, from real-time antivirus scans and from streaming a whole file with a single read on engine builds without whole-file hydration"
	avScanNoteHydrateFailed = "the engine's own hydration of the whole-file request failed; the error is in the preceding FETCH_WHOLE_FILE result=err record"
	avScanRemedy = "the engine must hydrate whole-file requirements itself (FETCH_WHOLE_FILE in the serve log); if the events persist, add a Defender exclusion for %s"
)

// avScanStallText — Warn-запись (чистая функция; тесты сверяют текст).
func avScanStallText(r avScanStallRecord) string {
	return fmt.Sprintf("FETCH_AV_STALL fileID=%d path=%s size=%d monolith_off=0 monolith_len=%d timeout_off=%d timeout_len=%d elapsed=%ds on_disk=%d events=%d files=%d basis=%s note=\"%s\" remedy=\""+avScanRemedy+"\"",
		r.fileID, r.fsPath, r.size, r.monolithLen, r.timeoutOff, r.timeoutLen,
		int(r.elapsed.Seconds()), r.onDisk, r.events, r.files, r.basis, r.note, r.root)
}
```

Значения полей по основам:

| Поле | A — пара | B — нет посадки | C — неудачная гидратация |
|---|---|---|---|
| `timeout_off=` / `timeout_len=` | отвергнутая джоба | `-1` / `-1` | `-1` / `-1` |
| `elapsed=` | от ответа монолита до отказа | от ответа монолита до события (≥ `AVScanLandGrace`) | от ответа монолита до `result=err` |
| `on_disk=` | `-1` | последний замер (`0` — данных нет); `-1` — замеров не было | последний замер; `-1` — замеров не было |
| `note=` | `avScanNotePair` | `avScanNoteNoLanding` | `avScanNoteHydrateFailed` |

Дословные тексты (золотые тесты; корень `C:\Users\u\AgioDrive`, файл
`doc.bin` размером 1 МиБ):

```text
FETCH_AV_STALL fileID=7 path=C:\Users\u\AgioDrive\doc.bin size=1048576 monolith_off=0 monolith_len=1048576 timeout_off=-1 timeout_len=-1 elapsed=30s on_disk=0 events=1 files=1 basis=whole-file-fetch-answered-no-landing note="the engine sees the kernel request range and the on-disk data size only; a whole-file request answered with no new on-disk data also comes from opening a cold file for write, from section mapping after FILE_FLAG_SEQUENTIAL_SCAN, from real-time antivirus scans and from streaming a whole file with a single read on engine builds without whole-file hydration" remedy="the engine must hydrate whole-file requirements itself (FETCH_WHOLE_FILE in the serve log); if the events persist, add a Defender exclusion for C:\Users\u\AgioDrive"

FETCH_AV_STALL fileID=7 path=C:\Users\u\AgioDrive\doc.bin size=1048576 monolith_off=0 monolith_len=1048576 timeout_off=-1 timeout_len=-1 elapsed=3s on_disk=0 events=1 files=1 basis=whole-file-hydration-failed note="the engine's own hydration of the whole-file request failed; the error is in the preceding FETCH_WHOLE_FILE result=err record" remedy="the engine must hydrate whole-file requirements itself (FETCH_WHOLE_FILE in the serve log); if the events persist, add a Defender exclusion for C:\Users\u\AgioDrive"

FETCH_AV_STALL fileID=7 path=C:\Users\u\AgioDrive\doc.bin size=1048576 monolith_off=0 monolith_len=1048576 timeout_off=65536 timeout_len=4096 elapsed=121s on_disk=-1 events=1 files=1 basis=whole-file-fetch-answered-then-request-timeout note="the engine sees the kernel request range only; the pair comes from opening a cold file for write, from section mapping after FILE_FLAG_SEQUENTIAL_SCAN and from real-time antivirus scans" remedy="the engine must hydrate whole-file requirements itself (FETCH_WHOLE_FILE in the serve log); if the events persist, add a Defender exclusion for C:\Users\u\AgioDrive"
```

`remedy` изменён на «if the events persist» (было «if the pair persists»):
пара — не единственная основа; остальной текст тот же.

### Счётчики, маркер, status, файл состояния

Без изменений по формату и семантике: `events` и `files` растут на каждое
событие любой основы; маркер `[progress] av-stall: events=<N> files=<K>
last=<unix>` (INFO); строка `AV stall:` в `clouddrive status`; файл
`av-stall.txt` (`events`, `files`, `first`, `last`). Основы различает только
`basis=` Warn-записи — маркер и `status` счётчики по основам не делят
(контракт приложения не меняется).

Дедупликация:

- эмиссии — как прежде (I4): Warn и маркер не чаще 1 / `AVScanWarnInterval`,
  первое событие — сразу;
- инцидента (I2): событие по любой основе снимает `seen` и `land` того же
  `FileID` — одно требование платформы даёт не более одного события;
  повторный монолит того же файла (повтор запроса платформой через ~120 с,
  новое открытие) — новое требование и новое наблюдение.

### Инвариант I1 для итерации 3

- `noteAVScan` по-прежнему выполняется после ответа и `finish()`; добавлены
  только O(1) операции с картами под мьютексом детектора.
- Замеры `StandardInfoOf` — только в цикле наблюдения, вне пула FETCH и вне
  пути ответа; на пути ответа по-прежнему нет ни одного `StandardInfoOf`,
  `Hydrate`, `CfHydratePlaceholder`.
- Детектор не вызывает `Hydrate`, не ставит флаг отмены, не меняет постановку
  задачи V2 (сборка без тега `nowholefile`).
- Тест `TestServeFetchJobNotifiesAVScan` дополнен: ответ монолита и
  последующих джоб не изменился при живом наблюдении.

### Воспроизведение S10 на сборке линии (тег сборки nowholefile)

На финальной сборке линии V2 сажает данные любого требования, поэтому
естественного stall'а нет. Явный способ — тест-сборка из линии с тегом
`nowholefile`, отключающим только постановку задачи V2:

```go
// pkg/cfprovider/fetch_wholefile_on.go [НОВЫЙ]
//go:build windows && !nowholefile
// +build windows,!nowholefile

// wholeFileHydrationEnabled — хук гидратации требования включён (сборка по
// умолчанию).
func wholeFileHydrationEnabled() bool { return true }

// pkg/cfprovider/fetch_wholefile_off.go [НОВЫЙ]
//go:build windows && nowholefile
// +build windows,nowholefile

// wholeFileHydrationEnabled — тест-сборка гейта S10 (change
// fix-cfapi-av-scan-stall): постановка задачи V2 отключена тегом сборки.
func wholeFileHydrationEnabled() bool { return false }
```

```go
// scheduleWholeFileHydration — первая проверка (pkg/cfprovider/fetch_wholefile.go).
	if !wholeFileHydrationEnabled() {
		logger.Debugf("%s", fetchWholeFileDropText(job.FileID, p.onTheFlyPathOf(job), job.FileSize, "disabled-by-build-tag"))
		return false
	}
```

`fetchWholeFileDropText(fileID, path, size, reason)` — существующий текст
`result=drop reason=queue-full` сохраняется дословно (вызов передаёт
`"queue-full"`).

- Команда сборки: `CGO_ENABLED=0 go build -tags
  cfapionly,nosqlite,nogspt,nogateway,nowebdav,nowholefile .`
- Признак тест-сборки в журнале serve: на каждый whole-file ответ —
  Debug-строка `FETCH_WHOLE_FILE fileID=… path=… size=… result=drop
  reason=disabled-by-build-tag`; записей `result=skip|ok|err` нет.
- Тег существует только для стендовой сборки; в линию и релизные сборки не
  входит (DoD: BUILD без тега — основной, с тегом — проверка компиляции).
  Переключатель env отклонён: вторая ветка поведения в проде без нужды.
- С тегом выполняются только BUILD и VET (компиляция тестов); TEST/DET — без
  тега: тесты V2 (`fetch_wholefile_test.go`) ожидают постановку задачи.
- Отклонённая альтернатива — сборка из истории линии до влития V2 с
  cherry-pick итерации 3 (как `int2a-bdc9a5f3`): требует ручной сборки вне
  линии и правки хука C, которого в том дереве нет.

### Решения итерации 3

| # | Решение | Обоснование | Альтернатива, отклонённая |
|---|---|---|---|
| D9 | Событие — три основы (A пара, B нет посадки, C неудачная гидратация); одна снимает ожидания остальных | B не зависит от второй джобы — единственная основа, работающая в тишине 120 с (S10) и с V2; A сохранена как точная сигнатура для среды, где посадка ненаблюдаема; C — быстрый и точный признак отказа лечения | Оставить только A — детектор слеп (S10) и бесполезен с V2; заменить A на B — потеря точной сигнатуры |
| D10 | B — отсутствие прогресса: рост `OnDiskDataSize` или успешная explicit-джоба файла продлевают льготу `AVScanLandGrace` | Гидратация крупного файла идёт минутами и сажается шагами; критерий «меньше размера» дал бы ложное событие на каждом большом файле | Порог «меньше размера через N секунд» |
| D11 | `AVScanLandGrace` = 30 с, `AVScanLandPoll` = 1 с, инвариант `Grace + Poll < 60 с` и `Grace > wholeFileSettleMax` (тест констант) | Снизу — здоровый старт гидратации (единицы секунд, 30× запас к `wholeFileSettleMax`); сверху — половина платформенного ожидания 120 с: событие в журнале до ошибки потребителя | 10 с (ложные под нагрузкой); 60–120 с (совпадает с ошибкой) |
| D12 | Один цикл наблюдения на провайдера с реестром ≤ 256, ленивый запуск и выход при пустом реестре; `p.clock` | Горутина на файл держалась бы ≥ 30 с на каждое чтение целиком (поток требований читателей — design.md V2 D10); один таймер проще тестируется на `fakeClock` | Горутина на файл; опрос из репортёра прогресса |
| D13 | Формат записи единый: `timeout_off=-1 timeout_len=-1` без отвергнутой джобы, новый ключ `on_disk=`, `basis=` называет основу | Один парсер для приложения; `-1` — принятое в коде «значения нет» (`fileSize = -1`, `prevOnDisk = -1`); остальной порядок ключей прежний | Отдельный формат записи на основу; `na` вместо `-1` |
| D14 | Тег сборки `nowholefile` — способ воспроизвести S10 на линии | Детерминированная сборка из линии, ноль влияния на прод; env-переключатель — постоянная вторая ветка | env-переключатель; сборка из истории |
| D15 | `remedy` — «if the events persist» | Честность I3: remedy относится ко всем основам | Оставить «pair» для B и C |
| D16 | Основа C подавляется предикатом `avScanHydrateAborted` по коду HRESULT ошибки гидратации; отмена снимает наблюдение и запомненный ответ монолита (`seen`, половина пары) без события, новая пара не образуется; ожидающая пара подтверждения (реестр `pair`, итерация 6) не снимается — O19 | Ошибка доходит до хука как `*cfapi.HRESULTError` (цепочка `%w`), код различает отмену и отказ; после отмены потребителя требование снято и событие ложно. Sharing violation и таймауты отменой не считаются: требование не снято | Подавлять по признаку «explicit-джоба файла отменена» (гонка порядка вызовов); оставить любой `result=err` событием (ложные события при закрытии редактора); расширять `cfapi.ClassifyFilterError` (чужой change, все потребители классов) |

### Риски итерации 3

| # | Риск | Митигация |
|---|---|---|
| R8 | Ложное событие B на потоковом чтении файла целиком одним `ReadFile` (S2 design.md V2) — только на движке без V2: посадки нет, stall нет | На финальной сборке V2 гидрирует файл — посадка есть; `note=` называет источник; S10 читается по секции/правке; ограничение — в runbook |
| R9 | Событие C при легальной отмене: закрытие редактора во время гидратации (W5 design.md V2) даёт `result=err` | Снят предикатом `avScanHydrateAborted` (D16) для опознанных кодов отмены; остаточный риск — код отмены вне таблицы (таблица дополняется по замеру S11, O12) |
| R14 | Пропуск события: платформа завершает гидратацию по собственному таймауту тем же кодом отмены, что и потребитель | Требование при этом всё ещё ждёт потребитель, а наблюдение снято. Замер S11 фиксирует коды (W5 — отмена потребителем; файл 1 ГиБ — гидратация длиннее платформенного ожидания). Признак реализации — Debug-запись подавления на файле 1 ГиБ при том, что операция потребителя завершилась ошибкой: эскалация архитектору, отмена распознаётся дополнительным признаком |
| R10 | Ложное событие B на движке с V2 при перегрузке: задача ждёт исполнителей дольше 30 с | 32 исполнителя и очередь 1024 (D10 design.md V2); `FETCH_WHOLE_FILE … waited=` показывает задержку; S11 с потоком требований |
| R11 | Межшаговый интервал посадки крупного файла больше `AVScanLandGrace` (шаги посадки не измерены) | explicit-джобы гидратации считаются прогрессом; S11 включает файл 1 ГиБ; при провале `AVScanLandGrace` увеличивается (константа, тест констант) |
| R12 | Цикл наблюдения числится в `p.wg` и при `Stop` выполняет `StandardInfoOf` | Один syscall; `Stop` ограничен `stopWait` — тот же компромисс, что у FETCH-пробы |
| R13 | Тег `nowholefile` попадёт в релизную сборку | В задачах — BUILD обоих вариантов; признак тест-сборки (`result=drop reason=disabled-by-build-tag`) виден в журнале serve; решение о сборке — вне change |

### Дельта спеки итерации 3

Правка собственных ADDED-требований (change не архивирован, MODIFIED не
требуется): «Детектор AV-stall распознаёт паттерн по данным фильтра» (три
основы, одно требование — одно событие), «Запись FETCH_AV_STALL и
дедупликация» (ссылка на основы), «Stall требования весь файл не зависит от
антивируса» (сценарий «Стенд без антивируса» — событие по отсутствию
посадки); добавлены «Детектор AV-stall распознаёт отсутствие посадки
данных», «Наблюдение посадки ограничено», «Неудачная гидратация требования —
событие AV-stall» (включая сценарий «Отмена гидратации потребителем»),
«Запись FETCH_AV_STALL различает основы события». Тексты —
specs/domain-cfapi-provider/spec.md.

### Runbook итерации 3

Правки docs/en/deployment/agio-drive-antivirus-exclusion.md (остальное — без
изменений).

**Root cause** — абзац «Mechanism (engine trace)» дополнить предложением:

> With the antivirus excluded and no engine hydration, the platform may issue
> no further callback at all after the answer: the operation fails after about
> 120 s (error 426) and the allocation stays 0.

Абзац «The engine cannot see the consumer …» заменить:

> The engine cannot see the consumer: it sees the kernel request range and
> the on-disk data size only. It reports `FETCH_AV_STALL` on three grounds,
> named in the `basis=` field:
>
> - `whole-file-fetch-answered-then-request-timeout` — a later request of
>   the same file is rejected after a whole-file answer;
> - `whole-file-fetch-answered-no-landing` — no new on-disk data appears for
>   30 seconds after a whole-file answer;
> - `whole-file-hydration-failed` — the engine's own hydration of the request
>   failed (see the preceding `FETCH_WHOLE_FILE … result=err` line).
>
> On an engine build without whole-file hydration, a whole file streamed with
> a single read also leaves no on-disk data and is reported on the second
> ground.

**How to verify**, шаг 4 — текст записи:

> 4. The engine log must not contain new `FETCH_AV_STALL` records. Every
>    record carries the remedy text:
>    `remedy="the engine must hydrate whole-file requirements itself (FETCH_WHOLE_FILE in the serve log); if the events persist, add a Defender exclusion for <root>"`.

**Limits** — дополнительные пункты:

> - A hydration canceled by the consumer or by another process (the user
>   closes the file while the engine is still hydrating it) is not reported
>   as `FETCH_AV_STALL`: the engine writes `FETCH_WHOLE_FILE … result=err` and
>   a Debug line `av-stall: whole-file hydration canceled, event suppressed`.
>   Only known cancellation codes are recognized; any other code is reported
>   as `basis=whole-file-hydration-failed` — the code is in the adjacent
>   `FETCH_WHOLE_FILE … err=` line.
> - On engine builds without whole-file hydration, a whole file read with a
>   single streaming request is reported as `basis=…-no-landing` although no
>   operation stalls.

### Одно окно «Defender активен»

S1–S2 итерации 1–2 написаны под движок без гидратации требования. На
финальной сборке линии (с V2) требование удовлетворяет сам движок: висяка и
события может не быть вовсе — это правильный исход. Поэтому гейты разделены
по сборкам; одно окно (снятие исключения владельца sync root, возврат после)
покрывает оба тура. Замена бинарника и рестарт движка — только по объявлению.

| Гейт | Сборка | Условие | PASS |
|---|---|---|---|
| S1V (≡ W4 design.md V2) | финальная, с V2 | Defender активен на root; холодные плейсхолдеры не меньше 64 КиБ: (i) открытие на чтение без записи и без секции; (ii) правка 4 МиБ (Open RW → запись → `Flush` → `Close`); (iii) секция после `FILE_FLAG_SEQUENTIAL_SCAN`, 16 МиБ; через 1 мин — повтор на свежих холодных файлах | (i) открытие завершено без ошибки; (ii) `Flush` ≤ 10 с (порог W1), байт изменён; (iii) ≤ 10 с (порог W7), без ошибки 426, `alloc` = размер; на каждый файл — `FETCH_WHOLE_FILE … result=ok` или `result=skip`; ни одной записи `FETCH_AV_STALL` любой основы, ни одного `[progress] av-stall:`; `clouddrive status` → `AV stall:   none` |
| S2V | финальная, с V2 | то же спустя > 10 мин | событий по-прежнему нет: `AV stall:   none` |
| S1-noV2 | тест-сборка `nowholefile` | Defender активен на root; чужой процесс открывает холодный плейсхолдер (16 МиБ) дважды с паузой 1 мин | признак сборки `result=drop reason=disabled-by-build-tag`, записей `result=skip\|ok\|err` нет; каждое открытие длится 120–122 с; не позднее 31 с после ответа монолита первого открытия — Warn `FETCH_AV_STALL` с `basis=whole-file-fetch-answered-no-landing timeout_off=-1 timeout_len=-1`, маркер `[progress] av-stall: events=1 files=1 last=…`; после второго открытия новых Warn и маркера нет, `status` → `events=2 files=1`; отвергнутая джоба `0x8007018e` после первого открытия (`FETCH_CANCEL_REJECTED`) счётчик не увеличила |
| S2-noV2 | тест-сборка `nowholefile` | то же спустя > 10 мин | вторая Warn и второй маркер |

Критерии чтения S1V: событие отсутствует — PASS. Появилась запись с основой
итерации 3 (`…-no-landing`, `whole-file-hydration-failed`) — детектор
сработал верно, но посадка под Defender реально не удалась: S1V не пройден,
разбор по соседнему `FETCH_WHOLE_FILE … result=err` (дефект гидратации, не
детектора). Появилась парная запись (`basis=…-then-request-timeout`) —
ложная пара на движке с V2: S1V не пройден как дефект детектора.

Порядок окна: тур A — финальная сборка (S1V, W4, ожидание > 10 мин, S2V;
≈ 12 мин); тур B — тест-сборка `nowholefile` (S1-noV2 ≈ 5 мин, ожидание >
10 мин, S2-noV2; ≈ 13 мин), затем возврат исключения и S10 на той же
тест-сборке. Пороги S1V взяты из гейтов V2 W1/W7 (≤ 10 с), а не «≤ 5 с»:
под активным Defender время не измерялось, W1 — доказанный порог (spike
2.5 с без Defender); порог 5 с — ориентир.

Уточнение по стенду (Integration #2, этап C, тур A, 2026-12-19; линия
98a2cbce): исход «событий нет» под активным Defender не достигается, и это
не дефект гидратации. Все шесть файлов S1V (r1/e1/m1, r2/e2/m2) дали
одинаковую картину: требование «весь файл» отвечено через 1,25 с
(`waited=1251ms`), но посадка первого ответа не состоялась — платформа
повторила требование через ≈117 с, второй ответ сел,
`FETCH_WHOLE_FILE … result=ok dur≈119 с`. Детектор зачёл по одному событию
основы B на файл (`events` 4 → 9); Warn и маркер выведены дважды — при первом
событии и спустя интервал дедупа `AVScanWarnInterval` (10 мин: r1 15:16:06,
m2 15:27:37); парной основы нет (ни одной отвергнутой джобы `0x8007018e`, ни
одной отмены за окно тура). Потребитель: (i) открытие на чтение 120,6–120,7 с,
(iii) `open=120,4–120,5 с`, `map` 3,1 с — то же ≈120 с, что и на сборке без
V2 (S1-noV2: 120–122 с) и что доказано утром 19.12 A/B/A (121 с на открытие
без исключения, 11 мс с исключением): задержка принадлежит платформе с
активным Defender, движок на неё не влияет. V2 под активным Defender лечит то,
что может: ответ данными за 1,25–3 с и (ii) `Flush` правки 451–541 мс (до V2 —
висяк 60–121 с до `Flush`).

Скорректированные критерии S1V/S2V: (i)–(iii) и `result=ok|skip` на каждый
файл — как выше; записи `FETCH_AV_STALL` — только основы
`whole-file-fetch-answered-no-landing`, ни одной парной; каждый выведенный
Warn имеет маркер `[progress] av-stall:`; `status` → `events > 0`. Критерий
«событий нет» остаётся за S11 (Defender исключён). Исход «основа B +
`result=err`» — дефект гидратации, как и прежде.

Парная основа A на стенде в чистом виде не выделяема: на движке без V2
основана B срабатывает через 30 с и снимает ожидание пары. A покрыта
юнит-тестами (`TestAVScanClassify`, `TestServeFetchJobNotifiesAVScan`,
`TestAVScanEmissionDedup`, `TestAVScanLandOneRequirementOneEvent`) и на
стенде проверяется только дедупом (отвергнутая джоба не увеличивает
`events`).

### Гейты итерации 3

| # | Проверка | Порог |
|---|---|---|
| S10 | Defender исключён; тест-сборка линии с тегом `nowholefile`; чужой процесс создаёт секцию холодных 16 МиБ после `FILE_FLAG_SEQUENTIAL_SCAN` (либо правит холодный 4 МиБ — для варианта с правкой учитывается повторный монолит через ~120 с) | не позднее 31 с после ответа монолита — Warn `FETCH_AV_STALL` с `basis=whole-file-fetch-answered-no-landing timeout_off=-1 timeout_len=-1 on_disk=0 elapsed=30s events=1 files=1`, маркер `[progress] av-stall: events=1 files=1 last=…`; `clouddrive status` → `events=1 files=1 …`; операция потребителя длится 60–121 с и завершается ошибкой (V2 отключён — не лечится); в журнале `result=drop reason=disabled-by-build-tag`, ни одной `result=skip\|ok\|err` |
| S11 | Финальная сборка линии (без тега): правка холодного 4 МиБ, рабочее mmap (flags 0), seq-mmap 16 МиБ, `clouddrive hydrate`, pin-revalidate; файл 1 ГиБ (seq-mmap или правка — гидратация идёт минуты); W5 — закрыть редактор во время гидратации требования (правка холодного 256 МиБ, `Close` до завершения `Flush`) | событий нет (`AV stall:   none`); событие — только при `FETCH_WHOLE_FILE … result=err` (`basis=whole-file-hydration-failed`, сразу за записью `result=err`) либо отсутствии прогресса посадки ≥ 30 с (`basis=…-no-landing`); на файле 1 ГиБ — ни одного события на всём времени гидратации; W5 — `FETCH_WHOLE_FILE … result=err err=…` записан, Debug `av-stall: whole-file hydration canceled, event suppressed … hresult=<код>`, `FETCH_AV_STALL` нет, `status` — `none`; код HRESULT зафиксировать в отчёте (O12): код вне таблицы — задача 10.4 дополняет её; на файле 1 ГиБ Debug-записи подавления при ошибке потребителя нет (иначе R14 — эскалация) |
| S12 (итерация 4) | Defender исключён; финальная сборка линии с итерацией 4; **S12a** — W5k: правка холодного 256 МиБ (редактора убить на 12 с → повторная правка), после `FETCH_WHOLE_FILE … result=ok` и `alloc` = размер удалить файл с каталогом сразу (≤ 5 с), наблюдение ≥ 90 с после удаления; **S12b** — та же правка без удаления; **S12c** — S10 на тест-сборке `nowholefile` с итерацией 4 | **S12a:** ни одной записи `FETCH_AV_STALL` любой основы, ни одного `[progress] av-stall:`, `clouddrive status` → `AV stall:   none`; в течение 3 с после удаления — Debug `av-stall: landing watch dropped, file gone fileID=<FileID>` (serve `--verbose`), далее по файлу ни событий, ни второй записи снятия. **S12b:** `result=ok`, ни событий, ни маркера, ни Debug-записей `av-stall: landing watch`. **S12c:** порог S10 без изменений — Warn `basis=whole-file-fetch-answered-no-landing … on_disk=0 elapsed=30s` не позднее 31 с (детектор не онемел). Подробные PASS/FAIL и оговорка по ошибке иного класса — tasks.md 11.5, design.md «Итерация 4», «Стенд-гейт S12» |
| S12p (итерация 5) | Defender исключён; финальная сборка линии с итерацией 5; правка холодного 256 МиБ, после ответа монолита и до `HYDRATE_SUMMARY` редактор убит и файл удалён не позднее 1 с после ответа; наблюдение ≥ 90 с после `FETCH_WHOLE_FILE … result=err` | записан `FETCH_WHOLE_FILE … result=err` (сценарий состоялся); ни одной записи `FETCH_AV_STALL` любой основы, ни одного `[progress] av-stall:`, `clouddrive status` → `AV stall:   none`; Debug-запись снятия ровно одна: `av-stall: whole-file hydration failed, event suppressed fileID=<FileID> reason=path-gone hresult=0x80070185 err=<…>` (допускаются `reason=file-replaced` либо пара `… event deferred fileID=<FileID> …` + `av-stall: landing watch dropped, file gone fileID=<FileID>` — неопределённая проверка, R21/R22/R23). Красный-до — 6ac4a1ff, 18:10:59: Warn `basis=whole-file-hydration-failed` и маркер. Подробные PASS/FAIL — tasks.md 12.5, design.md «Итерация 5», «Стенд-гейт S12p» |

### Open Questions итерации 3

- **O9 — `AVScanLandGrace` = 30 с** — значение принято по расчёту (D11);
  подтвердить по S10 (событие не позднее 31 с) и S11 (нет ложных событий под
  нагрузкой); при провале S11 — увеличить константу.
- **O10 — шаги посадки крупного файла** (интервал между ростами
  `OnDiskDataSize` при гидратации 1 ГиБ) не измерены: S11 с файлом 1 ГиБ
  фиксирует трассу; при интервале > 30 с без explicit-джоб между шагами —
  основание увеличить `AVScanLandGrace`.
- **O11 — `remedy` «if the events persist»** — снят: по проверке основной
  сессии (2026-12-19, репозиторий приложения agio-drive, worktree
  cfapi-drive-app) дословных сопоставлений `FETCH_AV_STALL` / `remedy=` /
  `AV stall` в коде приложения нет — текст записи никто не разбирает;
  маркер и `status` не меняются.
- **O12 — код HRESULT при отмене гидратации потребителем** (закрытие
  редактора во время гидратации) не измерен; таблица
  `avScanHydrateAbortCodes` построена по заголовкам Windows SDK 10.0.26100.0
  (`winerror.h`, `ntstatus.h`). Замер — S11 (W5): код вне таблицы дополняет её
  (задача 10.4); Debug-запись подавления при ошибке потребителя — код
  таймаута фильтра совпал с кодом отмены (R14, эскалация).

### Уточнение по ревью итерации 3 (Integration #2, 2026-12-19) — состояние кода

Эскизы разделов «Состояние», «Один тик цикла» и «Правило остановки» выше не переписаны;
изменения кода по итогам ревью (до влития) зафиксированы здесь — сверка кода, дельты спеки,
proposal.md и этого design.md выполнена (задача 10.8).

- **Остановка детектора.** Эскиз правила остановки был неполон: после `stopLanding()`
  (`landStop = nil`) поздний монолит воркера, дорабатывающего джобу после закрытия `stop`,
  перезапускал цикл (`ensureAVScanLandLoopLocked` → `p.wg.Add(1)` с каналом, который никто
  не закроет): `awaitWorkers` ждал весь `stopWait` и писал ложный Warn о срыве потолка, цикл
  утекал до `AVScanLandMaxAge` (на ~31-й секунде — Warn `FETCH_AV_STALL basis=…no-landing`,
  маркер и запись файла состояния после останова). Исправление: поле `avScanWatch.landHalt`;
  `stopLanding()` ставит его и очищает `seen` и `land`; `watchAVScanLandingLocked` возвращает
  false при `landHalt` (защита в глубину); `noteAVScan` после остановки выходит раньше любой
  записи — по всем трём основаниям (A — поздняя пара «монолит + отвергнутая джоба», B — тик,
  C — хук исхода гидратации); `reset()` снимает флаг (рестарт serve на том же Provider
  запускает цикл заново). Сценарий спеки «Остановка serve» («цикл наблюдения завершён,
  событий нет») выполняется. Тесты: `TestAVScanLandLateMonolithAfterStop`,
  `TestAVScanLandLatePairAfterStopNoEvent`, `TestAVScanLandStopInflightTickNoEmission`,
  `TestAVScanLandStopHookCAfterStopNoEmission` (+ контроли `TestAVScanLandStopControlsEmitWithoutStop`).
- **Свежий снимок времени в тике** (`avScanLandTick`): под вторым захватом `mu` `now` берётся
  заново (`p.clock.Now()`) и `sinceProg` пересчитывается по живой записи — успешная
  explicit-джоба, пришедшая во время замеров тика, видна классификации на границе льготы
  (иначе ложное событие B в узком окне). I/O под мьютексом в тике нет.
- **Тег `nowholefile` в тестах:** хелпер скипа `requireWholeFileHydration(t)` в
  fetch_wholefile_test.go и парные файлы fetch_wholefile_on_test.go / fetch_wholefile_off_test.go
  (build constraints); DoD-grep имени тега считается по производственному коду
  (`--exclude='*_test.go'`).

## Итерация 4 — файл исчез из-под наблюдения

Follow-up по промежуточному S11 (задача 9.8, Integration #2 этап C, 2026-12-19):
ложное событие основы B на файле, удалённом сразу после успешной гидратации
требования. Меняет только детектор (`pkg/cfprovider/avstall.go`), его тесты
(`pkg/cfprovider/avstall_land_test.go`), два собственных ADDED-требования
дельты спеки и один пункт runbook. Цикл наблюдения и его блокировки, константы
льготного периода, счётчики, маркер, `status`, файл состояния, формат записи
`FETCH_AV_STALL`, основы A и C, `pkg/cfapi`, гидратация требования — без
изменений. Задачи — tasks.md, группа 11. Строки кода — по worktree итерации 4
(`feature/fix-cfapi-followups` @fcf7cbc8; `avstall.go` тот же, что в сборке
факта).

### Факты (стенд 2026-12-19, manual serve; Defender исключён; лог verbose)

Сборка линии `1.5.0+20261219.6ac4a1ff`. Гейт W5k — правка холодного 256 МиБ,
редактора убивают на 12 с → повторная правка.

| Время | Событие | Значение для детектора |
|---|---|---|
| 16:29:35 | ответ монолита повторной правки — постановка наблюдения посадки | T0 наблюдения |
| 16:30:30 | explicit-джобы 6 поддиапазонов завершены; `HYDRATE_SUMMARY … size=268435456 ranges=6 dur=54365ms jobs=6 … result=ok`; `FETCH_WHOLE_FILE … result=ok` | гидратация требования отработала; каждая explicit-джоба продлевала `lastProgress` |
| 16:30:33 | гейт зафиксировал `alloc` = размер и удалил файл вместе с каталогом; движок в ту же секунду — «The system cannot find the path specified» | путь из снимка `seen.fsPath` перестал существовать |
| 16:31:01 | `FETCH_AV_STALL fileID=112667 … size=268435456 … elapsed=86s on_disk=262840320 events=1 files=1 basis=whole-file-fetch-answered-no-landing` и маркер | ЛОЖНОЕ событие: `elapsed` — от ответа монолита; событие — ровно через 30 с после последней explicit-джобы; `on_disk` — последний УСПЕШНЫЙ замер до удаления |

Контроль (16:41–16:47, та же правка без удаления, dur 46,7 с): события нет —
посадка дорастает до размера, наблюдение снимается по `avScanLandDone`. То же
с `on_disk=257245184` виделось в части 1 на 98a2cbce: дефект итерации 3, а не
сборки. Для пользователя ложное событие — ложный «AV stall» в `status` и
трее; критерий S11 «нет ложных событий при рабочей гидратации» нарушен.

### Корень (по коду)

Фаза замеров `avScanLandTick` (avstall.go:553-564) выполняется вне
мьютекса:

```go
		info, isPlaceholder, err := p.store.StandardInfoOf(pr.fsPath)
		if err != nil {
			continue // замера нет: placeholder=true, measured=false — не прогресс и не доказательство
		}
```

`continue` оставляет пробу с начальными `placeholder = true, measured = false`.
В применении тика (:574-580) `l.onDisk` не обновляется — устаревшее значение
остаётся в записи, `sinceProg` пересчитывается по `lastProgress`, и
`avScanLandClassify` попадает в ветку :241-242:

```go
	case s.sinceProg >= AVScanLandGrace:
		return avScanLandStall
```

— по одному `sinceProg`, без замера в тике решения. Комментарий «не прогресс и
не доказательство» верен наполовину: отказ замера не обновляет `lastProgress`
(не прогресс), но доказательством «посадки нет» его объявляет сам
классификатор. Два самостоятельных дефекта:

1. «файла по пути нет» трактуется как отказ, который стоит пережидать, —
   хотя наблюдать нечего: удаление с каталогом даёт 28 с отказов и событие
   с устаревшим `on_disk`;
2. событие B не требует замера в тике решения — любой устойчивый отказ замера
   иного рода (delete pending, права) даёт то же ложное событие под рабочей
   гидратацией.

### Доставка ошибки «пути нет» (проверено по коду и Go 1.26.5)

`p.store.StandardInfoOf` → `osStore.StandardInfoOf` (pkg/cfprovider/
placeholders.go:571-573) → `cfapi.StandardInfoOfPath` (pkg/cfapi/identity.go:
93-106). Три источника ошибки:

| Источник | Форма ошибки | Коды |
|---|---|---|
| `os.Lstat(path)` (identity.go:94-97) — ошибка возвращается как есть | `*fs.PathError` с `syscall.Errno`; в Go 1.26.5 для «не найдено» — `&PathError{Op: "GetFileAttributesEx", …}` (src/os/stat_windows.go:38-40), иначе `&PathError{Op: "CreateFile", …}` (:88) | ERROR_FILE_NOT_FOUND (2), ERROR_PATH_NOT_FOUND (3) — каталог удалён вместе с файлом |
| `openPlaceholderQueryHandle` (cfapi.go:431-442) — `windows.CreateFile` вернул ошибку | `fmt.Errorf("open %s: %w", path, err)` (:439), `err` — `syscall.Errno` (x/sys v0.47.0, windows/zsyscall_windows.go:1881-1888: `errnoErr(e1)`) | 2, 3 — файл удалён между Lstat и CreateFile; 5 — delete pending; 32 — sharing violation |
| `PlaceholderStandardInfoByHandle` | `*cfapi.HRESULTError` | ERROR_NOT_A_CLOUD_FILE — сентинел «не плейсхолдер» (identity.go:100-102); прочие — ошибка запроса |

`syscall.Errno.Is(oserror.ErrNotExist)` на Windows (Go 1.26.5,
src/syscall/syscall_windows.go:189-215) истинно для ERROR_FILE_NOT_FOUND,
_ERROR_BAD_NETPATH, ERROR_PATH_NOT_FOUND и ENOENT; `errors.Is` разворачивает
и `*fs.PathError`, и `%w`-цепочку `open …`. Отсюда предикат —
`errors.Is(err, fs.ErrNotExist)` (конвенция пакета: cleanup.go:730,
hydrate_cli.go:161, dehydrate.go:310-311). `os.IsNotExist` НЕ годится: он
разворачивает только `*PathError`, `*LinkError` и `*SyscallError`, для формы
`open %s: %w` вернул бы false — «пути нет» распознавалось бы лишь по ошибке
Lstat.

Delete pending (файл удалён, хендл жив): открытие отвечает STATUS_DELETE_PENDING
→ ERROR_ACCESS_DENIED (5), `fs.ErrNotExist` в цепочке нет. Ожидание для W5k —
код 2 или 3: на NTFS Windows 10 1809+ удаление, по имеющимся сведениям,
отсоединяет имя сразу даже при живых хендлах (POSIX-семантика по умолчанию) —
это предположение, не проверенное на стенде; фактический код в трассе не
зафиксирован (Debug-записи снятия не было) — S12a выносит его в отчёт (R15).
Отсюда второе правило: одно распознавание «пути нет» не закрывает класс
ложных событий.

### Решения итерации 4

| # | Решение | Обоснование | Альтернатива, отклонённая |
|---|---|---|---|
| D17 | Ошибка замера, разворачивающаяся в `fs.ErrNotExist`, — класс `avScanLandGone`: наблюдение снимается без события на этом тике (`land` очищается, `seen` не трогается — как у Done, Drop, Expired) | Файла по пути нет — наблюдать нечего; событие по нему ничего не говорит пользователю. Снятие применяется под `mu` после проверки `w.land[id] == ptr`: вердикт по старому снимку не трогает наблюдение, заменённое повторным монолитом | Пережидать отказ (дефект итерации 3); относить к `avScanLandDrop` «не плейсхолдер» (смешивает классы, Debug-запись снятия не отличить); разрешать путь заново по `p.idx.Path(fileID)` (индекс отстаёт от события переименования, путь из снимка — единственный канал по I3, случай редок — R16) |
| D18 | Событие B — только при успешном замере тика решения: `measured && sinceProg >= AVScanLandGrace`; отказ замера — наблюдение продолжается (Wait), по возрасту — Expired без события. Допустимое число отказавших тиков подряд перед тиком решения N = 0: тик решения сам обязан быть измеренным | Запись B утверждает «посадка не растёт» — это видно только из замера; без замера утверждение опирается на устаревший `onDisk` (W5k). Цена — задержка события на длительность отказа: реальный stall идёт с проходящим замером (S10 — Warn с `on_disk=0`, замер успешен), ложных событий класс «замера нет ≥ льготы» больше не даёт; для детектора ложный «AV stall» в `status` и трее дороже пропуска (stall пользователь видит сам — 60–121 с и ошибка) | Считать stall по одному `sinceProg` (дефект); допускать N ≥ 1 отказавших тиков (новое состояние и константа ради 1 с — при опросе раз в секунду выгоды нет); событие с `on_disk=-1` при отказе на всех замерах (сценарий «Замер недоступен» итерации 3 — ложное событие под рабочей гидратацией при правах или delete pending) |
| D19 | Две Debug-записи детектора (после снятия `mu`): снятие по «пути нет» — `av-stall: landing watch dropped, file gone fileID=<id> err=<ошибка>`; первый на наблюдение отказ замера иного рода — `av-stall: landing watch measure failed fileID=<id> err=<ошибка>` (`avScanLand.failNoted`). Без имени `FETCH_AV_STALL` и префикса `[progress]` — по ним гейты ищут событие | Гейт S12 отличает «снято по „пути нет“» от «событие подавлено правилом свежести» и выносит фактический код ошибки в отчёт (O13); ветка «замера нет — события нет» без записи тихая. Форма — как у `av-stall: whole-file hydration canceled, event suppressed` (D16) | Warn-запись (ложная тревога в логе); запись на каждом отказавшем тике (до 600 строк на файл за `AVScanLandMaxAge`) |

### Чистая функция классификации — правка (итерация 4)

Эскиз раздела «Чистая функция классификации» (итерация 3) не переписан; в
коде после итерации 4 блоки выглядят так:

```go
// avScanLandSample — один замер посадки для классификатора.
type avScanLandSample struct {
	placeholder bool          // STANDARD-запрос отвечал и запись — плейсхолдер
	measured    bool          // OnDiskDataSize известен (placeholder == true)
	gone        bool          // пути файла нет (avScanPathGone) — снять без события (итерация 4)
	onDisk      int64         // замер
	sinceProg   time.Duration // с последнего признака прогресса
	age         time.Duration // с ответа монолита
}

// avScanLandClass — решение классификатора посадки по одному замеру.
type avScanLandClass int

const (
	avScanLandWait     avScanLandClass = iota // наблюдение продолжается
	avScanLandProgress                        // OnDiskDataSize растёт
	avScanLandDone                            // посадка завершена — снять без события
	avScanLandDrop                            // не плейсхолдер — снять без события
	avScanLandGone                            // файла по пути замера нет — снять без события (итерация 4)
	avScanLandExpired                         // возраст достиг AVScanLandMaxAge — снять без события
	avScanLandStall                           // прогресса нет дольше AVScanLandGrace при успешном замере — событие
)

// avScanLandClassify — решение по замеру; prevOnDisk < 0 — замер первый
// (роста судить не по чему). «Нет посадки» — отсутствие ПРОГРЕССА, а не
// «меньше размера»: гидратация крупного файла идёт минутами, и событие
// возникает только когда прогресса нет дольше AVScanLandGrace — и только по
// успешному замеру этого тика (итерация 4): отказ замера не доказывает
// «посадки нет», запись с устаревшим onDisk не выводится. Порядок проверок
// существенен: пути нет — снять (наблюдать нечего) прежде любых выводов по
// возрасту и льготе; завершённая посадка снимает наблюдение даже при истёкшей
// льготе; запись старше потолка снимается без события даже при отсутствии
// прогресса (design.md «Чистая функция классификации»).
func avScanLandClassify(size, prevOnDisk int64, s avScanLandSample) avScanLandClass {
	switch {
	case s.gone:
		return avScanLandGone
	case !s.placeholder:
		return avScanLandDrop
	case s.measured && s.onDisk >= size:
		return avScanLandDone
	case s.age >= AVScanLandMaxAge:
		return avScanLandExpired
	case s.measured && prevOnDisk >= 0 && s.onDisk > prevOnDisk:
		return avScanLandProgress
	case s.measured && s.sinceProg >= AVScanLandGrace:
		return avScanLandStall
	}
	return avScanLandWait
}

// avScanPathGone — чистый предикат: ошибка замера посадки означает «файла по
// пути нет» (удалён, перемещён, удалён родительский каталог). Коды приходят
// двумя формами (pkg/cfapi/identity.go, StandardInfoOfPath): os.Lstat —
// *fs.PathError с syscall.Errno; запросный хендл — fmt.Errorf("open …: %w") с
// syscall.Errno (cfapi.go, openPlaceholderQueryHandle). Обе разворачивает
// errors.Is: Errno.Is(fs.ErrNotExist) на Windows покрывает ERROR_FILE_NOT_FOUND
// и ERROR_PATH_NOT_FOUND; %w-цепочку второй формы разворачивает только
// errors.Is. Прочие неуспехи (access denied — в том числе delete pending,
// sharing violation, отказ CfGetPlaceholderInfo) — false: определённого
// ответа «файла нет» нет, наблюдение продолжает ждать замера.
func avScanPathGone(err error) bool {
	return errors.Is(err, fs.ErrNotExist)
}
```

`avScanLand` получает поле `failNoted bool` (первый отказ замера иного рода
уже записан в Debug); создаётся только `watchAVScanLandingLocked` (:438) —
нулевое значение, новых констант и состояний нет.

### Один тик цикла — правка (итерация 4)

Изменения относительно эскиза «Один тик цикла»: поле `probe.err`, пометка
`gone` в фазе замеров, ветка `avScanLandGone`, первая на наблюдение Debug-запись
отказа, вывод Debug-записей после `w.mu.Unlock()`. Порядок захватов прежний:
снимок под `mu` → замеры вне мьютекса и вне пути ответа (I1) → применение под
`mu` с повторной проверкой `w.land[id] == ptr`.

```go
func (p *Provider) avScanLandTick(stop <-chan struct{}) bool {
	w := p.avScan
	w.mu.Lock()
	if len(w.land) == 0 {
		if w.landStop == stop {
			w.landStop = nil
		}
		w.mu.Unlock()
		return false
	}
	type probe struct {
		id         uint64
		ptr        *avScanLand
		fsPath     string
		size       int64
		prevOnDisk int64
		err        error // ошибка StandardInfoOf; avScanPathGone(err) — файла по пути нет (итерация 4)
		sample     avScanLandSample
	}
	now := p.clock.Now()
	probes := make([]probe, 0, len(w.land))
	for id, l := range w.land {
		pr := probe{id: id, ptr: l, fsPath: l.seen.fsPath, size: l.seen.fileSize, prevOnDisk: l.onDisk}
		pr.sample.placeholder = true
		pr.sample.sinceProg = now.Sub(l.lastProgress)
		pr.sample.age = now.Sub(l.seen.at)
		probes = append(probes, pr)
	}
	w.mu.Unlock()
	for i := range probes {
		pr := &probes[i]
		info, isPlaceholder, err := p.store.StandardInfoOf(pr.fsPath)
		if err != nil {
			pr.err = err
			if avScanPathGone(err) {
				pr.sample.gone = true // файла по пути нет: снятие — в применении тика, под mu, после проверки записи
			}
			continue // замера нет: placeholder=true, measured=false — не прогресс и не доказательство (Stall требует measured)
		}
		pr.sample.placeholder = isPlaceholder
		pr.sample.measured = isPlaceholder
		if isPlaceholder && info != nil {
			pr.sample.onDisk = info.OnDiskDataSize // не плейсхолдер — размер не читается
		}
	}
	w.mu.Lock()
	now = p.clock.Now() // свежий снимок времени: замеры за пределами мьютекса могли идти долго
	var emissions []avScanEmission
	var dropped, failed []*probe // Debug-записи снятия и первого отказа замера — после снятия mu
	for i := range probes {
		pr := &probes[i]
		l, ok := w.land[pr.id]
		if !ok || l != pr.ptr {
			continue // снято (событие/Stop/reset) или заменено (повторный монолит) во время замера
		}
		if pr.sample.measured {
			l.onDisk = pr.sample.onDisk // последний замер — в запись события (on_disk=)
		}
		if pr.err != nil && !pr.sample.gone && !l.failNoted {
			// Первая на наблюдение Debug-запись отказа замера иного рода:
			// событие по нему не встаёт (Stall требует measured) — ветка не тихая.
			l.failNoted = true
			failed = append(failed, pr)
		}
		// Свежий снимок прогресса: lastProgress мог быть продлён
		// успешной explicit-джобой (noteAVScan) во время замеров.
		pr.sample.sinceProg = now.Sub(l.lastProgress)
		switch avScanLandClassify(pr.size, pr.prevOnDisk, pr.sample) {
		case avScanLandWait:
		case avScanLandProgress:
			l.lastProgress = now
		case avScanLandGone:
			// Файл удалён или перемещён во время наблюдения (итерация 4, D17):
			// наблюдать нечего — снять без события, счётчики не меняются (I2).
			// seen не трогается — как у Done/Drop/Expired: парная основа того же
			// FileID доживает окно AVScanPairWindow.
			delete(w.land, pr.id)
			dropped = append(dropped, pr)
		case avScanLandDone, avScanLandDrop, avScanLandExpired:
			delete(w.land, pr.id)
		case avScanLandStall:
			// Основа B (design.md «Основы события»): замер этого тика успешен,
			// прогресса нет дольше льготы. Одно требование — одно событие (I2) —
			// ожидания того же файла сняты до учёта.
			rec := avScanStallRecord{fileID: pr.id, fsPath: l.seen.fsPath, size: l.seen.fileSize,
				monolithLen: l.seen.length, timeoutOff: -1, timeoutLen: -1, onDisk: l.onDisk,
				elapsed: now.Sub(l.seen.at), basis: avScanBasisNoLanding, note: avScanNoteNoLanding, root: p.root}
			delete(w.land, pr.id)
			delete(w.seen, pr.id)
			state, emit := w.accountStallLocked(pr.id, now)
			rec.events, rec.files = state.Events, state.Files
			emissions = append(emissions, avScanEmission{rec: rec, emit: emit})
		}
	}
	w.mu.Unlock()
	for _, pr := range dropped {
		logger.Debugf("av-stall: landing watch dropped, file gone fileID=%d err=%v", pr.id, pr.err)
	}
	for _, pr := range failed {
		logger.Debugf("av-stall: landing watch measure failed fileID=%d err=%v", pr.id, pr.err)
	}
	for _, e := range emissions {
		p.emitAVScanStall(e.rec, e.emit) // Warn + маркер — только при emit
	}
	return true // реестр мог опустеть — цикл проверит это под mu на следующем тике
}
```

Ветка `avScanLandStall` телом не менялась: `l.onDisk` к моменту
классификации уже равен замеру этого тика (`measured == true`), поэтому
дословный текст S10 `… on_disk=0 elapsed=30s events=1 files=1` сохраняется.

### Что итерация 4 не меняет

- Инварианты I1 (наблюдение, не вмешательство: замеры — только в цикле, вне
  пула FETCH и пути ответа), I2 (одно требование — одно событие: Gone — не
  событие, счётчики и `seen` не трогает; событие по любой основе по-прежнему
  снимает `seen` и `land`), I3 (честная запись: B больше не печатает
  устаревший `on_disk` как текущий).
- Блокировки: `mu` реестра на снимке и применении, замеры вне мьютекса,
  повторная проверка `w.land[id] == ptr`; `stateMu → mu` в эмиссии.
- Правила реестра `land` (раздел «Состояние») пополняются одним пунктом
  «снимается без события: путь файла перестал существовать»; условие основы B
  (раздел «Основы события») уточнено: «замер тика решения успешен, измеренная
  посадка не завершена». Константы `AVScanLandPoll`, `AVScanLandGrace`,
  `AVScanLandMaxAge`, `AVScanLandWatchLimit` — прежние (`TestAVScanLandSpecConstants`).
- Точки встраивания: `noteAVScan` (fetch.go:840), `noteAVScanHydrateFailed`
  (fetch_wholefile.go:245), `stopLanding` (provider.go:898-904), `reset`,
  `watchAVScanLandingLocked` — без изменений. `pkg/cfapi` не меняется:
  предикат «пути нет» живёт в `avstall.go`, как и предикат отмены гидратации.

### Тесты итерации 4

Полный перечень с ожиданиями — tasks.md, задача 11.2; все — в существующем
pkg/cfprovider/avstall_land_test.go. Красный-до → зелёный-после:

| Тест | До 11.1 | После 11.1 |
|---|---|---|
| `TestAVScanPathGone` | не компилируется (нет `avScanPathGone`) | зелёный |
| `TestAVScanLandClassify` — случаи `gone_*`, `measure_unavailable_*_wait` | не компилируются; `measure_unavailable_grace_elapsed_wait` красный (сейчас `avScanLandStall`) | зелёные |
| `TestAVScanLandFileGone` — «удалён после роста посадки» (обе формы ошибки), «исчез к истечению льготы», «перемещён» | красные: Warn `basis=…-no-landing` с устаревшим `on_disk` на 30-м тике от последнего прогресса | зелёные |
| `TestAVScanLandFileGone` — «запись заменена во время замера», «файл появился снова» | зелёные (повторная проверка записи и повторная постановка уже есть) — охрана | зелёные |
| `TestAVScanLandMeasureUnavailable` — три подтеста | красные: событие на 30-м тике (`on_disk=-1` либо устаревший) | зелёные |
| Прочие `TestAVScanLand*`, `TestAVScan*`, `TestRunWholeFileHydrateErrNotifiesAVScan` | зелёные | зелёные без правки |

Два прежних тестовых случая кодировали противоположное (случай
`measure_unavailable_grace_elapsed_stall` в `TestAVScanLandClassify` и подтест
«отказ STANDARD-запроса — событие с on_disk=-1» в `TestAVScanLandProgressQuiet`,
avstall_land_test.go:229-231 и :396-421): они меняются вместе со сценарием
«Замер недоступен» (D18) — это смена спеки, а не ослабление тестов.

### Дельта спеки итерации 4

Правка собственных ADDED-требований (change не архивирован, MODIFIED не
требуется; заголовки требований не переименованы) —
specs/domain-cfapi-provider/spec.md:

- «Детектор AV-stall распознаёт отсутствие посадки данных»: в текст — «замер
  этого тика успешен и измеренный OnDiskDataSize меньше размера файла; тик с
  отказавшим замером SHALL продолжать наблюдение»; сценарий «Замер недоступен»
  переписан (отказ на всех замерах — событий нет, наблюдение до
  `AVScanLandMaxAge`); добавлены сценарии «Отказ замера в тике решения»,
  «Замер восстановился с ростом», «Файл исчез во время наблюдения»;
- «Наблюдение посадки ограничено»: в список снятий без события — «STANDARD-запрос
  ответил, что пути файла нет», в текст — правило распознавания (`fs.ErrNotExist`;
  ошибка иного рода наблюдение не снимает); добавлены сценарии «Файл удалён или
  перемещён», «Запись заменена во время замера», «Ошибка замера иного рода».

Остальные требования дельты без изменений: «Запись FETCH_AV_STALL различает
основы события» (`on_disk=` — последний замер либо −1) остаётся верным — у
основы B замер теперь всегда есть, `−1` возможен только у C; «Stall требования
весь файл не зависит от антивируса» (событие не позднее `AVScanLandGrace +
AVScanLandPoll` после ответа) — верно для стендовых условий, где замеры
проходят.

### Runbook итерации 4

docs/en/deployment/agio-drive-antivirus-exclusion.md, Limits — пункт после
пункта об отменённой гидратации (остальное — без изменений):

> - A file deleted or moved while the engine still watches its landing is not
>   reported: the watch is dropped and the engine writes a Debug line
>   `av-stall: landing watch dropped, file gone`. A landing watch whose
>   measurement keeps failing for another reason is not reported either: the
>   `…-no-landing` ground requires a successful measurement in the second the
>   event is recorded (the first failure — Debug line
>   `av-stall: landing watch measure failed`).

### Отношение к туру A «Defender активен»

Уточнение по стенду Integration #2 этап C (тур A, линия 98a2cbce) и
скорректированные критерии S1V/S2V записаны в разделе «Одно окно "Defender
активен"» — здесь не повторяются. Итерация 4 их не меняет: оба правила (D17,
D18) срабатывают только на отказ замера, а в описании тура A файл на месте и
отказов замера нет — события основы B зачитываются, как записано, парной
основы по-прежнему нет. Это вывод по описанию тура, не по новой трассе
(значение `on_disk` записей тура A в отчёте не приведено): если S1V на сборке
с итерацией 4 покажет `av-stall: landing watch measure failed`, события B
могли быть зачтены иначе, чем раньше — эскалация архитектору.

### Стенд-гейт S12

Строка S12 — таблица «Гейты итерации 3». Подробные условия, PASS/FAIL и
оговорка по ошибке иного класса — tasks.md, задача 11.5; сводка:

- S12a (повтор W5k с удалением) — PASS: за время от повторной правки до +90 с
  после удаления нет ни `FETCH_AV_STALL` любой основы, ни `[progress]
  av-stall:`; `clouddrive status` → `AV stall:   none`; в течение 3 с после
  удаления — Debug `av-stall: landing watch dropped, file gone fileID=<FileID>`
  и по этому FileID далее ни событий, ни второй записи снятия. FAIL — любая
  запись `FETCH_AV_STALL` или маркер, `status` ≠ `none`. Оговорка: события нет,
  записи снятия нет, есть `av-stall: landing watch measure failed … err=<…>` —
  событие подавлено правилом свежести, «пути нет» не распознано (R15): текст
  `err=` в отчёт.
- S12b (контроль без удаления) — PASS: `FETCH_WHOLE_FILE … result=ok`, ни
  событий, ни маркера, ни Debug-записей `av-stall: landing watch`.
- S12c (детектор не онемел) — S10 на тест-сборке `nowholefile` с итерацией 4,
  порог задачи 9.7 без изменений; FAIL блокирует влитие.
- Полный S11 — на итоговой сборке с итерацией 4 (задача 11.6).

Факты по стенду (Integration #2, сборка 6ac4a1ff без итерации 4, журнал
оркестратора) — воспроизведение W5k на стенде оказалось гонкой:

- **red-before S12a, 17:53:33:** удаление прошло через 84 мс после
  `HYDRATE_SUMMARY … result=ok` — посадка к этому моменту уже отражена в
  `OnDiskDataSize`, наблюдение завершилось по Done; события нет и на сборке
  без итерации 4. Ветка «файла нет» в этом прогоне не exercised: S12a не
  отличает сборку с итерацией 4 от сборки без неё.
- **`delwatch` (одиночная правка + удаление):** удаление блокировалось 27,6 с
  выгрузкой изменённого файла (ingest держит файл без share-delete); за это
  время посадка завершена — события нет и на сборке без итерации 4.

Вывод: S12a/S12b подтверждают на стенде только «события нет» (критерии
(1)–(2)); ложное событие B возникает лишь при удалении внутри лага платформы
после успешной гидратации (факт W5k, 16:30:33). Детерминированная репродукция
итерации 4 — юнит-тесты задачи 11.2. Детерминированный стендовый случай того
же класса — удаление ВО ВРЕМЯ гидратации требования (проба S12p, 18:10:59):
там ложное событие даёт хук C — это итерация 5, раздел «Итерация 5» и гейт
S12p.

### Риски итерации 4

| # | Риск | Митигация |
|---|---|---|
| R15 | Файл удалён при живом хендле (delete pending): запросный хендл отвечает ERROR_ACCESS_DENIED — не `fs.ErrNotExist`; D17 не срабатывает, наблюдение живёт до `AVScanLandMaxAge` с одним отказом замера в секунду | Ложного `FETCH_AV_STALL` нет — событие подавлено D18; S12a выносит фактический код в отчёт по Debug-записям (O13); при устойчивом ACCESS_DENIED на стенде — расширить `avScanPathGone` по факту (отдельная правка предиката и его таблицы) |
| R16 | Пропуск события: файл удалён или перемещён до истечения льготы при реально не растущей посадке — основа B не фиксируется (по старому пути наблюдать нечего, путь из снимка — единственный канал по I3) | Принято: файл пользователя исчез — stall для него не наблюдаем; основа A остаётся (`seen` сохранён: джобы того же FileID по живому хендлу delete pending), C после снятия невозможна (хук не находит наблюдения); переименование во время наблюдения — редкий случай; повторное разрешение пути по индексу отклонено (D17) |
| R17 | Окно не длиннее `AVScanLandPoll` между удалением файла и тиком снятия: хук C (`FETCH_WHOLE_FILE … result=err` с кодом вне `avScanHydrateAbortCodes`) при ещё живом наблюдении даёт основу C — ложную, если отказ гидратации вызван удалением | Подтвердился пробой S12p (2026-12-19 18:10:59, 6ac4a1ff): `result=err … HRESULT 0x80070185` → ложное событие C и маркер. Устраняется итерацией 5 (D20–D24: проверка файла наблюдения по пути снимка в `noteAVScanHydrateFailed` — I/O вне `mu` и с потолком, повторная проверка записи; подтверждение — гейт S12p); остаточные случаи — R21–R23 раздела «Итерация 5» |
| R18 | Пропуск события: реальный stall с постоянно отказывающим замером иного рода (права, отказ `CfGetPlaceholderInfo`) не фиксируется — движок не заявляет того, что не видит | В стендовом stall-сценарии S10 замер проходит — Warn с `on_disk=0`; тур A — см. «Отношение к туру A» (вывод по описанию); первый отказ виден в verbose-логе (D19); наблюдение снимается по возрасту |
| R19 | Следствие R15/D18: наблюдение с устойчивой ошибкой замера иного рода держит слот до `AVScanLandMaxAge` (10 мин) вместо 30 с; 256 таких файлов исчерпывают `AVScanLandWatchLimit` — новые монолиты остаются только на парной основе; до 256 отказавших `StandardInfoOf` в секунду | Принято: вероятность низкая; первый отказ каждого наблюдения виден в verbose-логе (`av-stall: landing watch measure failed`) |
| R20 | Подслучай R18: sharing violation предикат относит к «не gone — ждать»; сканер, держащий файл с ограниченным share mode во время реального stall, оставляет событие B незафиксированным | Принято; в verbose-логе видно как `measure failed` (оговорка тура A в разделе «Отношение к туру A») |

### Open Questions итерации 4

- **O13 — фактический код ошибки замера при удалении файла на стенде**
  (ERROR_FILE_NOT_FOUND / ERROR_PATH_NOT_FOUND против ERROR_ACCESS_DENIED у
  delete pending) не зафиксирован: S12a на стенде — гонка (удаление попадает
  в лаг платформы после `HYDRATE_SUMMARY result=ok` либо блокируется
  выгрузкой — раздел «Стенд-гейт S12»); в прогонах на 6ac4a1ff (red-before
  17:53:33, `delwatch`) посадка уже отражена и ветка «файла нет» не
  exercised. Код выносит в отчёт S12p итерации 5 — текст `err=` Debug-записи
  хука (`event suppressed reason=path-gone`) либо записи тика (`landing
  watch dropped`); отсутствие записей при отсутствии события — R15.
- **O14 — удаление файла во время гидратации требования (R17): снимается итерацией 5, подтверждение — гейт S12p.** Исход
  пробы S12p (6ac4a1ff, 2026-12-19 18:08:58–18:12:29, FileID 116738):
  `FETCH_WHOLE_FILE … result=err … CfHydratePlaceholder: HRESULT 0x80070185`
  (ERROR_CLOUD_FILE_UNSUCCESSFUL, 389), явные джобы `status=0xc0000034`
  (STATUS_OBJECT_NAME_NOT_FOUND), часть с `hresult=0x8007018e`; зафиксировано
  ложное событие C и маркер. Устранён итерацией 5 (D20–D24), гейт — S12p
  (tasks.md 12.5).
- **O15 — решение D18 переписывает сценарий «Замер недоступен» итерации 3**
  (`on_disk=-1` → событие; теперь — без события): подтверждено оркестратором
  (ревью итерации 4 APPROVED). Снят.

### Что добавлено сверх запрошенного объёма и как это вырезать

- **D18 (правило свежести замера).** Запрошено как оценка смежного вопроса;
  принято: без него класс ложных событий «замера нет ≥ льготы» остаётся для
  любых ошибок, кроме «пути нет» (W5k закрывается только для кодов 2/3 — R15),
  а комментарии «не доказательство» и ветка Stall остаются в противоречии.
  Если оркестратор отклоняет D18: (а) в `avScanLandClassify` вернуть `case
  s.sinceProg >= AVScanLandGrace` без операнда `s.measured`; (б) в спеке
  вернуть формулировку «…а OnDiskDataSize меньше размера файла» и сценарий
  «Замер недоступен» в редакции «зафиксировано одно событие с `on_disk=-1`»,
  удалить сценарии «Отказ замера в тике решения» и «Замер восстановился с
  ростом»; (в) тесты: `measure_unavailable_*` → `avScanLandStall`,
  `TestAVScanLandMeasureUnavailable` не добавлять, подтест «отказ
  STANDARD-запроса — событие с on_disk=-1» вернуть в `TestAVScanLandProgressQuiet`;
  (г) из S12a убрать оговорку про `measure failed` — при ошибке иного класса
  событие вернётся, и R15 станет дефектом. D17 при этом остаётся.
- **D19 (Debug-запись отказа замера иного рода).** Отделима от D17/D18 (поле
  `failNoted`, ветка `failed`): без неё ветка «замера нет — события нет»
  тихая; тест 11.2 «отказ на всех замерах» — без проверки этой записи.
- **Проба R17** (удаление во время гидратации) — вне PASS/FAIL, только замер.
  Исход пробы — ложное событие C (O14); проба стала гейтом S12p итерации 5.

## Итерация 5 — файл исчез во время гидратации: основа C

Follow-up по пробе S12p (задача 11.5, Integration #2, 2026-12-19): ложное
событие основы C на файле, удалённом во время гидратации требования. Правило
то же, что D17 итерации 4 для основы B, распространённое на хук C: файл
наблюдения исчез — события нет. Меняет только детектор
(`pkg/cfprovider/avstall.go`), его тесты (`pkg/cfprovider/avstall_land_test.go`,
`pkg/cfprovider/avstall_test.go`), два собственных ADDED-требования дельты
спеки (редакция) плюс одно новое и один пункт runbook. Цикл наблюдения и его
блокировки, константы льготного периода, счётчики, маркер, `status`, файл
состояния, формат записи `FETCH_AV_STALL`, основы A и B, `pkg/cfapi`,
гидратация требования (`fetch_wholefile.go`, `hydration.go`), ingest — без
изменений. Задачи — tasks.md, группа 12. Строки кода — HEAD a8e5e32a (тот же
`avstall.go`, что в сборке факта: итерация 4 хук C не меняла).

### Факты (стенд 2026-12-19, Integration #2; сборка 6ac4a1ff без итерации 4; Defender исключён; serve --verbose)

Гейт S12p (проба): правка холодного 256 МиБ
(`\Users\iobukhov\AgioDrive V3\home-john-doe-2\clockwork\wf2-180858\f000.bin`),
после ответа монолита редактор убит и файл удалён через 0,3 с — во время
гидратации задачи «весь файл». FileID 116738; журнал
`serve-int2g.log.err` (строки — по прочитанной копии).

| Время | Событие | Строка |
|---|---|---|
| ≈18:10:57.73 | задача «весь файл» запущена (расчёт: 58.980 минус `waited=1251ms`), ожидает посадки; наблюдение посадки живо с ответа монолита (`elapsed=1s` в записи события) | :6150, :6175 |
| 18:10:58.783 | `NOTIFY_FILE_CLOSE_COMPLETION` и `NOTIFY_DELETE` по `f000.bin`, fileID=116738 — rm пользователя дошёл до платформы | :6088-6089 |
| 18:10:58.784 | роутер: `notify delete … fileID=116738` → `delete /clockwork/wf2-180858/f000.bin: backend Unlink...` | :6093-6095 |
| 18:10:58.980 | задача начала гидратацию — `CfOpenFileWithOplock` прошёл, `FETCH_DATA fileID=116738: worker picked job` ×6: имя ещё открывается, удаления ещё не подтверждено | :6099-6103 |
| 18:10:59.018 | `delete …: backend done`, `removed from backend`, `outcome=propagated`; `ACK_DELETE status=0x0` | :6129-6132 |
| 18:10:59.019 | close completion по `$Extend\$Deleted\01B20000000A0DAB6518CD54`, fileID=116738 — имя отсоединено | :6133 |
| 18:10:59.066 | `FETCH_DATA fileID=116738: backend open failed … errno=2 (class=not_found)` — файл удалён из backend удалением самого движка | :6142 |
| 18:10:59.067 | `FETCH_JOB … phase=failed … status=0xc0000034 … err=The system cannot find the file specified.`; `HYDRATE_SUMMARY … result=err err=hydrate … CfHydratePlaceholder(…, 223696214, 44739242): CfHydratePlaceholder: HRESULT 0x80070185`; `FETCH_WHOLE_FILE … result=err waited=1251ms dur=88ms` | :6145-6150 |
| 18:10:59.069 | остальные явные джобы: `phase=failed … hresult=0x8007018e` (`CfExecute: HRESULT 0x8007018e` — платформа отменила запросы удалённого файла) | :6157-6171 |
| 18:10:59.071 | `FETCH_AV_STALL … timeout_off=-1 timeout_len=-1 elapsed=1s on_disk=0 events=1 files=1 basis=whole-file-hydration-failed` и `[progress] av-stall: events=1 files=1` | :6175-6176 |

Для пользователя: файл удалён им самим, приложение видит «AV stall» в
`status` и трее. Критерий «нет ложных событий при удалении файла» нарушен по
основе C; итерация 4 это окно не закрывала (R17, O14).

Коды: `0x80070185` = HRESULT_FROM_WIN32(ERROR_CLOUD_FILE_UNSUCCESSFUL = 389,
winerror.h:2820) — общий отказ операции с облачным файлом, об удалении не
говорит; `0xc0000034` = STATUS_OBJECT_NAME_NOT_FOUND; `0x8007018e` =
ERROR_CLOUD_FILE_REQUEST_CANCELED (код отмены из `avScanHydrateAbortCodes`).

### Корень (по коду)

Хук `noteAVScanHydrateFailed` (avstall.go:688-720) вызывается из
`runWholeFileHydrate` (fetch_wholefile.go:245) после Warn-записи
`FETCH_WHOLE_FILE … result=err` (:238). Различает только отмену:

```go
	if avScanHydrateAborted(err) {
		delete(w.land, fileID)
		delete(w.seen, fileID)
		w.mu.Unlock()
		logger.Debugf("av-stall: whole-file hydration canceled, event suppressed fileID=%d hresult=%#x", fileID, avScanHResultOf(err))
		return
	}
	now := p.clock.Now()
	rec := avScanStallRecord{fileID: fileID, fsPath: l.seen.fsPath, …, basis: avScanBasisHydrateFailed, …}
```

Любой иной код при живом наблюдении — событие C сразу, без проверки, существует
ли ещё файл по пути снимка `l.seen.fsPath`. В S12p отказ гидратации вызван
удалением: движок удалил файл из backend (59.018), явные джобы не открыли его
(`errno=2`), `CfHydratePlaceholder` вернул общий `0x80070185`. Хук отработал в
59.0675 — после `ACK_DELETE` (59.018), когда путь уже не разрешался, — и
записал событие с `on_disk=0` (последний замер тика, сделанный ещё по живому
имени). Дефект один: хук C не проверяет наличие файла наблюдения — то, что
итерация 4 (D17) дала тику для основы B.

### Доставка ошибки гидратации (проверено по коду)

`osStore.Hydrate` (hydration.go:401-457) оборачивает ошибки через `%w`:
`placeholder size %s: %w` (:414), `hydrate %s [%d,%d): %w` (:475),
`CfOpenFileWithOplock(%s): %w` (:543), `CfHydratePlaceholder(%s, %d, %d): %w`
(:549); лист — `*cfapi.HRESULTError`. `avScanHResultOf` (:183-189) достаёт
код через `errors.As` — работает по всей цепочке, Debug-записи итерации 5
печатают тот же код (`hresult=%#x`). Ошибка гидратации в проверке пути не
участвует: она говорит об операции платформы, а не о записи.

### Идентичность записи по пути (проверено по коду)

`FetchDataJob.FileID` — первые 8 байт `CF_CALLBACK_INFO.FileIdentity`
(`fileIDOf`, pkg/cfapi/structs.go:553-560); движок пишет в `FileIdentity`
inode записи LE 8 байт (`makeCreateInfo`, pkg/cfprovider/placeholders.go:
636-655) — FileID джоб равен inode. STANDARD-запрос возвращает ту же
`FileIdentity` (`CFPlaceholderStandardInfo.FileIdentity`), а
`InodeIdentity()` (pkg/cfapi/identity.go:78-84) декодирует её тем же
`leUint64`. Отсюда правило «файл наблюдения на месте»: плейсхолдер по пути
снапшота с `InodeIdentity() == FileID` — та же запись, что в снимке монолита;
иная ненулевая идентичность — другая запись под тем же именем. Идентичности
нет либо она короче 8 байт — плейсхолдер вне договорённости движка
(`classifyIdentityInfo` называет такую foreign, pkg/cfprovider/identity.go:
80-93) — вывода нет. Платформенный `FileId` для сверки не годится: в FileID
джоб он не входит (pkg/cfapi/identity.go:20-24).

### Удаление в движке: pending-delete и потолок STANDARD-запроса (проверено по коду)

Удаление blocked-style (U19, ingest.go:2490-2506): `notifyDeletePath`
(:2507-2518) отвечает `ACK_DELETE` в `defer` после тела — rm пользователя не
завершается до ответа движка; тело (`propagateDelete`, :2459-2488) удаляет
запись в backend, затем в индексе. STANDARD-запрос по записи в pending-delete
блокируется в CreateFile — в живой трассировке 27.11 без потолка и навсегда
(:1505-1508); роутер ingest защищён потолком `stateQueryTimeout` = 3 с
(:1509), `boundedSyncState` (:1540-1585) и сентинелом `errStateQueryTimeout`
(:1521). Поле `Provider.stateQueryTimeout` — injectable (provider.go:169,
:456).

Для детектора два следствия:

1. Между колбэком удаления и `ACK_DELETE` имя ещё разрешается — в S12p
   `CfOpenFileWithOplock` прошёл в 58.980, через 197 мс после колбэка; после
   ответа имя не разрешается (59.019 — `$Extend\$Deleted`). Проверка пути
   хуком, попавшая в это окно, ответит «на месте» (или заблокируется до
   ответа).
2. Замер посадки тика и новая проверка хука — те же STANDARD-запросы: без
   потолка удалённый файл в pending-delete подвешивает проверку исполнителя
   гидратации и единственную горутину цикла (все наблюдения) до `ACK_DELETE`.
   До итерации 5 замер тика был без потолка (R25).

### Решения итерации 5

| # | Решение | Обоснование | Альтернатива, отклонённая |
|---|---|---|---|
| D20 | Хук C: перед событием — свежая проверка файла наблюдения по пути снимка `l.seen.fsPath`. Lookup и ветка отмены — под `mu`; путь и указатель записи снимаются под тем же захватом; проверка — вне мьютекса; применение — под `mu` с повторной проверкой `w.land[fileID] == ptr` (как в тике). Gone и Replaced — наблюдение снято без события (`land` очищается, `seen` сохраняется — D17), Debug-запись подавления; Present — тело события C прежнее, замер хука в `l.onDisk` не пишется | `0x80070185` об удалении не говорит; путь — только из снимка (I3); порядок захватов — как у тика (I1: I/O вне мьютекса и вне пути ответа FETCH). Событие C остаётся немедленным: ни задержки, ни льготного периода, ни нового состояния для хука | Снимать ожидания по `NOTIFY_FILE_DELETED` (детектор — наблюдатель, новые точки встраивания в ingest.go; колбэк приходит до `ACK_DELETE`, а имя живёт до ответа — замер всё равно нужен); отдать решение тику (событие C теряет immediacy и код ошибки); считать `0x80070185` отменой (код общий — молчало бы истинное событие C) |
| D21 | Неопределённая проверка (`avScanFileUnknown`: ошибка иного рода — отказ доступа, в том числе delete pending, sharing violation, отказ `CfGetPlaceholderInfo`; истечение потолка) — события сразу нет, наблюдение не трогается, Debug-запись `event deferred`; решение остаётся за циклом наблюдения: тик снимет по Gone/Replaced, даст основу B по льготе, если файл на месте и посадка не растёт, снимет по возрасту | Симметрично D18: событие — только по успешному доказательству «файл на месте». Нового состояния не нужно: тик уже покрывает все исходы; повторный `result=err` того же FileID даёт ещё одну запись `event deferred` — по одной на вызов хука | Снимать наблюдение при любой ошибке проверки (теряется истинное событие C при отказе доступа); событие C сразу (ложное при delete pending); состояние «deferred» со своим таймером (новые поля и ветки ради случая, который тик покрывает) |
| D22 | «Файл наблюдения на месте» — по идентичности (`avScanClassifyFile`): обычная запись по пути либо плейсхолдер с иной ненулевой `InodeIdentity()` — Replaced; плейсхолдер без определённой идентичности — Present (льготно). То же правило — в тике: плейсхолдер с иной идентичностью по пути наблюдения снимается без события (через `avScanLandGone`, отдельная Debug-запись `file replaced`); ответ «не плейсхолдер» остаётся классом `avScanLandDrop` | Имя может быть занято другой записью (переименование, создание нового файла); мерить чужой плейсхолдер и делать по нему вывод B — ложное событие того же класса, что итерация 4. Льгота: в sync root движка каждый плейсхолдер несёт inode (`makeCreateInfo`), чужой — признак повреждения, событие честнее молчания | Строгий `classifyIdentityInfo` (foreign → Unknown → отложено → B по льготе: ложное событие возвращается); сверять по платформенному `FileId`; тик не менять (ложная основа B по чужой записи — часть для тика отделима) |
| D23 | Debug-записи (после снятия `mu`; без имени `FETCH_AV_STALL` и префикса `[progress]`): подавление — `av-stall: whole-file hydration failed, event suppressed fileID=<id> reason=path-gone hresult=<код> err=<ошибка проверки>` и `… reason=file-replaced hresult=<код>`; отложено — `av-stall: whole-file hydration failed, event deferred fileID=<id> hresult=<код> err=<ошибка проверки>`; тик — `av-stall: landing watch dropped, file replaced fileID=<id>` | S12p отличает исходы и выносит фактический код проверки в отчёт (O13, O16); форма — как у `canceled, event suppressed` (D16) и `landing watch dropped, file gone` (D19) | Warn-запись (ложная тревога); без записей (ветки тихие, гейт не отличит исходы) |
| D24 | Замер с потолком — `(*Provider).avScanMeasureOf(path)`: `p.store.StandardInfoOf(path)` в отдельной горутине, ожидание не дольше `p.stateQueryTimeout` (по умолчанию 3 с, injectable; нулевое значение — константа `stateQueryTimeout`), по истечении — `errStateQueryTimeout`; поздний результат теряется (канал с буфером 1, горутина запроса завершается сама). Применяется в двух местах: фаза замеров тика и проверка хука C. Для тика таймаут — «замер иного рода» (D18, D19: Wait и Debug `measure failed`), для хука — Unknown (D21) | Pending-delete блокирует CreateFile (U19): без потолка проверка хука подвешивает исполнителя гидратации, а замер тика — единственную горутину цикла. Потолок и сентинел — те же, что у роутера ingest: одно свойство, одна константа | Отдельный таймаут детектора (ещё одна константа ради того же свойства); контекст с отменой (`StandardInfoOf` ctx не принимает, syscall не отменить — как и в `boundedSyncState`); оставить тик без потолка (два пути к одному запросу, R25 остаётся) |

### Классификация файла наблюдения

После `avScanPathGone` (avstall.go:269-271):

```go
// avScanFileState — состояние файла наблюдения по пути снимка монолита
// (итерация 5): основа C фиксируется только при Present.
type avScanFileState int

const (
	avScanFilePresent  avScanFileState = iota // плейсхолдер этого FileID либо плейсхолдер без определённой идентичности
	avScanFileGone                            // пути нет (avScanPathGone) — файл удалён или перемещён
	avScanFileReplaced                        // по пути обычная запись либо плейсхолдер с иной FileIdentity
	avScanFileUnknown                         // проверка не дала определённого ответа
)

// avScanClassifyFile — чистая функция: состояние файла наблюдения по ответу
// STANDARD-запроса пути из снимка. Идентичность записи — inode (первые 8
// байт FileIdentity, InodeIdentity), FileID джоб — те же 8 байт (fileIDOf):
// плейсхолдер с иной ненулевой идентичностью — другая запись под тем же
// именем. Идентичность не определена (нет или короче 8 байт — плейсхолдер
// вне договорённости движка, или ответ без структуры) — льготно Present:
// событие по файлу, который не доказано исчез, честнее молчания. Ошибка
// иного рода (отказ доступа, в том числе delete pending, занятость, отказ
// CfGetPlaceholderInfo, истечение потолка замера) — Unknown: определённого
// ответа нет.
func avScanClassifyFile(info *cfapi.CFPlaceholderStandardInfo, isPlaceholder bool, err error, fileID uint64) avScanFileState {
	identity := uint64(0)
	if info != nil {
		identity = info.InodeIdentity()
	}
	switch {
	case err != nil && avScanPathGone(err):
		return avScanFileGone
	case err != nil:
		return avScanFileUnknown
	case !isPlaceholder:
		return avScanFileReplaced
	case identity != 0 && identity != fileID:
		return avScanFileReplaced
	}
	return avScanFilePresent
}
```

### Замер с потолком

После `avScanPathGone`:

```go
// avScanMeasureOf — замер посадки с потолком времени (итерация 5, D24).
// STANDARD-запрос по записи в pending-delete (rm пользователя в полёте до
// ACK_DELETE движка) блокируется в CreateFile (ingest.go stateQueryTimeout,
// U19): зависший замер не должен держать цикл наблюдения (одна горутина на
// все наблюдения) и исполнителя гидратации. Потолок — p.stateQueryTimeout;
// по истечении — errStateQueryTimeout: для тика это «замер иного рода»
// (Wait и Debug-запись measure failed), для хука C — avScanFileUnknown
// (событие отложено). Поздний результат теряется: канал с буфером 1 —
// горутина запроса завершается сама при ближайшем возврате из syscall.
func (p *Provider) avScanMeasureOf(path string) (*cfapi.CFPlaceholderStandardInfo, bool, error) {
	timeout := p.stateQueryTimeout
	if timeout <= 0 {
		timeout = stateQueryTimeout
	}
	type measure struct {
		info          *cfapi.CFPlaceholderStandardInfo
		isPlaceholder bool
		err           error
	}
	ch := make(chan measure, 1)
	go func() {
		info, isPlaceholder, err := p.store.StandardInfoOf(path)
		ch <- measure{info: info, isPlaceholder: isPlaceholder, err: err}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case m := <-ch:
		return m.info, m.isPlaceholder, m.err
	case <-timer.C:
		return nil, false, errStateQueryTimeout
	}
}
```

Единственный вызов `p.store.StandardInfoOf` в файле — внутри помощника (DoD:
`grep -c "p.store.StandardInfoOf" pkg/cfprovider/avstall.go` — ровно 1).

### Хук C — две фазы

```go
// noteAVScanHydrateFailed — основа C (итерация 3, 5): FETCH_WHOLE_FILE …
// result=err при живом наблюдении — событие сразу, не дожидаясь льготного
// периода, но только если файл наблюдения на месте: проверка пути снимка
// (D20, D22) вне мьютекса и с потолком (D24); файл исчез или заменён — без
// события, наблюдение снято; проверка не дала ответа — без события, решение
// за циклом наблюдения (D21). Отмена гидратации (avScanHydrateAborted) и
// отсутствие наблюдения — без события (design.md «Точки встраивания», D16).
func (p *Provider) noteAVScanHydrateFailed(fileID uint64, err error) {
	w := p.avScan
	if w == nil || fileID == 0 {
		return
	}
	w.mu.Lock()
	l, ok := w.land[fileID]
	if !ok {
		w.mu.Unlock()
		return
	}
	if avScanHydrateAborted(err) {
		// Отмена потребителя — как в итерации 3: путь не проверяется, seen и
		// land снимаются, Debug-запись отмены прежняя.
		delete(w.land, fileID)
		delete(w.seen, fileID)
		w.mu.Unlock()
		logger.Debugf("av-stall: whole-file hydration canceled, event suppressed fileID=%d hresult=%#x", fileID, avScanHResultOf(err))
		return
	}
	fsPath, ptr := l.seen.fsPath, l
	w.mu.Unlock()

	// Проверка файла наблюдения — вне мьютекса и вне пути ответа FETCH (I1),
	// с потолком; путь — только из снимка монолита (I3).
	info, isPlaceholder, probeErr := p.avScanMeasureOf(fsPath)
	fileState := avScanClassifyFile(info, isPlaceholder, probeErr, fileID)
	hresult := avScanHResultOf(err)

	w.mu.Lock()
	// Повторная проверка записи: за время проверки наблюдение могло быть снято
	// (тик, Stop, reset) или заменено повторным монолитом — вердикт по старому
	// снимку его не трогает (как в применении тика).
	if l, ok = w.land[fileID]; !ok || l != ptr {
		w.mu.Unlock()
		return
	}
	switch fileState {
	case avScanFileGone, avScanFileReplaced:
		// Файл удалён, перемещён или заменён другой записью: событие по нему
		// ничего не говорит пользователю — снять без события (I2); seen не
		// трогать (D17: парная основа доживает окно AVScanPairWindow).
		delete(w.land, fileID)
		w.mu.Unlock()
		if fileState == avScanFileGone {
			logger.Debugf("av-stall: whole-file hydration failed, event suppressed fileID=%d reason=path-gone hresult=%#x err=%v", fileID, hresult, probeErr)
		} else {
			logger.Debugf("av-stall: whole-file hydration failed, event suppressed fileID=%d reason=file-replaced hresult=%#x", fileID, hresult)
		}
		return
	case avScanFileUnknown:
		// Проверка не дала определённого ответа: события сразу нет, наблюдение
		// живёт — решение за циклом (D21).
		w.mu.Unlock()
		logger.Debugf("av-stall: whole-file hydration failed, event deferred fileID=%d hresult=%#x err=%v", fileID, hresult, probeErr)
		return
	}
	now := p.clock.Now()
	rec := avScanStallRecord{fileID: fileID, fsPath: l.seen.fsPath, size: l.seen.fileSize,
		monolithLen: l.seen.length, timeoutOff: -1, timeoutLen: -1, onDisk: l.onDisk,
		elapsed: now.Sub(l.seen.at), basis: avScanBasisHydrateFailed, note: avScanNoteHydrateFailed, root: p.root}
	delete(w.land, fileID)
	delete(w.seen, fileID)
	state, emit := w.accountStallLocked(fileID, now)
	rec.events, rec.files = state.Events, state.Files
	w.mu.Unlock()
	p.emitAVScanStall(rec, emit)
}
```

Тело события C — прежнее (запись `on_disk=` — последний замер цикла; замер
хука в `l.onDisk` не пишется, дословный текст записи не меняется). Порядок
захватов: `stateMu → mu` (файл состояния) не затронут — `emitAVScanStall`
вызывается вне обоих.

### Тик — другая идентичность

Фаза замеров (avstall.go:583-598):

```go
		// Останов между замерами (Provider.Stop): остальные замеры
		// пропускаются; применять тик не нужно (stopLanding очистил реестр).
		select {
		case <-stop:
			return true
		default:
		}
		info, isPlaceholder, err := p.avScanMeasureOf(pr.fsPath) // с потолком (D24)
		if err != nil {
			pr.err = err
			if avScanPathGone(err) {
				pr.sample.gone = true
			}
			continue // замера нет: placeholder=true, measured=false — не прогресс и не доказательство (Stall требует measured)
		}
		if isPlaceholder && avScanClassifyFile(info, isPlaceholder, nil, pr.id) == avScanFileReplaced {
			// По пути — плейсхолдер с иной FileIdentity: наблюдать нечего (D22);
			// снятие — в применении тика, под mu, после проверки записи.
			pr.replaced = true
			pr.sample.gone = true
			continue
		}
		pr.sample.placeholder = isPlaceholder
		pr.sample.measured = isPlaceholder
		if isPlaceholder && info != nil {
			pr.sample.onDisk = info.OnDiskDataSize
		}
```

Завершение тика (D26): после применения, Debug-записей снятия и эмиссии —
`w.mu.Lock(); w.applied++; w.mu.Unlock()` (под `mu`, последним шагом тика):
счётчик завершённых тиков, по которому тесты ждут тик (см. «Правки по
ревью»). Останов между замерами (D25) — выход до применения: замер, уже
ушедший в syscall на момент останова, всё равно ждётся до
`stateQueryTimeout`, остальные пропускаются.

Применение (:625-631 и Debug-записи :649-654): у пробы поле `replaced bool`;
в ветке `avScanLandGone` помеченные пробы идут отдельным списком:

```go
		case avScanLandGone:
			delete(w.land, pr.id)
			if pr.replaced {
				replaced = append(replaced, pr)
			} else {
				dropped = append(dropped, pr)
			}
	…
	for _, pr := range replaced {
		logger.Debugf("av-stall: landing watch dropped, file replaced fileID=%d", pr.id)
	}
```

Ответ «не плейсхолдер» остаётся классом `avScanLandDrop` (снятие без Debug,
итерация 3): замена плейсхолдера обычным файлом без события уже покрыта.
Запись `landing watch dropped, file gone` не меняется — её ищет S12a.

### Ответы на вопросы оркестратора

1. **Delete pending и access denied.** Проверка пути по записи в
   pending-delete либо блокируется до `ACK_DELETE` (U19) — потолок 3 с,
   Unknown, отложено, либо отвечает отказом доступа — Unknown, отложено.
   Событие не поднимается: событие — только по успешному доказательству
   «файл на месте» (симметрично D18). Дальше решает тик: после ответа движка
   имя пропадает — Gone, снятие без события. Если удаления не произошло
   (backend недоступен — фильтр завершает rm ошибкой, файл остаётся), файл на
   месте и посадка не растёт — через льготу основа B (R22).
2. **Файл появился снова по тому же пути.** Новая запись — новый inode, иная
   `FileIdentity` — Replaced, события нет, наблюдение снято. Обычная запись —
   Replaced. Плейсхолдер без определённой идентичности — Present (R24); в sync
   root движка такого не бывает (`makeCreateInfo` пишет 8 байт inode).
   Монолит нового файла — другое наблюдение (другой FileID), старое снятое
   наблюдение его не касается. Наблюдение, поставленное до переименования,
   снимается тиком по тому же правилу (D22, часть для тика).
3. **Закрывается ли окно R17 полностью.** Для определённых исходов — да:
   Gone и Replaced дают снятие без события в хуке, проверка не блокирует
   цикл. Остаток — окно между колбэком удаления и `ACK_DELETE` (на стенде
   235 мс): имя ещё разрешается, отказ гидратации внутри окна даёт Present и
   событие C (R21). В S12p хук отработал после ответа движка — ожидаемый
   исход `reason=path-gone`. Ширину остатка на стенде мерит S12p по Debug-записям
   (O16).
4. **Истинное событие C.** Не меняется: Present — событие сразу, дословный
   текст прежний. Контроль — подтест «по пути тот же плейсхолдер» и
   существующий `TestAVScanLandHydrateFailed` (фикстура без идентичности —
   Present) без правки ожиданий.
5. **Debug-текст и пункт runbook.** D23; пункт runbook — ниже, дословно.
6. **Тесты красный-до.** Раздел «Тесты итерации 5»; детерминированная
   репродукция S12p — подтест «файл удалён во время гидратации — события
   нет (S12p)».
7. **Стенд-гейт.** S12p — раздел «Стенд-гейт S12p»; S10/S11 без изменений
   (S12c ≡ S10 на тест-сборке с итерацией 5, полный S11).

### Тесты итерации 5

Красный-до → зелёный-после (tasks.md 12.2):

- `TestAVScanClassifyFile` (avstall_test.go) — таблица чистой
  классификации: формы `landNotFoundErrors` → Gone; `errFake`, отказ доступа
  обеих форм, sharing violation, `hrOf(0x80070002)` → Unknown; `(nil, false,
  nil)` → Replaced; идентичность 7 при FileID 7 → Present; идентичность 8 при
  FileID 7 → Replaced; плейсхолдер без идентичности и с идентичностью в 4
  байта → Present; `(nil, true, nil)` → Present.
- `TestAVScanHydrateFailedFileGone` (avstall_land_test.go): «файл удалён во
  время гидратации — события нет (S12p)» (таблица по `landNotFoundErrors`:
  ни Warn, ни маркера, файл состояния нет, `seen` сохранён, `land` пуст,
  Debug `event suppressed … reason=path-gone hresult=0x80070185` — ровно
  одна); «по пути обычная запись» и «по пути другой плейсхолдер»
  (`reason=file-replaced`); контроль «по пути тот же плейсхолдер» (событие C
  сразу, `on_disk=-1`); «проверка не дала ответа — событие отложено» с
  продолжениями (путь исчез — тик снимает `file gone`; замер восстановился,
  посадки нет — основа B на 30-м тике); «наблюдение снято во время проверки»
  и «запись заменена во время проверки» (`landBlockingStore`: повторная
  проверка записи).
- `TestAVScanLandFileGone` — подтесты «по пути другой плейсхолдер —
  наблюдение снято» и контроль «тот же плейсхолдер — наблюдение живо».
- `TestAVScanMeasureTimeout` (avstall_land_test.go, новый помощник
  `landBlockingPathStore` — блокируются запросы по одному пути):
  «тик: замер завис — наблюдение живо, остальные файлы меряются», «тик:
  останов между замерами — остальные файлы не меряются» (по ревью, D25;
  `landBlockingStore`) и «хук C: проверка зависла — событие отложено»;
  `p.stateQueryTimeout` = 50 мс.
- Помощники ожидания (по ревью, D26): `landApplied(p)`, `landTicks(t, p,
  fc, store, base, n)` и `landTickDone(t, p, fc)` ждут завершения тика по
  счётчику `avScanWatch.applied`, а не момента «замер дошёл до store».
- Помощник `landSetIdentity(store, path, ino)` — плейсхолдер с заданной
  идентичностью по пути (`store.identities`).
- Без изменений по ожиданиям (правки только харнесса ожидания — D26):
  `TestAVScanLandHydrateFailed`, `TestAVScanLandStopHookCAfterStopNoEmission`,
  `TestAVScanLandStopControlsEmitWithoutStop` (в контроле `inflight_tick`
  добавлено ожидание завершения тика), `TestRunWholeFileHydrateErrNotifiesAVScan`.

Красный-до: `TestAVScanClassifyFile` не компилируется; сценарии «события нет»
падают по Warn основы C и маркеру; `TestAVScanMeasureTimeout` — тик без
потолка не выходит из замера, хук без проверки даёт событие C сразу.

### Дельта спеки итерации 5

Требования — собственные ADDED-требования change (заголовки не
переименовываются, редакция на месте), тексты не длиннее 500 символов:

- «Детектор AV-stall распознаёт отсутствие посадки данных» — без изменений.
- «Наблюдение посадки ограничено» — в текст добавлен случай «по нему
  плейсхолдер с иной FileIdentity»; новый сценарий «По пути другой
  плейсхолдер»; в сценарии «Ошибка замера иного рода» — истечение потолка
  замера.
- «Неудачная гидратация требования — событие AV-stall» — событие C только
  когда путь из снимка ведёт к плейсхолдеру этого FileID; исчезновение файла
  и неопределённая проверка — не событие; новые сценарии «Файл удалён во время
  гидратации», «По пути другая запись», «Проверка пути не дала ответа»,
  «Отложенный отказ фиксируется наблюдением», «Наблюдение снято во время
  проверки».
- Новое «Замер посадки ограничен по времени» (D24): замер и проверка
  прерываются по `stateQueryTimeout`, истечение потолка — ошибка иного рода;
  сценарии «STANDARD-запрос завис», «Проверка пути зависла».

### Правки по ревью (второй проход fix → review)

- **D25 — останов между замерами тика.** Фаза замеров начинается с проверки
  канала останова (`select` с `default`) на каждой итерации. Прежде после
  `stopLanding` тик, уже ушедший в замеры, дорабатывал весь снимок — до
  `stateQueryTimeout` на зависший файл, то есть дольше `stopWait` (2 с), —
  и мог дать ложный Warn `ingest stop cap`. Теперь после останова тик
  выходит без применения (реестр уже очищен `stopLanding`), цикл
  завершается по `stop`. Тест — подтест «тик: останов между замерами —
  остальные файлы не меряются» (`TestAVScanMeasureTimeout`).
- **D26 — счётчик завершённых тиков `avScanWatch.applied`.** Поле растёт под
  `mu` последним в тике — после применения, Debug-записей снятия и эмиссии —
  и служит только тестам: с D24 замер идёт в горутине, и ожидание «замер
  дошёл до store» заканчивается раньше применения вердикта. Под RACE это
  дало три флака (`TestAVScanLandMaxAgeAndNotPlaceholder` «запись перестала
  быть плейсхолдером», `TestAVScanHydrateFailedFileGone` «отложено: путь
  исчез», `TestAVScanLandNoLanding` — маркер записывается после Warn).
  Помощники `landTicks(t, p, fc, store, base, n)` и `landTickDone(t, p,
  fc)` ждут замер И завершение тика; ожидания событий не менялись; после
  правки — RACE ×40 и DET ×20 по AVScan без падений, DATA RACE нет.
- Помощник `landBlockingPathStore`: поле `release` убрано (не читалось),
  выпуск — только `closeRelease()`.

### Runbook итерации 5

Пункт раздела Limits после пункта итерации 4 (docs/en/deployment/
agio-drive-antivirus-exclusion.md:141-147), дословно:

```markdown
- A file deleted, moved or replaced by another entry while the engine hydrates
  its whole-file requirement is not reported: before recording the event the
  engine checks the path from the snapshot of the answered monolith and writes
  a Debug line `av-stall: whole-file hydration failed, event suppressed` with
  `reason=path-gone` or `reason=file-replaced`. When the check gives no
  definite answer (access denied, a deletion still pending, a check that did
  not finish within the 3 second limit of a placeholder state query), the
  event is not recorded at once: the landing watch decides, and the engine
  writes a Debug line `av-stall: whole-file hydration failed, event deferred`.
  A landing watch whose path now holds a placeholder with another identity is
  dropped without an event (Debug line
  `av-stall: landing watch dropped, file replaced`). Landing measurements are
  limited by the same 3 second limit: a measurement that did not finish counts
  as a failed measurement (`av-stall: landing watch measure failed`).
```

### Стенд-гейт S12p

Строка таблицы — «Гейты итерации 3», S12p (итерация 5). Подробные условия и
PASS/FAIL — tasks.md 12.5; сводка:

- Сценарий — как проба 18:08:58 на 6ac4a1ff, сборка линии с итерацией 5,
  свежий serve: правка холодного 256 МиБ; после ответа монолита и до
  `HYDRATE_SUMMARY` редактор убит, файл удалён не позднее 1 с после ответа;
  наблюдение ≥ 90 с после `FETCH_WHOLE_FILE … result=err`.
- PASS: записан `FETCH_WHOLE_FILE … result=err` (сценарий состоялся); ни
  одной записи `FETCH_AV_STALL` любой основы, ни одного `[progress]
  av-stall:`, `clouddrive status` → `AV stall:   none`; Debug-запись снятия
  ровно одна — `av-stall: whole-file hydration failed, event suppressed
  fileID=<FileID> reason=path-gone hresult=0x80070185 err=<…>`; допускаются
  `reason=file-replaced` либо пара «`… event deferred fileID=<FileID> …` +
  `av-stall: landing watch dropped, file gone fileID=<FileID>`» (R21/R22/R23,
  тексты `err=` — в отчёт).
- FAIL: любая запись `FETCH_AV_STALL` или маркер, `status` ≠ `none`.
- Не засчитывается (повторить): записи `result=err` нет — удаление не успело
  либо заблокировано (как `delwatch`).
- Красный-до — тот же сценарий на 6ac4a1ff (18:10:59). Контроль истинного
  события C — юнит-тесты; на стенде — по возможности (отказ backend во время
  гидратации).
- Регрессия: S12a/S12b, S12c ≡ S10, полный S11 (tasks.md 12.6).

### Риски итерации 5

| # | Риск | Митигация |
|---|---|---|
| R21 | Остаток R17: отказ гидратации между колбэком удаления и `ACK_DELETE` — имя ещё разрешается, проверка отвечает Present, событие C фиксируется ложным | Окно ограничено задержкой backend-удаления (235 мс в S12p); по факту платформа завершает гидратацию ошибкой уже после ответа движка — хук видит «пути нет». При проявлении на S12p — второй сигнал (запись индекса по ino удалена) отдельной правкой; решение за оркестратором |
| R22 | Неопределённая проверка → отложено: истинное событие C превращается в основу B на 30 с позже, если файл остался (отказ доступа по существующему файлу) | Принято (симметрия D18): событие не потеряно, причина — в предшествующем `FETCH_WHOLE_FILE … result=err`; Debug-запись `event deferred` видно в verbose-логе |
| R23 | Проверка хука упёрлась в pending-delete дольше потолка: исполнитель гидратации стоит до 3 с, горутина зависшего запроса живёт до возврата из syscall (до `ACK_DELETE`; при недоступном backend — до ответа ошибкой). Два следствия задержки до 3 с: задача «весь файл» числится в `wholeFileInflight` до отложенного `wholeFileDone` (fetch_wholefile.go:224) — повторное требование того же FileID в этом окне не ставится (fetch_wholefile.go:125, молча); исполнитель гидратации числится в `p.wg`, поэтому при программном Stop в этом окне возможен тот же Warn `ingest stop cap` | Принято: та же цена, что у роутера ingest (`boundedSyncState`); горутина запроса после возврата завершается сама (буфер 1) и в `p.wg` не числится — задержку Stop даёт не она, а исполнитель гидратации (не дольше потолка); окно узкое (удаление файла во время гидратации + Stop); исход — отложено, не ложное событие |
| R24 | Льготная идентичность: плейсхолдер без определённой `FileIdentity` по пути считается «на месте» — событие C фиксируется | Принято: в sync root движка каждый плейсхолдер несёт inode; строгая схема (foreign → Unknown) вернула бы ложную основу B по льготе |
| R25 | До итерации 5 замер тика был без потолка: файл в pending-delete держал единственную горутину цикла до `ACK_DELETE` — замеры остальных наблюдений останавливались, Stop мог упереться в stopWait; проверка `wholeFileOnDisk` задачи «весь файл» (fetch_wholefile.go:209-215) потолка по-прежнему не имеет | D24 закрывает замер тика и проверку хука; `wholeFileOnDisk` — вне файлов итерации (V2), её ожидание ограничено задержкой ответа движка; перевод на тот же помощник — одна строка, решение за оркестратором (O18) |
| R26 | Тик с зависшими замерами длиннее: до `stateQueryTimeout` на зависший файл, событие B по остальным файлам сдвигается | Принято: реалистично один такой файл на тик; зависание видно по `measure failed … state query timed out`; без потолка задержка была бы не ограничена |

### Open Questions итерации 5

- **O16 — фактический исход проверки пути хуком на стенде** (продолжение
  O13): ожидается `reason=path-gone` с текстом `err=` (какая форма — Lstat
  `GetFileAttributesEx` либо `open …`); пара «`event deferred` + `landing
  watch dropped, file gone`» означает попадание в pending-delete (R22/R23).
  Выносит в отчёт S12p; если проявится R21 — эскалация архитектору.
- **O17 — блокируется ли STANDARD-запрос в окне pending-delete в этом
  сценарии:** в S12p `CfOpenFileWithOplock` внутри окна прошёл (58.980) —
  блокировка не универсальна; юнит-тесты моделируют оба исхода; на стенде
  возможен `event deferred … err=cfprovider: state query timed out`. Действий
  нет, пока S12p PASS.
- **O18 — потолок для `wholeFileOnDisk` (R25):** перевести на
  `avScanMeasureOf` в этой итерации (одна строка в fetch_wholefile.go —
  выходит за список файлов) либо отдельным follow-up; по умолчанию — не
  трогать.

### Что добавлено сверх запрошенного объёма и как это вырезать

- **D22, часть для тика** (плейсхолдер с иной идентичностью по пути
  наблюдения снимается без события). Отделима от хука C: без неё хук закрыт
  полностью, но наблюдение, оставшееся после «отложено» (или поставленное до
  переименования), меряет чужой плейсхолдер и через льготу даёт ложную основу
  B. При вырезании: не добавлять подтест «по пути другой плейсхолдер» в
  `TestAVScanLandFileGone`, сценарий «По пути другой плейсхолдер» спеки,
  строку `file replaced` у тика и поле `probe.replaced`.
- **D24 (замер с потолком).** Не отделим от хука C: проверка пути — новый
  STANDARD-запрос по только что удалённому файлу, то есть ровно тот случай,
  где CreateFile блокируется. Тик получает потолок тем же помощником —
  разделять два пути к одному запросу не стоит. Отделимо только требование
  спеки «Замер посадки ограничен по времени» как отдельный заголовок — но не
  его содержание.
- **D25 (останов между замерами тика).** Внесён по ревью: без него тик,
  ушедший в замеры до `stopLanding`, дорабатывал снимок — до
  `stateQueryTimeout` на зависший файл, дольше `stopWait`. Вырезание: убрать
  `select` по `stop` в фазе замеров и подтест «тик: останов между замерами —
  остальные файлы не меряются».
- **D26 (поле `avScanWatch.applied`).** Прод-поле ради тестов: растёт под
  `mu` последним шагом тика. Вырезание: убрать поле и инкремент, вернуть
  `landTicks` к ожиданию по счётчику замеров, а `landTickDone` — к `advance`;
  возвращаются флаки (подтверждено мутацией: 1–2 падения на 20 RACE-прогонов).
- **Помощник тестов `landBlockingPathStore`.** Существующий
  `landBlockingStore` блокирует через `sync.Once`, который держит и
  последующих вызывающих до возврата первой, — годится для «наблюдение снято
  во время проверки», не годится для «остальные файлы меряются». Новый
  помощник — переармаемый затвор поверх fakeStore: `entered` закрывается при
  первом входе на блокируемый путь, `closeRelease` закрывает текущий затвор
  (идемпотентно — годится и для cleanup), `blockAgain` ставит новый
  (повторное зависание на следующем тике); зависший запрос до `fakeStore` не
  доходит — счётчик `standardOfCalls` растёт только после выпуска.
  Вырезание: помощник уходит вместе с `TestAVScanMeasureTimeout` (и его
  подтестами останова); `landSetIdentity` ему не принадлежит — она нужна D22.

## Итерация 6 — основа A: файл исчез до отвергнутой джобы

Находка S12p-2 (Integration #2, сессия int2i, 19.12.2026 22:34, сборка v5 линии
`1.5.0+20261219.64b58a1c` (итерация 5 `e4c13966` входит), Defender исключён, serve `--verbose`): после ответа
монолита холодного файла 256 МиБ пользователь закрыл редактор и удалил файл;
явные джобы задачи «весь файл» платформа отвергла `CfExecute` с `0x8007018e`
без CANCEL_FETCH_DATA — детектор зафиксировал ложное событие основы A
(`basis=whole-file-fetch-answered-then-request-timeout`) и маркер, хотя файла
по пути снимка уже не было. Итерация 5 закрыла тот же класс для основы C (хук
проверяет путь перед записью), но не для основы A: её ветка в `noteAVScan`
фиксирует событие сразу. Итерация 6 распространяет правило «файл наблюдения
на месте» на пару. Меняются только `pkg/cfprovider/avstall.go` и существующие
тестовые файлы (`avstall_land_test.go`, `avstall_test.go`).

### Факты

Журнал движка `serve-int2i.log.err` (время журнала — локальное, UTC+3: маркер
несёт `last=1797708871` = 19:34:31Z — та же секунда), FileID 121887, 256 МиБ:

| Время | Факт | Строки |
|---|---|---|
| 22:34:30.550 | Монолит отвечен: `FETCH_JOB fileID=121887 … phase=completed … elapsed=59533ms status=0x0` (`explicit=0`, `session=off`) — `seen` и наблюдение посадки поставлены, цикл наблюдения запущен | :10858 |
| 22:34:31.392–31.402 | `NOTIFY_FILE_DELETED queued … fileID=121887` (закрытие редактора), затем удаление в backend | :10866–10871 |
| 22:34:31.804–31.805 | Шесть явных джоб задачи «весь файл» стартовали (`session=on explicit=1`; off = 44740608, 178958336, 134221824, 0, 89481216, 223694848) — через 1,25 с после монолита (наблюдение посадки задачи) | :10878–10895 |
| 22:34:31.854–31.999 | `ACK_DELETE status=0x0`, запись в `$Extend\$Deleted`, каталог удалён | :10896–10928 |
| 22:34:31.958 | Первая явная джоба (off=178958336): `backend open failed … errno=536870952 (class=io_device)` → `phase=failed … status=0xc0000185 … hresult=0x0` — ответ принят фильтром, не вторая половина пары | :10910–10917 |
| 22:34:31.959 | `HYDRATE_SUMMARY … result=err`, `FETCH_WHOLE_FILE … result=err waited=1251ms dur=157ms` (`CfHydratePlaceholder … HRESULT 0x80070185` — код вне `avScanHydrateAbortCodes`) | :10922, :10924 |
| 22:34:31.959–31.964 | Три явные джобы (off=134221824, 89481216, 223694848): `phase=failed … status=0xc0000185 … hresult=0x8007018e` (`CfExecute` отверг ответ) — вторая половина пары | :10925, :10931, :10933, :10945 |
| 22:34:31.963 | `FETCH_AV_STALL fileID=121887 … timeout_off=134221824 timeout_len=44736512 elapsed=1s on_disk=-1 events=1 files=1 basis=whole-file-fetch-answered-then-request-timeout` и `[progress] av-stall: events=1 files=1 …` | :10939–10940 |
| 22:34:31.997–31.999 | Две явные джобы (off=0, 44740608): `errno=2 (class=not_found)` → `status=0xc0000034 … hresult=0x8007018e` | :10949–10959 |

Дополнительно по журналу: за 22:34:30–22:34:59 нет ни `CANCEL_FETCH_DATA`,
ни одной Debug-записи `av-stall:` (в том числе `landing watch dropped` —
`dropRecords=0` отчёта). Контраст (integration-2-results.md): int2h v4 — та же
проба с удалением через 0,2 с после ответа: `FETCH_WHOLE_FILE … result=err
waited=1251ms dur=0ms` (задача завершилась до старта явных джоб), Debug — одна
запись подавления хуком C, `otherBases=0`; int2e v3 — ложное событие основы C
(закрыто итерацией 5). В int2i ложное событие мигрировало с основы C на
основу A.

Допущение (не измерялось): отвергнутые явные джобы возникают, когда удаление
отправлено после ответа монолита, но к старту явных джоб (+1,25 с) ещё не
подтверждено (`ACK_DELETE`) — запись в pending-delete. В S12p-2 NOTIFY — в
+0,84 с, `ACK_DELETE` — в +1,30 с. При удалении в +0,2 с (int2h) явные джобы
не стартовали вовсе.

### Корень (по коду)

Слоя два, оба в `pkg/cfprovider/avstall.go` (состояние после итерации 5):

1. **Ветка основы A не проверяет файл.** `noteAVScan`, `case avScanStall`
   (:492-510): после классификации — `delete(w.seen)`, `delete(w.land)`,
   `accountStallLocked`, построение записи и `emitAVScanStall` немедленно.
   Проверка пути появилась в итерациях 4 (тик — `avScanLandGone`, :725-736) и 5
   (хук C — :829-853), но только для основ B и C.
2. **Хук C итерации 5 не оставил следа.** Хук двухфазный (:804-871): lookup под
   `mu` → проверка пути вне мьютекса → повторная проверка `w.land[fileID] ==
   ptr` (:837-840). В S12p-2 `FETCH_WHOLE_FILE … result=err` (31.959035) и
   терминал первой отвергнутой джобы (31.959035) — одна миллисекунда. Возможны
   оба порядка, исход один: (а) хук взял `land`, ушёл в STANDARD-запрос, а к
   повторной проверке ветка пары уже сняла `land` (:499) — тихий выход по
   `!ok || l != ptr`; (б) хук пришёл после классификации пары — `land` нет,
   выход по `!ok` (:810-814). Отсюда «Debug-записей подавления нет» при
   записанном событии. Тик наблюдения (~31.55) стоял в STANDARD-запросе по
   записи в pending-delete; к применению тика (:705-708) записи `land` уже не
   было — замер отброшен без Debug.

Вторая половина пары — явные сеансные джобы задачи «весь файл»:
`avScanClassify` (:157-161) ограничивает флагом explicit и сеансом только
первую половину (монолит); отвергнутой может быть любая джоба файла. Код
`0x8007018e` получен от платформы при удалении файла; `c.cancelled` ложен
(CANCEL_FETCH_DATA до джоб не дошёл), поэтому исключение «отмена запросчиком»
(:158) не отличает этот случай от истинной пары. NT-статус ответа тоже не
отличает: первые три отвергнутые джобы — `status=0xc0000185`, как у истинной
пары; `0xc0000034` (`errno=2`) дали только две последние — после того как
`seen` был израсходован.

### Решения итерации 6

| # | Решение | Обоснование | Альтернатива, отклонённая |
|---|---|---|---|
| D27 | Событие основы A фиксируется тиком цикла наблюдения после подтверждения «файл наблюдения на месте» — `avScanMeasureOf` + `avScanClassifyFile`, то же правило, что у хука C. В `noteAVScan` пара только ставится в реестр ожидания: без учёта, эмиссии и I/O. Снимок монолита без пути — событие сразу (защитная ветка: монолитным классифицируется только кандидат с путём, :437-446, :162-166) | Вторая половина пары в S12p-2 — отвергнутые явные джобы удалённого файла; ни код HRESULT, ни CANCEL_FETCH_DATA, ни NT-статус не отличают удаление от stall — отличает только наличие файла. I1: STANDARD-запрос — только в цикле | (а) проверять путь в `noteAVScan` — I/O на воркере FETCH, в pending-delete до `stateQueryTimeout`; (б) исключить явные и сеансные джобы из второй половины — теряет чувствительность под активным AV и не покрывает неявные отвергнутые джобы; (в) исключать по NT-статусу `0xc0000034` — первый терминал S12p-2 был `0xc0000185`; (г) снимать пару из хука C — хук после классификации пары наблюдения не находит (корень, слой 2) |
| D28 | Собственный реестр `avScanWatch.pair` (`map[uint64]*avScanPair`). Запись события строится в момент классификации (`elapsed` — от ответа монолита до отвергнутой джобы, без задержки подтверждения; `events`/`files` — при учёте). Срок жизни пары — `AVScanPairWindow` от ответа монолита. Повторная пара того же `FileID` до подтверждения заменяет ожидающую | Реестр `land` не годится: запись `land` снимается при классификации (I2, :499), может отсутствовать (потолок `AVScanLandWatchLimit`; снята тиком как Gone — порядок «тик раньше джобы») и заменяется повторным монолитом; `seen` израсходован парой | (а) флаг «пара» в записи `land` — ломает `avScanLandClassify` и хук C; (б) таймер на пару — вторая горутина либо таймеры сверх единственного цикла наблюдения |
| D29 | Неопределённая проверка (`avScanFileUnknown`) — пара остаётся до следующего тика, Debug `event deferred` один раз на пару; после `AVScanPairWindow` — снятие без события, Debug `event dropped … reason=unconfirmed`. Подавление (Gone, Replaced) — Debug, в стиле хука C | pending-delete даёт отказ доступа либо истечение потолка — это не «файла нет» (R15/R21); событие не теряется, если файл на месте (симметрия D21); без срока пара с вечно неопределённой проверкой жила бы бесконечно с замером каждый тик | (а) Unknown → подавить сразу — теряет истинное событие при отказе доступа по живому файлу; (б) бессрочное ожидание — запись и замер навсегда |
| D30 | Тик: пары меряются после посадки, с той же проверкой останова между замерами (D25) и потолком (D24); применяются после применения посадки, под `mu`, с повторной проверкой `w.pair[id] == ptr`; условие выхода цикла — оба реестра пусты; `stopLanding` и `reset` очищают `pair`; при классификации пары — `ensureAVScanLandLoopLocked()` | Один цикл, один порядок захватов, одна точка I/O (`avScanMeasureOf` остаётся единственным вызовом `StandardInfoOf` в файле). Цикл мог уже выйти (наблюдение снято тиком до отвергнутой джобы) — без перезапуска пара не подтверждается никогда | отдельная горутина подтверждения; подтверждение в хуке C |

Задержка истинного события A — до двух тиков (1 с каждый) плюс замер; прежде
событие фиксировалось в момент терминала джобы. Гейтов, где основа A —
ожидаемый исход, на стенде с исключённым Defender нет (S10 — основа B на
тест-сборке `nowholefile`); см. «Стенд-гейт S12p (редакция итерации 6)».

### Код итерации 6 (эскизы — pkg/cfprovider/avstall.go)

Раунд ревью 2026-12-20 (I2 в полном виде) добавил три `delete(w.pair, …)`
к местам учёта события: ветка основы B в `avScanLandTick`, Present-ветка хука
C, защитная ветка «снимок без пути» в `noteAVScan` — событие по любой основе
снимает и ожидающую пару того же `FileID` (см. таблицу порядков ниже).

Состояние — рядом с `avScanSeen` (:129-140) и в `avScanWatch` (:368-382):

```go
// avScanPair — пара основы A, ожидающая подтверждения (итерация 6, D27):
// классификатор распознал «монолит отвечен → джоба того же файла отвергнута
// фильтром без отмены», но событие ещё не зафиксировано: до учёта цикл
// наблюдения проверяет по пути из снимка монолита, что плейсхолдер этого
// файла на месте (то же правило, что у хука C — avScanClassifyFile).
type avScanPair struct {
	rec    avScanStallRecord // запись события: всё, кроме events/files — их заполняет учёт при эмиссии
	seenAt time.Time         // момент ответа монолита: срок жизни пары — AVScanPairWindow от него
	noted  bool              // Debug-запись «event deferred» по этой паре уже была
}
```

```go
type avScanWatch struct {
	mu        sync.Mutex
	stateMu   sync.Mutex
	seen      map[uint64]avScanSeen
	land      map[uint64]*avScanLand // файлы под наблюдением посадки (итерация 3)
	pair      map[uint64]*avScanPair // пары основы A, ожидающие подтверждения (итерация 6)
	// … остальные поля без изменений
}

func newAVScanWatch() *avScanWatch {
	return &avScanWatch{
		seen:  make(map[uint64]avScanSeen),
		land:  make(map[uint64]*avScanLand),
		pair:  make(map[uint64]*avScanPair),
		files: make(map[uint64]bool),
	}
}
```

`noteAVScan`, ветка `case avScanStall` (:492-510) — остальное в функции без
изменений (ранний выход по `landHalt`, `avScanProbeSize` до захвата,
классификация):

```go
	case avScanStall:
		// Основа A: после успешного монолита отвергнута джоба того же файла.
		// Одно требование — одно событие (инвариант I2): ожидания того же файла
		// сняты до учёта — первая половина пары израсходована, наблюдение
		// посадки снято (решение по требованию — за парой). on_disk=-1 — у
		// пары замеров посадки нет.
		// Итерация 6, D27: событие фиксирует не воркер FETCH, а цикл
		// наблюдения — после проверки, что файл снимка на месте (S12p-2: файл
		// удалён, а явные джобы задачи «весь файл» платформа отвергла тем же
		// кодом — без CANCEL_FETCH_DATA). Проверка — STANDARD-запрос, поэтому
		// только в тике, не здесь (инвариант I1).
		elapsed := now.Sub(seenAt)
		delete(w.seen, av.fileID)
		delete(w.land, av.fileID)
		// Warn строится из снимка монолита (ревью итерации 2, п. 1;
		// инвариант I3: путь файла — только в записи).
		rec := avScanStallRecord{fileID: av.fileID, fsPath: seen.fsPath, size: seen.fileSize,
			monolithLen: seen.length, timeoutOff: av.off, timeoutLen: av.leng, onDisk: -1,
			elapsed: elapsed, basis: avScanBasisPair, note: avScanNotePair, root: p.root}
		if seen.fsPath == "" {
			// Снимка пути нет — подтвердить нечего: событие без проверки
			// (файл не доказано исчез — честнее события, чем молчания, D22).
			state, emit := w.accountStallLocked(av.fileID, now)
			rec.events, rec.files = state.Events, state.Files
			w.mu.Unlock()
			p.emitAVScanStall(rec, emit)
			return
		}
		// Повторная пара того же FileID до подтверждения заменяет ожидающую
		// (новое требование — новая пара).
		w.pair[av.fileID] = &avScanPair{rec: rec, seenAt: seenAt}
		p.ensureAVScanLandLoopLocked() // цикл мог выйти: наблюдение снято тиком до джобы
		w.mu.Unlock()
```

`avScanLandTick` (:637-772) — пять правок, фазы посадки не меняются
(пятая — `delete(w.pair, …)` в `case avScanLandStall`, раунд ревью
2026-12-20).

Условие выхода (:639-646):

```go
	w.mu.Lock()
	if len(w.land) == 0 && len(w.pair) == 0 { // итерация 6: цикл жив, пока есть пара без подтверждения
		if w.landStop == stop {
			w.landStop = nil
		}
		w.mu.Unlock()
		return false
	}
```

Снимок пар — под тем же захватом `mu`, сразу после снимка `probes` (:657-665):

```go
	type pairProbe struct {
		id            uint64
		ptr           *avScanPair
		fsPath        string
		info          *cfapi.CFPlaceholderStandardInfo
		isPlaceholder bool
		err           error
	}
	pairs := make([]pairProbe, 0, len(w.pair))
	for id, pr := range w.pair {
		pairs = append(pairs, pairProbe{id: id, ptr: pr, fsPath: pr.rec.fsPath})
	}
```

Замеры пар — после замеров посадки (:667-698), вне мьютекса и вне пула FETCH:

```go
	// Пары основы A — после посадки: тот же потолок (D24) и та же проверка
	// останова между замерами (D25).
	for i := range pairs {
		select {
		case <-stop:
			return true
		default:
		}
		pp := &pairs[i]
		pp.info, pp.isPlaceholder, pp.err = p.avScanMeasureOf(pp.fsPath)
	}
```

Применение пар — после применения посадки (:703-752) и до `w.mu.Unlock()`
(:753); срезы `pairGone`, `pairReplaced`, `pairDeferred`, `pairUnconfirmed`
объявляются рядом с `dropped, replaced, failed` (:702):

```go
	for i := range pairs {
		pp := &pairs[i]
		pr, ok := w.pair[pp.id]
		if !ok || pr != pp.ptr {
			continue // снято (Stop/reset) или заменено повторной парой во время замера
		}
		fileState := avScanClassifyFile(pp.info, pp.isPlaceholder, pp.err, pp.id)
		switch fileState {
		case avScanFilePresent:
			// Файл наблюдения на месте — основа A фиксируется. Одно
			// требование — одно событие (I2): ожидания того же файла сняты.
			delete(w.pair, pp.id)
			delete(w.seen, pp.id)
			delete(w.land, pp.id)
			state, emit := w.accountStallLocked(pp.id, now)
			pr.rec.events, pr.rec.files = state.Events, state.Files
			emissions = append(emissions, avScanEmission{rec: pr.rec, emit: emit})
		case avScanFileGone, avScanFileReplaced:
			// Файл удалён, перемещён или заменён другой записью: событие по
			// нему ничего не говорит пользователю — снять без события (I2).
			delete(w.pair, pp.id)
			if fileState == avScanFileGone {
				pairGone = append(pairGone, pp)
			} else {
				pairReplaced = append(pairReplaced, pp)
			}
		case avScanFileUnknown:
			// Проверка не дала определённого ответа (отказ доступа, потолок):
			// пара ждёт следующего тика — не дольше окна пары (D29).
			if now.Sub(pr.seenAt) > AVScanPairWindow {
				delete(w.pair, pp.id)
				pairUnconfirmed = append(pairUnconfirmed, pp)
			} else if !pr.noted {
				pr.noted = true
				pairDeferred = append(pairDeferred, pp)
			}
		}
	}
```

Debug-записи подавления — после снятия `mu`, в ряду записей посадки
(:754-762), до эмиссии; `applied++` (:768-770) остаётся последним шагом тика:

```go
	for _, pp := range pairGone {
		logger.Debugf("av-stall: request timeout pair, event suppressed fileID=%d reason=path-gone timeout_off=%d timeout_len=%d err=%v",
			pp.id, pp.ptr.rec.timeoutOff, pp.ptr.rec.timeoutLen, pp.err)
	}
	for _, pp := range pairReplaced {
		logger.Debugf("av-stall: request timeout pair, event suppressed fileID=%d reason=file-replaced timeout_off=%d timeout_len=%d",
			pp.id, pp.ptr.rec.timeoutOff, pp.ptr.rec.timeoutLen)
	}
	for _, pp := range pairDeferred {
		logger.Debugf("av-stall: request timeout pair, event deferred fileID=%d timeout_off=%d timeout_len=%d err=%v",
			pp.id, pp.ptr.rec.timeoutOff, pp.ptr.rec.timeoutLen, pp.err)
	}
	for _, pp := range pairUnconfirmed {
		logger.Debugf("av-stall: request timeout pair, event dropped fileID=%d reason=unconfirmed timeout_off=%d timeout_len=%d err=%v",
			pp.id, pp.ptr.rec.timeoutOff, pp.ptr.rec.timeoutLen, pp.err)
	}
```

`stopLanding` (:785-795) и `reset` (:910-921) — по одной строке рядом с
очисткой `land`:

```go
	w.pair = make(map[uint64]*avScanPair)
```

Комментарии к правке: заголовок файла (правило «файл наблюдения на месте» —
для всех трёх основ), `noteAVScan` (абзац про ранний выход: основа A теперь
тоже завязана на цикл наблюдения), `avScanLandTick`, `stopLanding` (очистка
`pair` закрывает и подтверждение пары после останова). Новых констант, полей
`Provider`, экспортируемых имён и текстов `FETCH_AV_STALL`, `[progress]
av-stall:` и `status` нет. Новый префикс Debug-записей — `av-stall: request
timeout pair,` — не совпадает с существующими (`whole-file hydration …`,
`landing watch …`) и не содержит имён, по которым гейты ищут событие.

### Основа A после итерации 6: порядки и гонки

Ожидающая пара — единственный носитель решения по требованию: `seen`
израсходован, `land` снят. Событие по любой другой основе (B — тик, C — хук)
снимает и ожидающую пару того же `FileID` (`delete(w.pair)`; раунд ревью
2026-12-20): без этого подтверждение пары ближайшим тиком давало бы второе
событие того же требования. Поэтому для одного требования событие одно при
любом порядке основ:

| Порядок | Исход |
|---|---|
| Хук C раньше: путь на месте → событие C (снимает `seen`, `land`) | отвергнутая джоба пары не образует — `seen` нет; одно событие, основа C |
| Хук C раньше: пути нет → наблюдение снято, `seen` сохранён (D17) | отвергнутая джоба → пара → тик: Gone → подавление, Debug пары; двух Debug-записей подавления по `FileID` не избежать (разные тексты) — учтено в критерии S12p |
| Пара раньше классификации | хук C не находит `land` — тихий выход (как в S12p-2); тик: Present → событие A |
| Хук C взял `land`, пара пришла во время его проверки | повторная проверка хука не находит запись — тихий выход; решение за парой |
| Отмена гидратации (код из `avScanHydrateAbortCodes`) раньше джобы | `seen` и `land` сняты — пары нет, событие не создаётся (D16 без изменений) |
| Отмена гидратации после классификации пары | хук не находит `land` — на пару не влияет; после повторного монолита хук находит `land`, ветка отмены снимает `land`/`seen` (половину пары) и ожидающую пару подтверждения не трогает — исход тот же: пара подтверждается по наличию файла, одно событие A (O19) |
| Повторный монолит того же `FileID` до подтверждения | `seen`/`land` поставлены заново; подтверждённая пара даёт событие и снимает их (I2); если до подтверждения фиксируется событие B или C — оно снимает и пару (две строки ниже) |
| Событие C до подтверждения пары (повторный монолит снова поставил `seen`/`land`) | хук C находит `land`, файл на месте → событие C; событие снимает и ожидающую пару — тик не подтверждает; одно событие, основа C (подтест «событие C до подтверждения пары») |
| Событие B в один тик с успешной проверкой пары (повторный монолит снова поставил `land`, льгота истекла при успешном замере посадки) | в применении тика событие B предшествует парам и снимает `land`/`seen` с ожидающей парой — подтверждения пары в том же тике нет; одно событие, основа B (подтест «основы B и пары за один тик») |
| Повторная пара до подтверждения | заменяет ожидающую: одно событие по последней паре |

Хук C, тик и `noteAVScan` по-прежнему захватывают только `mu` (эмиссия —
`stateMu` → `mu`); нового порядка захватов нет.

### Влияние на основы B и C

- **Основа B — проверки не добавляются.** Закрыта итерациями 4–5: событие B
  требует успешного замера тика решения (`avScanLandClassify`, :246-262 —
  `case s.gone` раньше `avScanLandStall`, `Stall` требует `s.measured`), «пути
  нет» и «по пути другая идентичность» снимают наблюдение (:681-692, :725-736).
  Остаток — окно pending-delete между `NOTIFY_FILE_DELETED` и `ACK_DELETE`,
  когда имя ещё разрешается: замер блокируется либо отвечает отказом доступа —
  оба исхода дают Wait, события нет; событие B потребовало бы истёкшей к тому
  моменту льготы (30 с), т.е. удаления не «сразу после монолита». Это R21 для
  основы B — ниже R28.
- **Основа C — без изменений.** Хук C двухфазный (итерация 5); после
  классификации пары он наблюдения не находит и на пару не влияет. Обратный
  порядок (хук C подавил, `seen` сохранён, позже — отвергнутая джоба) теперь
  закрыт подтверждением пары.
- **Путь `0xc0000034`.** Классификация второй половины от NT-статуса ответа не
  зависит (:158) — обе формы (`0xc0000185` и `0xc0000034`) дают пару и одну и
  ту же проверку наличия файла. Исключение по `0xc0000034` отклонено: в
  S12p-2 его дали две последние джобы, когда `seen` уже был израсходован; будь
  они первыми — их пришлось бы подавлять той же проверкой.

### Связь с отменой по CANCEL_FETCH_DATA

- Исключение «отмена запросчиком» — `c.cancelled` (:158): джоба с дошедшим
  CANCEL_FETCH_DATA пары не образует. В S12p-2 CANCEL_FETCH_DATA не дошёл ни
  до одной джобы (журнал), хотя отмена была: платформа отвергла запросы
  удалённого файла без колбэков по уже стартовавшим джобам. По коду отмены
  этот случай от истинной пары неотличим — различает только наличие файла.
- Вторая половина пары остаётся любой джобой файла, включая явные и сеансные:
  под активным AV отвергаются и они, а в S12p-2 отвергнуты именно они. Сужение
  классификатора — вне итерации.
- Не закрывается итерацией 6 (и ею не вводится): отмена потребителем на живом
  файле — если при этом стартовавшая джоба отвергнута `0x8007018e` без
  CANCEL_FETCH_DATA, пара подтверждается (файл на месте) и даёт событие A. На
  стенде не наблюдалось (W5ka int2i: записи `FETCH_AV_STALL` нет). Отделимое
  расширение — в ветке отмены хука C снимать ожидающую пару того же `FileID`
  (симметрия D16: отмена — не событие); по умолчанию не входит — O19.

### Связь с задачей «весь файл» и resume-дизайном

- Явные джобы задачи «весь файл» (V2) — вторая половина пары в S12p-2. Итерация
  6 меняет только исход: удалённый файл — подавление.
- **Отказ продолжения по коду отмены события не даёт** — подтверждено по коду:
  `noteAVScanHydrateFailed` (вызов — ветка `result=err` в
  `fetch_wholefile.go`) при `avScanHydrateAborted` (:199-201, таблица :177-185)
  снимает `seen` и `land` и пишет Debug `whole-file hydration canceled, event
  suppressed` (:815-823); пара по файлу после этого не образуется. Итерация 6
  хук C не трогает.
- Отметка «требование прервано» и триггер продолжения (change
  `fix-cfapi-whole-file-resume`) живут в исполнителе задачи: успешный неявный
  ranged-ответ — класс `avScanNone`, ветка `default` (:511-520) ничего не
  меняет. Общего состояния с детектором нет.
- По файлам: resume правит `fetch_wholefile.go`, `fetch.go` и тесты
  `fetch_wholefile*_test.go`; итерация 6 — только `avstall.go`,
  `avstall_land_test.go`, `avstall_test.go`. В производстве пересечений нет.
  Общий файл один — `docs/en/deployment/agio-drive-antivirus-exclusion.md`
  (обе правки добавляют пункт Limits): правка итерации 6 — отдельным
  коммитом, при конфликте — сохранить оба пункта.

### Инварианты детектора (сверка)

| Инвариант | Как соблюдён |
|---|---|
| I1 — наблюдение, не вмешательство | `noteAVScan` по-прежнему без STANDARD-запроса: в ветке пары только операции над картами под `mu`. Проверка пути — `avScanMeasureOf` в тике, вне пула FETCH и вне пути ответа; единственный вызов `p.store.StandardInfoOf` в файле остаётся внутри `avScanMeasureOf`. Детектор не вызывает `Hydrate`, не ставит флаг отмены, не меняет постановку задачи V2. Статус ответа отвергнутой джобы детектор не меняет |
| I2 — одно требование — одно событие | Классификация пары израсходует `seen` и снимает `land` (как прежде); подтверждение снимает `seen`/`land`/`pair` того же `FileID` и учитывает одно событие; события основ B и C снимают и ожидающую пару того же `FileID` (`delete(w.pair)` — раунд ревью 2026-12-20, таблица порядков), как и защитная ветка «снимок без пути»; повторные отвергнутые джобы без нового монолита пару не образуют; хук C после классификации пары наблюдения не находит (таблица порядков) |
| I3 — честная запись | Путь проверки и путь записи — только из снимка монолита (`rec.fsPath`); запись `FETCH_AV_STALL`, её текст (`avScanStallText`), `basis=`, `note=`, `remedy=` без изменений; `elapsed` — как прежде, время до отвергнутой джобы; новые записи — Debug, путь файла в них — только из снимка монолита и в тексте ошибки замера `err=%v` (для отказов `os.Lstat` текст несёт путь — `pkg/cfapi/identity.go`, `StandardInfoOfPath` возвращает ошибку как есть; так же в Debug-записях итераций 4–5) |

### Ответы на вопросы оркестратора

1. **Нужна ли основе B та же проверка?** Нет. Событие B фиксируется только по
   успешному замеру тика решения, а «пути нет» и «по пути другая
   идентичность» снимают наблюдение без события (итерации 4–5, D17/D18/D22).
   Файл, исчезший до истечения наблюдения, основы B не даёт; остаётся окно
   pending-delete (R28) — проверкой пути оно не закрывается.
2. **Путь `0xc0000034`?** Отдельной обработки не нужно: классификация второй
   половины от NT-статуса не зависит, обе формы отвергнутого ответа дают
   пару, а пара подтверждается наличием файла. Фильтр по `0xc0000034` неполон
   (S12p-2: первая отвергнутая джоба — `0xc0000185`) и отклонён.

### Тесты итерации 6

Новые — в `pkg/cfprovider/avstall_land_test.go` (часы — `fakeClock`, помощники
итераций 3–5; новый помощник `landPairHold(p, fileID) bool` — числится ли пара
в реестре под `mu`):

| Тест | Сценарий спеки и проверки | Красный-до (до 13.1) |
|---|---|---|
| `TestAVScanPairFileGone` — «файл удалён до отвергнутой джобы» | «Файл удалён до отвергнутой джобы»: монолит (путь зарегистрирован), путь удалён из хранилища, отвергнутая джоба → сразу events=0, `land` снят, пара в реестре; один тик → events=0, Warn и маркера нет, Debug `… event suppressed fileID=7 reason=path-gone timeout_off=65536 timeout_len=4096` ровно одна, реестр пар пуст | не компилируется (`landPairHold`); «события нет» красный по Warn основы A |
| … — «по пути другой плейсхолдер» | то же с `landSetIdentity(store, path, 8)` после монолита → Debug `reason=file-replaced timeout_off=65536 timeout_len=4096` | красный (Warn основы A) |
| … — «файл на месте» (контроль) | «Файл на месте»: часы +2 с между монолитом и джобой; до тика events=0; после тика — одно событие A, Warn с `timeout_off=65536 timeout_len=4096 elapsed=2s on_disk=-1`, маркер | проверка конечного состояния зелёная до и после; events=0 до тика — красная |
| … — «проверка не дала ответа» | «Проверка не дала ответа»: `store.standardOfErr[path]` — ошибка иного рода → тик: события нет, Debug `event deferred` одна; второй тик — без второй записи; путь восстановлен → тик: событие A одно | красный: событие фиксируется сразу, Debug-записи нет |
| … — «проверка упёрлась в потолок» | «Проверка пары зависла»: `landBlockingPathStore`, `p.stateQueryTimeout = 50ms` → Debug `event deferred … err=cfprovider: state query timed out` | красный (без пары записи нет) |
| … — «окно пары истекло в ожидании» | «Окно пары истекло в ожидании»: ошибка иного рода + часы за `AVScanPairWindow` → Debug `event dropped … reason=unconfirmed`, события нет, реестр пуст | красный |
| … — «явная сеансная джоба — вторая половина пары» | «Отвергнутая джоба явной гидратации»: кандидат `explicit=true, inSession=true`, `0x8007018e` — пара; файл удалён → подавление; файл на месте (подтест) → событие | удалён — красный (Warn основы A); на месте — зелёный до и после |
| … — «снимок без пути» | «Снимок монолита без пути»: запись `seen` подготовлена напрямую под `mu` (`fsPath: ""`) → событие сразу, пары в реестре нет | зелёный до и после — событие по снимку без пути фиксируется сразу и до, и после итерации 6 (защитная ветка пару не создаёт) |
| … — «наблюдение снято тиком до джобы» | D30: монолит → тик по исчезнувшему пути (`landing watch dropped, file gone`) → тик по пустому реестру (цикл вышел) → отвергнутая джоба → `landStop != nil`, тик → подавление | красный (после выхода цикла подтверждения нет) |
| … — «повторный монолит до подтверждения» | I2: пара → повторный монолит (`land` поставлен) → тик: одно событие, `land` и `seen` сняты | красный до 13.1: событие при классификации пары, повторный монолит ставит `seen`/`land` заново — после тика проверка `landHold` видит их не снятыми |
| … — «повторная пара заменяет ожидающую» | D28: две пары (off 65536, затем 131072) до тика → одно событие с `timeout_off=131072` | красный (до 13.1 — два события) |
| `TestAVScanPairOneRequirementOneEvent` — «хук C после классификации пары» | «Хук неудачной гидратации после классификации пары»: `noteAVScanHydrateFailed` — без события и без Debug; тик: одно событие A | зелёный до и после (контрольный) |
| … — «хук C до отвергнутой джобы» | событие C на живом файле → отвергнутая джоба пары не образует, событий 1 | зелёный до и после (контрольный) |
| … — «хук C: пути нет, затем отвергнутая джоба» | ветка «затем джоба отвергнута» сценария «Файл удалён во время гидратации»: хук C подавил (`seen` сохранён), отвергнутая джоба → пара → тик: подавление пары; событий 0, обе Debug-записи подавления по одной | красный (Warn основы A) |
| … — «запись заменена во время замера пары» | D30: тик заблокирован в замере пары → пара заменена → выпуск: устаревшая проба пропущена, событие по новой паре на следующем тике, одно | красный (без реестра событие фиксируется при классификации) |
| … — «событие C до подтверждения пары» (раунд ревью 2026-12-20) | порядок «C → A» из ревью: пара → повторный монолит (`seen`/`land` снова поставлены) → событие C (файл на месте) → событие снимает и ожидающую пару (`delete(w.pair)`); тики: событий больше нет — events=1 files=1, всех ожиданий нет | красный до раунда ревью (без `delete(w.pair)` тик подтверждает пару: events=2 files=1) |
| … — «основы B и пары за один тик» (раунд ревью 2026-12-20) | порядок «B + A за один тик» из ревью: пара → повторный монолит → два тика с отказами замеров посадки и проверок пары одного рода (ошибка иного рода; `event deferred` одна) → прыжок часов на `AVScanLandGrace` → тик: успешный замер посадки (событие B) и успешная проверка пары (Present) в одном тике; событие B снимает пару — events=1 files=1, всех ожиданий нет | красный до раунда ревью (events=2 files=1 — подтверждение пары в том же тике, Warn основы A) |
| `TestAVScanPairStopNoEmission` — «останов при ожидающей паре» | «Остановка serve во время подтверждения»: пара → `stopLanding` → тики: событий, Warn, маркера и замеров нет, реестр пуст; подтест `reset` при ожидающей паре → тик: событий нет | красный (событие фиксируется до остановки) |
| … — «останов во время замера пары» | тик в замере пары → `stopLanding` → выпуск: эмиссии нет, `p.wg.Wait()` возвращается | красный |
| `TestAVScanPairNoSyncIOOnAnswerPath` | «Проверка вне пути ответа»: `standardOfCalls` не растёт между монолитом и отвергнутой джобой; растёт ровно на 1 после тика | красный: events=0 до тика и «замер только в тике» |

Существующие тесты — ожидания конечного состояния не меняются, меняется
время проверки (событие A — после тика) и подготовка пути:

| Тест | Правка |
|---|---|
| `TestAVScanLandOneRequirementOneEvent`, «пара, затем тики без события» (:2024-2051) | после `landReject` — events=0 и `land` снят; `landTickDone` → events=1; тики за льготу → 1. Красный-до: events=1 сразу |
| `TestAVScanLandWatchLimit` (:2057-2095) | store не отбрасывать; `wholeFileStoreSet` для пути 257-го файла; после `landReject(1000)` — events=0 до тика, `landTickDone` → 1/1. Красный-до: events=1 до тика |
| `TestAVScanLandLatePairAfterStopNoEvent` (:2422-2464) | после останова — реестр пар пуст; контроль после `reset()`: часы в переменной, путь `pair-restart.bin` зарегистрирован, `landTickDone` → 1/1 |
| `TestServeFetchJobNotifiesAVScan` (avstall_test.go:475-588) | `p.clock = newFakeClock`, `wholeFileStoreSet(store, local, 0)`, после reject-джобы — events=0, `landTickDone`, затем прежние проверки (1/1, Warn с путём и размером монолита, маркер, `land` снят, ответы не изменены). Красный-до: events=1 до тика |
| `TestAVScanLandConcurrent` (:2358-2413) | без правки ожиданий (пути зарегистрированы, доводка тиками подтверждает пары); обновить комментарий: каждая отвергнутая джоба застает `seen` — событие по паре |
| `TestAVScanEmissionDedup` (avstall_test.go:279-336) | без правок: `avMono` без `fsPath` — ветка «снимок без пути», событие сразу |

Мутации (каждая должна краснить указанный тест):

| # | Мутация | Краснеет |
|---|---|---|
| M1 | в ветке пары — учёт и эмиссия сразу (откат D27) | «файл удалён до отвергнутой джобы», «по пути другой плейсхолдер», `TestAVScanPairStopNoEmission` |
| M2 | убрать `ensureAVScanLandLoopLocked` при классификации пары | «наблюдение снято тиком до джобы» (`TestAVScanLandWatchLimit` не краснеет: цикл уже жив на 256 записях `land`, пара подтверждается и без перезапуска) |
| M3 | условие выхода цикла — только `len(w.land) == 0` | «файл на месте» (контроль) |
| M4 | не очищать `pair` в `stopLanding` | «останов во время замера пары» |
| M5 | убрать повторную проверку `w.pair[id] == ptr` | «запись заменена во время замера пары» |
| M6 | `elapsed` пересчитывать в тике | «файл на месте» (`elapsed=3s` вместо `2s`) |
| M7 | Unknown трактовать как Gone | «проверка не дала ответа», «проверка упёрлась в потолок» |
| M8 | не снимать пару по истечении окна | «окно пары истекло в ожидании» |
| M9 | `noted` не ставить — `deferred` каждый тик | «проверка не дала ответа» (запись одна) |
| M10 | не снимать `seen`/`land` при подтверждении | «повторный монолит до подтверждения» |
| M11 | замер пары выполнять в `noteAVScan` до постановки | `TestAVScanPairNoSyncIOOnAnswerPath` |
| M12 | убрать ветку «снимок без пути» | «снимок без пути», `TestAVScanEmissionDedup` |
| M13 | Replaced трактовать как Present | «по пути другой плейсхолдер» |
| M14 | не очищать `pair` в `reset` | «останов при ожидающей паре» (подтест `reset`) |
| M15 | убрать `delete(w.pair, …)` в ветке основы B (тик посадки) | «основы B и пары за один тик» (раунд ревью 2026-12-20) |
| M16 | убрать `delete(w.pair, …)` в Present-ветке хука C | «событие C до подтверждения пары» (раунд ревью 2026-12-20) |
| M17 | убрать `delete(w.pair, …)` в защитной ветке «снимок без пути» | «снимок без пути — событие сразу» (раунд ревью 2026-12-20: заранее положенная пара того же `FileID`) |

### Дельта спеки итерации 6

В той же дельте `specs/domain-cfapi-provider/spec.md`:

- «Детектор AV-stall распознаёт паттерн по данным фильтра» — сценарий «Пара
  джоб одного файла» переписан (пара распознана, событие — по правилу
  подтверждения), добавлен сценарий «Отвергнутая джоба явной гидратации»;
  тело требования (около 483 символов — у лимита 500) не меняется.
- Новое требование «Событие пары подтверждается наличием файла» (тело около
  456 символов): сценарии «Файл удалён до отвергнутой джобы», «Файл на месте»,
  «Проверка не дала ответа», «Окно пары истекло в ожидании», «Снимок монолита
  без пути», «Остановка serve во время подтверждения», «Проверка вне пути
  ответа», «Хук неудачной гидратации после классификации пары», «Повторная
  пара до подтверждения».
- «Замер посадки ограничен по времени» — в тело добавлена проверка пары,
  сценарий «Проверка пары зависла».
- «Неудачная гидратация требования — событие AV-stall» — сценарий «Файл
  удалён во время гидратации» дополнен веткой «затем джоба отвергнута»
  (вторая Debug-запись подавления — пары, события по-прежнему нет); сценарий
  «Наблюдение снято во время проверки» — упомянута классификация пары.
- «Запись FETCH_AV_STALL различает основы события» — сценарий «Основа —
  пара» дополнен: `elapsed=` без задержки подтверждения.

### Runbook итерации 6

Пункт раздела Limits после пункта итерации 5, дословно:

```markdown
- The same rule applies to the pair basis (`whole-file-fetch-answered-then-request-timeout`).
  When the filter rejects a request of the file after an answered whole-file
  request, the engine does not record the event at once: the landing watch checks
  within one or two seconds that the placeholder is still at the path from the
  snapshot of the answered monolith. A deleted, moved or replaced file is not
  reported (Debug line `av-stall: request timeout pair, event suppressed` with
  `reason=path-gone` or `reason=file-replaced`). When the check gives no definite
  answer, the pair waits for the next check (Debug line
  `av-stall: request timeout pair, event deferred`) for at most the 10 minute pair
  window and is then dropped without an event (Debug line
  `av-stall: request timeout pair, event dropped`).
```

### Стенд-гейт S12p (редакция итерации 6)

Строка таблицы — «Гейты итерации 3», S12p. Подробные условия и PASS/FAIL —
tasks.md 13.5; сводка:

- Сценарий — как проба 22:34:30 на v5 `64b58a1c`: правка холодного 256 МиБ;
  после ответа монолита редактор убит и файл удалён через 0,5–1,0 с после
  ответа (допущение: окно pending-delete должно накрыть старт явных джоб в
  +1,25 с); наблюдение ≥ 90 с после `FETCH_WHOLE_FILE … result=err`.
- PASS (строгий): (1) сценарий состоялся — есть отвергнутая явная джоба
  (`FETCH_JOB … explicit=1 … hresult=0x8007018e`) и Debug-запись пары;
  (2) ни одной записи `FETCH_AV_STALL` любой основы, ни одного `[progress]
  av-stall:`, `clouddrive status` → `AV stall:   none`; (3) Debug-запись
  подавления пары ровно одна — `av-stall: request timeout pair, event
  suppressed fileID=<FileID> reason=path-gone timeout_off=<…> timeout_len=<…>
  err=<…>` либо `reason=file-replaced`; допускаются `event deferred … err=<…>`
  с последующей единственной записью подавления и не более одной записи хука C
  `av-stall: whole-file hydration failed, event suppressed fileID=<FileID>
  reason=path-gone hresult=0x80070185 err=<…>` (гонка — таблица порядков).
- FAIL: любая запись `FETCH_AV_STALL` или маркер; `status` ≠ `none`;
  `event dropped … reason=unconfirmed`.
- Не засчитывается (повторить с иным моментом удаления): отвергнутых джоб
  нет — удаление завершилось до старта явных джоб (`dur=0ms`, как в PASS-прогоне
  S12p 20:57) — сценарий S12p-2 не воспроизведён.
- Красный-до — уже записан: тот же сценарий на v5 `64b58a1c`, 19.12 22:34:31
  (FileID 121887): Warn основы A и маркер.
- Контроль истинной пары на живом файле — юнит-тесты («файл на месте»);
  S10 на тест-сборке `nowholefile` — детектор не онемел (основа B).

### Риски итерации 6

| # | Риск | Митигация |
|---|---|---|
| R27 | Задержка истинного события A до двух тиков плюс замер; при зависшем замере пары применение тика сдвигается до `stateQueryTimeout` (аналог R26), горутины зависших STANDARD-запросов копятся по одной на тик до возврата из syscall (аналог R23) | Принято: счётчик `events` от момента записи не зависит, дедупликация эмиссии — 10 мин; окно копления ограничено длительностью pending-delete; зависание видно по `event deferred … state query timed out` |
| R28 | Остаток для основы B и для пары: удаление в окне pending-delete, когда имя ещё разрешается и STANDARD-запрос отвечает плейсхолдером — пара подтверждается как Present и даёт событие по удаляемому файлу; для B нужен плюс истёкшая льгота | Окно ограничено задержкой backend-удаления (0,45 с в S12p-2); в S12p-2 запрос в окне блокировался (тихий тик), а не отвечал плейсхолдером. При проявлении на S12p — второй сигнал (запись индекса по ino удалена) отдельной правкой; решение за оркестратором (O20) |
| R29 | Отмена потребителем на живом файле + отвергнутая без CANCEL_FETCH_DATA джоба — событие A по файлу, который не исчез (не вводится итерацией 6, ею не закрывается) | На стенде не наблюдалось; гейты change `fix-cfapi-whole-file-resume` считают `avStall=0`; отдельное расширение — O19 |
| R30 | Ожидание подтверждения меняет время появления события A в гейтах, где основа A — ожидаемый исход | На стенде с исключённым Defender таких гейтов нет (S10 — основа B); при появлении — критерий «не позднее 2 тиков после терминала джобы» |
| R31 | Пересечение по файлу документации с change `fix-cfapi-whole-file-resume` (оба добавляют пункт Limits) | Отдельный коммит; при конфликте — сохранить оба пункта, порядок пунктов — как решит оркестратор |

### Open Questions итерации 6

- **O19 — снимать ли ожидающую пару в ветке отмены хука C?** Закрывает R29
  (отмена потребителем на живом файле). Меняет чувствительность основы A при
  отмене гидратации под активным AV; по умолчанию не входит. Решение за
  оркестратором.
- **O20 — окно pending-delete (R28):** нужен ли второй сигнал удаления (запись
  индекса по ino) для пары и основы B? Выносит в отчёт S12p: текст `err=` в
  Debug-записи пары. По умолчанию — не вводится.
- **O21 — момент удаления в S12p:** границы окна (0,5–1,0 с) — допущение по
  трассе S12p-2; если повтор не даёт отвергнутых джоб — сдвигать момент
  удаления к +0,8 с; фактические времена NOTIFY, `ACK_DELETE` и старта джоб —
  в отчёт.

### Что добавлено сверх запрошенного объёма и как это вырезать

- **Ветка «снимок без пути» (D27, защитная).** Недостижима через
  `avScanProbeSize` (монолитным классифицируется только кандидат с путём) —
  оставлена, чтобы тесты на `avMono` (без `fsPath`) не менялись и чтобы пустой
  путь никогда не давал бессрочного ожидания. Вырезание: убрать ветку,
  сценарий «Снимок монолита без пути», подтест, M12; тогда `avMono` в тестах
  получает путь.
- **Срок жизни пары и Debug `event dropped` (D29, половина).** Без него пара
  с вечно неопределённой проверкой жила бы до `Stop`. Вырезание: убрать ветку
  истечения окна, сценарий «Окно пары истекло в ожидании», подтест, M8.
- **`timeout_off`/`timeout_len` в Debug-записях пары.** Диагностика
  соответствия записи подавления терминалу джобы; вырезание — убрать два
  ключа из четырёх текстов и из проверок.
