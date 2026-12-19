# Tasks: fix-cfapi-whole-file-resume

Обозначения: `[НОВЫЙ]` — тип, функция или тест, которых в репозитории нет.
Строки — по дереву линии `2c26169c` (база change для сверок и `--new-from-rev`).
Новый `.go`-файл не создаётся: тесты продолжения добавляются в существующий
`pkg/cfprovider/fetch_wholefile_test.go` (рядом с тестами V2; AGENTS.md «extend
an existing test rather than scattering new cases»), тест сборки `nowholefile`
— в существующий `pkg/cfprovider/fetch_wholefile_off_test.go`
(`// mutate_test_job_number: 64` — как файл); новый номер `mutate_test_job_number`
не требуется. Комментарии — на русском, как вокруг; фигурные скобки всегда.

Коммиты: код и тесты — ОДИН коммит (группы 1-3), откатывается revert'ом;
артефакты change и правка docs — отдельные. Владение файлами (для
параллельных исполнителей): `pkg/cfprovider/fetch_wholefile.go` — задачи
1.1-1.5, 1.9-1.11; `pkg/cfprovider/fetch.go` — задача 1.6;
`pkg/cfprovider/provider.go` — задачи 1.2, 1.7; `pkg/cfprovider/events_apply.go`
— задача 1.8; `pkg/cfprovider/fetch_wholefile_test.go` — задачи 2.1-2.18,
2.19-2.29; `pkg/cfprovider/fetch_wholefile_off_test.go` — задачи 2.17, 2.30.
Файлы
`fetch_lanes.go`, `avstall.go`, `hydration.go`, `fetch_run.go`,
`fetch_diagnostics.go`, `fetch_aggregator.go`, `pkg/cfapi`, `cmd/`, `pkg/meta`,
`pkg/fs` не правятся.

Порядок для «красного-до»: задача 0.1 (стенд, до любой правки кода) →
задачи 1.1-1.3 (скелет) → группа 2 (тесты; прогон DET — красные по списку
задачи 2.18) → задачи 1.4-1.8 (встраивание) → DET зелёный.

**Статус на итерацию 2 (правка дизайна по ревью 20.12).** Исполнены: 0.1
(стенд, положительный исход), 1.1-1.8 и 2.1-2.17 (код в рабочем дереве, не
закоммичен), 4.1. Задача 2.18 — за оркестратором (прогоны DET/RACE/OFF/TEST
перед коммитом). Ревью итерации 1: CHANGES_REQUESTED — замечание уровня
дизайна (замороженная база отметки: чужое чтение расходует продолжение)
закрыто правкой D3 design.md; остальные замечания — задачи итерации 2: код
1.9-1.11, тесты 2.19-2.31, сверка 3.6-3.7, docs 4.3, стенд 5.12. Порядок
итерации 2: 1.9 (скелет `rebaseWholeFileInterrupted` и вызовы в
`wholeFileSettle`) → группа 2 (2.19-2.30; прогон DET — красные по списку
2.31) → 1.10-1.11 → DET, RACE, OFF, TEST зелёные. Нумерация продолжает
группы; тексты исполненных задач не переписываются — отклонения итерации 1
закрыты новыми задачами (1.4 → 1.10, 1.2 → 1.11, 2.5 → 2.24, 2.7 → 2.19,
2.9 → 2.23, 2.10 → 2.28, 2.12 → 2.29, 2.13 → 2.26, 2.16 → 2.27, 2.6 → 2.25).

Команды проверки (общие):

```text
BUILD : CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .
VET   : go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...
TEST  : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/
DET   : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'WholeFile' -count=1 ./pkg/cfprovider/
RACE  : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -race -gcflags=all=-d=checkptr=0 -run 'WholeFileResume|WholeFileInterrupted|FetchWholeFileStop|FetchWholeFileSingleFlight|FetchWholeFileHydrateErrorReleases|FetchLanesStartStop100' -count=3 ./pkg/cfprovider/
OFF   : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav,nowholefile -run 'WholeFile' -count=1 ./pkg/cfprovider/
GOFMT : gofmt -l pkg/cfprovider/fetch_wholefile.go pkg/cfprovider/fetch.go pkg/cfprovider/provider.go pkg/cfprovider/events_apply.go pkg/cfprovider/fetch_wholefile_test.go pkg/cfprovider/fetch_wholefile_off_test.go
LINT  : golangci-lint run --build-tags cfapionly,nosqlite,nogspt,nogateway,nowebdav --new-from-rev=2c26169c ./pkg/cfapi/... ./pkg/cfprovider/...
```

RACE — с `-gcflags=all=-d=checkptr=0` (дословный `-race` падает до запуска
тестов: `fatal error: checkptr` в `vfs.init` — пре-существующее для окружения,
design.md change fix-cfapi-hydration-restart-rejected).

## Group 0. Предреализационный эксперимент (оркестратор, стенд)

Условие, шаги и критерии — design.md «Stand Gates», G-R0. Выполняется на
сборке линии без change, до правки кода.

- [x] 0.1 **G-R0 — CLI-гидрация поверх продолжения**: W5ka до убийства
      редактора; после `FETCH_WHOLE_FILE … result=err` — повторная правка
      `edit-one.ps1` и, не дожидаясь её конца, CLI-гидрация того же файла.
      Зафиксировать: приходят ли явные колбэки `flags=0x2` при незавершённых
      неявных ranged-запросах того же transferKey; исход `CfHydratePlaceholder`;
      исход Flush; `alloc`. Положительный исход (Flush без ошибки, `alloc ==
      256 MiB`) — разрешение групп 1-2. Отрицательный — остановка: дизайн
      возвращается на пересмотр (design.md, риск R1, O2, O4), в задаче
      пишется результат. Не выполнялся — отметить с причиной.
      **Результат (20.12 00:52-00:54, сборка без change
      `1.5.0+20261219.64b58a1c`, гейт `w5kr`, лог `serve-int2k-a.log.err`
      :5858-6580, fileID=125954): PASS 3/0, исход положительный.** Первый
      эпизод: монолит отвечен за 20,3 с, редактор убит через 4 с,
      `consumer gone mark set` ×3, `FETCH_WHOLE_FILE … result=err
      waited=1251ms dur=4841ms`, пять явных джоб `phase=failed
      hresult=0x8007018e` + `rejected outcome neutralized` ×5, `alloc` = 0 на
      момент убийства. Продолжение через 20 с — ДВА неявных ranged-запроса с
      НОВЫМ transferKey …044303 (`off=0 len=89481216`, `off=97869824
      len=170565632`, `flags=0x0`, `optional=0+0`), без нового требования.
      CLI-гидрация через 5 с после начала правки: явные колбэки `flags=0x2`
      пришли с тем же ключом …044303, пока оба неявных задания не завершены
      (18,1 и 32,2 с), ни один не отвергнут, `CfHydratePlaceholder` принят,
      `state=ok` через 28 с; Flush повторной правки без ошибки — 32202 мс,
      `allocEnd` = 268435456. Гипотеза (а) Root Cause как посылка V2
      подтверждена; (а)/(б) не различены (Flush совпал с окончанием явной
      гидратации и второго ranged-задания). Подробнее — design.md «Stand
      Gates», G-R0.

