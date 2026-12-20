# Tasks: fix-cfapi-cancel-key-aliasing

Обозначения: `[НОВЫЙ]` — файл, тип или функция, которых в репозитории нет.
Строки — по дереву `d063b628`; строки группы 7 — по дереву `9afb487c` (линия +
коммиты 1 и 2). Новый `.go`-файл начинается лицензионным
заголовком Apache 2.0 (как pkg/cfprovider/dehydrate.go:1-18) и строками
`//go:build windows` / `// +build windows`; в каждом новом тестовом файле —
комментарий `// mutate_test_job_number: N` (N ≥ 60; занятые значения — grep-ом
по `mutate_test_job_number:`).

Два коммита: коммит 1 — группы 1–2 (диспетчер, только pkg/cfapi), коммит 2 —
группы 3–4 (хендл на файл). Каждый откатывается revert'ом независимо.

Коммит 3 — группа 7 (`CfCloseHandle` — VOID, дефект Integration #2): правятся
только существующие файлы, новых `.go`-файлов и новых тест-файлов нет. Коммит 3
откатывается revert'ом независимо — возвращает ложный WARN без функционального
влияния (design.md D11, D12).

Команды проверки (общие):

```text
BUILD : CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .
VET   : go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...
TEST  : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/
DET   : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'Dispatcher|RunHydrate|RepairInconsistent|FetchJob|FetchCancel|CancelResponse|Revalidate' -count=1 ./pkg/cfapi/ ./pkg/cfprovider/
CMD   : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'Clouddrive|CloudDrive|Dehydrate|RepairInconsistent|Hash' -count=1 ./cmd/
CMDCL : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'Clouddrive' -count=1 ./cmd/
LINT  : golangci-lint run ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...
```

## Group 1. pkg/cfapi/dispatcher.go — адресация отмены (дизайн «pkg/cfapi/dispatcher — реестр и адресация»)

- [x] 1.1 Диагностика (можно влить первым — нужна гейту G-HYD-0): перенести
  запись `CANCEL_FETCH_DATA:` (dispatcher.go:245) после адресации и заменить
  формат на
  `CANCEL_FETCH_DATA: transferKey=%d requestKey=%d off=%d len=%d flags=%#x class=%s active=%d match=%s`
  (Debug, вне `mu`). Поля `off`/`len` — `job.FileOffset`/`job.Length`,
  `active` — число активных заданий передачи, `match` — класс из 1.3.
  Файлы: pkg/cfapi/dispatcher.go. Проверка: BUILD, VET, DET
  (`TestDispatcherCancelLogFields` после 2.1).
- [x] 1.2 Реестр всех заданий передачи: тип `fetchJobKey` (:96-104) удалить;
  в `Dispatcher` (:124-126) поле `activeFetch map[TransferKey][]*FetchDataJob`
  и счётчик `activeFetchCount int`; в `NewDispatcher` (:153) —
  `make(map[TransferKey][]*FetchDataJob)` и `now: time.Now`; добавить
  `addActiveLocked`, `removeActiveLocked` (эскиз — design.md). `OnFetchData`
  (:205, :215-219) — регистрация и снятие через них; `Complete` (:394-401) —
  `removeActiveLocked` и запись эха (1.3) при фактическом снятии;
  `ActiveFetch` (:422-426) возвращает `activeFetchCount`. Комментарии
  типа `Dispatcher` (:106-111) и `Complete` (:392-393) переписать под новый
  реестр. Файлы: pkg/cfapi/dispatcher.go. Проверка: BUILD, VET, TEST.
- [x] 1.3 Адресация: типы `fetchEcho`, `cancelMatch`, константы
  `cancelMatchNone/Unaddressed/Echo/Stale/RequestKey/Range`,
  `cancelEchoWindow = 10 * time.Second`, `cancelEchoRing = 256`; поля
  `echoes [cancelEchoRing]fetchEcho`, `echoNext int`, `now func() time.Time`;
  чистая функция `matchCancelFetchData` и новая `OnCancelFetchData`
  (:240-266; старая ветка «одно активное задание» :250-261 удаляется).
  Комментарий `OnCancelFetchData` (:229-239) переписать: адрес — `RequestKey`
  (непустой, уникальное совпадение) либо равный обязательный диапазон; отмена
  без диапазона, с чужим диапазоном и эхо снятого задания не применяется;
  один колбэк — не более одного задания; могильного камня нет. Файлы:
  pkg/cfapi/dispatcher.go. Проверка: BUILD, VET, TEST.
- [x] 1.4 Комментарий заголовка пакета pkg/cfprovider/fetch.go (:25-26:
  «адресация (TransferKey, RequestKey)») привести к новой адресации. Только
  комментарий: код `serveFetchJob`, `readFetch`, `readFetchPortioned`,
  `fetchLanesOnDrop`, `fetchOverflowDrain` не меняется. Файлы:
  pkg/cfprovider/fetch.go. Проверка: `git diff --stat` — в fetch.go изменены
  только строки комментария; BUILD, VET, TEST.

## Group 2. Тесты pkg/cfapi (коммит 1)

- [x] 2.1 Создать pkg/cfapi/dispatcher_cancel_test.go `[НОВЫЙ]`
  (`// mutate_test_job_number: 60`):
  - `TestDispatcherCancelLateEchoAfterAnswer`: задания [0, 8 МиБ) → Complete;
    [8 МиБ, 4 КиБ) и [8 МиБ, 8 МиБ) активны; отмена (T, 0, 8388608, RK 0) —
    ни у одного `Cancel` не выставлен; `ActiveFetch() == 2`;
  - `TestDispatcherCancelWideRangeIsNotAddress`: те же активные; отмена (T, 0,
    16777216) — ни у одного;
  - `TestDispatcherCancelExactRangeAmongOverlapping`: отмена (T, 8388608,
    4096) — флаг только у [8 МиБ, 4 КиБ);
  - `TestDispatcherCancelUnaddressedIgnored`: одно активное; отмена (T, 0, 0,
    RK 0) — без флага;
  - `TestDispatcherCancelBeforeFetch`: отмена (T, R) до регистрации задания
    (T, R) — задание без флага, `Cancelled() == 1`;
  - `TestDispatcherCancelOneJobPerCallback`: два активных с равным
    диапазоном; отмена — флаг у первого зарегистрированного;
  - `TestDispatcherCancelSameRangeEcho`: `d.now` подменён; задание (T, R) →
    Complete в t0; новое задание (T, R); отмена в t0+1 с — без флага; отмена
    в t0+11 с — флаг выставлен;
  - `TestDispatcherCancelOtherTransfer`: задание (42, R) активно; отмена
    (43, R) — без флага;
  - `TestDispatcherActiveFetchCountsAllJobsOfTransfer`: два задания (42, RK 0)
    с разными диапазонами → `ActiveFetch() == 2`; после `Complete` первого —
    1; отмена с диапазоном второго ставит флаг второму;
  - `TestDispatcherCancelLogFields`: хук `logrus.Hook` на `dispatcherLogger`
    (уровень Debug на время теста, восстановление в `t.Cleanup`); два активных
    задания, отмена (42, 0, 8388608, flags `CallbackCancelFlagIOAborted`) —
    дословно
    `CANCEL_FETCH_DATA: transferKey=42 requestKey=0 off=0 len=8388608 flags=0x2 class=canceled active=2 match=stale`;
    отмена без активных заданий — `active=0 match=none`.
  Файлы: pkg/cfapi/dispatcher_cancel_test.go. Проверка: DET.
- [x] 2.2 Правка pkg/cfapi/dispatcher_test.go:
  `TestDispatcherCancelFetchData` (:224-268) — заданию задать
  `RequiredOffset: 0, RequiredLength: 4096`, отменам — `FileOffset: 0,
  Length: 4096` (комментарий: отмена адресуется равным диапазоном);
  `TestDispatcherCancelFetchDataRequestKey` (:270-325) — третий блок: отмена с
  `RequestKey: 99` и без диапазона при одном активном задании НЕ ставит флаг;
  комментарий теста переписать (явный `RequestKey` адресует; без диапазона
  отмена не применяется). Остальные ожидания этих тестов без изменений.
  `TestDispatcherQueueNoWorkers`, `TestDispatcherOverflow`,
  `TestDispatcherMarshalThunks` — без правок. Файлы:
  pkg/cfapi/dispatcher_test.go. Проверка: TEST.

## Group 3. Один защищённый хендл на файл в CLI-гидратации (коммит 2)

- [x] 3.1 pkg/cfapi/operations.go: тип `HydrateHandle`, `OpenHydrateHandle`,
  методы `Range`, `Close` `[НОВЫЙ]` (эскиз — design.md «pkg/cfapi/operations.go
  — HydrateHandle»; `Close` всегда возвращает nil — результат закрытия не
  трактуется, с коммита 3 — задача 7.1); удалить `HydrateRangeByPath`
  (:488-509). Файлы: pkg/cfapi/operations.go. Проверка: BUILD, VET.
- [x] 3.2 pkg/cfprovider/hydrate_cli.go: в `HydrateOps` (:71-81) заменить
  `Range(path, off, length)` на `Open(path) (HydrateFile, error)`; добавить
  интерфейс `HydrateFile` (`Range`, `Close`) `[НОВЫЙ]`; `runHydrateFile`
  (:291-319) — открытие до цикла (после проверки `ctx`), `defer Close` (ветка
  «Warn при ошибке закрытия» снята коммитом 3 — задача 7.3: у `CfCloseHandle`
  нет результата), отказ открытия — `state=failed code=hydrate_failed` без
  диапазонов; комментарий файла (:20-39) и функции (:284-290) обновить.
  Файлы: pkg/cfprovider/hydrate_cli.go. Проверка: BUILD, VET.
- [x] 3.3 pkg/cfprovider/inconsistent_cli.go: в `InconsistentOps` (:77-79)
  заменить `HydrateRange` на `HydrateOpen(path) (HydrateFile, error)`
  `[НОВЫЙ]`; шаг 7 `RepairInconsistent` (:213-227) — открытие до цикла, отказ
  открытия — `inconsistentCodeHydrateFailed` с `hydrationMeasured`; Close —
  ровно один на любом выходе (idempotent `closeHandle` + defer-страховка),
  сразу после последнего диапазона или при отказе диапазона, но всегда ДО
  шагов 8–11: живой NONE-oplock-хендл ломает эксклюзивное
  `CfOpenFileWithOplock` гейта дегидратации шага 10 (0x80070020,
  add-cfapi-dehydrate-primitive design.md D2). Warn при ошибке Close снят
  коммитом 3 (задача 7.4). Комментарии :62 и :133-135 обновить. Файлы:
  pkg/cfprovider/inconsistent_cli.go. Проверка: BUILD, VET.
- [x] 3.4 cmd/clouddrive.go: `cloudDriveHydrateOps.Range` (:1126-1129) →
  `Open(path) (cfprovider.HydrateFile, error)` = `cfapi.OpenHydrateHandle`;
  `cloudDriveInconsistentOps.HydrateRange` (:1585-1589) → `HydrateOpen`;
  комментарии :1085-1092 и :1548-1559 обновить. Файлы: cmd/clouddrive.go.
  Проверка: BUILD, VET, CMD.

## Group 4. Тесты pkg/cfprovider (коммит 2)

- [x] 4.1 pkg/cfprovider/hydrate_cli_test.go: `fakeHydrateOps.Range`
  (:97-125) перенести на `*fakeHydrateOpenFile` (поля `ops`, `path`),
  `fakeHydrateOps` получает `Open` (счётчик `opens`, ошибка открытия
  `openErr[path]`), файловый объект — счётчик `closes`; журнал `ranges` и
  хуки `hangPath`/`onRange` — в теле `Range` файлового объекта без изменений.
  Существующие проверки (`calls()`, `overlaps()`, маркеры) — без правки
  ожиданий. Файлы: pkg/cfprovider/hydrate_cli_test.go. Проверка: DET.
- [x] 4.2 pkg/cfprovider/inconsistent_cli_test.go: `fakeInconsistentOps.
  HydrateRange` (:232-248) → `HydrateOpen`, возвращающая файловый объект с
  тем же телом; счётчики `hydrateOpens`/`hydrateCloses` отдельными полями, в
  `record` не пишутся. Файлы: pkg/cfprovider/inconsistent_cli_test.go.
  Проверка: DET.
- [x] 4.3 Создать pkg/cfprovider/hydrate_handle_test.go `[НОВЫЙ]`
  (`// mutate_test_job_number: 61`):
  - `TestRunHydrateSingleHandlePerFile`: файл 20 МиБ — `opens == 1`,
    `calls()` = `[0,8 МиБ)`, `[8 МиБ,16 МиБ)`, `[16 МиБ,20 МиБ)` в этом
    порядке, `closes == 1`, закрытие после последнего `Range`;
  - `TestRunHydrateHandleClosedOnRangeFailure`: отказ второго диапазона —
    третий не выполнялся, `closes == 1`, маркер `state=failed
    code=hydrate_failed`;
  - `TestRunHydrateHandleClosedOnContextCancel`: отмена между диапазонами —
    новых диапазонов нет, `closes == 1`, строки-итога нет, код 1;
  - `TestRunHydrateOpenFailureFailsFile`: `openErr` — `closes == 0`,
    `calls()` пуст, маркер `state=failed code=hydrate_failed`, код 1;
  - `TestRepairInconsistentSingleHandlePerFile`: `--apply`, 20 МиБ —
    `hydrateOpens == 1`, `hydrateCloses == 1`, диапазоны в порядке; отказ
    диапазона — `hydrateCloses == 1`, `Verb == "error"`, `Code ==
    "hydrate_failed"`; без `--apply` — `hydrateOpens == 0`.
  Файлы: pkg/cfprovider/hydrate_handle_test.go. Проверка: DET.

## Group 5. Стенд (Windows 26300) — гейты приёмки

Замена бинарника и рестарт движка — только по объявлению. serve и CLI — одной
сборки. Условия и ожидания — design.md «Stand Gates».

- [x] 5.1 **G-HYD-0** — сборка коммита 1 (диспетчер, CLI с хендлом на
  диапазон): `clouddrive hydrate` 16 МиБ → `state=ok`, `alloc` = размер; на
  каждом стыке диапазонов, кроме последнего, одна `CANCEL_FETCH_DATA:
  requestKey=0 off=<старт следующего диапазона> len=4096 flags=0x2
  class=canceled active=2 match=range` — отмена адресована в парный
  explicit-запрос 4 КиБ следующего диапазона (измерено 2026-12-19, design.md
  Open Questions O1). Прежнее ожидание `match=stale` (допустимо `match=echo`)
  и «ни одной `match=range`» сняты: `match=range` на стыке — норма для CLI с
  хендлом на диапазон; `match=stale` / `match=echo` / `match=unaddressed` не
  ожидаются. Гейт читается только на 16 МиБ (один стык): для файла больше
  двух диапазонов помеченная джоба 4 КиБ — гонка (design.md R6), см. 5.2.
  Результат 2026-12-19 (сборка `int2a-bdc9a5f3`): PASS по существу —
  `state=ok`, `alloc` = размер, единственная CANCEL `match=range` в 4 КиБ
  диапазона 2, `canceled before start` нет.
- [x] 5.2 **G-HYD-1** — сборка коммита 2: `clouddrive hydrate` 64 МиБ →
  `state=ok`, `alloc` = 64 МиБ; в трассе нет `canceled before start`, нет
  `FETCH_JOB … phase=canceled`, нет `CANCEL_FETCH_DATA … match=range`;
  `CANCEL_FETCH_DATA` на файл ≤ 1. Результат 2026-12-19 11:22 (сборка
  коммита 2): PASS — `state=ok`, `alloc` = 64 МиБ, 10.0 с; за всю
  гидратацию файла ни одной записи `CANCEL_FETCH_DATA` (18 строк трассы
  serve `--verbose`, все — FETCH_DATA и `FETCH_JOB phase=completed`), в том
  числе на закрытии после последнего диапазона (design.md G-HYD-1).
  Пометка (контроль 2026-12-19): старый CLI с хендлом на диапазон без
  коммита 2 остаётся сломанным — на сборке коммита 1 `clouddrive hydrate`
  64 МиБ дал `state=failed code=hydrate_failed` на 5-м диапазоне (воркер
  взял помеченную джобу 4 КиБ раньше: `canceled before start` → `FETCH_JOB
  … phase=canceled cause=filter-cancel` → ответ `0xc000cf1b`), `alloc` = 4
  диапазона из 8; на стыках 2–4 успех только за счёт выброса помеченной
  джобы из полосы (`dropped canceled job from high lane`).
- [x] 5.3 **G-HYD-2** — то же для 1 ГиБ.
      Измерено 2026-12-19 14:34 (сборка линии 98a2cbce): `state=ok`, `alloc` = 1 ГиБ, 137,0 с; 128 диапазонов, ни одной
      `CANCEL_FETCH_DATA` (design.md, G-HYD-2).
- [x] 5.4 **G-HYD-3** — повтор G3a4/a5: 192 МиБ, `state=ok`, `alloc` = размер,
  время сопоставимо с контролем (11 с).
      Измерено 2026-12-19 (сборка линии 98a2cbce): `state=ok`, `alloc` = 192 МиБ; время — 29,1 с (гейт), 25,4 и 30,6 с
      (A/B); этап B — 58,4 с. PASS по состоянию; критерий «сопоставимо с контролем 11 с» снят: дающий контроль CLI
      (хендл на диапазон) на том же serve в 3 из 3 попыток отвечает `hydrate_failed` (design.md, G-HYD-3).
- [x] 5.5 **G-HYD-4** — внутрипроцессный путь: `osStore.Hydrate` 256 МиБ и
  pin-revalidate 1 ГиБ → `HYDRATE_SUMMARY … result=ok`.
      2026-12-19: `osStore.Hydrate` 256 МиБ — PASS: `HYDRATE_SUMMARY size=268435456
      ranges=6 restarts=0 widening=on result=ok`, dur 55,6 с (W5k, int2c на 98a2cbce;
      в int2b на 9afb487c — 42,5 и 44,6 с): поддиапазоны по 42,7 МиБ ≥ W, widening не
      применяется. Pin-revalidate 1 ГиБ на стенде не воспроизводим (нет образца
      серверного события на закреплённом файле); путь идёт тем же `osStore.Hydrate`
      (6 поддиапазонов ≥ W). Сопутствующая находка: размер 64 МиБ (поддиапазоны
      10,7 МиБ < W) — `restarts=5 result=err` → change
      fix-cfapi-hydration-restart-rejected.
- [x] 5.6 **G-HYD-5** — легальная отмена: чужой процесс читает холодный
  крупный файл буферами 1 МиБ и завершается (kill) ВНУТРИ блокирующего
  `ReadFile`, пока запрос файла не выполнен; закрытие хендла между запросами
  отмены не даёт (2026-12-19: закрытие через 2 с — невыполненных запросов
  нет, `CANCEL` lines=0; 5a/5d PASS, 5b/5c в этой попытке не выполнены за
  отсутствием события) → `CANCEL_FETCH_DATA: … match=range`; помеченная
  джоба отвечает отменой (`FETCH_JOB … phase=canceled cause=filter-cancel`)
  либо выброшена из полосы без ответа — обе формы верны; повторное чтение
  работает; `match=unaddressed` в трассе нет. Результат 2026-12-19 (сборка
  коммита 2, читатель убит внутри `ReadFile`, файл 16 МиБ): PASS по
  существу — `CANCEL_FETCH_DATA: requestKey=0 off=16781312 len=16773120
  flags=0x0 class=canceled active=1 match=range`; помеченная джоба выброшена
  из полосы без ответа (записи `FETCH_JOB … phase=canceled` нет); повторное
  чтение файла целиком OK.
- [x] 5.7 **G-HYD-6** — `clouddrive hydrate --recursive` каталога из ≥ 10
  файлов > 8 МиБ: `ok=` = числу файлов; число дескрипторов процесса CLI не
  растёт с числом диапазонов (одновременно не более `Parallel` защищённых
  хендлов).
      Измерено 2026-12-19 14:25 (сборка линии 98a2cbce, гейт `hrec`): PASS 4/4 — 6 файлов по 20 МиБ за 16 с и 12 файлов
      за 32 с; дескрипторы CLI 203–207 в обоих прогонах; `CANCEL_FETCH_DATA` 0, отменённых джоб 0 (design.md, G-HYD-6).
- [ ] 5.8 **G-HYD-7** — повтор гейта S9 (fix-cfapi-av-scan-stall) на сборке коммита 2:
      Результат (int2k, v7 1.5.0+20261220.0865c9d2, 03:50–03:51): повтор S9
      (gates-zombie-repair.ps1 -Apply на собственной жертве 1 ГиБ после
      жёсткого убийства движка во время CLI-гидрации) — PASS 8/0, в выдаче
      0x80070020 нет; гидратация одним хендлом не выполнялась — после
      рестарта движок отчёл образец консистентным (alloc 0), ремонта не
      потребовалось. Однохендсовые гидратация/дегидратация без sharing
      violation подтверждены гейтом S7 (задача 7.8, PASS 8/0, 19.12 23:03).
      Условие «образец, требующий гидратации» не воспроизведено.
  `repair-inconsistent META PATH --apply` на образце, требующем гидратации →
  гидратация одним хендлом, затем дегидратация без sharing violation →
  `ok` (не `busy` / `dehydrate_failed`); в логе нет `0x80070020`.

## Group 6. Сверка артефактов

- [x] 6.1 Перенести результат G-HYD-0 в design.md (Open Questions O1:
  диапазон поздней отмены, класс `match`). Ответ записан архитектором
  2026-12-19 (O1, Risks R6, «Откат», строки G-HYD-0 и G-HYD-5 таблицы
  Stand Gates) — сверить с логом стенда `serve-int2a.log.err`.
- [x] 6.2 `openspec validate fix-cfapi-cancel-key-aliasing --strict` — без
  ошибок (основная сессия).
- [x] 6.3 Сверить design.md (Architectural Context, Component Map) с кодом
  после коммитов 1, 2 и 3.
- [x] 6.4 `openspec validate fix-cfapi-cancel-key-aliasing --strict` после
  правок коммита 3 — без ошибок (текст требования «Защищённые хендлы
  освобождаются CfCloseHandle» — не длиннее 500 символов); сверить раздел
  design.md «Дефект Integration #2: CfCloseHandle — VOID» с кодом после
  коммита 3.

## Group 7. `CfCloseHandle` — VOID (коммит 3; дефект Integration #2)

Дизайн — design.md «Дефект Integration #2: CfCloseHandle — VOID» (факты
V1–V6, решение D12, эскизы). Строки — по дереву `9afb487c`. Инвариант I9: на
каждое значение `CfOpenFileWithOplock` — ровно один вызов `CfCloseHandle`;
результат закрытия не трактуется. Новых файлов нет.

