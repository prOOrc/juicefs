# Tasks: fix-cfapi-whole-file-single-read

Обозначения: `[НОВЫЙ]` — файл, тип или функция, которых в репозитории нет.
Строки — по дереву @9afb487c (worktree `feature/fix-cfapi-single-read`).
Невлитые дельты, которых эта дельта НЕ касается: `add-fetch-aggregator`,
`add-fetch-priority-lanes`, `add-explicit-hydration-high`,
`add-fetch-worker-release-antihang`, `fix-cfapi-fetch-fail-fast`,
`fix-cfapi-av-scan-stall`, `fix-cfapi-dehydrate-lazy-open`,
`fix-cfapi-cancel-key-aliasing`; дельта V2 `fix-cfapi-write-cold-placeholder`
— адресуется MODIFIED (её требования повторяются полностью). Новые `.go`-файлы
начинаются лицензионным заголовком Apache 2.0 (как
pkg/cfprovider/fetch_wholefile.go:1-18) и строками `//go:build windows` /
`// +build windows`; в новом тестовом файле пакета cfprovider — комментарий
`// mutate_test_job_number: N`. Занятые значения по grep `mutate_test_job_number:`
на момент проектирования: 1–17, 23–32, 40, 41, 50, 60, 61; change использует
70 и 71 — перед применением coder повторяет grep. Комментарии — на русском,
фигурные скобки всегда, без env-переключателей и новых флагов.

Два коммита. Коммит 1 — накопитель и порядок «после ответа» (группы 1A, 2A,
3): самостоятельная ценность (одно чтение для файлов ≤ потолка), откатывается
revert'ом независимо. Коммит 2 — конвейер (группы 1B, 2B): выполняется только
при положительном исходе X-A стенд-экспериментов (задача 0.9).

Команды проверки (общие):

```text
TAGS  = cfapionly,nosqlite,nogspt,nogateway,nowebdav
BUILD : CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .
VET   : go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...
TEST  : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/
DET   : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'WholeFile|Lane|FetchDataCallback|Hydrat|Widen|OnTheFly|FetchDiag|Broken|AVScan' -count=1 ./pkg/cfapi/ ./pkg/cfprovider/
EVT   : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'Events|Apply' -count=1 ./pkg/cfprovider/
RACE  : CGO_ENABLED=1 go test -race -gcflags=all=-d=checkptr=0 -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'WholeFile|Lane|Hydrat|Widen' -count=1 ./pkg/cfprovider/
FMT   : gofmt -l pkg/cfapi pkg/cfprovider cmd
LINT  : golangci-lint run ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...
```

`RACE` требует CGO (mingw-w64 gcc); `checkptr=0` — по прецеденту линии
(пре-существующее падение `-race` на init в `pkg/win`, change
`cfapi-ingest-read-deadline`, задача 9.1).

## Group 0. Стенд-эксперименты (оркестратор)

После закрытия текущего прогона гейтов финальной сборки. Порядок, команды и
рецепты счёта — design.md «Стенд-эксперименты». Замена бинарника, остановка
приложения и движка, исключение Defender — только оркестратор. Для каждого
шага сохраняются: вывод скрипта, кусок `--verbose`-лога от смещения до шага
до его конца, посчитанные числа.

- [ ] 0.1 **Спайк-сборка** (кодер): worktree `exp/whole-file-lane-spike` от
  @9afb487c; патч по design.md «Сборка спайка» (режимы env `AGIO_SPIKE_WF`:
  `schedule`, `schedule-observe`; запись `SPIKE_WF mode=` Debug при старте).
  В линию не вливается; переключатель и записи `SPIKE_WF` в линию не
  переносятся.
  Проверка: BUILD, VET, TEST спайк-дерева.
- [ ] 0.2 **Подготовка**: приложение и движок остановлены; `serve-manual.ps1
  -ExePath <спайк>`; `$env:JFS_ENGINE_LOG` указывает на лог; свободное место
  тома ≥ 3 × 1 ГиБ; файлы 512 и 1024 МиБ подготовлены и дегидратированы.