## Group 1. Код (design.md «Эскизы кода», решения D1-D9)

- [x] 1.1 `pkg/cfprovider/fetch_wholefile.go` — в существующий блок `const`
      (:43-66) константа `wholeFileResumeTTL = 10 * time.Minute` `[НОВЫЙ]` с
      комментарием (design.md D4); тип `wholeFileInterrupt` `[НОВЫЙ]` с
      комментарием (D2); в `wholeFileTask` (:69-73) поля `resume bool` и
      `onDiskBase int64` `[НОВЫЙ]` с комментарием (нулевые значения — задача
      V2); чистые функции `wholeFileResumeJob(job *cfapi.FetchDataJob) bool`,
      `wholeFileResumeLanded(onDisk, base int64) bool`,
      `fetchWholeFileResumeText(fileID uint64, size, onDisk int64, event string) string`
      `[НОВЫЙ]` — дословные тексты design.md «Integration Points» (D1, D3, D6).
      Проверка: BUILD, VET, DET (`TestWholeFileResumeSpecConstants`,
      `TestWholeFileResumeJob`, `TestWholeFileResumeLanded` после 2.1-2.3).
- [x] 1.2 `pkg/cfprovider/fetch_wholefile.go` — методы
      `armWholeFileInterrupted(t wholeFileTask)`,
      `clearWholeFileInterrupted(fileID uint64)`,
      `wholeFileInterruptedLive(fileID uint64, size int64) (wholeFileInterrupt, bool)`
      `[НОВЫЙ]` с комментарием (design.md D2, D4; тела — как в эскизе, но
      из `runWholeFileHydrate` пока не вызываются). `pkg/cfprovider/provider.go`
      — поле `wholeFileInterrupted map[uint64]wholeFileInterrupt` `[НОВЫЙ]`
      рядом с полями V2 (:115-117), с комментарием (под `wholeFileMu`, nil —
      отметок нет; создаётся лениво, как `wholeFileInflight`). `New` не
      правится. Проверка: BUILD, VET.
- [x] 1.3 `pkg/cfprovider/fetch_wholefile.go` — из тела
      `scheduleWholeFileHydration` (:108-139) выделить
      `enqueueWholeFileTask(job *cfapi.FetchDataJob, onDiskBase int64) bool`
      `[НОВЫЙ]` (всё, кроме проверки тега сборки: `wholeFileCh == nil`, путь,
      дедуп, постановка, `queue-full`; задача с `resume`/`onDiskBase` при
      `onDiskBase >= 0`); `scheduleWholeFileHydration` сохранить сигнатуру,
      комментарий и поведение (тег сборки + `enqueueWholeFileTask(job, -1)`);
      `scheduleWholeFileResume(job *cfapi.FetchDataJob, m wholeFileInterrupt) bool`
      `[НОВЫЙ]` (тег сборки с той же записью `disabled-by-build-tag`,
      постановка, Debug `event=trigger` при успехе). Существующие тесты V2
      (`TestFetchWholeFileSchedulesExplicitHydration`, `…QueueFullDrops`,
      `…LogBounded`, `…StopDrainsQueue`, `fetch_wholefile_off_test.go`) — без
      правок. Проверка: BUILD, VET, TEST.
- [x] 1.4 `pkg/cfprovider/fetch_wholefile.go` — `runWholeFileHydrate`
      (:237-247): в ветви отказа после `noteAVScanHydrateFailed` — при
      `avScanHydrateAborted(err)` явный `p.wholeFileDone(t.fileID)` (отложенный
      идемпотентен) и `p.armWholeFileInterrupted(t)`; после успешного `Hydrate`
      — `p.clearWholeFileInterrupted(t.fileID)` до записи `result=ok`
      (design.md D2, D4). Порядок записей `result=err` → `av-stall: …` →
      `event=armed` не менять. Проверка: BUILD, VET, DET (2.4, 2.5, 2.11).
- [x] 1.5 `pkg/cfprovider/fetch_wholefile.go` — `wholeFileSettle`
      (:180-205): после успешного замера — при `t.resume && waited == 0`
      ветка `wholeFileResumeLanded(onDisk, t.onDiskBase)` → `Landed`; иначе
      действующее `wholeFileLanding` (design.md D3). Для задач без `resume`
      тело дословно прежнее. Проверка: BUILD, VET, DET (2.7, 2.8).
- [x] 1.6 `pkg/cfprovider/fetch.go` — `serveFetchJob` (:856-866): условие
      V2 переписать по эскизу design.md — общие гварды, затем
      `if wholeFileRequirement(job) { scheduleWholeFileHydration } else if
      wholeFileResumeJob(job) { if m, live := p.wholeFileInterruptedLive(…);
      live { p.scheduleWholeFileResume(job, m) } }`; комментарий блока
      дополнить (design.md D1). Никаких других изменений в `serveFetchJob`.
      Проверка: BUILD, VET, DET (2.6, 2.9, 2.10), RACE.
- [x] 1.7 `pkg/cfprovider/provider.go` — `Stop`, секция `wholeFileMu`
      (:911-921): после `p.wholeFileInflight = nil` —
      `p.wholeFileInterrupted = nil`; комментарий блока дополнить одним
      предложением. Проверка: BUILD, VET, DET (2.14), RACE.
- [x] 1.8 `pkg/cfprovider/events_apply.go` — после блока `resetByIno` в каждой
      из двух точек (:733-735 и :1039-1041), вне условия `fetchAgg != nil`:
      `e.p.clearWholeFileInterrupted(ev.GetInode())` с комментарием (design.md
      D4). Проверка: BUILD, VET, TEST (`TestFetch*Event*`, `TestIngest*` — без
      правок), задача 3.3.