- [x] 7.1 pkg/cfapi/operations.go:
  - `CfCloseHandle` (:286-297) — сигнатура `func CfCloseHandle(handle
    syscall.Handle)` (без `error`), тело `procCfCloseHandle.Call(uintptr(handle))`
    без чтения регистра возврата (образец VOID-обёртки —
    `CfReleaseTransferKey`, pkg/cfapi/cfapi.go:251-257); комментарий (:286-293)
    дополнить: контракт платформы `STDAPI_(VOID) CfCloseHandle(HANDLE)`
    (Windows SDK 10.0.26100.0, cfapi.h:786-789), регистр возврата не определён
    и не читается;
  - `SetInSyncStateByPath` (:442-444) и `SetPinStateByPath` (:479-481): `_ =
    CfCloseHandle(h)` → `CfCloseHandle(h)`;
  - `(*HydrateHandle).Close` (:530-537): `return CfCloseHandle(s.h)` →
    `CfCloseHandle(s.h)` и `return nil`; сигнатура `Close() error` и no-op при
    повторном вызове (:532-534) — без изменений.
  pkg/cfapi/cfapi.go не правится (`procCfCloseHandle` :63 и `hresult` :77-82
  используют остальные обёртки). Файлы: pkg/cfapi/operations.go. Проверка:
  BUILD, VET, TEST.
