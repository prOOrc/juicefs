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
1.1-1.5; `pkg/cfprovider/fetch.go` — задача 1.6;
`pkg/cfprovider/provider.go` — задачи 1.2, 1.7; `pkg/cfprovider/events_apply.go`
— задача 1.8; `pkg/cfprovider/fetch_wholefile_test.go` — задачи 2.1-2.18;
`pkg/cfprovider/fetch_wholefile_off_test.go` — задача 2.17. Файлы
`fetch_lanes.go`, `avstall.go`, `hydration.go`, `fetch_run.go`,
`fetch_diagnostics.go`, `fetch_aggregator.go`, `pkg/cfapi`, `cmd/`, `pkg/meta`,
`pkg/fs` не правятся.

Порядок для «красного-до»: задача 0.1 (стенд, до любой правки кода) →
задачи 1.1-1.3 (скелет) → группа 2 (тесты; прогон DET — красные по списку
задачи 2.18) → задачи 1.4-1.8 (встраивание) → DET зелёный.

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

- [ ] 0.1 **G-R0 — CLI-гидрация поверх продолжения**: W5ka до убийства
      редактора; после `FETCH_WHOLE_FILE … result=err` — повторная правка
      `edit-one.ps1` и, не дожидаясь её конца, CLI-гидрация того же файла.
      Зафиксировать: приходят ли явные колбэки `flags=0x2` при незавершённых
      неявных ranged-запросах того же transferKey; исход `CfHydratePlaceholder`;
      исход Flush; `alloc`. Положительный исход (Flush без ошибки, `alloc ==
      256 MiB`) — разрешение групп 1-2. Отрицательный — остановка: дизайн
      возвращается на пересмотр (design.md, риск R1, O2, O4), в задаче
      пишется результат. Не выполнялся — отметить с причиной.

## Group 1. Код (design.md «Эскизы кода», решения D1-D9)

- [ ] 1.1 `pkg/cfprovider/fetch_wholefile.go` — в существующий блок `const`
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
- [ ] 1.2 `pkg/cfprovider/fetch_wholefile.go` — методы
      `armWholeFileInterrupted(t wholeFileTask)`,
      `clearWholeFileInterrupted(fileID uint64)`,
      `wholeFileInterruptedLive(fileID uint64, size int64) (wholeFileInterrupt, bool)`
      `[НОВЫЙ]` с комментарием (design.md D2, D4; тела — как в эскизе, но
      из `runWholeFileHydrate` пока не вызываются). `pkg/cfprovider/provider.go`
      — поле `wholeFileInterrupted map[uint64]wholeFileInterrupt` `[НОВЫЙ]`
      рядом с полями V2 (:115-117), с комментарием (под `wholeFileMu`, nil —
      отметок нет; создаётся лениво, как `wholeFileInflight`). `New` не
      правится. Проверка: BUILD, VET.
- [ ] 1.3 `pkg/cfprovider/fetch_wholefile.go` — из тела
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
- [ ] 1.4 `pkg/cfprovider/fetch_wholefile.go` — `runWholeFileHydrate`
      (:237-247): в ветви отказа после `noteAVScanHydrateFailed` — при
      `avScanHydrateAborted(err)` явный `p.wholeFileDone(t.fileID)` (отложенный
      идемпотентен) и `p.armWholeFileInterrupted(t)`; после успешного `Hydrate`
      — `p.clearWholeFileInterrupted(t.fileID)` до записи `result=ok`
      (design.md D2, D4). Порядок записей `result=err` → `av-stall: …` →
      `event=armed` не менять. Проверка: BUILD, VET, DET (2.4, 2.5, 2.11).
- [ ] 1.5 `pkg/cfprovider/fetch_wholefile.go` — `wholeFileSettle`
      (:180-205): после успешного замера — при `t.resume && waited == 0`
      ветка `wholeFileResumeLanded(onDisk, t.onDiskBase)` → `Landed`; иначе
      действующее `wholeFileLanding` (design.md D3). Для задач без `resume`
      тело дословно прежнее. Проверка: BUILD, VET, DET (2.7, 2.8).
- [ ] 1.6 `pkg/cfprovider/fetch.go` — `serveFetchJob` (:856-866): условие
      V2 переписать по эскизу design.md — общие гварды, затем
      `if wholeFileRequirement(job) { scheduleWholeFileHydration } else if
      wholeFileResumeJob(job) { if m, live := p.wholeFileInterruptedLive(…);
      live { p.scheduleWholeFileResume(job, m) } }`; комментарий блока
      дополнить (design.md D1). Никаких других изменений в `serveFetchJob`.
      Проверка: BUILD, VET, DET (2.6, 2.9, 2.10), RACE.