- [x] 1.9 (итерация 2) `pkg/cfprovider/fetch_wholefile.go` — метод
      `rebaseWholeFileInterrupted(fileID uint64, size, onDisk int64) bool`
      `[НОВЫЙ]` с комментарием (design.md D3, «Эскизы кода»): под `wholeFileMu`
      — записи нет или `m.size != size` → false, ничего не пишет; иначе
      `m.onDisk = onDisk` и запись структуры обратно в карту (`at`, `size`
      прежние), true. В `wholeFileSettle` (:326-359 рабочего дерева на момент
      ревью) перед каждым `return wholeFileSettleLanded` задачи продолжения —
      вызов с замером, давшим посадку: в ветке первого замера
      (`t.resume && waited == 0`, :347-349) — безусловный; в ветке
      `else if wholeFileLanding(...)` (:350-352) — под `if t.resume`. Для задач
      без `resume` тело дословно прежнее (I1, I11). Комментарий ветки первого
      замера дополнить (пересчёт базы, момент не меняется). Проверка: BUILD,
      VET, DET (2.19-2.22, 2.28, 2.29).
      **Результат (2026-12-20):** метод `rebaseWholeFileInterrupted`
      (fetch_wholefile.go:285); два вызова в `wholeFileSettle` (:376 — ветка
      первого замера, :383 — под `if t.resume`), оба непосредственно перед
      `return wholeFileSettleLanded`; BUILD/VET ok; DET 2.19-2.22, 2.28, 2.29
      зелёные.
- [x] 1.10 (итерация 2) `pkg/cfprovider/fetch_wholefile.go` —
      `runWholeFileHydrate` (:405-407 рабочего дерева на момент ревью): убрать
      явный `p.wholeFileDone(t.fileID)` в ветви `avScanHydrateAborted`;
      остаётся единственный вызов — отложенный (:378, `defer
      p.wholeFileDone(t.fileID)`). Комментарий ветви переписать (design.md D2,
      I12): снятие с учёта — отложенный вызов задачи; триггер, пришедший в
      окно одной Debug-записи между записью отметки и возвратом, отброшен
      дедупом без записи и повторяется следующим ranged-ответом. Порядок
      записей `result=err` → `av-stall: …` → `event=armed` не менять. В тесте
      2.4 текст ошибки проверки `wholeFileInflightHolds` — «задача не снята с
      учёта после постановки отметки». Проверка: BUILD, VET, DET (2.4), RACE;
      задача 3.6.
      **Результат (2026-12-20):** явный `wholeFileDone` убран; grep 3.6 —
      определение :226 и один отложенный вызов :412; текст проверки в 2.4
      переписан; DET (2.4) и RACE зелёные.
- [x] 1.11 (итерация 2) `pkg/cfprovider/fetch_wholefile.go` —
      `armWholeFileInterrupted` (:242-246 рабочего дерева на момент ревью): в
      ветви неудачного замера ДО записи `event=unarmed` —
      `p.clearWholeFileInterrupted(t.fileID)` (прежде стоявшая отметка
      снимается, design.md D2, D4); комментарий функции дополнить («отметки
      нет, в том числе прежде стоявшей»). Формат и уровень записи не менять.
      Проверка: BUILD, VET, DET (2.24), RACE.
      **Результат (2026-12-20):** `clearWholeFileInterrupted` перед записью
      `event=unarmed`; DET 2.24 (включая подтест (г)) и RACE зелёные.

## Group 2. Тесты (детали — design.md «Testing»)

Хелперы существующие: `wholeFileJob`, `wholeFileStoreSet`,
`wholeFileOnDiskSet`, `wholeFileDrain`, `wholeFileRunAsync`, `wholeFileWaitDone`,
`wholeFileInflightHolds`, `requireWholeFileHydration`, `wholeFileLogCapture`,
`wholeFileLogLevels`, `wholeFileLogRecords`, `wholeFileTickPerMeasure`
(fetch_wholefile_test.go:51-230), `newFetchTestProvider`, `fetchJob`, `waitFor`,
`transferFailStore` (fetch_wholefile_test.go:186-195), `newFakeClock`
(ingest_test.go:642), `standardOfCallsSnapshot`, `fakeStore.hydrateErrs`
(placeholders_test.go), `avScanSnapshotForTest` (avstall_test.go),
`newTestLanes`, `acquireAsync`, `assertBlockedAcquire` (fetch_lanes_test.go).
Новые помощники `resumeStore` `[НОВЫЙ]` (обёртка `*fakeStore`: `Hydrate` меняет
`OnDiskDataSize` пути и возвращает заданную ошибку; флаг `failStandard` —
STANDARD-запрос после отказа даёт ошибку; счётчик вызовов) и константа кода
отмены `hr uint32 = 0x8007018e` через ошибку
`&cfapi.HRESULTError{Call: "CfHydratePlaceholder", Code: cfapi.HRESULT(hr)}`
(по образцу avstall_test.go:461). Тестам, которым нужна включённая гидратация
требования, — первой строкой `requireWholeFileHydration(t)`. fileID — 101-110
(вне занятых в файле значений); при коллизии в пакете кодер назначает
свободный.

- [x] 2.1 `pkg/cfprovider/fetch_wholefile_test.go`:
      `TestWholeFileResumeSpecConstants` — литерал
      `wholeFileResumeTTL == 10*time.Minute`; золотые строки трёх записей
      `FETCH_WHOLE_RESUME` (`event=armed`, `event=trigger`, `event=unarmed
      reason=measure-failed`); ни одна не содержит `FETCH_AV_STALL`,
      `[progress]`, `fetch-watchdog`, `fetch-first-byte`. Проверка: DET.
- [x] 2.2 Тот же файл: `TestWholeFileResumeJob` — таблица предиката
      (design.md «Testing»): три истинных случая (ranged-джоба продолжения
      `off=53129216 len=36347904 FileSize=268435456`, чтение хвоста, `off=0
      len=65536 FileSize=1<<30`), четыре ложных (требование `[0, FileSize)`,
      флаг `0x2`, `FileSize=0`, `FileID=0`). Проверка: DET.
- [x] 2.3 Тот же файл: `TestWholeFileResumeLanded` — таблица: (`base`,
      `base`) → false; (`base+65536`, `base`) → true; (`base−1`, `base`) →
      true; (`size`, `base`) → true. Проверка: DET.
- [x] 2.4 Тот же файл: `TestFetchWholeFileInterruptedMarkArmed` — задача V2
      файла 101, `p.store = &resumeStore{…, onDisk: 262144, err: <код отмены>}`;
      после завершения: `wholeFileInterruptedLive(101, size)` → true,
      `onDisk == 262144`, `size == size`; Debug `… fileID=101 … onDisk=262144
      event=armed` ×1 уровня Debug; `wholeFileInflightHolds(101) == false`;
      Debug `av-stall: whole-file hydration canceled, event suppressed` ×1.
      Проверка: DET, RACE.
- [x] 2.5 Тот же файл: `TestFetchWholeFileInterruptedNotArmed` — (а) отказ
      без кода отмены → отметки и записей `FETCH_WHOLE_RESUME` нет; (б) код
      отмены + `failStandard` → отметки нет, Debug `event=unarmed
      reason=measure-failed` ×1; (в) `stop` закрыт в наблюдении → `Hydrate` не
      вызван, отметки нет. Проверка: DET, RACE.