- [ ] 0.3 **X0 — форма GET**: режим линии; `ab-hydrate-test.ps1 -FileMiB 64`;
  `write-hang-observe.ps1 -FileMiB 64`. Фиксируется: `RANGE(off,len)` в
  `GET chunks/…` либо полный GET; счёт GET на правку V2 (ожидание 32) и на
  CLI-гидрацию (16) — калибровка рецепта.
- [ ] 0.4 **X1 — X-A, правка 256 МиБ**: режим `schedule`;
  `write-hang-observe.ps1 -FileMiB 256 -MaxSec 240`. Фиксируется: первые
  `flags=0x2` раньше `phase=completed` неявной джобы (да/нет); каденс
  `FETCH_JOB … phase=piece` неявной джобы (нет остановов, нет Warn
  watchdog/first-byte); `CANCEL_FETCH_DATA:` (`match=`); `Flush` и исход
  правки; время первого `alloc>0`; число GET на файл.
- [ ] 0.5 **X2 — X-A, seq-mmap 256 МиБ**: режим `schedule`;
  `mmap-matrix.ps1 -SizesMiB 256 -Flags 1048576 -TimeoutSec 240`. То же плюс
  `map=<ms>`/ошибка.
- [ ] 0.6 **X3 — X-B**: режим `schedule-observe`; правка 256 МиБ.
  Фиксируется `FETCH_WHOLE_FILE … waited=`: ≈ 1250 мс — STANDARD-запрос не
  блокируется; заметно больше — блокируется до ответа.
- [ ] 0.7 **X4 — X-C, читатель**: режим `schedule`;
  `mmap-matrix.ps1 -SizesMiB 256 -Flags 0 -TimeoutSec 240`. Фиксируется:
  отмены, ошибки, время против базы V2 (25.9 с), `FETCH_WHOLE_FILE … result=`.
- [ ] 0.8 **X5 — X-D, X-E, крупные**: режим `schedule`; правка 512 и 1024 МиБ;
  `mmap-matrix.ps1 -SizesMiB 1024 -Flags 1048576 -TimeoutSec 900`.
  Фиксируется: исход операции (успех / 426 / повтор запроса), время, `alloc` в
  момент исхода, отменялась ли неявная джоба после начала посадки.
- [ ] 0.9 **X6 и решение**: по логам шагов — число `fetch-phase=probe` против
  `probe-skip` на файл. Оркестратор вносит исходы в design.md (таблица
  «Исходы стенд-экспериментов») и принимает решение по design.md «Критерии
  выбора варианта»:
  - X-A положительный — группы 1B, 2B выполняются;
  - X-A отрицательный (колбэки не приходят до ответа, ответ стопорится,
    CANCEL/сбой операции) — группы 1B, 2B **снимаются**; дельта-спека
    переформулируется до архивации: снять ADDED «Конвейер задачи весь файл
    вслед за ответом» и MODIFIED «Явная гидратация веером по смежным
    поддиапазонам»; MODIFIED «Явная гидратация по требованию весь файл
    ставится после ответа» — порядок «после ответа» для всех размеров; остаток
    для файлов > потолка — вопрос владельцу (O1);
  - X-B отрицательный — задача 1B.4 выполняется в варианте «без наблюдения
    посадки», тогда X-C обязан быть положительным;
  - X-D определяет формулировку гейта 4.7.
  Затем `stop-manual.ps1`; приложение и движок возвращаются в штатный режим.

## Group 1A. Реализация — накопитель и порядок «после ответа»