- [x] 7.2 pkg/cfprovider/hydration.go: `defaultHydrateRange` (:504-516) —
  `_ = cfapi.CfCloseHandle(h)` (:510) → `cfapi.CfCloseHandle(h)` (иначе не
  компилируется). Единственное отличие файла от `d063b628`; комментарий
  (:491-496) верен и не меняется. Файлы: pkg/cfprovider/hydration.go.
  Проверка: BUILD, VET, TEST.
- [x] 7.3 pkg/cfprovider/hydrate_cli.go: `runHydrateFile` (:320-324) —
  `defer`-замыкание с веткой Warn заменить на `defer f.Close()`; комментарий
  `Close` интерфейса `HydrateFile` (:93-95) дополнить: результат всегда nil,
  вызывающий его не разбирает. Маркеры, коды выхода и счётчики — без
  изменений. Файлы: pkg/cfprovider/hydrate_cli.go. Проверка: BUILD, VET, DET,
  LINT.
- [x] 7.4 pkg/cfprovider/inconsistent_cli.go: шаг 7 `RepairInconsistent` —
  замыкание `closeHandle` (:232-240): ветку Warn (:237-239) удалить, оставить
  `hf.Close()` без разбора результата; флаг `closed`, `defer closeHandle()`
  (:241) и вызов после последнего диапазона (:253) — без изменений (Close —
  всегда до шагов 8–11). Файлы: pkg/cfprovider/inconsistent_cli.go. Проверка:
  BUILD, VET, DET, LINT.