- [x] 2.6 Тот же файл: `TestFetchWholeFileResumeTriggeredByRangedAnswer` —
      отметка (база 65536) через прерванную задачу; снимок счётчика
      STANDARD-запросов; ranged-задание файла 102 (`RequiredOffset`/
      `RequiredLength` — поддиапазон) через `handleFetchData`: один успешный
      ответ с данными, счётчик не вырос, в `wholeFileCh` одна задача
      (`resume == true`, `onDiskBase == 65536`, `size == size`), Debug
      `event=trigger` ×1; задача в исполнителе: пять тиков с `onDisk == 65536`
      → `Hydrate` ×1, Info `result=ok` ×1 с `waited=1000ms`; после — отметки
      нет. Проверка: DET, RACE.
- [x] 2.7 Тот же файл: `TestFetchWholeFileResumeReaderLandedSkip` — база
      65536; перед ranged-ответом `wholeFileOnDiskSet(…, 131072)`; задача
      продолжения: первый тик → Debug `result=skip` ×1 с `waited=250ms`,
      `Hydrate` ×0, замеров 1; отметка жива; второй ranged-ответ → новая
      задача → снова `skip`. Проверка: DET, RACE.
- [x] 2.8 Тот же файл: `TestFetchWholeFileResumeDehydratedSkip` — база
      65536, `wholeFileOnDiskSet(…, 0)`; задача продолжения → `skip` на первом
      замере, `Hydrate` ×0. Проверка: DET.
- [x] 2.9 Тот же файл: `TestFetchWholeFileResumeNotTriggered` — по
      design.md «Testing»: explicit-флаг, отвергнутый ответ (`transferFailStore`),
      отменённое задание, метка «битый», иной `FileSize` (отметка снята),
      истёкший срок, без отметки → задач 0; отдельно требование `[0, FileSize)`
      при живой отметке → одна задача с `resume == false`. Проверка: DET.
- [x] 2.10 Тот же файл: `TestFetchWholeFileResumeSingleFlight` — задача
      продолжения в работе → три ranged-ответа → задач 0, `event=trigger` ×1;
      после `skip` → ranged-ответ ставит новую. Проверка: DET, RACE.
- [x] 2.11 Тот же файл: `TestFetchWholeFileResumeOutcomeRearmed` —
      продолжение с отказом по коду отмены (`onDisk: 327680`) → отметка
      перевставлена (`onDisk == 327680`, `event=armed` ×2 всего); второе
      продолжение с `errFake` → Warn `result=err`, отметки нет, `event=armed`
      по-прежнему 2. Проверка: DET, RACE.
- [x] 2.12 Тот же файл: `TestFetchWholeFileResumeMarkTTL` — отметка в `t0`;
      `fc.advance(wholeFileResumeTTL − 1нс)` → жива; `fc.advance(1нс)` →
      `wholeFileInterruptedLive` false, записи нет; ranged-ответ → задач 0.
      Проверка: DET.
- [x] 2.13 Тот же файл: `TestFetchWholeFileResumeForgetOnEvent` — отметка →
      `p.clearWholeFileInterrupted(101)` → отметки нет; посторонний `FileID` не
      затронут. Проверка: DET.
- [x] 2.14 Тот же файл: `TestFetchWholeFileStopClearsResumeMarks` — по образцу
      `TestFetchWholeFileStopDrainsQueue` (:858-950): отметка → `Stop` →
      `p.wholeFileInterrupted == nil`. Проверка: DET, RACE.
- [x] 2.15 Тот же файл: `TestFetchWholeFileResumeNoAVScanEvent` —
      `t.Cleanup(p.avScan.stopLanding)`; монолит через `handleFetchData`;
      задача V2 прервана (код отмены) → `seen`/`land` файла сняты; продолжение
      → `Hydrate` с `errFake` → Warn `result=err`, `FETCH_AV_STALL` ×0,
      `avScanSnapshotForTest().Events == 0`. Проверка: DET, RACE.
- [x] 2.16 Тот же файл: `TestFetchWholeFileResumeKeepsLaneBackoff` —
      `WithFetchLanes(true, "")`, `lanes := p.newFetchLanesIfEnabled()`,
      `p.fetchLanesPtr.Store(lanes)`; два `noteOutcome(id, fetchOutcomeAbandoned)`
      → `attempts == 2`; ranged-ответ с отметкой → задача поставлена, запись
      `backoff[id]` (`attempts`, `until`) не изменилась; явная джоба файла
      (`admit(…, true)`) удержана до `until` (`assertBlockedAcquire`), взята
      после. Проверка: DET, RACE.
- [x] 2.17 `pkg/cfprovider/fetch_wholefile_off_test.go` (тег `nowholefile`):
      `TestFetchWholeFileResumeDisabledByBuildTag` — `scheduleWholeFileResume`
      возвращает false, Debug `FETCH_WHOLE_FILE … result=drop
      reason=disabled-by-build-tag` ×1, `event=trigger` ×0, в `wholeFileCh`
      пусто. Проверка: OFF.
- [ ] 2.18 Красный-до/зелёный-после. На дереве с задачами 1.1-1.3 и группой 2,
      но БЕЗ задач 1.4-1.8, DET: красные — 2.4 («отметки нет»), 2.5 (подтест
      (б): «записи event=unarmed нет»), 2.6 («в очереди 0 задач»), 2.7, 2.8
      (задача не поставлена), 2.10, 2.11, 2.12 (заглушка: отметки нет), 2.14
      («wholeFileInterrupted != nil»), 2.15 (продолжение не строится), 2.16
      (задача не поставлена); зелёные и в этом состоянии (якоря) — 2.1-2.3,
      2.9, 2.13 и подпункты (а), (в) задачи 2.5. До скелета 2.1-2.3 не
      компилируются. После задач 1.4-1.8 — DET, RACE, OFF, TEST зелёные.
      Ревью воспроизводит красное мутациями m1-m18 (design.md «Testing»).
- [x] 2.19 (итерация 2) Тот же файл: `TestFetchWholeFileResumeReaderLandedSkip`
      — правка под пересчёт базы (design.md D3): после `skip` отметка жива,
      её база 131072, момент постановки прежний (сравнить `at` с моментом до
      ответа); хвост теста «второй ranged-ответ → снова skip» (:1684-1699
      рабочего дерева на момент ревью) удалить — по новому правилу второй
      ответ без посадки ведёт к `Hydrate`, это тест 2.20. Проверка: DET, RACE.
      **Результат (2026-12-20):** правка внесена (база 131072, `at` прежний,
      хвост удалён); DET и RACE зелёные.