- [ ] 1.7 `pkg/cfprovider/provider.go` — `Stop`, секция `wholeFileMu`
      (:911-921): после `p.wholeFileInflight = nil` —
      `p.wholeFileInterrupted = nil`; комментарий блока дополнить одним
      предложением. Проверка: BUILD, VET, DET (2.14), RACE.
- [ ] 1.8 `pkg/cfprovider/events_apply.go` — после блока `resetByIno` в каждой
      из двух точек (:733-735 и :1039-1041), вне условия `fetchAgg != nil`:
      `e.p.clearWholeFileInterrupted(ev.GetInode())` с комментарием (design.md
      D4). Проверка: BUILD, VET, TEST (`TestFetch*Event*`, `TestIngest*` — без
      правок), задача 3.3.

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

- [ ] 2.1 `pkg/cfprovider/fetch_wholefile_test.go`:
      `TestWholeFileResumeSpecConstants` — литерал
      `wholeFileResumeTTL == 10*time.Minute`; золотые строки трёх записей
      `FETCH_WHOLE_RESUME` (`event=armed`, `event=trigger`, `event=unarmed
      reason=measure-failed`); ни одна не содержит `FETCH_AV_STALL`,
      `[progress]`, `fetch-watchdog`, `fetch-first-byte`. Проверка: DET.
- [ ] 2.2 Тот же файл: `TestWholeFileResumeJob` — таблица предиката
      (design.md «Testing»): три истинных случая (ranged-джоба продолжения
      `off=53129216 len=36347904 FileSize=268435456`, чтение хвоста, `off=0
      len=65536 FileSize=1<<30`), четыре ложных (требование `[0, FileSize)`,
      флаг `0x2`, `FileSize=0`, `FileID=0`). Проверка: DET.
- [ ] 2.3 Тот же файл: `TestWholeFileResumeLanded` — таблица: (`base`,
      `base`) → false; (`base+65536`, `base`) → true; (`base−1`, `base`) →
      true; (`size`, `base`) → true. Проверка: DET.
- [ ] 2.4 Тот же файл: `TestFetchWholeFileInterruptedMarkArmed` — задача V2
      файла 101, `p.store = &resumeStore{…, onDisk: 262144, err: <код отмены>}`;
      после завершения: `wholeFileInterruptedLive(101, size)` → true,
      `onDisk == 262144`, `size == size`; Debug `… fileID=101 … onDisk=262144
      event=armed` ×1 уровня Debug; `wholeFileInflightHolds(101) == false`;
      Debug `av-stall: whole-file hydration canceled, event suppressed` ×1.
      Проверка: DET, RACE.
- [ ] 2.5 Тот же файл: `TestFetchWholeFileInterruptedNotArmed` — (а) отказ
      без кода отмены → отметки и записей `FETCH_WHOLE_RESUME` нет; (б) код
      отмены + `failStandard` → отметки нет, Debug `event=unarmed
      reason=measure-failed` ×1; (в) `stop` закрыт в наблюдении → `Hydrate` не
      вызван, отметки нет. Проверка: DET, RACE.
- [ ] 2.6 Тот же файл: `TestFetchWholeFileResumeTriggeredByRangedAnswer` —
      отметка (база 65536) через прерванную задачу; снимок счётчика
      STANDARD-запросов; ranged-задание файла 102 (`RequiredOffset`/
      `RequiredLength` — поддиапазон) через `handleFetchData`: один успешный
      ответ с данными, счётчик не вырос, в `wholeFileCh` одна задача
      (`resume == true`, `onDiskBase == 65536`, `size == size`), Debug
      `event=trigger` ×1; задача в исполнителе: пять тиков с `onDisk == 65536`
      → `Hydrate` ×1, Info `result=ok` ×1 с `waited=1000ms`; после — отметки
      нет. Проверка: DET, RACE.
- [ ] 2.7 Тот же файл: `TestFetchWholeFileResumeReaderLandedSkip` — база
      65536; перед ranged-ответом `wholeFileOnDiskSet(…, 131072)`; задача
      продолжения: первый тик → Debug `result=skip` ×1 с `waited=250ms`,
      `Hydrate` ×0, замеров 1; отметка жива; второй ranged-ответ → новая
      задача → снова `skip`. Проверка: DET, RACE.
- [ ] 2.8 Тот же файл: `TestFetchWholeFileResumeDehydratedSkip` — база
      65536, `wholeFileOnDiskSet(…, 0)`; задача продолжения → `skip` на первом
      замере, `Hydrate` ×0. Проверка: DET.