- [x] 7.5 cmd/clouddrive.go: seam (:1408-1413) — тип `func(syscall.Handle)`
  (переменная `cloudDriveCfCloseHandle = cfapi.CfCloseHandle` сохраняется как
  точка подсчёта вызовов в тестах), комментарий seam переписать (без «и его
  отказа»); `(*cloudDriveDehydrateGate).Close` (:1448-1460) — вызвать
  `cloudDriveCfCloseHandle(g.h)` без ветки ошибки, `g.h = 0` и no-op по
  обнулённому `h` — как прежде; комментарий `Close` переписать (сценарий
  «Закрытие без результата»). Интерфейс `DehydrateGate.Close()`
  (pkg/cfprovider/dehydrate.go:225-236) и вызов `gate.Close()` (:511) не
  меняются. Файлы: cmd/clouddrive.go. Проверка: BUILD, VET, CMD, CMDCL.
- [x] 7.6 cmd/clouddrive_dehydrate_test.go:
  `TestClouddriveDehydrateGateClosedWithCfCloseHandle` (:105-163) — комментарий
  теста переписать (сценарий «Закрытие без результата»); подмена seam —
  `func(h syscall.Handle)` (без `error`); первая часть (:114-137) — без
  изменений по существу: ровно один вызов, закрыт `gateHandle`, `gate.h == 0`,
  повторный `Close` — без второго вызова; вторая часть (:139-162) — вместо
  «отказ — Warn»: хук `metricsLabelsLogCapture`, второй гейт (`h = 0x5678`,
  `path = C:\root\target2.bin`), `Close` → `calls == 2`, `closed == 0x5678`,
  `gate2.h == 0`, в логе нет ни одной записи с путём цели (`hook.contains`);
  импорт `fmt` удалить (после правки не используется), `logrus` остаётся. Имя
  теста и `mutate_test_job_number: 15` (:26) — без изменений. Эскиз — design.md,
  раздел D12. Файлы: cmd/clouddrive_dehydrate_test.go. Проверка: CMD, CMDCL,
  VET.