- [x] 2.20 (итерация 2) Тот же файл:
      `TestFetchWholeFileResumeRebasedThenHydrate` `[НОВЫЙ]` — тест ревью
      («читатель досадил → повторное открытие → Hydrate»): отметка базой 65536
      (`resumeArmMark`, момент `t0`); читатель посадил 131072 до
      ranged-ответа; ответ → задача → `skip` на первом замере; отметка жива,
      `onDisk == 131072`, `at == t0`; второй ranged-ответ без новой посадки →
      задача с `onDiskBase == 131072`; пять тиков на 131072 (`wholeFileTickPerMeasure`)
      → `Hydrate` ×1, Info `result=ok` ×1; отметка снята; Debug `event=trigger`
      ×2, вторая запись содержит `onDisk=131072`. Проверка: DET, RACE.
      **Результат (2026-12-20):** тест добавлен; DET и RACE зелёные.
- [x] 2.21 (итерация 2) Тот же файл: `TestFetchWholeFileResumeGrowthSkip`
      `[НОВЫЙ]`: отметка базой 65536; ranged-ответ → задача; тик 1 — замер
      65536 равен базе; `wholeFileOnDiskSet(…, 131072)`; тик 2 → `skip` на
      втором замере, `Hydrate` ×0, замеров ровно 2; база отметки 131072.
      Проверка: DET, RACE.
      **Результат (2026-12-20):** тест добавлен; DET и RACE зелёные.
- [x] 2.22 (итерация 2) Тот же файл: `TestFetchWholeFileResumeRebaseGuards`
      `[НОВЫЙ]` — прямые вызовы `rebaseWholeFileInterrupted`: (а) отметки нет
      → false, `len(p.wholeFileInterrupted) == 0`; (б) отметка иного размера →
      false, база прежняя; (в) тот же размер → true, база новая, `at`
      прежний; (г) отметка снята (`clearWholeFileInterrupted`) между триггером
      и замером — `skip` задачи запись не восстанавливает; (д) задача V2
      (`scheduleWholeFileHydration`, `resume == false`) при живой отметке
      завершилась `skip` (посадка между замерами) — база отметки прежняя.
      Проверка: DET, RACE.
      **Результат (2026-12-20):** тест добавлен (подтесты (а)-(д) зелёные,
      RACE зелёный); в (б)/(в) фейковые часы с ходом времени до пересчёта —
      проверка момента чувствительна к переносу `at` (мутация m20).
- [x] 2.23 (итерация 2) Тот же файл: `TestFetchWholeFileResumeNotTriggered` —
      правка (ревью, замечания 4a, 4b): в подтесте «иной размер снимает
      отметку» добавить `len(p.wholeFileInterrupted) == 0` (снимок под
      `wholeFileMu`); добавить подтесты → задач 0, `event=trigger` ×0,
      `Hydrate` ×0: «активная сессия явной гидратации» (`job.FileKey = 555`,
      `p.hydration.add(job.FileKey, 0, size, hydrationBlock)` — образец
      `TestFetchWholeFileNotScheduledOutsideScope`; ответ задания не
      проверять); «очередь полна» (`wholeFileQueueCap` задач других файлов
      через `scheduleWholeFileHydration` — образец
      `TestFetchWholeFileQueueFullDrops`; ответ данными; Debug `result=drop
      reason=queue-full` ×1; `wholeFileInflightHolds` false). Проверка: DET.
      **Результат (2026-12-20):** снимок карты в «иной размер снимает
      отметку» и два подтеста добавлены («очередь полна» — под
      `requireWholeFileHydration`, как тест-образец: в сборке nowholefile
      заполнение очереди через `scheduleWholeFileHydration` невозможно);
      DET зелёный.
- [x] 2.24 (итерация 2) Тот же файл: `TestFetchWholeFileInterruptedNotArmed` —
      правка (замечание 2): подтест (г) `[НОВЫЙ]` — отметка файла стоит
      (`resumeArmMark`), затем задача V2 с отказом по коду отмены и
      `failStandard` → `wholeFileInterruptedLive` false, записи в карте нет,
      Debug `event=unarmed reason=measure-failed` ×1; в подтесте (а) — тот же
      сценарий при стоявшей отметке и отказе без кода отмены. Проверка: DET,
      RACE.
      **Результат (2026-12-20):** подтест (г) «неудачный замер снимает
      прежнюю отметку» добавлен, (а) дополнен прежней отметкой и снимком
      карты; DET и RACE зелёные.
- [x] 2.25 (итерация 2) Тот же файл: `TestFetchWholeFileResumeTriggeredByRangedAnswer`
      — правка (замечание 4d): снимки `store.statOfCalls` (под `store.mu`) и
      `len(store.hydrateCalls())` до `handleFetchData`; после — не выросли
      (спека «Нет синхронного I/O на пути ответа»). Проверка: DET, RACE.
      **Результат (2026-12-20):** снимки добавлены, проверки без роста; DET
      и RACE зелёные.
- [x] 2.26 (итерация 2) Тот же файл: `TestFetchWholeFileResumeForgetOnEvent` —
      переписать (замечание 4e): событие применяется применителем —
      `newApplyEvents(t, nil)`, `seedPlaceholder`, `evFile`, `applyOne`
      (events_apply_test.go:60-178; образец `TestFetchAggEventsResetByIno`,
      fetchagg_test.go:1102-1187): FILE_WRITTEN своего inode (размер события
      отличен от локального — мимо noop-проверки) → отметка снята;
      FILE_DELETED своего inode → verdict applied, отметка снята; FILE_DELETED
      чужого inode → skipped, отметка цела; отметка другого `FileID` не
      затронута. Отметку ставить `armWholeFileInterrupted`, если
      `StandardInfoOf` фикстуры даёт плейсхолдер; иначе — прямой записью в
      `p.wholeFileInterrupted` под `wholeFileMu` (предмет теста — применение
      события). Проверка: DET.
      **Результат (2026-12-20):** переписан на применителя
      (`newApplyEvents`/`seedPlaceholder`/`applyOne`); отметки ставятся
      `armWholeFileInterrupted` (фикстура отдаёт плейсхолдер);
      FILE_WRITTEN/FILE_DELETED своего inode снимают, чужой inode skipped —
      отметка цела; DET зелёный.
- [x] 2.27 (итерация 2) Тот же файл: `TestFetchWholeFileResumeKeepsLaneBackoff`
      — переписать на реальную последовательность (замечание 3; отклонение
      кодера «`fetchLanesPtr` публикуется после ответа» снимается):
      `WithFetchLanes(true, "")`, `lanes, laneClock := newTestLanes(t, 2, nil)`,
      `p.fetchLanesPtr.Store(lanes)` ДО ranged-ответа; пауза
      `noteOutcome(102, fetchOutcomeAbandoned)` ×2 → `attempts == 2`;
      ranged-ответ с отметкой → задача в `wholeFileCh` ×1, `event=trigger`
      ×1, записи `lanes.backoff[102]` нет (терминал `completed` снял паузу —
      действующее «успех снимает паузу»); пауза, возникшая после триггера:
      `noteOutcome(102, fetchOutcomeAbandoned)` ×2 → явная джоба файла
      (`admit(…, true)`) удержана до `until` (`assertBlockedAcquire`), взята
      после. Проверка: DET, RACE.
      **Результат (2026-12-20):** переписан на реальную последовательность
      (`fetchLanesPtr` опубликован до ответа; запись backoff снята
      терминалом completed ranged-джобы; пост-триггерная пауза удерживает
      явную джобу); DET и RACE зелёные.
