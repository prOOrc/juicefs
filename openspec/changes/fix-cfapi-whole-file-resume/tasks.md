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

**Статус на итерацию 3 (20.12, вердикт после G-R1 FAIL на v7 `0865c9d2`).**
Итерация 2 реализована, ревью APPROVED, влита в линию (`0865c9d2`): задачи
1.1-1.11, 2.1-2.31, 3.x, 4.1-4.3 — исполнены и перепроверке не подлежат; их
тексты ниже сохранены как есть. Гейт 5.1 (G-R1) — FAIL: предпосылка итерации 2
ложна для формы продолжения B (тот же transferKey) — веер `osStore.Hydrate`
попадает на «фантомные» диапазоны и висит 121 с (design.md «Итерация 3»,
K1-K12). Итерация 3: группы 7 (эксперименты), 8 (код), 9 (тесты), 10 (стенд);
решения D20-D29; спека — два новых ADDED-требования и правка действующего
ADDED. Отклонение от правила «файлы не правятся» итерации 1-2: в итерации 3
правится `pkg/cfprovider/hydration.go` (только добавление `HydrateRanges` и
выделение общего внутреннего метода без изменения поведения `Hydrate`).
Владение файлами итерации 3: `fetch_wholefile.go` — задачи 8.1, 8.3, 8.4,
8.6; `fetch.go` — 8.2 и вызов записи диапазона (8.3); `hydration.go` — 8.5;
тесты — `fetch_wholefile_test.go`, `fetch_wholefile_off_test.go`,
`hydrate_explicit_test.go` (группа 9).

Команды проверки (общие):