- [ ] 2.9 Тот же файл: `TestFetchWholeFileResumeNotTriggered` — по
      design.md «Testing»: explicit-флаг, отвергнутый ответ (`transferFailStore`),
      отменённое задание, метка «битый», иной `FileSize` (отметка снята),
      истёкший срок, без отметки → задач 0; отдельно требование `[0, FileSize)`
      при живой отметке → одна задача с `resume == false`. Проверка: DET.
- [ ] 2.10 Тот же файл: `TestFetchWholeFileResumeSingleFlight` — задача
      продолжения в работе → три ranged-ответа → задач 0, `event=trigger` ×1;
      после `skip` → ranged-ответ ставит новую. Проверка: DET, RACE.
- [ ] 2.11 Тот же файл: `TestFetchWholeFileResumeOutcomeRearmed` —
      продолжение с отказом по коду отмены (`onDisk: 327680`) → отметка
      перевставлена (`onDisk == 327680`, `event=armed` ×2 всего); второе
      продолжение с `errFake` → Warn `result=err`, отметки нет, `event=armed`
      по-прежнему 2. Проверка: DET, RACE.
- [ ] 2.12 Тот же файл: `TestFetchWholeFileResumeMarkTTL` — отметка в `t0`;
      `fc.advance(wholeFileResumeTTL − 1нс)` → жива; `fc.advance(1нс)` →
      `wholeFileInterruptedLive` false, записи нет; ranged-ответ → задач 0.
      Проверка: DET.
- [ ] 2.13 Тот же файл: `TestFetchWholeFileResumeForgetOnEvent` — отметка →
      `p.clearWholeFileInterrupted(101)` → отметки нет; посторонний `FileID` не
      затронут. Проверка: DET.
- [ ] 2.14 Тот же файл: `TestFetchWholeFileStopClearsResumeMarks` — по образцу
      `TestFetchWholeFileStopDrainsQueue` (:858-950): отметка → `Stop` →
      `p.wholeFileInterrupted == nil`. Проверка: DET, RACE.
- [ ] 2.15 Тот же файл: `TestFetchWholeFileResumeNoAVScanEvent` —
      `t.Cleanup(p.avScan.stopLanding)`; монолит через `handleFetchData`;
      задача V2 прервана (код отмены) → `seen`/`land` файла сняты; продолжение
      → `Hydrate` с `errFake` → Warn `result=err`, `FETCH_AV_STALL` ×0,
      `avScanSnapshotForTest().Events == 0`. Проверка: DET, RACE.
- [ ] 2.16 Тот же файл: `TestFetchWholeFileResumeKeepsLaneBackoff` —
      `WithFetchLanes(true, "")`, `lanes := p.newFetchLanesIfEnabled()`,
      `p.fetchLanesPtr.Store(lanes)`; два `noteOutcome(id, fetchOutcomeAbandoned)`
      → `attempts == 2`; ranged-ответ с отметкой → задача поставлена, запись
      `backoff[id]` (`attempts`, `until`) не изменилась; явная джоба файла
      (`admit(…, true)`) удержана до `until` (`assertBlockedAcquire`), взята
      после. Проверка: DET, RACE.
- [ ] 2.17 `pkg/cfprovider/fetch_wholefile_off_test.go` (тег `nowholefile`):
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

## Group 3. Сверка

- [ ] 3.1 `git diff 2c26169c --stat -- pkg/ cmd/` — изменены только:
      `pkg/cfprovider/fetch_wholefile.go`, `pkg/cfprovider/fetch.go`,
      `pkg/cfprovider/provider.go`, `pkg/cfprovider/events_apply.go`,
      `pkg/cfprovider/fetch_wholefile_test.go`,
      `pkg/cfprovider/fetch_wholefile_off_test.go`.
- [ ] 3.2 `git diff 2c26169c -- pkg/cfprovider/fetch_lanes.go pkg/cfprovider/avstall.go pkg/cfprovider/hydration.go pkg/cfprovider/fetch_run.go pkg/cfprovider/fetch_diagnostics.go pkg/cfprovider/fetch_aggregator.go pkg/cfapi/ pkg/meta pkg/fs cmd/ go.mod go.sum openspec/specs/`
      — пусто.
- [ ] 3.3 `grep -n "clearWholeFileInterrupted" pkg/cfprovider/*.go` —
      определение в `fetch_wholefile.go`; вызовы: `runWholeFileHydrate` (1),
      `events_apply.go` (ровно 2 — после блоков `resetByIno`), тесты.
      `grep -rn "armWholeFileInterrupted\|wholeFileInterruptedLive\|scheduleWholeFileResume\|enqueueWholeFileTask" pkg/`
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
      «Stand Gates» и Open Questions O1-O4.