- [ ] 1A.1 pkg/cfprovider/fetch_lane.go `[НОВЫЙ]`, тексты — design.md «Key
  Code Blocks»: константы `wholeFileLaneFileCap` (64 МиБ),
  `wholeFileLaneBudget` (256 МиБ); типы `wholeFileLane`, `wholeFileLanes`
  (поля `fileCap`, `budget` — значения констант в `newWholeFileLanes`, точка
  подмены в тестах), `laneFile`; функции `newWholeFileLanes`,
  `(*wholeFileLanes).open`, `.lookup`, `.drop`, `.publish`,
  `(*wholeFileLane).block`, `.retain`, `.release`, `.markRead`,
  `.producerFinished`, `.releaseThrough`, `.awaitFetched`, `finishLane`
  (метод на `wholeFileTask`, nil-safe, первый вызов выигрывает);
  `wholeFileBlockRanges` (чистая), `fetchWholeFileLaneText` (чистая),
  `(*laneFile).Pread`, `.Close`, `.ReadCause`; `Provider.openWholeFileLane`,
  `Provider.wrapLaneFile`, `Provider.dropWholeFileLane`,
  `Provider.closeWholeFileLanes`. Строка `FETCH_WHOLE_LANE` собирается только
  в `fetchWholeFileLaneText` и пишется один раз на накопитель (Info при
  `end=ok`, иначе Debug). Порядок блокировок `wholeFileLanes.mu` →
  `wholeFileLane.mu`. Файлы: pkg/cfprovider/fetch_lane.go. Проверка: BUILD, VET.
- [ ] 1A.2 pkg/cfprovider/fetch_wholefile.go: поля `wholeFileTask` — `lane`,
  `fileKey`, `pipeline`; `[НОВЫЙ]` `enqueueWholeFile(job, pipeline bool) bool`
  (дедуп по `FileID`, `select` с `default`, Debug-запись `result=drop
  reason=queue-full`, ссылка задачи на накопитель, `mode` на накопителе);
  `scheduleWholeFileHydration` — через `enqueueWholeFile(job, false)` (сигнатура
  и текст записи без изменений); `runWholeFileHydrate` (:213-232) —
  `defer t.finishLane("stopped")` после `defer p.wholeFileDone`,
  `t.finishLane("skip"|"err"|"ok")` на соответствующих выходах. Существующие
  тесты (fetch_wholefile_test.go) собираются без правок: задачи-литералы без
  накопителя — nil-safe путь. Файлы: pkg/cfprovider/fetch_wholefile.go.
  Проверка: BUILD, VET, TEST.
- [ ] 1A.3 pkg/cfprovider/fetch.go, шесть точек (тексты — design.md
  «pkg/cfprovider/fetch.go — встраивание»):
  - `serveFetchJob`, между концом блока widening (:643) и `fetchOrRead`
    (:646): `lane = p.openWholeFileLane(job)` при `sess == nil && !broken &&
    !job.Cancel.Load() && job.FileID != 0 && wholeFileRequirement(job)`,
    `defer lane.release()`;
  - после терминальной `FETCH_JOB` (:773): `lane.producerFinished()`;
  - условие постановки после `finish()` (:821-824): добавляется `!scheduled`;
  - `openFetchFile` (:1045-1054): `f = p.wrapLaneFile(job, f)`;
  - `fetchAggAnswer`, `open`-замыкание (:1097-1105): `f = p.wrapLaneFile(job, f)`;
  - `markPlaceholderBroken` (:1606-1608): `p.dropWholeFileLane(job.FileID)`.
  Док-комментарий `serveFetchJob` дополнить абзацем о накопителе. Файлы:
  pkg/cfprovider/fetch.go. Проверка: BUILD, VET, TEST.
- [ ] 1A.4 pkg/cfprovider/provider.go: поля `lanes *wholeFileLanes`,
  `openHydrateFile func(path string) (HydrateFile, error)` (рядом с полями
  V2, :115-117); в `New` (:427-465) — `lanes: newWholeFileLanes()`,
  `openHydrateFile: openLaneHydrateFile`; в `Stop` после слива `wholeFileCh`
  (:905-915) — `p.closeWholeFileLanes()`. Файлы: pkg/cfprovider/provider.go.
  Проверка: BUILD, VET, TEST.
- [ ] 1A.5 pkg/cfprovider/events_apply.go: `e.p.dropWholeFileLane(ev.GetInode())`
  рядом с каждым `e.p.fetchAgg.resetByIno(ev.GetInode())` (:734, :1038).
  Файлы: pkg/cfprovider/events_apply.go. Проверка: BUILD, VET, EVT.

## Group 1B. Реализация — конвейер (только при положительном X-A)