```text
BUILD : CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .
VET   : go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...
TEST  : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/
DET   : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'WholeFile' -count=1 ./pkg/cfprovider/
RACE  : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -race -gcflags=all=-d=checkptr=0 -run 'WholeFileResume|WholeFileInterrupted|FetchWholeFileStop|FetchWholeFileSingleFlight|FetchWholeFileHydrateErrorReleases|FetchLanesStartStop100' -count=3 ./pkg/cfprovider/
OFF   : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav,nowholefile -run 'WholeFile' -count=1 ./pkg/cfprovider/
GOFMT : gofmt -l pkg/cfprovider/fetch_wholefile.go pkg/cfprovider/fetch.go pkg/cfprovider/provider.go pkg/cfprovider/events_apply.go pkg/cfprovider/fetch_wholefile_test.go pkg/cfprovider/fetch_wholefile_off_test.go
LINT  : golangci-lint run --build-tags cfapionly,nosqlite,nogspt,nogateway,nowebdav --new-from-rev=2c26169c ./pkg/cfapi/... ./pkg/cfprovider/... (для итерации 3 база диффа — 0865c9d2)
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
- [x] 2.18 Красный-до/зелёный-после. На дереве с задачами 1.1-1.3 и группой 2,
      но БЕЗ задач 1.4-1.8, DET: красные — 2.4 («отметки нет»), 2.5 (подтест
      (б): «записи event=unarmed нет»), 2.6 («в очереди 0 задач»), 2.7, 2.8
      (задача не поставлена), 2.10, 2.11, 2.12 (заглушка: отметки нет), 2.14
      («wholeFileInterrupted != nil»), 2.15 (продолжение не строится), 2.16
      (задача не поставлена); зелёные и в этом состоянии (якоря) — 2.1-2.3,
      2.9, 2.13 и подпункты (а), (в) задачи 2.5. До скелета 2.1-2.3 не
      компилируются. После задач 1.4-1.8 — DET, RACE, OFF, TEST зелёные.
      Ревью воспроизводит красное мутациями m1-m18 (design.md «Testing»).
      Результат (20.12): красный-до/зелёный-после мутаций m1-m18 (кодер,
      20.12 ~05:00 на 80cc1992) - 18/18 буквальных убиты; ревью (выборочная
      сверка m8/m11/m18, APPROVED) нашло 4 семантических пробела - закрыты
      тестами в коммите 19316d49 (каждый мутант убит только своим тестом);
      ревью итерации 2 (9 nit, APPROVED) - коммит 24491930: ещё два соседних
      пробела (m40-m42), прямое подтверждение отказа замера, doc-комментарии.
      Итог: DET 108 RUN / 50 тестов верхнего уровня / 0 FAIL, OFF
      (nowholefile) без FAIL, RACE 0 DATA_RACE (новые тесты count=10 -
      190/190), -count=20 - 380/380; design.md «Testing» - строки m36-m42.
      Непокрытых соседей по перечню ревью не осталось; продакшен-код не
      менялся.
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

- [x] 3.1 `git diff 2c26169c --stat -- pkg/ cmd/` — изменены только:
      `pkg/cfprovider/fetch_wholefile.go`, `pkg/cfprovider/fetch.go`,
      `pkg/cfprovider/provider.go`, `pkg/cfprovider/events_apply.go`,
      `pkg/cfprovider/fetch_wholefile_test.go`,
      `pkg/cfprovider/fetch_wholefile_off_test.go`.
      Результат (20.12 05:02, линия 69c914ee): `git diff 2c26169c --stat --
      pkg/ cmd/` на линии включает файлы других change этой же линии
      (av-scan-stall итерации 6: avstall.go, avstall_land_test.go,
      avstall_test.go), поэтому граница проверена по коммитам change и по его
      слияниям в линию: итерация 2 — `git diff 0865c9d2^1 0865c9d2 -- pkg/
      cmd/` = ровно шесть перечисленных файлов (1948+/6-); итерация 3 — `git
      diff 0865c9d2 69c914ee -- pkg/ cmd/` = шесть файлов: fetch.go,
      fetch_wholefile.go, fetch_wholefile_off_test.go,
      fetch_wholefile_test.go + hydration.go, hydrate_explicit_test.go
      (design.md I3: HydrateRanges и общий hydrateExplicit, D26-D28). cmd/ не
      тронут.
- [x] 3.2 `git diff 2c26169c -- pkg/cfprovider/fetch_lanes.go pkg/cfprovider/avstall.go pkg/cfprovider/hydration.go pkg/cfprovider/fetch_run.go pkg/cfprovider/fetch_diagnostics.go pkg/cfprovider/fetch_aggregator.go pkg/cfapi/ pkg/meta pkg/fs cmd/ go.mod go.sum openspec/specs/`
      — пусто.
      Результат (20.12 05:02): по коммитам change (f7c1e9d0, 80cc1992) и
      слияниям в линию fetch_lanes.go, avstall.go, fetch_run.go,
      fetch_diagnostics.go, fetch_aggregator.go, pkg/cfapi/, pkg/meta,
      pkg/fs, cmd/, go.mod, go.sum — не тронуты. Отклонение итерации 3:
      pkg/cfprovider/hydration.go правится change сознательно (+91/-22,
      design.md I3, D26-D28; ревью APPROVED). Различия openspec/specs/ линии
      от 2c26169c — файлы других change (clouddrive-dehydrate и др.); дельта
      настоящего change — только domain-cfapi-provider/spec.md.
- [x] 3.3 `grep -n "clearWholeFileInterrupted" pkg/cfprovider/*.go` —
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
      Результат (20.12 05:02): `clearWholeFileInterrupted` — определение
      fetch_wholefile.go:391; вызовы: :367 (ветка unarmed
      armWholeFileInterrupted — отказ замера), :590 (отказ без кода отмены),
      :606 (задача продолжения: успех с замером >= размера либо отказ
      замера), :609 (задачи V2; при частичной посадке задачи продолжения
      вместо снятия пересчитывается база — соседний вызов :603 rebase,
      итерация 3/D28); events_apply.go :739 и :1048 (ровно два, после блоков
      resetByIno); тесты. Перечисленные символы — только fetch.go (2 строки),
      fetch_wholefile.go (18), fetch_wholefile_test.go,
      fetch_wholefile_off_test.go. `noteOutcome(` — определение
      fetch_lanes.go:772 и один продакшен-вызов fetch.go:488; fetch_lanes.go
      change не трогает.
- [x] 3.4 `grep -rn "FETCH_WHOLE_RESUME" pkg/ docs/` — один формат в
      `fetch_wholefile.go`, тесты, один пункт docs; `grep -n "FETCH_AV_STALL\|\[progress\]\|fetch-watchdog\|fetch-first-byte" pkg/cfprovider/fetch_wholefile.go`
      — совпадения только в существующих комментариях/текстах, которых change
      не трогал (в новых строках — ни одного); `grep -n "FETCH_WHOLE_FILE fileID=%d path=%s size=%d result=%s waited=%dms dur=%dms" pkg/cfprovider/fetch_wholefile.go`
      — одна строка (формат без изменений).
      Результат (20.12 05:02): FETCH_WHOLE_RESUME — формат записи отметки
      (fetchWholeFileResumeText, fetch_wholefile.go:174:
      fileID/size/onDisk/event) и второй формат итерации 3
      (fetchWholeResumeHoldText, :210:
      fileID/size/event=cancel-held/off/len/delivered — design.md I3.4),
      тесты (fetch_wholefile_test.go, fetch_wholefile_off_test.go), один
      пункт docs (docs/en/deployment/agio-drive-antivirus-exclusion.md).
      Защищённые токены (FETCH_AV_STALL, [progress], fetch-watchdog,
      fetch-first-byte) в добавленных строках fetch_wholefile.go по коммитам
      change — 0; FETCH_WHOLE_FILE format — одна строка.
      Дополнение (20.12 05:24): после пункта Limits итерации 3
      FETCH_WHOLE_RESUME в docs — 3 вхождения в двух пунктах (было 2 в
      одном).
- [x] 3.5 Сверить design.md (Architectural Context, Component Map, Testing)
      с кодом после коммита; перенести результаты гейтов группы 5 в design.md
      «Stand Gates» и Open Questions O1-O3, O7, O8.
      Результат (20.12 05:17): Architectural Context / Component Map /
      Testing сверены с кодом по коммитам f7c1e9d0 и 80cc1992 (I3.5-I3.8,
      задача 8.7); результаты гейтов групп 5 и 10 - в design.md I3.9
      (K19-K26), I3.10 и I3.11 (R20-R23); O1 (срок состояния) и O3 (число
      skip) на v8 не измеряются (S1 - продолжения нет); по результатам v8 в
      O7, O8 изменений нет.
- [x] 3.6 (итерация 2) `grep -n "wholeFileDone(" pkg/cfprovider/fetch_wholefile.go`
      — определение и ровно один вызов в `runWholeFileHydrate`: отложенный
      `defer p.wholeFileDone(t.fileID)` (design.md I12; мутация m25).
      `grep -n "rebaseWholeFileInterrupted" pkg/cfprovider/fetch_wholefile.go`
      — определение и ровно два вызова, оба непосредственно перед
      `return wholeFileSettleLanded` в `wholeFileSettle`, второй — под
      `if t.resume`.
      Результат (20.12 05:02): `wholeFileDone(` — определение
      fetch_wholefile.go:345 и ровно один вызов :548 (отложенный `defer
      p.wholeFileDone(t.fileID)` в runWholeFileHydrate).
      `rebaseWholeFileInterrupted` — определение :405; вызовы :496 и :503 в
      wholeFileSettle перед return wholeFileSettleLanded (второй — под `if
      t.resume`, как в итерации 2) и :603 — итерация 3: частичная посадка
      задачи продолжения (D28).
- [x] 3.7 (итерация 2) Тела требований дельты — не длиннее 500 символов
      (strict-validate): MODIFIED «Требование весь файл не меняет прочие пути
      FETCH» и ADDED «Продолжение прерванного требования весь файл» (493
      после правки); в артефактах change нет CJK-символов:
      `grep -rnP "[\x{3000}-\x{303F}\x{4E00}-\x{9FFF}\x{FF00}-\x{FFEF}]" openspec/changes/fix-cfapi-whole-file-resume/`
      — пусто.
      Результат (20.12 05:05): `openspec validate fix-cfapi-whole-file-resume
      --strict` — valid (INFO о порядке зависимостей write-cold -> resume
      ожидаем до архивации базового change); тела требований дельты не
      длиннее 500 символов; CJK-скан по каталогу change — 0 совпадений.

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
- [x] 4.2 Если оркестратор решит, что пункт не нужен, — задача 4.1 снимается
      решением оркестратора с записью здесь; тексты записей остаются
      задокументированными в design.md «Integration Points» и в спеке.
      Решение оркестратора (20.12 05:24): пункт 4.1/4.3 нужен и остаётся; для
      итерации 3 раздел Limits дополнен вторым пунктом
      (docs/en/deployment/agio-drive-antivirus-exclusion.md:170-194):
      удержание отмены явных запросов после ответа задачи «весь файл»,
      повторные запросы платформы и их отвержение, ложная FETCH_AV_STALL до
      исправления детектора (design.md F1). Проверка: FETCH_WHOLE_RESUME в
      docs — 3 вхождения в двух пунктах; git diff 2c26169c --stat -- docs/ —
      только этот файл.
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

- [x] 5.1 **G-R1 — W5ka** (`gates-wholefile2.ps1 -Only W5ka`): Check 1 — как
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
      Результат итерации 2 (int2k, v7 `0865c9d2`, часть B 02:39-02:42, FileID
      126980): Check 2 FAIL - Flush 89 697 мс «The operation was canceled»,
      allocEnd 151 МиБ; платформа продолжила только отменённые джобы,
      неотменённые стали фантомами (RC-3) - открыта итерация 3. Результат
      итерации 3 (20.12 04:41-05:21, v8 `1.5.0+20261220.69c914ee`, W5ka x2 +
      головы W5kaR x3/W5kaM/W5kaS/W5kaL x2): Check 2 PASS - Flush 12 302 и 12
      162 мс, allocEnd 256 МиБ; форма S1 во всех 9 эпизодах: cancel-held 1-3,
      продолжения нет (armed 0, trigger 0); повторные запросы платформы и их
      отвержение - design.md K20-K23.
- [x] 5.2 **G-R2 — W5k** (`-Only W5k`): оба Check — PASS, как прежде;
      `FETCH_WHOLE_RESUME` по файлу — 0.
      Результат: v7 (int2k, часть B 02:33-02:41) - W5k PASS x2. v8
      `1.5.0+20261220.69c914ee` (20.12 04:44-04:52, FileID 132102,
      gates/int2c-int2kx-w5k1-044423.log) - PASS 2/0: после убийства
      редактора в 11,5 с монолит отвергнут 0x8007018e, исход нейтрализован
      (rejected outcome neutralized), 300 с без посадки (alloc 0 -
      потребителя нет), повторная правка Flush 60 359 мс (на v7 - 52 385 мс),
      wholeFileHydrations=1, allocEnd 256 МиБ; FETCH_WHOLE_RESUME по файлу -
      0. Двойное чтение повторной правки (монолит 19,2 с + 6 явных джоб 39,9
      с) - design.md K25.
- [ ] 5.3 **G-R3 — пути V2** (`-Only W2c,W7c,W8s1,W8s2,W9,W3r`; W2s — при
      окне стенда): критерии без изменений; `FETCH_WHOLE_RESUME` по файлам
      гейтов — 0.
      Результат: v7 (часть B) - w3r PASS 2 / FAIL 1, wf2r PASS 1 / FAIL 2 (W9
      16 МиБ 4286 мс, W8s1 2151 мс, W8s2 1237 мс). v8 (20.12 04:56-05:02) -
      w3r PASS 3/0 (W8s2 379 мс, W3r 880 мс, CLI hydrate 1 ГиБ 101 с), wf2r
      PASS 2 / FAIL 1 (W9 16 МиБ 1275 мс и 256 МиБ 20 470 мс - PASS; W8s1
      1042 мс при лимите 1000 - FAIL только порога времени, поведение верное:
      alloc 0, гидратации нет); FETCH_WHOLE_RESUME по файлам гейтов - 0. На
      v7/v8 не выполнялись W2c, W7c (PASS на сборках 19.12). Порог W8s1 -
      общий открытый вопрос с fix-cfapi-write-cold-placeholder (задача 4.3).
      Дополнение (20.12 08:16-08:21, сеанс v9b, v9
      `1.5.0+20261220.c81c7150`): wf2r PASS 2 / FAIL 1 (W9 16 МиБ 1440 мс и
      256 МиБ 23 121 мс - PASS; W8s1 1161 мс при лимите 1000 - FAIL порога
      времени, alloc 0, гидратации нет; gates/int2c-int2n-wf2r-081619.log);
      w3r PASS 3/0 (W8s2 472 мс, W3r ranged 1012 мс, CLI hydrate 1 ГиБ 110
      с). Порог W8s1 не пройден и на v9 (1042 мс на v8, 2151 мс на v7):
      поведение верное, вопрос о пороге времени остаётся за владельцем; W2c,
      W7c на v9 не выполнялись (PASS на сборках 19.12).
- [x] 5.4 **G-R4 — S12a/S12b/S12p**: критерии без изменений; ложных
      `FETCH_AV_STALL` нет; по удалённому файлу после события нет `event=trigger`.
      Результат: v7 (часть B) - s12 PASS 9/0 (S12a/S12b/S12p), s12p6 PASS
      3/0, s11 PASS 3/0. v8 (20.12 05:02-05:07,
      gates/int2c-int2kx-s12p6-050209.log) - s12p6 PASS 2 / FAIL 1: сценарий
      PASS (FETCH_AV_STALL по файлу 0, подавление пары ровно одно
      reason=path-gone, event=trigger по удалённому файлу нет); FAIL - status
      показывает «AV stall: events=4 files=4» вместо none: счётчик ложных
      событий K24 (design.md I3.9) от четырёх предыдущих эпизодов W5ka этого
      serve. Ложные FETCH_AV_STALL на отвергнутых повторных запросах -
      регрессия детектора от взаимодействия с итерацией 3, follow-up F1;
      задача остаётся открытой до исправления.
      Результат (20.12, v9 `1.5.0+20261220.c81c7150` = v8 + F1
      fix-cfapi-avstall-reject-after-hold): s12p6 PASS 3/0
      (gates/int2c-int2m-s12p6-072549.log), в том числе clause status → none;
      s12 PASS 8/0 (gates/int2c-int2m-s12-073056.log: S12a 4 + INFO, S12b 3,
      S12p 1; 8 проверок вместо 9 - landing watch в S12a завершился до
      удаления, INFO гейта). Ложных FETCH_AV_STALL нет: за весь журнал сеанса
      FETCH_AV_STALL 0, `[progress] av-stall:` 0; по удалённому файлу
      event=trigger нет. Причина FAIL на v8 (K24) закрыта change F1.
- [x] 5.5 **G-R5 — pinmix (G-R7), S11**: критерии без изменений; записей
      `FETCH_WHOLE_RESUME` нет.
      Дополнение (20.12 05:27-05:29, app-smoke установленной сборки, v8
      `1.5.0+20261220.69c914ee`, gates/v8app-pinmix-052740.log и
      v8app-s11-052808.log): pinmix - PASS 11 / FAIL 1: сценарий pin+hydrate
      PASS; FAIL только «G-R7 every explicit job: session=off explicit=1
      phase=completed status=0x0» - проверке нужен verbose-журнал serve
      (Debug FETCH_JOB), движок app-режима пишет не-verbose журнал (explicit
      started=0); то же на v6 в app-smoke 19.12 - ограничение режима, не
      движка. S11 - PASS 3/0 (write-open flush 2128 мс, mmap 16 МиБ cold 1890
      мс, CLI hydrate, pin/unpin; FETCH_AV_STALL 0; status -> AV stall:
      none). Критерий «записей FETCH_WHOLE_RESUME нет» и проверка каждой
      явной джобы в app-режиме не проверяемы (нет Debug-строк) - задача
      закрывается в ручном verbose-сеансе на сборке с F1
      (fix-cfapi-avstall-reject-after-hold) вместе с 10.3.
      Результат (20.12, v9 `1.5.0+20261220.c81c7150`, ручной verbose serve
      07:16-07:55): pinmix PASS 12 FAIL 0
      (gates/int2c-int2m-pinmix-075430.log; каждая явная джоба completed
      hresult=0x0 - started=9 completed=9; G-R7 explicit hydration 7541 мс);
      S11 PASS 3/0 (…-s11-075332.log); FETCH_AV_STALL 0; status → AV stall:
      none. Записей FETCH_WHOLE_RESUME после эпизодов W5ka (строки журнала с
      9475-й до конца сеанса, включая окна S11 и pinmix) - 0. В app-smoke
      установленной сборки (gates/v9app-pinmix-080054.log) - PASS 11 / FAIL 1
      по той же причине, что на v8 (проверке G-R7 нужен verbose-журнал).
- [x] 5.6 **G-R6 — W5ka-read** (новый): чтение 64 КиБ чужим процессом обычным
      ReadFile (без `FILE_FLAG_SEQUENTIAL_SCAN`) после `event=armed` — дважды
      с паузой 1 с: по одному `event=trigger` и `result=skip` на чтение, без
      `result=ok|err` на этапе чтения, вторая запись `trigger` с пересчитанной
      базой `onDisk=`; повторная правка — как G-R1 (перед `result=ok`
      допустим ещё ≤ 1 `skip`).
      Результат (20.12, v8 `1.5.0+20261220.69c914ee`): сценарий event=armed
      на сборке с итерацией 3 не реализуется - во всех 9 эпизодах W5ka форма
      S1 (продолжения нет), тело итерации 2 N/A. Проверка потребителя после
      эпизода выполнена проверкой tailcheck.ps1 (W5kaL, W5kaR x2): чтение 64
      КиБ чужим процессом внутри отвергнутого повторного запроса - 268-284
      мс, md5 = эталон, FETCH_DATA по файлу 0; повторная правка внутри
      отвергнутой части - Flush 1-7 мс. На v7 тело гейта было недействительно
      (дефект скрипта $F/$f, исправлен). design.md K19-K22.
- [x] 5.7 **G-R7 — W5ka-mmap** (новый): рабочее mmap файла с отметкой — без
      гидратации движком (`result=skip` ≥ 1, без `result=ok|err`), время ≤
      база + 1 с; число `skip` записать — данные O3.
      Результат (20.12, v8 `1.5.0+20261220.69c914ee`): сценарий «mmap файла с
      отметкой» не реализуется (S1 x9, отметки нет); mmap всего файла после
      эпизода - ok за 361-392 мс, FETCH_DATA по файлу 0, alloc без изменений
      (tail check, 3 измерения). Данные O3 (число skip) не получены - skip не
      возникает.
- [x] 5.8 **G-R8 — W5ka-late** (новый): повторная правка через 3 и 15 минут
      после `event=armed`; результат — в design.md O1 (срок отметки).
      Результат (20.12 05:07-05:10, w5kal на v8 `1.5.0+20261220.69c914ee`,
      gates/int2c-int2kx-w5kal-050710.log): оба эпизода - форма S1.
      3-минутный: повторные запросы 4 x 4 КиБ обслужены, отвергнутых нет.
      15-минутный: 1 обслужен, 1 отвергнут; tail check PASS 3/0 (чтение 268
      мс, md5 верен; mmap 392 мс; правка Flush 1 мс; FETCH_DATA 0).
      Продолжения (отметки) нет - срок O1 на v8 не измеряется; для старых
      сборок O1 остаётся открытым (Э7 не выполнялся).
- [x] 5.9 **G-R9** (опционально): повторное убийство редактора во время
      гидратации продолжения — `event=armed` ×2, третья правка успешна. Не
      выполнялся — отметить с причиной.
      Не выполнялась (N/A): сценарий «повторное убийство редактора во время
      гидратации продолжения» на v8 не реализуется - продолжения
      (event=armed) нет ни в одном из 9 эпизодов.
- [x] 5.10 Серверный сценарий 17.12 (permanently зависшие meta-Read) — «НЕ
      ВЫПОЛНЯЛСЯ: на стенде невоспроизводим»; неизменность закреплена якорем
      2.16 и прежними тестами серии. Записать в design.md «Stand Gates».
      Результат: в design.md раздел «Stand Gates» содержит запись - сценарий
      17.12 (permanently зависшие серверные чтения, пауза после abandon и
      отверженных ответов без отметки) на стенде невоспроизводим;
      неизменность закреплена якорем 2.16 и прежними тестами серии.
- [x] 5.11 Результаты гейтов — в tasks.md (этот раздел) и design.md «Stand
      Gates»; исход G-R8 — в Open Questions O1; число `skip` гейтов G-R6,
      G-R7, G-R10 — в Open Questions O3.
      Результат (20.12 05:17): результаты гейтов - в этом разделе (5.1-5.12,
      10.1-10.8) и design.md I3.9 («Результаты G-R1 на v8», K19-K26) и I3.10
      («Уточнение по результату»); G-R8 на v8 - S1, продолжения нет, срок O1
      не измеряется; числа skip гейтов G-R6/G-R7/G-R10 не получены - skip не
      возникает (O3).
- [x] 5.12 (итерация 2) **G-R10 — W5ka-seqread** (новый): после `event=armed`
      чужой процесс открывает файл с `FILE_FLAG_SEQUENTIAL_SCAN` и читает
      64 КиБ через ReadFile (`seq-read-job.ps1`, как W8s1) — чтение ≤ 2 с без
      ошибки; `event=trigger` ×1, `FETCH_WHOLE_FILE … result=ok` ×1
      (гидратация движком — принятый предел, design.md R13), `result=err`
      нет; `alloc` после — размер файла; повторная правка без ошибки и без
      новых `event=trigger` по файлу.
      Результат (20.12, v8 `1.5.0+20261220.69c914ee`): сценарий «после
      event=armed» не реализуется (S1 x9). Обычное чтение 64 КиБ внутри
      отвергнутого повторного запроса - 268-284 мс, md5 верен, FETCH_DATA 0
      (tail check); чтение с FILE_FLAG_SEQUENTIAL_SCAN по файлу после эпизода
      отдельно не выполнялось.

RACE — итерация 3: `-run 'WholeFileCancel|WholeFileResumeRanges|WholeFileResumePartial|WholeFileResumeRangeRecorded|WholeFileResumeHydrates'`;
GOFMT/LINT — дополнительно `pkg/cfprovider/hydration.go`,
`pkg/cfprovider/hydrate_explicit_test.go`.

## Group 7. Итерация 3 — решающие эксперименты (оркестратор, стенд; design.md I3.9)

Сборка v8 = линия `0865c9d2` + группы 8-9. Красный-до — архивный прогон
int2k (`serve-int2k.log.err` :6873-7235). Ничего из группы 7 не блокирует
начало групп 8-9: V1 и V2 от исходов экспериментов не зависят.

- [x] 7.1 **Э1 — W5kaD (целостность фантомных диапазонов; готов).** Сборка v5
      `64b58a1c` (веер движка не мешает). W5ka до убийства редактора; сразу
      после `FETCH_WHOLE_FILE … result=err` чужой процесс читает `[96 МиБ,
      +64 КиБ)` и `[200 МиБ, +64 КиБ)` с md5 против эталона
      (`System.Random(seed).NextBytes`); зафиксировать код Win32-ошибки
      `CreateFile` (включая пробу с `FILE_FLAG_OPEN_REPARSE_POINT`),
      `FETCH_DATA` по файлу, `alloc` до/после. Повторить после повторной
      правки (+30 с) и через 3 мин. Исход — один из H6-a..d — в design.md
      I3.3 (H6) и Risks R20. md5 неверен — эскалация P0 немедленно.
      Э1 выполнен 20.12 04:07–04:17 на v5 `64b58a1c` без change (гейт
      `w5dad`, W5kaD ×2 эпизода; `gates/int2c-int2kx-w5dad-040802.log`,
      журнал движка `serve-e1b-v5.log.err`). Исход H6 → d: чтение 64 КиБ
      внутри фантомного диапазона — до движка 0 `FETCH_DATA`, ошибка
      платформы через 60,9 с («The cloud operation was not completed before
      the time-out period expired»); mmap — «map failed 426» через 85,6 с;
      Flush правки отменён через 60,4 с; 5 из 5 обслуженных чтений с верным
      md5 (целостность не нарушена в наблюдённых случаях); во 2-м эпизоде
      форма A (новые ключи): mmap сажает файл за 19 с, Flush 1 мс. Факты
      K13–K18 в design.md I3.9; H4 (недетерминизм форм), H6, R20 обновлены;
      Э1-a закрыт отрицательно (чтение фантома не даёт FETCH_DATA → V3-R
      нежизнеспособен). Первый прогон 03:56 недействителен (дефект скрипта
      `$F`/`$f`, исправлен).
- [x] 7.2 **Э2 — спайк S2 (ответ CANCELED вместо FAILED), опционально.**
      v7 + правка в `readFetchPortioned` (fetch.go:1447-1452): при
      `hresultOfErr(transferErr)` равном `0x8007018e` возвращать
      `cfapi.StatusCloudFileRequestCanceled` вместо `StatusInternalError`.
      W5ka. Ожидание H7: множество продолжения не меняется. Изменилось —
      V3-A рабочий (≈10 строк), сообщить архитектору.
      Не выполнялась (N/A): спайк нужен был для ветки V3-A при остаточных
      фантомах; на v8 фантомов нет (S1 x9, design.md K19) - вопрос H7 потерял
      актуальность.
- [x] 7.3 **Э3 — гидрация кусками 8 МиБ по фантомам (без сборки).** v5, W5ka
      до `result=err`; повторная правка; через 30 с — `clouddrive hydrate
      <файл>` (`RunHydrate`). Снять offsets явных колбэков, точку
      зависания (`state=stall`), `alloc` до/после. Ожидание H5: зависание на
      первом фантомном куске. Колбэки по фантомам и `state=ok` — V3-B
      рабочий (отдельная задача).
      Не выполнялась (N/A): Э3 относится к ветке O-B (фантомы остались);
      исход G-R1 - S1, ветка не реализовалась. Для старых сборок (v5)
      сохраняется R20.
- [x] 7.4 **Э3b — частота форм продолжения (без сборки).** W5ka на v5 ×3,
      гидрация через +5 с после правки; сосчитать повторы с тем же и с новым
      transferKey. Форма A в большинстве — V2 не критична; записать в H4.
      Не выполнялась (N/A): как серия x3; ответ по существу получен Э1 (K17)
      - формы A и B появляются на одной сборке при одинаковом тайминге, выбор
      недетерминирован (H4); на v8 в форме S1 продолжения нет.
- [x] 7.5 **Э7 — срок состояния платформы (без сборки).** v5, W5ka до
      `result=err`; повторная правка, ranged-джобы дослужены; 3 и 15 мин без
      потребителей; повторная правка + чтение фантома с md5. В O1.
      Не выполнялась (N/A): на v8 продолжения нет (S1 x9), срок состояния
      платформы не измеряется; для старых сборок O1 остаётся открытым
      (наблюдено >= 2 минут по int2k).
- [x] 7.6 **Э5 — спайк Z, только при исходе O-B гейта 10.1.** Хендл
      `CfOpenFileWithOplock` → `WriteFile` 1 МиБ по смещению фантома из
      backend; `FETCH_DATA`, `alloc`, md5. Положительный исход —
      предварительный отдельный change (Z: 400-600 строк, design.md I3.4).
      Не выполнялась (N/A): спайк Z нужен только при исходе O-B; исход - S1.
- [x] 7.7 Результаты 7.1-7.6 — в design.md (I3.3 H4-H7, H9, H10; Risks
      R14, R20; O1) и в этот раздел; непросроченные — отметить с причиной.
      Результат: 7.1 - в design.md I3.3 (H6 -> d), I3.9 (K13-K18) и Risks
      R20; 7.2-7.6 не выполнялись - причины в задачах; по результатам v8 в
      design.md: I3.9 K19-K26 и вывод по дереву решений, I3.10 «Уточнение по
      результату», I3.11 R21-R23, I3.13 F1-F3; O1 (срок) для старых сборок
      остаётся открытым.

## Group 8. Итерация 3 — код (design.md I3.5, I3.7; D20-D29)

Один коммит с группой 9. Код — по эскизам design.md I3.7; имена — оттуда.

- [x] 8.1 **Удержание отмены — предикаты.** `pkg/cfprovider/fetch_wholefile.go`:
      константы `wholeFileCancelHoldMax` (= `fetchFilterIOTimeout` − 10 с),
      `wholeFileResumeRangesMax` (16); чистый `wholeFileCancelHold(explicit,
      age)`; `(p *Provider) holdWholeFileCancel(job)` (чтение
      `wholeFileInflight` под `wholeFileMu`, без I/O); чистая сборка
      `fetchWholeResumeHoldText`. Проверка: BUILD, VET; DET — тест 9.1/9.2
      зелёные.
      **Результат (2026-12-20):** `fetchFilterIOTimeout` — константа времени
      (fetch_lanes.go:125, 60 с); константы, предикат, метод и сборка текста
      — по эскизу design.md I3.7 дословно; BUILD/VET ok, DET 9.1 зелёный.
- [x] 8.2 **Удержание отмены — ветка.** `pkg/cfprovider/fetch.go`,
      `readFetchPortioned` (:1370-1375): при `job.Cancel.Load()` и
      `holdWholeFileCancel(job)` — не отвечать отменой, продолжать цикл;
      Debug-запись `FETCH_WHOLE_RESUME … event=cancel-held` ровно одна на
      джобу (локальный флаг `held`); иначе — прежняя ветка без изменений.
      `fetch_lanes.go`, `fetch_run.go`, `avstall.go` не трогать.
      Проверка: DET 9.3-9.6 зелёные; RACE.
      **Результат (2026-12-20):** ветка по эскизу; комментарий дополнен
      (diag.cancel и FETCH_CANCEL не пишутся — D21); DET 9.3-9.5 зелёные,
      RACE (count=3) ok.
- [x] 8.3 **Диапазоны продолжения.** `wholeFileInterrupt.ranges [][2]int64`;
      чистая `addResumeRange` (слияние пересекающихся и смежных, порядок по
      началу, ёмкость 16); `(p *Provider) recordWholeFileResumeRange(job)` —
      одна критическая секция, проверки `wholeFileResumeJob`, срока и размера;
      вызов на старте задания в `serveFetchJob` сразу после Debug-строки
      `FETCH_DATA:` (:581); задача продолжения несёт копию `ranges`
      (`enqueueWholeFileTask`/`scheduleWholeFileResume`). Срез отметки не
      мутирует на месте — только замена. Проверка: DET 9.7, 9.8 зелёные;
      счётчики `StandardInfoOf`/`StatOf`/`Hydrate` на пути ответа не выросли.
      **Результат (2026-12-20):** `enqueueWholeFileTask` получил третий
      параметр `ranges [][2]int64` (V2-вызовы — nil); копия —
      `append([][2]int64(nil), ranges...)`; DET 9.7, 9.8 зелёные, счётчики
      не растут.
- [x] 8.4 **Гидратация диапазонов.** `(p *Provider) hydrateWholeFileRanges(t)`
      через необязательную возможность хранилища (`HydrateRanges(path, rngs)
      error`), откат на `store.Hydrate(t.path)`; ветка в
      `runWholeFileHydrate`: `t.resume && len(t.ranges) > 0` → диапазоны,
      иначе прежний вызов. Проверка: DET 9.9 зелёный.
      **Результат (2026-12-20):** по эскизу; DET 9.9 зелёный (оба подтеста).
- [x] 8.5 **`osStore.HydrateRanges`.** `pkg/cfprovider/hydration.go`:
      экспортируемый `HydrateRanges(path string, rngs [][2]int64) error`
      (пустой список — `nil` без записей); общий внутренний метод сессии,
      веера и `HYDRATE_SUMMARY` того же формата; `Hydrate` — поведение
      дословно прежнее (существующие тесты `hydrate_explicit_test.go` без
      правок). Проверка: DET 9.10 зелёный; TEST зелёный.
      **Результат (2026-12-20):** тело `Hydrate` выделяется в
      `hydrateExplicit(path, size, sizeErr, fileKey, rngs, sessRange)` (к
      эскизу добавлены sizeErr/fileKey/sessRange — иначе не выразить отказ
      sizeOf и диапазон сессии [первый.начало, последний.конец) без дублирования
      сводки); порядок и содержание записей `Hydrate` прежние,
      `hydrate_explicit_test.go` — без правок; DET 9.10 зелёный, TEST
      зелёный. `dur=` в `HYDRATE_SUMMARY` считается от входа в
      `hydrateExplicit` и не включает время `sizeOf`/`onDiskOf` (формат и
      остальные поля записей не изменились — ревью раунда 2).
- [x] 8.6 **Частичная посадка.** `runWholeFileHydrate`: после успеха задачи
      продолжения — замер `wholeFileOnDisk`; `onDisk < t.size` →
      `rebaseWholeFileInterrupted` + Debug `event=partial`, отметка жива;
      иначе — прежнее снятие. Задачи V2 — без изменений. Проверка: DET 9.11
      зелёный.
      **Результат (2026-12-20):** по эскизу; отказ замера (ok=false) —
      прежнее снятие (ветка else); DET 9.11 зелёный. Семантика D28
      противоречит ожиданиям двух тестов итерации 2
      (`TestFetchWholeFileResumeTriggeredByRangedAnswer`,
      `TestFetchWholeFileResumeRebasedThenHydrate` — успех при замере меньше
      размера теперь оставляет отметку с записью partial): их хвосты
      переписаны на новую семантику (спека «Частичная посадка»).
- [x] 8.7 **Сверка границ.** `git diff --stat 0865c9d2 -- pkg/cfapi pkg/meta
      pkg/fs pkg/cfprovider/avstall.go pkg/cfprovider/fetch_lanes.go
      pkg/cfprovider/fetch_run.go pkg/cfprovider/fetch_diagnostics.go` —
      пусто; `grep -n` по диффу: форматы `FETCH_WHOLE_FILE`,
      `HYDRATE_SUMMARY`, `FETCH_JOB`, `CANCEL_FETCH_DATA`, `FETCH_BACKOFF` не
      изменены (golden-тесты `TestFetchWholeFileTextGolden` и тесты
      диагностики зелёные без правок ожиданий).
      **Результат (2026-12-20):** diff по чужим файлам пуст; изменены только
      шесть файлов (fetch.go, fetch_wholefile.go, hydration.go + три
      тестовых); форматы не тронуты, golden-тесты зелёные.
- [x] 8.8 **`nowholefile`.** Сборка с тегом зелёная; OFF зелёный; тест 9.6 —
      удержание невозможно (нет задач «весь файл»).
      **Результат (2026-12-20):** BUILD/VET с `,nowholefile` ok; OFF — 23
      PASS / 29 SKIP / 0 FAIL, оба `…ByBuildTag` зелёные.

## Group 9. Итерация 3 — тесты (design.md I3.8)

Порядок «красного-до»: 8.1-8.3 (скелет) → группа 9 (DET — красные по списку
9.12) → 8.4-8.6 → DET, RACE, OFF зелёные.

- [x] 9.1 `TestWholeFileCancelHold` [НОВЫЙ ТЕСТ] (`fetch_wholefile_test.go`):
      таблица — явная/молодая → true; неявная; возраст = предел; возраст >
      предела; отрицательный → false. Красный-до: функция отсутствует.
      **Результат (2026-12-20):** добавлен (+ литерал предела и случай
      возраста 0); красный-до — «функция отсутствует, не компилируется»
      (текстом); зелёный PASS.
- [x] 9.2 `TestFetchWholeFileCancelHeldForWholeFileTask` [НОВЫЙ ТЕСТ]:
      задача «весь файл» в работе, явная джоба с флагом отмены после первой
      порции — доставлена до конца, `StatusSuccess`, ответа отмены нет,
      `event=cancel-held` ×1, `FETCH_CANCEL` нет. Красный-до: ответ отменой.
      **Результат (2026-12-20):** добавлен; файл 24 МиБ (порции 8+8+8 —
      вторая граница после отмены нужна мутации m30); красный-до FAIL
      (ответов 2 — порция + отмена); зелёный PASS (3 порции, дословная
      запись, phase=completed).
- [x] 9.3 `TestFetchWholeFileCancelHeldDeadline` [НОВЫЙ ТЕСТ]: возраст ≥
      предела → `StatusCloudFileRequestCanceled` на остаток, записи нет.
      Красный-до: зелёный и до правки (страховка); мутация m28 по design.md
      I3.8 убивается `TestWholeFileCancelHold` (9.1), не этим тестом
      (формулировка выправлена по ревью раунда 3).
      **Результат (2026-12-20):** добавлен; зелёный и в красном прогоне
      (страховка). По design.md I3.8 мутация m28 (`age < max` → `age <= max`)
      убивается тестом `TestWholeFileCancelHold` (9.1 — таблица границы
      возраста), не этим тестом.
- [x] 9.4 `TestFetchWholeFileCancelNotHeldWithoutTask` [НОВЫЙ ТЕСТ]: без
      задачи файла; неявная джоба с задачей; `FileID` 0; нулевой `QueuedAt` —
      отмена немедленно. Красный-до: как 9.3.
      **Результат (2026-12-20):** добавлен (4 подтеста); зелёный и в красном
      прогоне; убивает m29.
- [x] 9.5 `TestWholeFileResumeHoldText` [НОВЫЙ ТЕСТ]: дословный формат
      записи. Красный-до: функция отсутствует.
      **Результат (2026-12-20):** добавлен; красный-до — «функция
      отсутствует» (текстом); зелёный PASS.
- [x] 9.6 `TestFetchWholeFileCancelNotHeldByBuildTag` [НОВЫЙ ТЕСТ]
      (`fetch_wholefile_off_test.go`): в сборке `nowholefile` отмена
      немедленная, записей `cancel-held` нет.
      **Результат (2026-12-20):** добавлен; OFF зелёный (отмена немедленная,
      cancel-held ×0, FETCH_WHOLE_RESUME ×0).
- [x] 9.7 `TestWholeFileResumeRanges` [НОВЫЙ ТЕСТ]: `addResumeRange` —
      слияние пересекающихся и смежных, порядок, ёмкость 16 (17-й далёкий не
      записан), пустой список. Красный-до: функция отсутствует.
      **Результат (2026-12-20):** добавлен (+ литерал ёмкости и слияние в
      полный список); красный-до — «функция отсутствует» (текстом); зелёный
      PASS.
- [x] 9.8 `TestFetchWholeFileResumeRangeRecordedAtJobStart` [НОВЫЙ ТЕСТ]:
      диапазон в отметке до ответа ranged-задания; без отметки, с истёкшим
      сроком, с иным размером — не записан; счётчики STANDARD/Stat/Hydrate на
      пути ответа не выросли. Красный-до: отметка без диапазонов.
      **Результат (2026-12-20):** добавлен (5 подтестов, включая запись при
      отвергнутом ответе — доказательство «на старте»); красный-до FAIL
      (диапазоны []); зелёный PASS.
- [x] 9.9 `TestFetchWholeFileResumeHydratesContinuationRangesOnly` [НОВЫЙ
      ТЕСТ]: хранилище с `HydrateRanges` получило ровно записанные
      диапазоны, `Hydrate` не вызван; хранилище без метода — `Hydrate(path)`.
      Красный-до: вызван `Hydrate` всего файла.
      **Результат (2026-12-20):** добавлен + помощник `rangesStore`
      (обёртка `resumeStore`) и `resumeTaskWithRanges`; красный-до FAIL
      (HydrateRanges не вызван); зелёный PASS (оба подтеста).
- [x] 9.10 `TestOsStoreHydrateRanges` [НОВЫЙ ТЕСТ]
      (`hydrate_explicit_test.go`): хук `hydratePlaceholder` вызван ровно
      для переданных диапазонов; пустой список — ни одного вызова;
      `HYDRATE_SUMMARY ranges=<n> result=ok`; ошибка диапазона —
      `result=err` и ошибка до вызывающего (короткое замыкание веера —
      свойство общего `hydrateRanges`; юнитами не утверждается ни для
      `Hydrate`, ни для `HydrateRanges`; правка формулировки по ревью
      раундов 2-3). Красный-до: метод
      отсутствует.
      **Результат (2026-12-20):** добавлен (4 подтеста — веер, пустой
      список, отказ диапазона, отказ замера размера); красный-до — «метод
      отсутствует, пакет не компилируется» (текстом); зелёный PASS;
      существующие тесты файла — без правок.
- [x] 9.11 `TestFetchWholeFileResumePartialKeepsMark` [НОВЫЙ ТЕСТ]: успех +
      on-disk < размера — отметка жива, база = замеру, момент прежний,
      `event=partial` ×1; on-disk ≥ размера — снята. Красный-до: отметка
      снята в обоих случаях.
      **Результат (2026-12-20):** добавлен (2 подтеста, порядок partial →
      result=ok); красный-до FAIL (частичная посадка — отметка снята);
      зелёный PASS.
- [x] 9.12 **Прогон DET до встраивания (8.4-8.6)** — красные ровно: 9.2, 9.8,
      9.9, 9.11; 9.1, 9.5, 9.7, 9.10 — красные по отсутствию функций после
      8.1-8.3/8.5 соответственно; 9.3, 9.4, 9.6 — зелёные (страховка).
      Зафиксировать вывод.
      **Результат (2026-12-20):** красный прогон (скелет 8.1 + 8.3 без
      интеграционных вызовов, группа 9 без 9.10): **79 PASS / 4 FAIL** —
      ровно 9.2 (ответов 2 вместо 3), 9.8 (диапазоны [], 2 подтеста), 9.9
      (HydrateRanges не вызван), 9.11 (отметка снята частичной посадкой);
      9.1, 9.3, 9.4, 9.5, 9.7 зелёные (страховка/чистые функции); 9.10 в
      прогоне не участвовала (не компилировалась до 8.5). После 8.2-8.6 —
      DET зелёный.
- [x] 9.13 **Мутации (design.md I3.8)**: m27-m35 — каждая убита указанным
      в design.md I3.8 тестом (m28 — `TestWholeFileCancelHold`); вывод
      зафиксировать. Существующие тесты — без правки ожиданий, кроме двух
      тестов итерации 2, чьи хвосты переписаны по D28 (задача 8.6).
      **Результат (2026-12-20):** все девять убиты и откачены: m27
      (предикат false) → FAIL 9.2; m28 (`<`→`<=`) → FAIL 9.1; m29 (busy не
      проверяется) → FAIL 9.4; m30 (запись на каждой границе) → FAIL 9.2
      (записей 2); m31 (без слияния) → FAIL 9.7; m32 (`>=`→`>`) → FAIL 9.7;
      m33 (всегда store.Hydrate) → FAIL 9.9; m34 (partial снимает отметку) →
      FAIL 9.11; m35 (вызов убран) → FAIL 9.8. Требование «существующие
      тесты — без правки ожиданий» НЕ распространяется на два теста
      итерации 2, переписанных под семантику D28 (см. 8.6):
      `TestFetchWholeFileResumeTriggeredByRangedAnswer` и
      `TestFetchWholeFileResumeRebasedThenHydrate` (ревью раунда 2).
- [x] 9.14 DET, RACE (с дополненным `-run`), OFF, TEST — зелёные; GOFMT по
      шести изменённым файлам — пусто.
      **Результат (2026-12-20):** DET 83 PASS (топ-уровень) / 147 подтестов /
      0 FAIL; RACE ×3 (`-run 'TestWholeFile|TestFetchWholeFile'`) ok; OFF —
      PASS, TEST (`./pkg/cfapi/ ./pkg/cfprovider/`) — ok (первый прогон —
      FAIL таймингового `TestEventsStartupStaleMarkOlderThanInterval`,
      изолированно ×3 и повторным полным прогоном — зелёный; к change не
      относится — события не затронуты); GOFMT по шести изменённым .go —
      пусто (по LF-копиям); golangci-lint `--new-from-rev=0865c9d2` —
      0 issues.
      **Результат раунда 2 (2026-12-20, правки по ревью):** переходный
      подтест «удержана на границе — отменена на следующей» в
      `TestFetchWholeFileCancelHeldDeadline` (мутация-засечка
      `held || p.holdWholeFileCancel(job)` — красная, откатена); D21-утверждения
      в 9.2 («canceled after» ×0, «cause=filter-cancel» ×0; мутация
      `diag.cancel.Store(true)` в ветке удержания НЕ наблюдаема — читатели
      поля: fetchCauseOf (только фазы canceled/failed FETCH_JOB) и
      av.cancelled (только stall-ветка avScanClassify при hrFail) — на
      терминале completed мертвы; ближайшая наблюдаемая мутация «отменная
      диагностика в ветке удержания» (diag.cancel + FETCH_CANCEL) убита
      проверкой FETCH_CANCEL ×0); обёртка ошибки sizeOf в `HydrateRanges`
      та же, что у `Hydrate`; guard вырожденного диапазона в
      `addResumeRange` + два случая в 9.7; подтесты «срок истёк»/«размер
      иной» 9.8 переведены на `transferFailStore` с проверкой
      `len(m.ranges) == 0` (мутации снятия проверок срока/размера больше
      не маскируются удалением отметки); устаревшие комментарии приведены к
      D28/новой реальности; DET/OFF/RACE(count=1)/gofmt/lint — зелёные.
      **Результат раунда 3 (2026-12-20, правки по повторному ревью):**
      9.2 реструктурирован в подтесты «удержана до конца» / «удержана, затем
      ошибка чтения» — одиночная мутация `diag.cancel.Store(true)` в ветке
      удержания теперь НАБЛЮДАЕМА и убита: на failed-терминале после ошибки
      чтения порции 2 она даёт `cause=filter-cancel` в FETCH_JOB
      (fetch_diagnostics.go:123 через fetchCauseOf), подтест красный
      (FAIL «записей cause=filter-cancel = 1»), откатена; подтест
      `TestOsStoreHydrateRanges/отказ замера размера` — обёртка
      `placeholder size <path>:` в ошибке, веера нет, ровно одна
      HYDRATE_SUMMARY result=err; запасы переходного подтеста 9.3
      расширены (500 мс до предела, сон 700 мс, `-count=20` зелёный);
      формулировки 9.3/9.10/9.13 выправлены (m28 — тест 9.1; короткое
      замыкание веера юнитами не утверждается); продакшен-код не менялся.

## Group 10. Итерация 3 — стенд (Windows 26300; design.md I3.10)

- [x] 10.1 **G-R1 — W5ka на v8** (`gates-wholefile2.ps1 -Only W5ka`): Check 2
      PASS — Flush ≤ 160 с без ошибки, `allocEnd == 256 МиБ`. Форма S1
      (ожидаемая): `FETCH_WHOLE_RESUME … event=cancel-held` ≥ 1; все явные
      джобы первого эпизода `phase=completed … status=0x0`;
      `FETCH_WHOLE_FILE fileID=<id> … result=ok` ×1 в первом эпизоде;
      `event=armed` — 0; `FETCH_AV_STALL` — 0; после повторной правки
      ranged-заданий `flags=0x0` по файлу нет. Форма S2 (допустимая):
      `cancel-held` ≥ 1, часть явных джоб `phase=failed`, `result=err`,
      `armed` ×1, `trigger` ×1, `FETCH_WHOLE_FILE … result=ok` без
      `event=partial`, файл на диске целиком. Иное — O-B: `result=ok` +
      `event=partial`, `allocEnd` < 256 МиБ — гейт FAIL, дерево решений
      design.md I3.9. Скрипт гейта: Check 1 блока W5ka допускает обе формы
      первого эпизода (`result=ok` либо `result=err` + `av-stall: whole-file
      hydration canceled`).
      Результат (20.12 04:41-04:44, v8 `1.5.0+20261220.69c914ee`, w5ka3 x2,
      gates/int2c-int2kx-w5ka3-044118.log и …-044251.log): Check 2 PASS x2 -
      Flush 12 302 и 12 162 мс, allocEnd 256 МиБ. Форма S1 x2: cancel-held 3
      и 2, явные джобы 6/6 completed status=0x0, FETCH_WHOLE_FILE … result=ok
      x1, event=armed 0. Отступления от заранее заданных clauses, объяснённые
      новыми фактами платформы (design.md K20-K24): (а) после ответа
      удержанным джобам платформа повторно запрашивает части их диапазонов -
      ranged-задания flags=0x0 после терминальной строки есть (прогон 2:
      одно, через 8 мс; поэтому form=none, PASS 2 / FAIL 1), продолжения
      (trigger/partial/задачи гидратации) нет; (б) FETCH_AV_STALL
      basis=…request-timeout (INFO) появляется ~0,5 с после отвержения
      повторного запроса - ложная тревога детектора (F1), в окно фактов
      прогонов не попала. Прогон 1 - PASS 3/0 по всем clauses. Итог G-R1 -
      S1, итерация 3 принята (design.md I3.9).
- [x] 10.2 **G-R1-tag** — сборка `nowholefile`, W5ka: отмена отвечается
      немедленно, `cancel-held` — 0, `FETCH_WHOLE_RESUME` — 0.
      Результат (20.12 05:10-05:16, сборка nowholefile
      1.5.0+20261220.69c914ee sha256 129fa77f…,
      gates/int2c-int2ky-w5kat-051048.log, FileID 133122): PASS 1/0 -
      cancel-held 0, FETCH_WHOLE_RESUME 0, FETCH_WHOLE_FILE … result=drop
      reason=disabled-by-build-tag. Дополнительно: повторная правка на сборке
      без задачи «весь файл» - Flush 121 113 мс с ошибкой платформы, allocEnd
      0 (красный-до самой задачи «весь файл»).
- [x] 10.3 **G-R2, G-R3, G-R4, G-R5** — критерии без изменений; `cancel-held`
      по файлам гейтов — 0 (отмен явных джоб задачи «весь файл» там нет);
      `FETCH_WHOLE_RESUME` — как в итерации 2.
      Результат (20.12, v8 `1.5.0+20261220.69c914ee`): G-R2 (W5k) - PASS 2/0;
      cancel-held по файлам гейтов - 0 (задачи «весь файл» в полёте нет).
      G-R3 - w3r PASS 3/0, wf2r PASS 2 / FAIL 1 (W8s1 1042 мс - порог
      времени); W2c/W7c на v8 не выполнялись. G-R4 - s12p6 PASS 2 / FAIL 1
      (только status -> none из-за ложных событий K24, follow-up F1). G-R5
      (pinmix, S11) - в app-smoke установленной сборки.
      Дополнение (20.12 05:27-05:32, app-smoke установленной сборки, v8
      `1.5.0+20261220.69c914ee`): G-R5 - S11 PASS 3/0, pinmix PASS 11 / FAIL
      1 (verbose-проверка в app-режиме). G-R4 остаётся открытым до F1 (ложные
      события K24: status -> none).
      Результат (20.12, v9 `1.5.0+20261220.c81c7150`): G-R4 и G-R5 - сеанс
      07:16-07:55 (s12p6 PASS 3/0 со status → none; pinmix PASS 12/0, S11
      PASS 3/0). G-R2 и G-R3 - сеанс v9b 08:10-08:29 (тот же бинарник,
      run-v9b.sh): W5k PASS 2/0 (gates/int2c-int2n-w5k1-082149.log: повторная
      правка Flush 71 848 мс, allocEnd 256 МиБ - двойное чтение K25
      сохраняется); w3r PASS 3/0 (…-w3r-081755.log: W8s2 472 мс, W3r ranged
      1012 мс, CLI hydrate 1 ГиБ 110 с); wf2r PASS 2 / FAIL 1
      (…-wf2r-081619.log: W9 16 МиБ 1440 мс и 256 МиБ 23 121 мс - PASS; W8s1
      1161 мс при лимите 1000 - FAIL порога времени, alloc 0, гидратации
      нет). cancel-held по файлам гейтов G-R2/G-R3/G-R4/G-R5 - 0;
      FETCH_WHOLE_RESUME после эпизодов - 0. Порог W8s1 - задача 5.3 (вопрос
      владельца).
- [x] 10.4 **G-R6 / G-R7 / G-R10** — как 5.6, 5.7, 5.12; часть B — после
      исправления regex скриптов оркестратором (в выводе итерации 3 не
      учитывались). При `result=ok` — `HYDRATE_SUMMARY … ranges=` равно числу
      записанных диапазонов.
      Результат (20.12, v8 `1.5.0+20261220.69c914ee`): во всех эпизодах форма
      S1 - тела гейтов G-R6/G-R7/G-R10 (после event=armed) N/A; проверка
      потребителя после эпизода - tailcheck.ps1 (W5kaL 15 мин, W5kaR x2):
      PASS 3/0 в каждом (чтение 64 КиБ внутри отвергнутого повторного запроса
      268-284 мс, md5 верен, FETCH_DATA 0; mmap 361-392 мс; правка Flush 1-7
      мс). HYDRATE_SUMMARY … ranges= на v8 не возникает (задач гидрации
      продолжения нет). Часть B (v7) тел недействительна - дефект скрипта.
- [x] 10.5 **G-R11** — исход Э1 (7.1) зафиксирован в design.md H6/R20.
      Исход Э1 записан в design.md: I3.9 (факты K13–K18 и выводы по дереву
      решений), I3.3 H6 → d, H4 (недетерминизм подтверждён, различитель не
      найден), I3.11 R20 переписан как риск доступности (60–86 с на обращение
      к фантомному диапазону), целостность в наблюдённых случаях не нарушена.
- [x] 10.6 **G-R12** — исход Э7 (7.5) в design.md O1.
      Не выполнялась (N/A): Э7; на v8 продолжения нет (S1 x9), срок состояния
      платформы не измеряется; в design.md O1 остаётся открытым для старых
      сборок (наблюдено >= 2 минут).
- [x] 10.7 **G-R13** (опционально) — W5ka на v8 с повторным убийством
      редактора во время гидратации продолжения: `cancel-held` во втором
      эпизоде, третья правка успешна.
      Не выполнялась (N/A): опционально; гидратации продолжения на v8 нет (S1
      x9).
- [x] 10.8 Результаты — в tasks.md (этот раздел) и design.md I3.10; исход
      G-R1 — оркестратору для решения Q1/Q3 (design.md I3.13).
      Результат (20.12): результаты - в этом разделе (10.1-10.7) и design.md
      I3.9 («Результаты G-R1 на v8», K19-K26, вывод по дереву решений) и
      I3.10 («Уточнение по результату»). Исход G-R1 - S1; решение
      оркестратора: итерация 3 принята, V1 остаётся (Q1 - на подтверждение
      владельцу), Q3 (порядок при O-B) не потребовался; следствия - F1
      (ложная FETCH_AV_STALL), F3 (повторные запросы),
      fix-cfapi-whole-file-single-read (K25).

## Definition of Done

- [x] `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .` — успех (сборка с `,nowholefile` — тоже).
      Результат (verify-final линии 69c914ee, 20.12 04:40-04:42,
      verify-final-69c914ee.log): BUILD rc=0 (теги
      cfapionly,nosqlite,nogspt,nogateway,nowebdav), BUILD nowholefile rc=0.
      Сборки v8: 1.5.0+20261220.69c914ee sha256 4046a498…, nowholefile sha256
      129fa77f….
- [x] `go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...` — без замечаний.
      Результат (verify-final 69c914ee): VET rc=0 (./pkg/cfapi/...
      ./pkg/cfprovider/... ./cmd/...), VET nowholefile rc=0.
- [x] `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/` — зелёные.
      Результат (verify-final 69c914ee): TEST cfapi+cfprovider rc=0 (ok
      pkg/cfapi 0,346 s; ok pkg/cfprovider 33,556 s), TEST cmd rc=0 (ok 2,736
      s).
- [x] DET, RACE и OFF — зелёные; красный-до зафиксирован по задачам 2.18
      Результат (20.12): DET итераций 1-3 - зелёный (108 RUN / 50 тестов, 0
      FAIL; ревью итерации 2 по тестам APPROVED); OFF (nowholefile) -
      зелёный; RACE по набору DET change - 0 DATA_RACE (канонический рецепт
      tasks.md count=3; новые тесты count=10 - 190/190); красный-до
      зафиксирован по 2.18 (m1-m18, m36-m42) и 2.31 (m19-m26), по итерации 3
      - 9.12 и мутации m27-m35. Полный прогон линии под -race (verify-final
      69c914ee): rc=1, DATA_RACE=6 - отчёты в тестовом коде других change
      (кадров этого change нет); падают TestEventsRunDegradedRunsFullWalk
      (гонка внутри самого теста, 1 из 300 в изоляции),
      TestFetchProbeSkippedWhileFileHydrating,
      TestJournalDeferredDirForeignTerminalWithinAttempts,
      TestStateQueryLateResultLogged - pre-existing, долг тестов линии, в
      отчёт владельцу.
  (итерация 1) и 2.31 (итерация 2).
      Результат (20.12): DET итерации 3 — зелёный (кодер и ревью: 83 теста /
      151 подтест; контроль зелёный после каждого отката мутаций m27-m35);
      OFF и RACE по набору DET change — зелёные по отчётам кодера и ревью
      итерации 3. Полный прогон линии под -race (verify-final 69c914ee):
      rc=1, DATA_RACE=6 — все отчёты в тестовом коде других change (кадров
      итерации 3 нет); падают TestEventsRunDegradedRunsFullWalk (известный
      flaky), TestFetchProbeSkippedWhileFileHydrating,
      TestJournalDeferredDirForeignTerminalWithinAttempts,
      TestStateQueryLateResultLogged — pre-existing, вне диффа change;
      вынесено в отчёт владельцу как долг тестов линии. Красный-до: 2.18
      (m1-m18, 20.12 05:00) и 2.31 (m19-m26).
- [x] `gofmt -l` по шести изменённым `.go`-файлам — пусто.
      Результат (verify-final 69c914ee): GOFMT checked=112 bad=0.
- [x] `golangci-lint run --build-tags cfapionly,nosqlite,nogspt,nogateway,nowebdav --new-from-rev=2c26169c ./pkg/cfapi/... ./pkg/cfprovider/...` — без новых замечаний по диффу change.
      Результат (verify-final 69c914ee): LINT rc=0 — 0 issues (для итерации 3
      база диффа — 0865c9d2).
- [x] Существующие тесты зелёные без правки ожиданий: `TestWholeFile*`,
      `TestFetchWholeFile*`, `TestFetchWholeFileTextGolden`,
      `fetch_wholefile_off_test.go`, `fetch_wholefile_on_test.go`,
      `TestFetchLanesBackoff*`, `TestServeFetchJobNotifiesAVScan`,
      `TestAVScan*` — кроме двух тестов итерации 2, переписанных под
      семантику D28 в итерации 3 (`…ResumeTriggeredByRangedAnswer`,
      `…ResumeRebasedThenHydrate` — см. 8.6; ревью раунда 2).
      Результат (verify-final 69c914ee): go test ./pkg/cfapi/
      ./pkg/cfprovider/ — ok; перечисленные тесты входят в прогон пакета и
      зелёные; два теста итерации 2 переписаны под семантику D28 (задача 8.6,
      ревью APPROVED).
- [x] Задачи 3.1-3.4, 3.6, 3.7 (сверка границ и grep-критерии) выполнены.
      Результат (20.12 05:05): задачи 3.1, 3.2, 3.3, 3.4, 3.6, 3.7 отмечены с
      доказательствами (коммиты change f7c1e9d0 и 80cc1992, слияния в линию,
      grep по линии 69c914ee).
- [x] Задачи итерации 2 (1.9-1.11, 2.19-2.31, 4.3) выполнены; мутации
  m19-m26 убиты (design.md «Testing»).
      Результат (20.12 05:40, сверка tasks.md): задачи 1.9-1.11, 2.19-2.31,
      4.3 отмечены с доказательствами (открытых в группах 1, 2 и 4.3 нет,
      кроме 2.18 итерации 1 - на ревью тестов покрытия); мутации m19-m26
      убиты (design.md «Testing», ревью итерации 2 APPROVED).
- [x] Задачи итерации 3 (8.1-8.8, 9.1-9.14, 7.1, 7.3-7.5, 7.7, 10.1-10.4)
      Дополнение (20.12 08:35): задача 10.3 закрыта на v9 (G-R2-G-R5, сеансы
      07:16-07:55 и 08:10-08:29); из задач итерации 3 открытых нет; G-R1 -
      PASS в форме S1 на v9 (5 эпизодов, разбор журнала f1check.ps1 4/4,
      ложных FETCH_AV_STALL 0 - K24 закрыт change
      fix-cfapi-avstall-reject-after-hold). В change по-прежнему открыта
      только 5.3 (порог времени W8s1 - вопрос владельца; задача не итерации
      3).
  выполнены; красный-до зафиксирован по 9.12 и архивным прогоном int2k;
  мутации m27-m35 убиты; G-R1 — PASS в форме S1 или S2.
      Дополнение (20.12 05:40): из перечисленных задач открыта только 10.3
      (до F1: G-R4 status -> none из-за ложных событий K24); красный-до
      зафиксирован по 9.12 и архивному прогону int2k; мутации m27-m35 убиты;
      G-R1 - PASS в форме S1 (9 эпизодов, design.md I3.9).
- [x] `openspec validate fix-cfapi-whole-file-resume --strict` — без
  предупреждений о длине тел (оба тела ≤ 500 символов; ADDED — 493 после
  правки итерации 2); запускает оркестратор.
      Результат (20.12 05:05): valid; INFO о порядке зависимостей (write-cold
      -> resume) ожидаем до архивации базового change; предупреждений о длине
      тел нет.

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
- Задача 0.1 (G-R0) исполнена 20.12 с положительным исходом (раздел Group 0);
  выводы из неё перечитаны итерацией 3 (design.md O4): форма A без фантомов,
  положительный исход не переносится на форму B.
- Итерация 3: группы 7-10; после кодера (8, 9) — ревью, стенд 10.1, затем
  решение по дереву design.md I3.9; Q1-Q3 (I3.13) — владельцу до merge.
- Итерация 2 (правка дизайна по ревью 20.12): после задач кодера 1.9-1.11 и
  2.19-2.31 — повторное ревью тем же списком замечаний итерации 1 (база
  отметки; `unarmed` и прежняя отметка; пауза полос; пробелы тестов 4a-4e;
  замечания 5-8 — решения в design.md «Design Notes», D2, Execution Flow F).
- После реализации и ревью — `openspec archive fix-cfapi-whole-file-resume --yes`.
- Вопросы design.md (Open Questions O1-O3, O7, O8) — владельцу: срок
  состояния платформы; фоновая догидратация после льготного срока; порог
  интервала задач `skip`; различитель по необязательному диапазону (O7);
  первый замер без тика 250 мс (O8). O4 закрыт исходом G-R0.