- [x] 2.28 (итерация 2) Тот же файл: `TestFetchWholeFileResumeSingleFlight` —
      правка под пересчёт базы: после `skip` задачи с посадкой 131072 второй
      ranged-ответ ставит задачу с `onDiskBase == 131072`; перед вторым
      ответом `wholeFileOnDiskSet(…, 196608)` (читатель сажает дальше) —
      вторая задача снова `skip` на первом замере (иначе она дойдёт до
      `Hydrate` лишь на пятом тике, и `wholeFileWaitDone` не дождётся).
      Проверка: DET, RACE.
      **Результат (2026-12-20):** база второй задачи 131072, посадка 196608 —
      skip на первом замере; DET и RACE зелёные.
- [x] 2.29 (итерация 2) Тот же файл: `TestFetchWholeFileResumeMarkTTL` —
      дополнить: после `skip` задачи продолжения (пересчёт базы) `at` отметки
      прежний; срок истекает в `t0 + wholeFileResumeTTL`
      (`fc.advance(wholeFileResumeTTL)` → `Live` false). Проверка: DET.
      **Результат (2026-12-20):** `at` прежний после skip (база 131072);
      срок истекает в `t0 + wholeFileResumeTTL − wholeFileSettlePoll` + 1нс
      (наблюдение задачи продолжения израсходовало один тик); DET зелёный.
- [x] 2.30 (итерация 2) `pkg/cfprovider/fetch_wholefile_off_test.go` (тег
      `nowholefile`): `TestFetchWholeFileResumeRangedAnswerDroppedByBuildTag`
      `[НОВЫЙ]` — сквозной негатив (замечание 6): `newFetchTestProvider`, файл
      в `backend.files` и индексе, отметка `resumeArmMark`; ranged-ответ
      через `handleFetchData` → один успешный ответ данными,
      `len(p.wholeFileCh)` == 0, Debug `result=drop
      reason=disabled-by-build-tag` ×1, `event=trigger` ×0. Проверка: OFF.
      **Результат (2026-12-20):** тест добавлен; OFF зелёный (DROP ×1
      Debug, tasks 0, trigger 0).
- [x] 2.31 (итерация 2) Красный-до/зелёный-после итерации 2. На дереве
      итерации 1 (задачи 1.1-1.8, 2.1-2.17) с группой 2.19-2.30, но БЕЗ задач
      1.9-1.11, DET: красные — 2.20 (`Hydrate` ×0), 2.22 (не компилируется до
      скелета 1.9), 2.24 (подтест (г): отметка оставалась), 2.19, 2.21, 2.28,
      2.29 (база и момент не пересчитаны); зелёные и в этом состоянии (якоря
      действующих гвардов) — 2.23 (новые подтесты), 2.25, 2.26, 2.27, 2.30.
      После задач 1.9-1.11 — DET, RACE, OFF, TEST зелёные. Ревью
      воспроизводит красное мутациями m19-m26 (design.md «Testing»).
      **Результат (2026-12-20):** красный-до — DET 6 FAIL / 32 PASS
      (ReaderLandedSkip, RebasedThenHydrate, GrowthSkip, SingleFlight,
      MarkTTL, NotArmed/неудачный-замер-снимает-прежнюю-отметку), RebaseGuards
      — build failed до скелета 1.9; зелёный-после — DET 39 PASS / 0 FAIL,
      RACE (count=3) ok, OFF ok, TEST ok; мутации m19-m26 убиты (m25 — через
      grep 3.6), m12 убит.

## Group 3. Сверка

- [ ] 3.1 `git diff 2c26169c --stat -- pkg/ cmd/` — изменены только:
      `pkg/cfprovider/fetch_wholefile.go`, `pkg/cfprovider/fetch.go`,
      `pkg/cfprovider/provider.go`, `pkg/cfprovider/events_apply.go`,
      `pkg/cfprovider/fetch_wholefile_test.go`,
      `pkg/cfprovider/fetch_wholefile_off_test.go`.
- [ ] 3.2 `git diff 2c26169c -- pkg/cfprovider/fetch_lanes.go pkg/cfprovider/avstall.go pkg/cfprovider/hydration.go pkg/cfprovider/fetch_run.go pkg/cfprovider/fetch_diagnostics.go pkg/cfprovider/fetch_aggregator.go pkg/cfapi/ pkg/meta pkg/fs cmd/ go.mod go.sum openspec/specs/`
      — пусто.
- [ ] 3.3 `grep -n "clearWholeFileInterrupted" pkg/cfprovider/*.go` —
      определение в `fetch_wholefile.go`; вызовы: `runWholeFileHydrate` (2 —
      отказ без кода отмены и успех; правка итерации 2 по замечанию ревью 7),
      `armWholeFileInterrupted` (1 — ветка `unarmed`, после задачи 1.11),
      `events_apply.go` (ровно 2 — после блоков `resetByIno`), тесты.
      `grep -rn "armWholeFileInterrupted\|wholeFileInterruptedLive\|scheduleWholeFileResume\|enqueueWholeFileTask\|rebaseWholeFileInterrupted" pkg/`
      — только `fetch_wholefile.go`, `fetch.go` (по одному вызову
      `wholeFileResumeJob`, `wholeFileInterruptedLive`, `scheduleWholeFileResume`
      в `serveFetchJob`), `fetch_wholefile_test.go`,
      `fetch_wholefile_off_test.go`; `grep -n "noteOutcome(" pkg/cfprovider/*.go`
      — без изменений (определение и один вызов в `noteFetchOutcome`).
- [ ] 3.4 `grep -rn "FETCH_WHOLE_RESUME" pkg/ docs/` — один формат в
      `fetch_wholefile.go`, тесты, один пункт docs; `grep -n "FETCH_AV_STALL\|\[progress\]\|fetch-watchdog\|fetch-first-byte" pkg/cfprovider/fetch_wholefile.go`
      — совпадения только в существующих комментариях/текстах, которых change
      не трогал (в новых строках — ни одного); `grep -n "FETCH_WHOLE_FILE fileID=%d path=%s size=%d result=%s waited=%dms dur=%dms" pkg/cfprovider/fetch_wholefile.go`
      — одна строка (формат без изменений).