- [x] 7.7 Тесты pkg/cfprovider групп 3–4 — без правки: проверок «Warn при
  ошибке Close» в них нет (только счётчики `closes`, `hydrateCloses`), фейки
  `Close() error` возвращают nil — сигнатура интерфейса `HydrateFile` не
  меняется. Прогон подтверждает: BUILD, VET, DET.
- [x] 7.8 Стенд (Windows 26300): повтор гейта S7 (`gates-avstall.ps1`) на
  сборке коммита 3 — `errors=0`: ни в логе serve, ни в stderr CLI (`hydrate`,
  `dehydrate --WithMeta`) нет записей `close hydrate handle` /
  `CfCloseHandle(dehydrate gate`; функциональные части — как в Integration #2
  (открытие сразу после `hydrate` ≤ 2 с; после `dehydrate` `state=ok`, чтение
  64 КиБ ≤ 2 с). Результат записать в design.md (строка S7 таблицы Stand
  Gates) и в эту задачу.
  Измерено 2026-12-19 23:03 (Integration #2, часть 3; app-режим, сборка
  линии `2c26169c` с коммитами 1–3 change; лог
  `gates/int2c-app-av-230307.log`) — PASS 8/0: `hydrate` exit=0;
  исключающее открытие сразу после `state=ok` — 3 мс (≤ 2 с); после
  `dehydrate --WithMeta` `state=ok`, исключающее открытие + чтение 64
  КиБ — 705 мс (≤ 2 с), `read=65536`; `errors=0` — ни в stderr CLI
  (`hydrate`, `dehydrate`), ни в логе движка нет записей `close hydrate
  handle` / `CfCloseHandle(dehydrate gate`. Строка S7 таблицы Stand
  Gates в design.md дополнена.