- [ ] 1B.1 pkg/cfprovider/fetch_wholefile.go: `[НОВЫЙ]` `errWholeFileStopped`,
  `wholeFileStopped(ctx, stop) bool`, `openLaneHydrateFile`,
  `Provider.scheduleWholeFilePipeline(job)` (через `enqueueWholeFile(job, true)`,
  переносит `job.FileKey`). Проверка: BUILD, VET.
- [ ] 1B.2 pkg/cfprovider/fetch_wholefile.go: `[НОВЫЙ]` `Provider.runWholeFilePipeline`,
  `Provider.hydrateFollowing` — текст design.md «Key Code Blocks»: один хендл
  (`p.openHydrateFile`), сессия `p.hydration.add(t.fileKey, 0, t.size,
  hydrationPortion)` и снятие, диапазоны P строго по порядку после
  `awaitFetched`, `releaseThrough(end)`, одна `HYDRATE_SUMMARY`
  (`hydrationSummaryText`), записи `FETCH_WHOLE_FILE` `result=ok|err`.
  `runWholeFileHydrate`: ветка `if t.pipeline { …; return }` (задача 1A.2).
  Проверка: BUILD, VET.
- [ ] 1B.3 pkg/cfprovider/fetch.go, `serveFetchJob`: внутри блока открытия
  накопителя — `if job.FileSize > wholeFileLaneFileCap { scheduled =
  p.scheduleWholeFilePipeline(job) }` (задача после ответа ставится только
  при `!scheduled`). Проверка: BUILD, VET, TEST.
- [ ] 1B.4 Наблюдение посадки в конвейере — по X-B: положительный —
  `wholeFileSettle` в `runWholeFilePipeline` остаётся (текст design.md);
  отрицательный — `runWholeFilePipeline` без `wholeFileSettle`: гидратация
  начинается сразу после готовности первой порции, запись `FETCH_WHOLE_FILE`
  одна — по исходу гидратации. Проверка: BUILD, VET, DET.

## Group 2A. Тесты — накопитель

pkg/cfprovider/fetch_lane_test.go `[НОВЫЙ]` (`// mutate_test_job_number: 70`).
Харнесс — newFetchTestProvider/fetchJob/wholeFileJob/widenJob/fakeStore/
logCapture/fakeClock (fetch_test.go, fetch_wholefile_test.go,
fetch_widen_test.go, placeholders_test.go, provider_test.go, ingest_test.go);
`[НОВЫЙ]` подменный backend со счётчиком байт `countingBackend` (обёртка
`*fakeFetchBackend`: `Open` возвращает файл, считывающий байты `Pread`).
Имена тестов = `Verified-by` дельта-спеки:

- [ ] 2A.1 `TestWholeFileBlockRanges` — таблица: запрос в одном блоке;
  невыровненное начало; невыровненный конец; несколько блоков; хвостовой
  короткий блок; `off >= size` → пусто; `length <= 0` → пусто.
- [ ] 2A.2 `TestWholeFileLaneSpecConstants` — литералы: 64 МиБ, 256 МиБ;
  `newWholeFileLanes` берёт их в `fileCap`/`budget`.
- [ ] 2A.3 `TestWholeFileLanePutGetEvict` — публикация и попадание; над
  потолком (`fileCap` теста) вытесняется старейший, `evicted` и `peak`
  растут, счётчик `used` реестра сходится.
- [ ] 2A.4 `TestWholeFileLaneBudgetShared` — второй накопитель не публикует
  сверх общего бюджета, первый продолжает.
- [ ] 2A.5 `TestWholeFileLaneLookupSizeMismatch` — `lookup` с другим размером
  файла → nil; с нулевым `FileID` → nil.
- [ ] 2A.6 `TestWholeFileLaneRefsAndText` — разрушение при уходе последней
  ссылки; `finishLane` срабатывает один раз; дословный текст
  `FETCH_WHOLE_LANE fileID=7 path=<путь> size=1048576 mode=after-answer store=1048576 lane=1048576 evicted=0 peak=1048576 end=ok`;
  уровень Info при `end=ok`, Debug при `end=skip`; одна строка на накопитель.