- [ ] 3.5 Сверить design.md (Architectural Context, Component Map, Testing)
      с кодом после коммита; перенести результаты гейтов группы 5 в design.md
      «Stand Gates» и Open Questions O1-O3, O7, O8.
- [ ] 3.6 (итерация 2) `grep -n "wholeFileDone(" pkg/cfprovider/fetch_wholefile.go`
      — определение и ровно один вызов в `runWholeFileHydrate`: отложенный
      `defer p.wholeFileDone(t.fileID)` (design.md I12; мутация m25).
      `grep -n "rebaseWholeFileInterrupted" pkg/cfprovider/fetch_wholefile.go`
      — определение и ровно два вызова, оба непосредственно перед
      `return wholeFileSettleLanded` в `wholeFileSettle`, второй — под
      `if t.resume`.
- [ ] 3.7 (итерация 2) Тела требований дельты — не длиннее 500 символов
      (strict-validate): MODIFIED «Требование весь файл не меняет прочие пути
      FETCH» и ADDED «Продолжение прерванного требования весь файл» (493
      после правки); в артефактах change нет CJK-символов:
      `grep -rnP "[\x{3000}-\x{303F}\x{4E00}-\x{9FFF}\x{FF00}-\x{FFEF}]" openspec/changes/fix-cfapi-whole-file-resume/`
      — пусто.

## Group 4. Runbook и документация

Решение: новая страница не нужна — единственный agio-drive runbook по
прерванным гидратациям — `docs/en/deployment/agio-drive-antivirus-exclusion.md`;
его раздел Limits уже описывает прерванную потребителем гидратацию (два
пункта). Туда — один пункт после них (AGENTS.md: «user-facing changes update
the docs»).

- [x] 4.1 `docs/en/deployment/agio-drive-antivirus-exclusion.md`, раздел
      Limits — после пункта «A hydration interrupted by the consumer …»
      (сейчас :141-151) один пункт (английский, как документ): «When the
      whole-file hydration is interrupted by the consumer, the platform
      re-opens the file with ranged requests instead of a new whole-file
      request, and the data of these requests is not written to disk. The
      engine recognizes the continuation: the interrupted file is marked, and
      the first successfully answered ranged request of that file schedules
      the whole-file hydration again. The file is hydrated by the engine only
      while its on-disk size stays equal to the value recorded at the
      interruption; a reader that lands the data itself (a lazy read, a
      working memory-mapped file) ends the task without hydration. The verbose
      serve log shows `FETCH_WHOLE_RESUME … event=armed` at the interruption
      and `FETCH_WHOLE_RESUME … event=trigger` when the continuation is
      recognized. The mark lives 10 minutes and is not kept across an engine
      restart: a re-open after the mark has expired or after a restart fails
      with a platform timeout as before.» Текст пункта свёрнут по ширине
      абзаца. Проверка: `grep -o "FETCH_WHOLE_RESUME" docs/en/deployment/agio-drive-antivirus-exclusion.md | wc -l`
      — 2; `git diff 2c26169c --stat -- docs/` — только этот файл.
- [ ] 4.2 Если оркестратор решит, что пункт не нужен, — задача 4.1 снимается
      решением оркестратора с записью здесь; тексты записей остаются
      задокументированными в design.md «Integration Points» и в спеке.
- [x] 4.3 (итерация 2) `docs/en/deployment/agio-drive-antivirus-exclusion.md`,
      раздел Limits — пункт задачи 4.1 заменить целиком на текст ниже
      (пересчёт базы и принятый предел R13 — design.md; английский, как
      документ; свёрнут по ширине абзаца): «When the whole-file hydration is
      interrupted by the consumer, the platform re-opens the file with ranged
      requests instead of a new whole-file request, and the data of these
      requests is not written to disk. The engine recognizes the
      continuation: the interrupted file is marked, and a successfully
      answered ranged request of that file schedules the whole-file hydration
      again. The task compares the on-disk size with the value recorded in
      the mark: when they differ, another process has landed data (antivirus,
      indexer, a lazy read, a working memory-mapped file) and the task ends
      without hydration, re-recording the new value as the reference. When
      they are equal, the task waits up to one second and then hydrates the
      file. The engine cannot tell such a continuation from a read that lands
      nothing on disk: on a marked file, a streaming read with
      `FILE_FLAG_SEQUENTIAL_SCAN` hydrates the whole file once. The verbose
      serve log shows `FETCH_WHOLE_RESUME … event=armed` at the interruption
      and `FETCH_WHOLE_RESUME … event=trigger` when the continuation is
      recognized. The mark lives 10 minutes from the interruption and is not
      kept across an engine restart: a re-open after the mark has expired or
      after a restart fails with a platform timeout as before.» Проверка:
      `grep -o "FETCH_WHOLE_RESUME" docs/en/deployment/agio-drive-antivirus-exclusion.md | wc -l`
      — 2; `grep -c "re-recording the new value" docs/en/deployment/agio-drive-antivirus-exclusion.md`
      — 1; `git diff 2c26169c --stat -- docs/` — только этот файл.
      **Результат (2026-12-20):** пункт 4.1 заменён дословно заданным текстом;
      критерии: FETCH_WHOLE_RESUME ×2, re-recording ×1, diff docs — только
      этот файл (+18 строк).

## Group 5. Стенд (Windows 26300) — гейты приёмки

Замена бинарника и рестарт движка — только по объявлению. Условия, ожидания
и разбор журнала — design.md «Stand Gates». Красный-до зафиксирован прогоном
19.12 22:15 на `64b58a1c` (`serve-int2i.log.err` :7604-7981; гейт :10).

- [ ] 5.1 **G-R1 — W5ka** (`gates-wholefile2.ps1 -Only W5ka`): Check 1 — как
      прежде; Check 2 — PASS (Flush ≤ 160 с без ошибки, `allocEnd == 256 MiB`);
      по журналу движка: `FETCH_WHOLE_RESUME fileID=<id> … event=armed` ×1;
      `… event=trigger` ×1 после первого `phase=completed` ranged-джобы;
      `FETCH_WHOLE_FILE fileID=<id> … result=ok waited=1000ms` ×1;
      `HYDRATE_SUMMARY path=<файл> … result=ok` ×1; явные джобы после
      `event=trigger`; `queue wait 0s` для всех ranged-джоб продолжения (≥ 1:
      четыре в красном прогоне, две в G-R0 — форма продолжения свойство
      платформы), записей `queue wait` > 0 с по файлу нет; повторной серии
      ranged-запросов (повтор уже запрошенного `off=`/`len=` позже
      `HYDRATE_SUMMARY … result=ok`) нет; `CANCEL_FETCH_DATA … class=timeout`
      по transferKey файла — 0; `FETCH_RESTART` — 0. Числа первого эпизода
      (`consumer gone mark set`, `… neutralized`) — информационные.
      Допустимо (только при `onDisk=` записи `armed` > 0): `result=skip` ×1 и
      `event=trigger` ×2 перед `result=ok` — поздняя посадка первого эпизода,
      Check 2 — PASS. `result=skip` ≥ 2 до `result=ok` или `result=err` после
      первого эпизода — аномалия (design.md «Stand Gates», G-R1), гейт не
      засчитывать.