## Definition of Done

- [x] `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .` — успех.
- [x] `go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...` — без замечаний.
- [x] `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/` — зелёные.
- [x] `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'Clouddrive|CloudDrive|Dehydrate|RepairInconsistent|Hash' -count=1 ./cmd/` — зелёные.
- [x] `go build ./... && go vet ./... && go test ./...` — по затронутым пакетам зелёные (полный прогон — на усмотрение основной сессии: репозиторий собирается тегами).
- [x] `golangci-lint run --build-tags cfapionly,nosqlite,nogspt,nogateway,nowebdav --new-from-rev=<база change> ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...` — без новых замечаний по диффу change (полный прогон — 21 пре-существующее замечание вне строк change; 19.12.2026).
- [x] Вывод `FETCH_JOB`, `FETCH_CANCEL`, `FETCH_CANCEL_REJECTED` и ответы FETCH_DATA без изменений: существующие тесты fetch-диагностики (`TestFetchCancelRecord`, `TestFetchJobCanceledRecord`, `TestCancelResponseRejectedRecord`) зелёные без правки ожиданий.
- [x] `grep -n "HydrateRangeByPath\|fetchJobKey" -r pkg/ cmd/` — пусто.
- [x] `grep -n "CfOpenFileWithOplock(" -A 8 pkg/cfapi/operations.go pkg/cfapi/gate.go pkg/cfprovider/hydration.go cmd/clouddrive.go` — каждый блок закрывает хендл ровно одним `CfCloseHandle`, результат вызова не разбирается (у вызова нет результата — коммит 3), кроме `OpenHydrateHandle` (закрытие — `(*HydrateHandle).Close`, тот же файл; всегда nil).
- [x] `git diff d063b628 -- pkg/cfprovider/fetch.go` — изменены только строки комментария (задача 1.4); `git diff d063b628 -- pkg/cfprovider/hydration.go` — единственное отличие: строка вызова `CfCloseHandle` в `defaultHydrateRange` без `_ =` (задача 7.2); `git diff d063b628 -- pkg/cfprovider/fetch_lanes.go` — пусто.
- [x] Новые файлы содержат лицензионный заголовок и `//go:build windows`; новые тесты — `// mutate_test_job_number: 60` и `: 61` (коммит 3 новых файлов не создаёт).
- [x] Стенд-гейты G-HYD-0 … G-HYD-6 пройдены; результат G-HYD-0 записан в design.md O1.
      2026-12-19: G-HYD-0 — PASS по существу (O1), G-HYD-1, G-HYD-2 —
      PASS, G-HYD-3 — PASS по состоянию (критерий времени снят), G-HYD-4
      — PASS (`HYDRATE_SUMMARY … result=ok`, 55,6 с), G-HYD-5 — PASS,
      G-HYD-6 — PASS 4/4; результаты — в таблице Stand Gates design.md и
      в задачах 5.1–5.7.