- [ ] 2A.7 `TestWholeFileLaneAwaitFetched` — ожидание префикса
  (`markRead` вразброс продвигает только непрерывную часть); освобождение по
  `producerFinished`; `false` по отмене ctx и закрытию `stop`.
- [ ] 2A.8 `TestWholeFileLaneDrop` — `drop`: блоки освобождены, `lookup` →
  nil, строка `end=reset` одна, после drop публикации не принимаются;
  `closeWholeFileLanes` — все накопители сброшены, по одной строке
  `end=stopped`, `used` реестра равен 0.
- [ ] 2A.9 `TestLaneFileServesCopyWithoutStore` — два последовательных
  задания файла (неявное, затем явное): второй ответ байт-в-байт равен
  первому, байты backend равны размеру файла, `lane=` равен размеру файла.
- [ ] 2A.10 `TestLaneFileUnalignedSplitsByBlock` — невыровненный запрос:
  `inner.Pread` вызван ровно по числу пересекаемых блоков, каждый — ровно
  блок; данные ответа байт-в-байт.
- [ ] 2A.11 `TestLaneFileReadCauseForwarded` — внутренний хендл с причиной
  `utils.ErrObjectNotFound`: ответ `StatusObjectNameNotFound`, `diag.missing`
  доходит до `markPlaceholderBroken` (счётчик вызовов растёт).
- [ ] 2A.12 `TestLaneFileTailAndEOF` — хвостовой блок короче B читается
  целиком один раз; `off >= size` → `(0, io.EOF)`.
- [ ] 2A.13 `TestFetchWholeFileAfterAnswerSingleRead` — через
  `handleFetchData`: требование ≤ потолка отвечено прежним правилом (одна
  задача после ответа, `RestartHydration` не вызывался); явная джоба того же
  файла с флагом 0x2 и `FileKey` отвечена данными, байты backend не выросли;
  `FETCH_WHOLE_LANE … mode=after-answer … end=ok`.
- [ ] 2A.14 `TestFetchWholeFileLaneNoSyncIOOnAnswerPath` — при открытом
  накопителе счётчики `StandardInfoOf`, `StatOf`, `Hydrate` не растут до
  возврата `serveFetchJob`.
- [ ] 2A.15 `TestFetchWholeFileRangedNoLane` — ranged-джоба и джоба без
  `FileSize`: накопителя нет, обёртки нет (счётчик `inner.Pread` прежний),
  ни одной `FETCH_WHOLE_LANE`.

Проверка: DET, TEST.

## Group 2B. Тесты — конвейер (только при положительном X-A)

pkg/cfprovider/fetch_wholefile_pipeline_test.go `[НОВЫЙ]`
(`// mutate_test_job_number: 71`). Потолок файла в тестах уменьшен через поля
`wholeFileLanes` (файл в 3–6 блоков B). Фикстуры: подменный `openHydrateFile`
(как `fakeHydrateOps`/`fakeHydrateOpenFile` в hydrate_cli_test.go: `Range`
с записью вызовов, блокирующий хук, ошибка), медленный backend (`fileHook` +
`onRead`).

- [ ] 2B.1 `TestFetchWholeFilePipelineScheduledAtRecognition` — задача лежит
  в `wholeFileCh` до возврата `handleFetchData` (продюсер заблокирован в
  первом `Pread`), `pipeline=true`, `fileKey` перенесён; после ответа второй
  задачи нет; очередь полна — после ответа ставится задача «после ответа».
- [ ] 2B.2 `TestFetchWholeFilePipelineFollowsAnswer` — `Range` каждого
  диапазона вызывается не раньше готовности его блоков; диапазоны строго
  последовательны, длины ≤ P; сессия `[0, S)` с блоком `hydrationPortion`
  открыта до первого `Range` и снята после последнего; байты backend равны
  размеру файла; `HYDRATE_SUMMARY … result=ok` одна; `FETCH_WHOLE_FILE …
  result=ok`; `FETCH_WHOLE_LANE … mode=pipeline … end=ok` Info.
