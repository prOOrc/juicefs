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

## Root Cause (факты стенда F22–F27)

| Условие | Холодный серверный плейсхолдер | Update-дегидрированный |
|---|---|---|
| Defender RTP активен на root | open 120.5–121.3 с, каждое открытие (5/5 файлов; движки exp3/exp2/line; регистрации Progressive+0x2, +0xE, Partial+0, 0xA) | open ~121 с |
| Путь sync root в `ExclusionPath` | open 11 мс, чтение 64 КиБ 0.8 с, alloc=0 | open 11–12 мс, 3/3; self-recall 0/3 |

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

## Execution Flow

### Детектор AV-stall (pkg/cfprovider/avstall.go)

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
- **I2 — нет событий без пары.** Одной монолитной джобы (в том числе explicit,
  `self`, сеансной) для события недостаточно; каждая из них исключается и из
  первой половины пары.
- **I3 — честная запись.** `FETCH_AV_STALL` несёт `basis=`, `note=` и
  `remedy=` с путём корня; маркер и `status` несут только счётчики.
- **I4 — дедупликация только эмиссии.** Warn и маркер — не чаще 1/10 мин;
  `events` растёт на каждое событие; файл состояния записывается на каждом.
- **I5 — защищённый хендл закрывается `CfCloseHandle`.** После change ни одно
  значение, возвращённое `CfOpenFileWithOplock`, не передаётся
  `windows.CloseHandle` (grep по `pkg/` и `cmd/`).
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
| D2 | Паттерн из двух джоб одного файла (монолит отвечен → поздний запрос отвергнут `0x8007018e`) | Единственная сигнатура, отделяющая AV-stall от mmap (данные сохраняются, таймаута нет) и от медленного движка (монолит не отвечен) | Детект по одной джобе — ложные срабатывания на mmap |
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
  обязательно для ленивой гидратации и для эффективности дегидратации
  (runbook). Кто и когда его применяет — решение владельца (O5).

## Stand Gates

Стенд: Windows build 26300, движок линии с change (после влития follow-up-1).

| # | Проверка | Порог |
|---|---|---|
| S1 | Defender активен на root; чужой процесс открывает холодный плейсхолдер дважды с паузой 1 мин | ровно одна Warn `FETCH_AV_STALL` с `remedy="real-time antivirus scan of the sync root: add a Defender exclusion for <root>"` и один маркер `[progress] av-stall: events=1 files=1 last=…`; после второго открытия новых Warn/маркера нет, `status` показывает `events=2 files=1` |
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
| R7 | Условие пары `!cancelled` — предположение по описанию трассы F22 (отвергнутая джоба `off=65536 len=4096`): если перед ней фильтр присылает CANCEL_FETCH_DATA, детектор событие не зафиксирует | Стенд-гейт S1 проверяет это напрямую; при провале условие `cancelled` снимается (детектор остаётся корректным: для отмены запросчиком пара невозможна без успешного монолита в окне) |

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
  (R7); проверить по логу стенда до кодирования.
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