- [ ] 5.2 **G-R2 — W5k** (`-Only W5k`): оба Check — PASS, как прежде;
      `FETCH_WHOLE_RESUME` по файлу — 0.
- [ ] 5.3 **G-R3 — пути V2** (`-Only W2c,W7c,W8s1,W8s2,W9,W3r`; W2s — при
      окне стенда): критерии без изменений; `FETCH_WHOLE_RESUME` по файлам
      гейтов — 0.
- [ ] 5.4 **G-R4 — S12a/S12b/S12p**: критерии без изменений; ложных
      `FETCH_AV_STALL` нет; по удалённому файлу после события нет `event=trigger`.
- [ ] 5.5 **G-R5 — pinmix (G-R7), S11**: критерии без изменений; записей
      `FETCH_WHOLE_RESUME` нет.
- [ ] 5.6 **G-R6 — W5ka-read** (новый): чтение 64 КиБ чужим процессом обычным
      ReadFile (без `FILE_FLAG_SEQUENTIAL_SCAN`) после `event=armed` — дважды
      с паузой 1 с: по одному `event=trigger` и `result=skip` на чтение, без
      `result=ok|err` на этапе чтения, вторая запись `trigger` с пересчитанной
      базой `onDisk=`; повторная правка — как G-R1 (перед `result=ok`
      допустим ещё ≤ 1 `skip`).
- [ ] 5.7 **G-R7 — W5ka-mmap** (новый): рабочее mmap файла с отметкой — без
      гидратации движком (`result=skip` ≥ 1, без `result=ok|err`), время ≤
      база + 1 с; число `skip` записать — данные O3.
- [ ] 5.8 **G-R8 — W5ka-late** (новый): повторная правка через 3 и 15 минут
      после `event=armed`; результат — в design.md O1 (срок отметки).
- [ ] 5.9 **G-R9** (опционально): повторное убийство редактора во время
      гидратации продолжения — `event=armed` ×2, третья правка успешна. Не
      выполнялся — отметить с причиной.
- [ ] 5.10 Серверный сценарий 17.12 (permanently зависшие meta-Read) — «НЕ
      ВЫПОЛНЯЛСЯ: на стенде невоспроизводим»; неизменность закреплена якорем
      2.16 и прежними тестами серии. Записать в design.md «Stand Gates».
- [ ] 5.11 Результаты гейтов — в tasks.md (этот раздел) и design.md «Stand
      Gates»; исход G-R8 — в Open Questions O1; число `skip` гейтов G-R6,
      G-R7, G-R10 — в Open Questions O3.
- [ ] 5.12 (итерация 2) **G-R10 — W5ka-seqread** (новый): после `event=armed`
      чужой процесс открывает файл с `FILE_FLAG_SEQUENTIAL_SCAN` и читает
      64 КиБ через ReadFile (`seq-read-job.ps1`, как W8s1) — чтение ≤ 2 с без
      ошибки; `event=trigger` ×1, `FETCH_WHOLE_FILE … result=ok` ×1
      (гидратация движком — принятый предел, design.md R13), `result=err`
      нет; `alloc` после — размер файла; повторная правка без ошибки и без
      новых `event=trigger` по файлу.

## Definition of Done

- [ ] `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .` — успех (сборка с `,nowholefile` — тоже).
- [ ] `go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...` — без замечаний.
- [ ] `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/` — зелёные.
- [ ] DET, RACE и OFF — зелёные; красный-до зафиксирован по задачам 2.18
  (итерация 1) и 2.31 (итерация 2).
- [ ] `gofmt -l` по шести изменённым `.go`-файлам — пусто.
- [ ] `golangci-lint run --build-tags cfapionly,nosqlite,nogspt,nogateway,nowebdav --new-from-rev=2c26169c ./pkg/cfapi/... ./pkg/cfprovider/...` — без новых замечаний по диффу change.
- [ ] Существующие тесты зелёные без правки ожиданий: `TestWholeFile*`,
      `TestFetchWholeFile*`, `TestFetchWholeFileTextGolden`,
      `fetch_wholefile_off_test.go`, `fetch_wholefile_on_test.go`,
      `TestFetchLanesBackoff*`, `TestServeFetchJobNotifiesAVScan`,
      `TestAVScan*`.
- [ ] Задачи 3.1-3.4, 3.6, 3.7 (сверка границ и grep-критерии) выполнены.
- [ ] Задачи итерации 2 (1.9-1.11, 2.19-2.31, 4.3) выполнены; мутации
  m19-m26 убиты (design.md «Testing»).
- [ ] `openspec validate fix-cfapi-whole-file-resume --strict` — без
  предупреждений о длине тел (оба тела ≤ 500 символов; ADDED — 493 после
  правки итерации 2); запускает оркестратор.

## Workflow follow-up

- `openspec validate fix-cfapi-whole-file-resume --strict` — запускает
  оркестратор после записи артефактов. Пока `fix-cfapi-write-cold-placeholder`
  не архивирован, MODIFIED адресует требование, которого нет в SoT, — возможна
  диагностика «not found»; она снимается архивацией базового change раньше
  настоящего (design.md O5, «Структура дельты»).
- Порядок архивации: `fix-cfapi-write-cold-placeholder` → настоящий change;
  `fix-cfapi-whole-file-single-read` — в любом порядке относительно настоящего
  (заголовки дельт не пересекаются), второй архивированный сверяет тела своих
  MODIFIED с SoT.
- Задача 0.1 (G-R0) исполнена 20.12 с положительным исходом (раздел Group 0).
- Итерация 2 (правка дизайна по ревью 20.12): после задач кодера 1.9-1.11 и
  2.19-2.31 — повторное ревью тем же списком замечаний итерации 1 (база
  отметки; `unarmed` и прежняя отметка; пауза полос; пробелы тестов 4a-4e;
  замечания 5-8 — решения в design.md «Design Notes», D2, Execution Flow F).
- После реализации и ревью — `openspec archive fix-cfapi-whole-file-resume --yes`.
- Вопросы design.md (Open Questions O1-O3, O7, O8) — владельцу: срок
  состояния платформы; фоновая догидратация после льготного срока; порог
  интервала задач `skip`; различитель по необязательному диапазону (O7);
  первый замер без тика 250 мс (O8). O4 закрыт исходом G-R0.