- [ ] 2B.3 `TestFetchWholeFilePipelineReaderLanded` — (при положительном
  X-B) первый замер видит посадку → `Range` не вызывался, `FETCH_WHOLE_FILE
  … result=skip`, `FETCH_WHOLE_LANE … end=skip` Debug. При отрицательном X-B
  тест заменяется на `TestFetchWholeFilePipelineNoSettle`: `Range` первого
  диапазона вызывается без замеров `StandardInfoOf`.
- [ ] 2B.4 `TestFetchWholeFilePipelineProducerCanceled` — неявная джоба
  отменена после первого диапазона: исполнитель продолжает ranges, явные
  джобы читают недостающие блоки из backend; сумма байт backend равна размеру
  файла; `end=ok`.
- [ ] 2B.5 `TestFetchWholeFilePipelineRangeError` — ошибка `Range`:
  `FETCH_WHOLE_FILE … result=err` (Warn), `HYDRATE_SUMMARY … result=err`,
  сессия снята, хендл закрыт ровно один раз, `end=err`.
- [ ] 2B.6 `TestFetchWholeFilePipelineOpenFailure` — отказ открытия хендла:
  `Range` не вызывался, `result=err`, сессии не было.
- [ ] 2B.7 `TestFetchWholeFilePipelineStop` — `stop` закрыт в ожидании и
  внутри `Range`: ни одной записи `FETCH_WHOLE_FILE`/`HYDRATE_SUMMARY`,
  `end=stopped`, хендл закрыт.
- [ ] 2B.8 `TestFetchWholeFilePipelineSessionBlock` — явная джоба длиной P
  внутри сессии конвейера обслуживается без RESTART; джоба короче P
  расширяется RESTART'ом не дальше P; RESTART на требование «весь файл» не
  выпускается.
- [ ] 2B.9 `TestWholeFileLaneConcurrentReaders` — производитель и шесть
  явных читателей одновременно (`-race`): данные всех ответов байт-в-байт,
  байты backend не больше размера файла, `used` реестра после задач равен 0.

Проверка: DET, TEST, RACE.

## Group 3. Верификация

- [ ] 3.1 `gofmt -l pkg/cfapi pkg/cfprovider cmd` — пусто.
- [ ] 3.2 BUILD — успех.
- [ ] 3.3 VET — без замечаний.
- [ ] 3.4 TEST — зелёные; `git diff --stat -- '*_test.go'` содержит только
  новые файлы (`fetch_lane_test.go`, `fetch_wholefile_pipeline_test.go`).
- [ ] 3.5 DET — зелёные (включая `AVScan*`, `Broken*`, `Hydrat*`, `Widen*` —
  детектор, fail-fast и widening не задеты).
- [ ] 3.6 EVT — зелёные (применение событий с новыми сбросами).
- [ ] 3.7 RACE — зелёные.
- [ ] 3.8 LINT — без замечаний.
- [ ] 3.9 `grep -n "openWholeFileLane\|producerFinished\|wrapLaneFile\|dropWholeFileLane\|scheduleWholeFilePipeline" pkg/cfprovider/fetch.go`
  — вызовы: `openWholeFileLane` 1, `producerFinished` 1, `wrapLaneFile` 2
  (`openFetchFile`, `fetchAggAnswer`), `dropWholeFileLane` 1
  (`markPlaceholderBroken`), `scheduleWholeFilePipeline` 1 (при конвейере);
  `grep -n "dropWholeFileLane" pkg/cfprovider/events_apply.go` — 2;
  `grep -n "ReadCause() error" pkg/cfprovider/fetch_lane.go` — есть.
- [ ] 3.10 `grep -n "CfHydratePlaceholder\|\.Hydrate(\|StandardInfoOf\|StatOf" pkg/cfprovider/fetch_lane.go`
  — пусто (накопитель не гидратирует и не опрашивает состояние);
  `grep -n "Getenv\|SPIKE\|RestartHydration(" pkg/cfprovider/fetch_lane.go` —
  пусто; `grep -rn "SPIKE\|AGIO_SPIKE" pkg/cfprovider/ cmd/` — пусто.