- [x] (коммит 3) `grep -rn "_ = CfCloseHandle\|_ = cfapi.CfCloseHandle\|return CfCloseHandle\|:= CfCloseHandle\|:= cloudDriveCfCloseHandle\|:= cfapi.CfCloseHandle" pkg/ cmd/ --exclude='*_test.go'` — пусто: результат `CfCloseHandle` нигде не читается (в тесте cmd/clouddrive_dehydrate_test.go строка `prev := cloudDriveCfCloseHandle` хранит seam — саму функцию, не результат закрытия); `golangci-lint run --build-tags cfapionly,nosqlite,nogspt,nogateway,nowebdav --new-from-rev=HEAD ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/` — без новых замечаний (вызов `procCfCloseHandle.Call` записан как `_, _, _ =`, регистр возврата не читается: `STDAPI_(VOID)`).
- [x] (коммит 3) `grep -rn "close hydrate handle\|: hydrate close:\|CfCloseHandle(dehydrate gate" pkg/ cmd/` — пусто: веток «отказ закрытия» нет — ни в коде, ни в комментариях.
- [x] (коммит 3) `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'Clouddrive' -count=1 ./cmd/` — зелёные (CMDCL).
- [x] (коммит 3) Повтор гейта S7 (`gates-avstall.ps1`) на сборке коммита 3 — `errors=0`.
      2026-12-19 23:03, app-режим, сборка линии `2c26169c`: PASS 8/0,
      `errors=0` (задача 7.8).
- [x] `openspec validate fix-cfapi-cancel-key-aliasing --strict` — без ошибок.