## Group 4. Runbook и документация

Решение: новая страница не нужна — единственный agio-drive runbook по
прерванным гидратациям — `docs/en/deployment/agio-drive-antivirus-exclusion.md`;
его раздел Limits уже описывает прерванную потребителем гидратацию (два
пункта). Туда — один пункт после них (AGENTS.md: «user-facing changes update
the docs»).

- [ ] 4.1 `docs/en/deployment/agio-drive-antivirus-exclusion.md`, раздел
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
      `event=trigger`; `queue wait 0s` для четырёх ranged-джоб; третьей серии
      ranged-запросов нет; `CANCEL_FETCH_DATA … class=timeout` по transferKey
      файла — 0; `FETCH_RESTART` — 0.
- [ ] 5.2 **G-R2 — W5k** (`-Only W5k`): оба Check — PASS, как прежде;
      `FETCH_WHOLE_RESUME` по файлу — 0.
- [ ] 5.3 **G-R3 — пути V2** (`-Only W2c,W7c,W8s1,W8s2,W9,W3r`; W2s — при
      окне стенда): критерии без изменений; `FETCH_WHOLE_RESUME` по файлам
      гейтов — 0.
- [ ] 5.4 **G-R4 — S12a/S12b/S12p**: критерии без изменений; ложных
      `FETCH_AV_STALL` нет; по удалённому файлу после события нет `event=trigger`.
- [ ] 5.5 **G-R5 — pinmix (G-R7), S11**: критерии без изменений; записей
      `FETCH_WHOLE_RESUME` нет.
- [ ] 5.6 **G-R6 — W5ka-read** (новый): чтение 64 КиБ чужим процессом после
      `event=armed` — `event=trigger` ≥ 1, `result=skip`, без `result=ok|err`;
      повторная правка — как G-R1.
- [ ] 5.7 **G-R7 — W5ka-mmap** (новый): рабочее mmap файла с отметкой — без
      гидратации движком, время ≤ база + 1 с.
- [ ] 5.8 **G-R8 — W5ka-late** (новый): повторная правка через 3 и 15 минут
      после `event=armed`; результат — в design.md O1 (срок отметки).
- [ ] 5.9 **G-R9** (опционально): повторное убийство редактора во время
      гидратации продолжения — `event=armed` ×2, третья правка успешна. Не
      выполнялся — отметить с причиной.
- [ ] 5.10 Серверный сценарий 17.12 (permanently зависшие meta-Read) — «НЕ
      ВЫПОЛНЯЛСЯ: на стенде невоспроизводим»; неизменность закреплена якорем
      2.16 и прежними тестами серии. Записать в design.md «Stand Gates».
- [ ] 5.11 Результаты гейтов — в tasks.md (этот раздел) и design.md «Stand
      Gates»; исход G-R8 — в Open Questions O1.

## Definition of Done

- [ ] `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .` — успех (сборка с `,nowholefile` — тоже).
- [ ] `go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...` — без замечаний.
- [ ] `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/` — зелёные.
- [ ] DET, RACE и OFF — зелёные; красный-до зафиксирован по задаче 2.18.
- [ ] `gofmt -l` по шести изменённым `.go`-файлам — пусто.
- [ ] `golangci-lint run --build-tags cfapionly,nosqlite,nogspt,nogateway,nowebdav --new-from-rev=2c26169c ./pkg/cfapi/... ./pkg/cfprovider/...` — без новых замечаний по диффу change.
- [ ] Существующие тесты зелёные без правки ожиданий: `TestWholeFile*`,
      `TestFetchWholeFile*`, `TestFetchWholeFileTextGolden`,
      `fetch_wholefile_off_test.go`, `fetch_wholefile_on_test.go`,
      `TestFetchLanesBackoff*`, `TestServeFetchJobNotifiesAVScan`,
      `TestAVScan*`.
- [ ] Задачи 3.1-3.4 (сверка границ и grep-критерии) выполнены.
- [ ] `openspec validate fix-cfapi-whole-file-resume --strict` — без
  предупреждений о длине тел (оба тела ≤ 500 символов); запускает
  оркестратор.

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
- Задача 0.1 (G-R0) — до правки кода: отрицательный исход останавливает
  реализацию.
- После реализации и ревью — `openspec archive fix-cfapi-whole-file-resume --yes`.
- Вопросы design.md (Open Questions O1-O6) — владельцу: срок состояния
  платформы; фоновая догидратация после льготного срока; порог интервала задач
  `skip`; исход G-R0.