- [ ] 3.11 `grep -c "FETCH_WHOLE_LANE" pkg/cfprovider/*.go` — сборка записи
  только в `fetch_lane.go`; `git diff -- pkg/cfprovider/fetch_wholefile_test.go pkg/cfprovider/avstall.go pkg/cfprovider/avstall_test.go`
  — пусто; новых `cli.*Flag` в cmd/clouddrive.go нет.
- [ ] 3.12 `git diff --stat -- cmd pkg/chunk pkg/fs pkg/vfs pkg/meta pkg/cfapi` —
  пусто; `go.mod` без `replace` и новых `require`.
- [ ] 3.13 `openspec validate fix-cfapi-whole-file-single-read --strict` — без
  ошибок и предупреждений (см. DoD: при отказе на MODIFIED требований
  невлитой дельты — сначала архивировать V2).

## Group 4. Стенд-гейты приёмки (Windows 26300, Defender исключён)

Прод-сборка линии с change под приложением (Info-лог). Замена бинарника и
рестарт — оркестратор. Порог времени `T_max(S) = max(10 с, S / 1.6 МиБ/с)`:
16 МиБ → 10 с; 64 МиБ → 40 с; 256 МиБ → 160 с; 1 ГиБ → 640 с. Критерий
однократного чтения — `store == size` в записи `FETCH_WHOLE_LANE` за окно
шага (grep Info-лога от смещения до шага). Значения `size`: 4 МиБ = 4194304,
16 МиБ = 16777216, 64 МиБ = 67108864, 256 МиБ = 268435456, 1 ГиБ = 1073741824.

- [ ] 4.1 **G0 — гейты V2 без регрессии**: `gates-wholefile.ps1` (W1, W2a,
  W2b, W3, W4, W5a, W5b, W6, H1, H2) — все PASS.
- [ ] 4.2 **G1 — правка холодного 4 МиБ** (W1): `Flush` ≤ 5 с, правка
  сохранена, `FETCH_WHOLE_FILE … result=ok`, `FETCH_WHOLE_LANE …
  mode=after-answer store=4194304 end=ok`.
- [ ] 4.3 **G2 — правка холодных 16 и 64 МиБ**: `write-hang-observe.ps1
  -FileMiB 16|64`; `Flush` ≤ `T_max(S)`, правка сохранена, `store == size`,
  `evicted=0`.
- [ ] 4.4 **G3 — seq-mmap 16 МиБ ×3 и 64 МиБ**: `mmap-matrix.ps1 -SizesMiB
  16 -Flags 1048576`, `-SizesMiB 64 -Flags 1048576 -TimeoutSec 90`; время ≤
  `T_max(S)`, без 426, `alloc == size`, `store == size`.
- [ ] 4.5 **G4 — правка холодного 256 МиБ (конвейер)**: `write-hang-observe.ps1
  -FileMiB 256 -MaxSec 300`; `Flush` ≤ `T_max(S)` без ошибки платформы;
  `FETCH_WHOLE_LANE … mode=pipeline store=268435456`; `evicted=0` — иначе
  пересмотр потолка (design.md D4, O2), не отказ гейта; `HYDRATE_SUMMARY …
  result=ok`. При снятом конвейере (0.9) — `mode=after-answer`.
- [ ] 4.6 **G5 — seq-mmap 256 МиБ (конвейер)**: `mmap-matrix.ps1 -SizesMiB
  256 -Flags 1048576 -TimeoutSec 240`; время ≤ `T_max(S)`, без 426,
  `alloc == size`, `FETCH_WHOLE_FILE … result=ok`, `HYDRATE_SUMMARY …
  result=ok`.
- [ ] 4.7 **G6 — правка холодного 1 ГиБ**: `write-hang-observe.ps1 -FileMiB
  1024 -MaxSec 900`; `store == 1073741824`. Исход операции — по X-D:
  положительный — первая попытка без ошибки платформы; отрицательный — как
  W2 V2: либо первая попытка без ошибки, либо ошибка таймаута при
  гидратированном файле (`FETCH_WHOLE_FILE … result=ok`) и успешная повторная
  правка. Spike-база V2: оценка 310 с.
- [ ] 4.8 **G7 — рабочее mmap без ложной гидратации** (W5a/W5b):
  `mmap-matrix.ps1 -SizesMiB 16,256 -Flags 0 -TimeoutSec 120`; время ≤ база +
  1 с (16 МиБ — 1.5 с, 256 МиБ — 25.9 с), ни одной записи `FETCH_WHOLE_FILE …
  result=ok|err` и `HYDRATE_SUMMARY` по файлу (в `--verbose` —
  `FETCH_WHOLE_LANE … lane=0 end=skip`).
- [ ] 4.9 **G8 — вне требования**: чтение 64 КиБ холодного 1 ГиБ —
  ranged-джобы, свободное место тома уменьшилось менее чем на четверть, ни
  одной `FETCH_WHOLE_LANE`; CLI-гидрация H1/H2 (`ab-hydrate-test.ps1`) без
  изменений; `clouddrive hash` после правки изменился (выгрузка доведена).
- [ ] 4.10 **G9 — отмена в конвейере**: закрыть редактор на правке холодного
  256 МиБ через ~10 с после старта; `FETCH_WHOLE_FILE … result=err` и
  `HYDRATE_SUMMARY … result=err` (Warn), следующая правка того же файла
  успешна, `Stop` serve — не дольше `stopWait`.
- [ ] 4.11 **G10 — нет шторма и утечки**: 100 правок холодных файлов ≤ 16 МиБ
  подряд — одна `FETCH_WHOLE_LANE` на файл, ни одной `result=drop`; рабочая
  группа serve и число горутин (`[progress] queue:`/HandleCount) через 60 с
  после последней задачи — в пределах ±10 % от замера до серии.
- [ ] 4.12 **X6-контроль** (при конвейере): один прогон правки 256 МиБ в
  `--verbose` — доля `fetch-phase=probe` среди завершившихся явных джоб; если
  проба выполняется на каждый диапазон P — зафиксировать и открыть follow-up
  (укрупнение диапазона до W), в этот change не входит.

## Definition of Done

- [ ] `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .` — успех.
- [ ] `go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...` — без замечаний.
- [ ] `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/` — зелёные.
- [ ] DET, EVT, RACE — зелёные; `gofmt -l pkg/cfapi pkg/cfprovider cmd` — пусто.
- [ ] `golangci-lint run ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...` — без замечаний.
- [ ] Существующие тесты зелёные без правок (fetch_test.go, fetch_run_test.go,
  fetch_diagnostics_test.go, fetchagg_test.go, fetch_onthefly_test.go,
  fetch_widen_test.go, fetch_lanes*_test.go, hydrate_explicit_test.go,
  fetch_broken_test.go, fetch_wholefile_test.go, avstall_test.go,
  events_apply_test.go, pkg/cfapi/*_test.go); `git diff -- '*_test.go'` —
  только новые файлы с лицензионным заголовком и `//go:build windows`.
- [ ] На пути ответа FETCH_DATA нет синхронных state-запросов при открытом
  накопителе (тест 2A.14); воркеры FETCH_DATA не вызывают
  `CfHydratePlaceholder` (3.10); детектор AV-stall не изменён (3.11);
  переключателя спайка в линии нет (3.10).
- [ ] Память: сумма удержаний накопителей ≤ `wholeFileLaneBudget`, после
  задач `used` реестра равен 0 (тесты 2A.3, 2B.9, гейт 4.11).
- [ ] Исходы стенд-экспериментов X0–X6 записаны в design.md; решение по
  конвейеру принято (0.9) и отражено в дельта-спеке; гейты G0–G10 пройдены
  на прод-сборке.
- [ ] `openspec validate fix-cfapi-whole-file-single-read --strict` — без
  ошибок и предупреждений. Дельта адресует требования невлитой дельты V2:
  если валидатор не находит их в `openspec/specs/`, сначала архивируется
  `fix-cfapi-write-cold-placeholder`; архивация этого change — строго после
  него.
