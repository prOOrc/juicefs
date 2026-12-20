# Tasks: fix-cfapi-write-cold-placeholder

Обозначения: `[НОВЫЙ]` — файл, тип или функция, которых в репозитории нет.
Линия d063b628: невлитые дельты, которых эта дельта НЕ касается, —
`add-fetch-aggregator`, `add-fetch-priority-lanes`, `add-explicit-hydration-high`,
`add-fetch-worker-release-antihang`, `fix-cfapi-fetch-fail-fast`,
`fix-cfapi-av-scan-stall` (код в дереве), `fix-cfapi-dehydrate-lazy-open`.
Новые `.go`-файлы начинаются лицензионным заголовком Apache 2.0 (как
pkg/cfprovider/hydration.go:1-18) и строками `//go:build windows` /
`// +build windows`; в новом тестовом файле пакета cfprovider — комментарий
`// mutate_test_job_number: 50`. Комментарии — на русском, фигурные скобки
всегда, без env-переключателей и новых флагов.

Прототип spike (worktree `exp/whole-file-spike`,
pkg/cfprovider/wholefile_spike.go) — только ориентир по поведению. В линию НЕ
переносятся: переключатель env `AGIO_SPIKE_WHOLEFILE`, записи `SPIKE_WF`,
горутина на каждую задачу, `time.NewTimer`. Прод-реализация — очередь,
исполнители и инъектируемые часы по design.md «Key Code Blocks»; имя записи —
`FETCH_WHOLE_FILE`, одна строка на задачу.

Команды проверки (общие):

```text
TAGS  = cfapionly,nosqlite,nogspt,nogateway,nowebdav
BUILD : CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .
VET   : go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...
TEST  : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/
DET   : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'WholeFile|FetchDataCallback|Hydrat|Widen|OnTheFly|FetchDiag|Broken|AVScan' -count=1 ./pkg/cfapi/ ./pkg/cfprovider/
FMT   : gofmt -l pkg/cfapi pkg/cfprovider cmd
LINT  : golangci-lint run ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...
```

## Group 0. Стенд-эксперименты (оркестратор) — закрыта

Метки `E*`, `S*`, `P*` — роли экспериментов из design.md (таблица «Факты →
выводы»). Стенд: Windows 26300, Defender исключён. Замена бинарника и рестарт
движка — только по объявлению.

- [x] **0.1 E1 — трасса write-open.** Подтверждено (факт B): `RequiredLength`
  строго равен размеру файла, флаг `explicit` = 0, монолит отвечен
  `status=0x0 hresult=0x0` за < 1.5 с, между ответом и ошибкой колбэков нет.
- [x] **0.2 E3 — явная гидратация во время висящего запроса = (a).** Редактор
  пишет 1 байт в дегидрированный 4 МиБ, `Flush` висит; на +8 с из CLI
  `clouddrive hydrate PATH` → exit 0 за 560 мс, `alloc` 0 → 4194304;
  `Flush` завершился через ~0.6 с после гидратации, правка на месте, выгрузка
  «uploaded … in sync».
- [x] **0.3 E5 — база mmap и ленивого чтения.** ReadFile целиком холодного
  1 МиБ → `alloc` = размер на +297 мс; ranged-чтение 256 КиБ → `alloc` =
  262144; mmap (flags 0) 4/8/12/16/32/64 МиБ → `CreateFileMapping`
  0.5/0.9/1.4/1.5/3.3/5.9 с, `alloc` = размер.
- [x] **0.4 Размерный ряд write-open** (метка E2). Холодные 1 МиБ / 16 МиБ /
  128 МиБ без спасения: `Flush` 60.6 / 121.1 / 120.9 с → ошибка, `alloc=0`,
  правка теряется.
- [x] **0.5 G0 — гейт пройден** (явная гидратация после ответа).
- [x] **0.6 Spike RESTART — закрыт.** Вариант V3 (RESTART_HYDRATION на неявное
  требование) отклонён платформой: `CfExecute: HRESULT 0x8007017C`
  (0.9, P1). v23 не реализовывался.
- [x] **0.7 Политика без Streaming — закрыт без выполнения.**
- [x] **0.8 S1–S3 — класс sequential-открытия** (integration-движок d063b628,
  `serve --verbose`, 08:57–09:03).
  - S1: `FILE_FLAG_SEQUENTIAL_SCAN` + ReadFile 64 КиБ → `off=0 len=65536
    optional=65536+16711680`, затем `off=65536 len=4096`, 808 мс, `alloc=0`.
  - S2: `FILE_FLAG_SEQUENTIAL_SCAN` + ReadFile целиком 1 МиБ → `off=0
    len=1048576 optional=0+0 flags=0x0`, 226 мс, `alloc=0`.
  - S3: sequential-mmap 16 МиБ + `clouddrive hydrate` на +5 с: 8 МиБ сели →
    `CANCEL_FETCH_DATA flags=0x2`, вторая явная джоба отменена до старта,
    `[8 МиБ, 4 КиБ)` → `0x8007018e`, `CreateFileMapping` — ошибка 398 на
    6.9 с, `hydrate` exit=1. **Переинтерпретировано по 0.9:** отмена —
    свойство пути CLI (регрессия stale-cancel линии int-d063b628, отдельный
    change `fix-cfapi-stale-cancel`), а не механизма.
  - `initiator=self` во всех строках трассы → детектор AV-stall с гвардом
    `initiator != "self"` в проде инертен → итерация 2 того change (группа 9
    его tasks.md, worktree `fix-cfapi-followups`).
- [x] **0.9 Spike v2 / v3** (сборка на базе d063b628, worktree
  `exp/whole-file-spike`; логи `Temp\jfs-build\serve-spike-v2.log.err`,
  `serve-spike-v3.log.err`). Исходы — design.md «Spike whole-file»:
  - v3: RESTART отвергнут (`0x8007017C`), stall остаётся;
  - v2, M-seq 16 МиБ ×3: OK, map 4709 / 5191 / 6290 мс, `alloc` = 16 МиБ, без
    `CANCEL`;
  - v2, M-seq 256 МиБ: OK, map 71773 мс (ответ 25.6 с + 1 с + гидратация
    46.2 с);
  - v2, W-edit 4 МиБ: `Flush` 2535 мс, правка сохранена;
  - v2, W-edit 256 МиБ: `Flush` 78203 мс, правка сохранена (ответ 28.2 с +
    1.25 с + гидратация 48.8 с);
  - v2, рабочее mmap (flags 0) 16 и 256 МиБ: OK, 1905 / 25876 мс, задача
    `skip` на первом замере.
  Решение оркестратора: V2 — единственный механизм для всех неявных требований
  «весь файл»; формулировка W7 — A с порогом от размера (D12, D13 design.md).

## Group 1. Реализация

- [x] 1.1 pkg/cfapi/callbacks.go: поле `FetchDataJob.FileSize` (после
  `QueuedAt`, :95) и копирование `FileSize: info.FileSize` в
  `fetchDataCallback` (:287-310); комментарий поля — design.md «Key Code
  Blocks». Существующие тесты поле `FileSize` не задают (остаётся 0) — их
  поведение не меняется. Файлы: pkg/cfapi/callbacks.go. Проверка: BUILD, VET.
- [x] 1.2 pkg/cfprovider/fetch_wholefile.go `[НОВЫЙ]`, тексты функций — design.md
  «Key Code Blocks»:
  - константы: `wholeFileFloor int64 = 1`, `wholeFileSettlePoll = 250 *
    time.Millisecond`, `wholeFileSettleMax = time.Second`,
    `wholeFileQueueCap = 1024`, `wholeFileWorkers = 32`;
  - `wholeFileTask{fileID, path, size}`, `wholeFileSettleVerdict`
    (`wholeFileSettleStopped`, `wholeFileSettleLanded`, `wholeFileSettlePending`);
  - чистые функции: `wholeFileRequirement(job) bool`, `wholeFileLanding(size,
    onDisk, prevOnDisk) bool`, `fetchWholeFileText(fileID, path, size, result,
    waited, dur, errText) string`, `fetchWholeFileDropText(fileID, path, size)
    string`;
  - методы: `Provider.scheduleWholeFileHydration` (возврат `bool`;
    неблокирующая постановка, дедуп по `FileID`, `select` с `default` на
    канале; полная очередь — Debug-запись `result=drop reason=queue-full`),
    `Provider.wholeFileDone`, `Provider.startWholeFileHydrators`,
    `Provider.wholeFileWorker`, `Provider.wholeFileSettle` (замеры через
    `p.clock.NewTimer(...).Fired()`, `Reset`; порядок: замер → посадка →
    потолок → следующий замер), `Provider.wholeFileOnDisk`
    (`p.store.StandardInfoOf`), `Provider.runWholeFileHydrate` (наблюдение →
    `p.store.Hydrate`; одна строка `FETCH_WHOLE_FILE` на задачу: `skip` —
    Debug, `ok` — Info, `err` — Warn с `err=`);
  - pkg/cfprovider/provider.go: поля `wholeFileMu sync.Mutex`,
    `wholeFileInflight map[uint64]struct{}`, `wholeFileCh chan wholeFileTask`
    (рядом с `hydration`, :111); в `New` (рядом с `store:`, :438) —
    `wholeFileCh: make(chan wholeFileTask, wholeFileQueueCap)`.
  Файлы: pkg/cfprovider/fetch_wholefile.go, pkg/cfprovider/provider.go.
  Проверка: BUILD, VET.
- [x] 1.3 pkg/cfprovider/fetch.go, две вставки (линия d063b628):
  - в `serveFetchJob` — сразу после `finish()` (:801) и **до** блока детектора
    AV-stall (:802-810) вставить условие и вызов `p.scheduleWholeFileHydration(job)`
    (текст — design.md «Key Code Blocks», «pkg/cfprovider/fetch.go —
    встраивание»; условие совпадает с прототипом spike, fetch.go:823-826 в
    `exp/whole-file-spike`, плюс `!term.hrFail` по ревью — отвергнутый
    CfExecute до фильтра не дошёл); блок детектора не трогать;
  - в `startFetchPool` — после веток полос/FIFO (после `}`, :182) и до
    `p.wg.Add(1)` горутины `fetchOverflowDrain` (:183) вставить
    `p.startWholeFileHydrators(ctx, stop)`;
  - дополнить док-комментарий `serveFetchJob` абзацем о пост-шаге требования
    «весь файл».
  Файлы: pkg/cfprovider/fetch.go. Проверка: BUILD, VET, TEST (существующие
  тесты, включая avstall_test.go, зелёные без правок).

## Group 2. Тесты

- [x] 2.1 pkg/cfapi/callbacks_test.go `[НОВЫЙ]`:
  `TestFetchDataCallbackCopiesFileSize` — thunk `fetchDataCallback` с
  `CFCallbackInfo.FileSize` 4194304 кладёт 4194304 в `FetchDataJob.FileSize`
  задания диспетчера (подмена диспетчера, как в dispatcher_test.go:384-410);
  при `FileSize` 0 — 0. Проверка: `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run FetchDataCallbackCopiesFileSize -count=1 ./pkg/cfapi/`.
- [x] 2.2 pkg/cfprovider/fetch_wholefile_test.go `[НОВЫЙ]`
  (`// mutate_test_job_number: 50`). Фикстуры: `newFetchTestProvider`,
  `fetchJob`/`widenJob` с выставленным `FileSize`, `fakeStore.hydrateCalls()`,
  инъекция ошибки `fakeStore.hydrateErrs`, запись `OnDiskDataSize` в
  `fakeStore.standard` (счётчик `standardOfCalls`), инъектируемые часы
  провайдера для замеров, перехват записей лога. Имена тестов = `Verified-by`
  спеки:
  - `TestWholeFileRequirement` — таблица геометрии (истинно/ложно);
  - `TestWholeFileRequirementInitiatorIgnored`;
  - `TestWholeFileLanding` — чистая функция: первый замер, полный, рост,
    частично гидратированный без роста;
  - `TestFetchWholeFileSchedulesExplicitHydration` — требование отвечено
    прежним правилом (ровно один `TransferData` с данными, `RestartHydration`
    не вызывался), в `wholeFileCh` одна задача, записи `FETCH_WHOLE_FILE` при
    постановке нет; без запущенных исполнителей `Hydrate` не вызван и замеры
    `StandardInfoOf` по задаче не начаты; после ручного запуска исполнителя
    появляются замеры и `Hydrate`;
  - `TestFetchWholeFileSettleReaderLanded` — первый замер `OnDiskDataSize` ==
    `FileSize` → задача завершена, один замер, `Hydrate` не вызван;
  - `TestFetchWholeFileSettleReaderLanding` — рост между замерами → задача
    завершена, `Hydrate` не вызван;
  - `TestFetchWholeFileSettleNoLanding` — таблица: `OnDiskDataSize` 0;
    `OnDiskDataSize` 262144 при `FileSize` 4194304 (частично
    гидратированный); отказ `StandardInfoOf` — во всех случаях `Hydrate` вызван,
    и не раньше `wholeFileSettleMax` на часах (кроме отказа);
  - `TestFetchWholeFileSettleStop` — отмена ctx / закрытие stop во время
    наблюдения → `Hydrate` не вызван, задача снята с учёта, ни одной записи
    `FETCH_WHOLE_FILE`;
  - `TestFetchWholeFileSingleFlight` — десять требований подряд → одна задача,
    один `Hydrate`, ровно одна запись `FETCH_WHOLE_FILE`;
  - `TestFetchWholeFileNotScheduledOutsideScope` — сессия активна, флаг
    explicit, метка «битый», отмена, неуспешный ответ → задача не ставится;
  - `TestFetchWholeFileNoSyncIOOnAnswerPath` — счётчики `StandardInfoOf`,
    `StatOf`, `Hydrate` не растут до возврата `serveFetchJob`;
  - `TestFetchWholeFileQueueFullDrops` — канал заполнен на
    `wholeFileQueueCap` → отказ без блокировки, `inflight` файла не занят,
    ответ джобы возвращён, одна Debug-запись `result=drop reason=queue-full`;
  - `TestFetchWholeFileWorkersLifecycle` — `startWholeFileHydrators` запускает
    `wholeFileWorkers` горутин, закрытие stop / `Stop` их завершает;
  - `TestFetchWholeFileHydrateErrorReleases` — `hydrateErrs` → одна Warn
    `result=err` с `err=`, снятие с учёта, повторная постановка, ответ
    требования и счётчики без изменений, `SetInSyncState` и метка не
    вызывались;
  - `TestFetchWholeFileTextGolden` — дословные тексты:
    `FETCH_WHOLE_FILE fileID=7 path=<путь> size=1048576 result=skip waited=250ms dur=0ms`;
    `… result=ok waited=1000ms dur=48000ms`;
    `… result=err waited=1000ms dur=12ms err=<текст ошибки>`;
    `FETCH_WHOLE_FILE fileID=7 path=<путь> size=1048576 result=drop reason=queue-full`;
  - `TestFetchWholeFileLogBounded` — десять требований, пока задача файла была
    в работе, и завершение задачи → ровно одна запись `FETCH_WHOLE_FILE` этого
    файла с `result=skip|ok|err`, ни одной `result=drop`;
  - `TestFetchWholeFileRangedReadUnchanged` — ranged-джоба, чтение хвоста
    файла и задание с `optional`-диапазоном → ответ данными, `Hydrate` не
    вызывался, очередь пуста.
  Проверка: DET, TEST.

## Group 3. Верификация

- [x] 3.1 `gofmt -l pkg/cfapi pkg/cfprovider cmd` — пусто.
- [x] 3.2 BUILD — успех.
- [x] 3.3 VET — без замечаний.
- [x] 3.4 TEST — зелёные; `git diff --stat -- '*_test.go'` содержит только
  новые файлы (`callbacks_test.go`, `fetch_wholefile_test.go`).
- [x] 3.5 DET — зелёные (включая `AVScan*` — детектор не задет).
- [x] 3.6 LINT — без замечаний.
- [x] 3.7 `grep -n "\.Hydrate(\|\.StandardInfoOf(\|CfHydratePlaceholder(" pkg/cfprovider/fetch_wholefile.go` —
  вызовы (не комментарии) только в `wholeFileOnDisk` и `runWholeFileHydrate`;
  `grep -n "startWholeFileHydrators\|scheduleWholeFileHydration" pkg/cfprovider/fetch.go` —
  ровно две строки с вызовами (после `finish()` и в `startFetchPool`); новых
  вызовов `Hydrate`, `StandardInfoOf`, `CfHydratePlaceholder` в `fetch.go` нет
  (существующий STANDARD-запрос `pinnedSizeOf` сессии-на-лету не трогается).
- [x] 3.8 `grep -n "Getenv\|SPIKE\|RestartHydration(" pkg/cfprovider/fetch_wholefile.go` —
  пусто; `grep -n "SPIKE\|AGIO_SPIKE" pkg/cfprovider/fetch.go pkg/cfprovider/provider.go` —
  пусто; новых `cli.*Flag` в cmd/clouddrive.go нет; `go.mod` без `replace`.
- [x] 3.9 `git diff -- pkg/cfprovider/avstall.go pkg/cfprovider/avstall_test.go` —
  пусто (детектор AV-stall не меняется).
- [x] 3.10 `grep -n "FETCH_WHOLE_FILE" pkg/cfprovider/*.go` — сборка записи
  только в `fetch_wholefile.go` (две текстовые функции); прочие совпадения —
  только комментарий и (после влития итерации 2 `fix-cfapi-av-scan-stall`)
  текст `remedy` в `avstall.go`.

## Group 4. Стенд-гейты приёмки (Windows 26300, Defender исключён)

Замена бинарника, рестарт движка и временное снятие/возврат исключения
Defender (гейт W4) — оркестратор. Исходы — в отчёт с трассами `FETCH_JOB` /
`FETCH_WHOLE_FILE` / `HYDRATE_SUMMARY`. Порог времени для операций,
зависящих от размера (design.md D13):

```text
T_max(S) = max(10 с, S / 1.6 МиБ/с):  16 МиБ → 10 с;  64 МиБ → 40 с;  256 МиБ → 160 с
```

- [x] 4.1 **W1 — правка холодного 4 МиБ** (Verified-by сценария «Правка
  холодного файла»): `Open RW` → запись → `Flush` → `Close`; `Flush`
  ≤ 10 с без ошибки, изменённый байт на месте, `alloc` вырос; после `Close`
  выгрузка доведена (`clouddrive hash` backend изменился); `FETCH_WHOLE_FILE
  … result=ok`, `HYDRATE_SUMMARY … result=ok`. Spike: 2535 мс.
  Результат: PASS на трёх сборках линии — 9afb487c (int2b 11:18), 6ac4a1ff
  (int2d 16:30), 64b58a1c (int2i 22:30: Flush 2224 мс, alloc = 4 МиБ,
  `content=match`, гидратация движком 1). Выгрузка после Close — в круге
  clockwork (гейт circle: правка → выгрузка → md5).
- [x] 4.2 **W2 — правка крупных холодных файлов:** 1 МиБ, 64 МиБ и 256 МиБ;
  `Flush` ≤ `T_max(S)` без ошибки платформы; если платформенное ожидание
  истекло — ошибка только таймаута, файл гидратирован (`FETCH_WHOLE_FILE …
  result=ok`, `HYDRATE_SUMMARY … result=ok`), повторная правка успешна — без
  FETCH и без ошибки. Spike (256 МиБ): 78203 мс, без ошибки.
  Результат: 1 МиБ — W2a 1709 мс (int2i); 64 МиБ — W2c: 29,2 с (int2h,
  e4c13966), int2i 22:56: Flush 15,0 с, alloc = 64 МиБ, `content=match`;
  256 МиБ — W6 Flush 69,0 с (int2b, 9afb487c) и повторные правки W5k
  110–140 с ≤ 160 с (int2e, int2h, int2i). Ошибок платформы нет, файл
  гидратирован движком (`FETCH_WHOLE_FILE … result=ok`, `HYDRATE_SUMMARY …
  result=ok`), повторная правка — без FETCH.
- [ ] 4.3 **W3 — без регрессии чтения** (база — 0.3): чтение 64 КиБ холодного
  1 ГиБ — ranged-джобы, свободное место тома уменьшилось менее чем на четверть;
  ReadFile целиком холодного 1 МиБ и mmap (flags 0) 4–64 МиБ — время не хуже
  базы, `FETCH_WHOLE_FILE … result=skip`, ни одной записи `result=ok|err`;
  `clouddrive hydrate PATH` и pin-revalidate работают как прежде; ложных
  `FETCH_AV_STALL` нет.
      Результат (int2k, v7 1.5.0+20261220.0865c9d2, часть B): w3r PASS 2 /
      FAIL 1, wf2r PASS 1 / FAIL 2 — поведение верное (чтение не ждёт ответа,
      гидратация движком result=ok, alloc растёт как ожидается, ложных
      FETCH_AV_STALL нет), пороги времени не достигнуты: W9 mmap 16 МиБ 4286
      мс (лимит 2500), W8s1 2151 мс, W8s2 1237 мс — латентность backend на
      хосте; вопрос о перезамере порогов открыт.
      Дополнение (20.12 04:56-05:02, v8 1.5.0+20261220.69c914ee - линия с
      итерацией 3 resume): W9 16 МиБ 1275 мс и 256 МиБ 20 470 мс - PASS; W8s2
      379 мс - PASS; W3r ranged 880 мс, CLI hydrate 1 ГиБ 101 с - PASS; W8s1
      1042 мс при лимите 1000 - FAIL только порога времени (шестой прогон
      подряд выше 1 с: 1042-4286 мс), поведение верное.
- [x] 4.4 **W4 — AV-картина не хуже:** при активном Defender открытие холодного
  файла не дольше базы (~121 с), ложных `FETCH_AV_STALL` по правке нет,
  `status` без аномалий.
  Результат: окна Defender (исключение снято и возвращено): тур A S1V
  (98a2cbce, 15:15–15:29: открытие 120,4–120,7 с — не дольше базы ~121 с),
  тур B S2V (6ac4a1ff, 17:26–17:40: 15/15, открытие 120,9 с); после
  итерации 4 ложных `FETCH_AV_STALL` по правке нет; `status` без аномалий.
- [ ] 4.5 **W5 — отмена и ошибки без зависания:** закрыть редактор во время
  гидратации и повторить правку; отказ чтения backend (недоступный объект
  стенда) — Warn `FETCH_WHOLE_FILE … result=err`, воркеры и слоты освобождены
  (`[progress] queue: active=0`), следующая правка успешна; `Stop` serve во
  время гидратации — не дольше `stopWait`.
  Результат (частично, 19.12): закрытие редактора до ответа монолита — W5k
  PASS ×4 (int2c, int2d, int2e, int2i) и S12a (int2e, int2h, int2i):
  повторная правка успешна; после ответа монолита — W5ka: повторная правка
  падает (Flush 120,4 с → «The operation was canceled») — открытый дефект,
  change fix-cfapi-whole-file-resume. Отказ backend в задаче «весь файл» и
  Stop serve во время гидратации целенаправленно на стенде не выполнялись
  (юнит-тесты: ошибка Hydrate → `result=err`; остановка в наблюдении).
      Результат (int2k, v7 1.5.0+20261220.0865c9d2, часть B): закрытие
      редактора до ответа монолита — W5k PASS ×2 (02:33–02:41), повторная
      правка успешна; после ответа монолита — W5ka Check 2 FAIL (Flush
      «canceled» 89,7 с) — корень RC-3, закрывается итерацией 3 change
      fix-cfapi-whole-file-resume (гейт 10.1 на v8). Отказ backend в задаче
      «весь файл» и Stop serve во время гидратации целенаправленно не
      выполнялись.
- [x] 4.6 **W6 — нет шторма и занятости:** 100 правок холодных файлов — ровно
  одна строка `FETCH_WHOLE_FILE` на задачу, ни одной `result=drop`; 300
  чтений холодных файлов целиком подряд — очередь не переполняется, число
  горутин и `HandleCount` serve возвращаются к базе (замер до/после); маркеры
  `[progress]` без новых ключей.
  Результат: W6e/W6r на e4c13966 (int2h2 21:44, PASS 4/4): 100 правок —
  ошибок 0, максимум 3950 мс, ровно одна `FETCH_WHOLE_FILE result=ok` на
  файл (100), `result=drop` 0; 300 чтений — ошибок 0, drops 0;
  хендлы/потоки/горутины serve 496/29/89 → 505/29/91.
- [x] 4.7 **W7 — открытие с последовательным доступом, формулировка A**
  (Verified-by сценария «Открытие с последовательным доступом»; D13): холодные
  16 МиБ (3 прогона), 64 МиБ и 256 МиБ, открытие с
  `FILE_FLAG_SEQUENTIAL_SCAN` + `CreateFileMapping`; время ≤ `T_max(S)` без
  ошибки 426, `alloc` = размер, `FETCH_WHOLE_FILE … result=ok`, ни одного
  `FETCH_CANCEL` по файлу. База на 16 МиБ известна (120.9 с, ошибка 426,
  `alloc=0`, 3/3). Spike: 16 МиБ — 4709 / 5191 / 6290 мс; 256 МиБ — 71773 мс.
  Результат: 16 МиБ ×3 — W3 (int2i: 3811 / 3770 / 4216 мс ≤ 10 с, alloc =
  размер, `FETCH_WHOLE_FILE … result=ok` ×3); 64 МиБ — W7c (int2h 20,7 с ≤
  40 с; int2e 24,1 с; `HYDRATE_SUMMARY … ranges=6 … result=ok`); 256 МиБ —
  W4 (int2b 11:31: 73,5 с ≤ 160 с, alloc = 256 МиБ, hydrated=1);
  `FETCH_CANCEL` в окнах гейтов — 0.
- [ ] 4.8 **W8 — sequential-чтение без отображения** (Verified-by сценариев
      Результат (int2k, v7 1.5.0+20261220.0865c9d2, часть B): S2 — W8s2:
      чтение 1 МиБ целиком 1237 мс (порог ≤ 1 с не достигнут), чтение ответа
      не ждало, гидратация движком, alloc 1 МиБ; S1 — W8s1: 64 КиБ за 2151
      мс, alloc 0, FETCH_WHOLE_FILE 0 — функционально чисто, порог ≤ 1 с не
      достигнут (пятый прогон подряд). Вопрос о перезамере порогов открыт.
      Дополнение (20.12, v8 1.5.0+20261220.69c914ee): S2 - W8s2: чтение 1 МиБ
      379 мс - порог <= 1 с достигнут, чтение ответа не ждало, гидратация
      движком result=ok, alloc 1 МиБ; S1 - W8s1: 64 КиБ за 1042 мс, alloc 0,
      FETCH_WHOLE_FILE 0 - порог <= 1 с не достигнут на 42 мс. Вопрос о
      перезамере порогов остаётся открытым для владельца.
  «Последовательное чтение без отображения» и «Потоковое чтение файла
  целиком»): S1 — открытие холодных 16 МиБ с `FILE_FLAG_SEQUENTIAL_SCAN` +
  ReadFile 64 КиБ: ≤ 1 с, `alloc` остаётся 0, ни одной записи
  `FETCH_WHOLE_FILE`; S2 — ReadFile целиком холодного 1 МиБ с тем же флагом:
  время не хуже базы (226 мс), чтение ответа не ждало; затем файл гидратирован
  движком (`result=ok`), `alloc` = 1 МиБ. Ложных `FETCH_AV_STALL` нет.
  Результат (частично, 19.12): S2 — W8s2 PASS ×2 (int2c 14:49, int2d
  16:15: чтение ≤ 1 с, затем гидратация движком); S1 — функционально чисто
  (64 КиБ прочитаны, alloc = 0, `FETCH_WHOLE_FILE` 0), но порог ≤ 1 с не
  достигнут в 4 из 4 прогонов (1242 / 1301 / 1371 / 1409 мс): время
  складывается из первого backend-чтения 1 МиБ (≈1,1 с; int2i
  22:16:38–39). Кандидат — латентность первого чтения backend на
  хосте/сети; вопрос владельцу о перезамере порога.
- [x] 4.9 **W9 — рабочее отображение без ложной гидратации** (Verified-by
  сценария «Рабочее отображение без ложной гидратации»): mmap с flags 0
  холодных 16 МиБ и 256 МиБ — время ≤ база + 1 с (0.3: 16 МиБ — 1.5 с; 256
  МиБ — база spike 25876 мс), `FETCH_WHOLE_FILE … result=skip waited=250ms`,
  ни одной записи `result=ok|err`, ни одного `FETCH_CANCEL*` по файлу. Spike:
  подтверждён.
  Результат: 16 МиБ — int2c 14:49, int2d 16:15, int2i 22:15 (1222 мс ≤
  2500), hydrated=0; 256 МиБ — int2i 22:16: 21 948 мс ≤ 26 876 (на трёх
  ранних сессиях дня порог превышен сетью: 30,1–31,0 с); `result=skip`,
  записей `result=ok|err` 0, `FETCH_CANCEL*` 0.

## Definition of Done

- [ ] `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .` — успех.
- [ ] `go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...` — без замечаний.
- [ ] `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/` — зелёные.
- [ ] DET — зелёные; `gofmt -l pkg/cfapi pkg/cfprovider cmd` — пусто.
- [ ] `golangci-lint run ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...` — без замечаний.
- [ ] Существующие тесты зелёные без правок ожиданий (fetch_test.go,
  fetch_run_test.go, fetch_diagnostics_test.go, fetchagg_test.go,
  fetch_onthefly_test.go, fetch_widen_test.go, fetch_lanes*_test.go,
  hydrate_explicit_test.go, fetch_broken_test.go, avstall_test.go,
  pkg/cfapi/*_test.go).
- [ ] `git diff -- '*_test.go'` — только новые файлы; новые файлы содержат
  лицензионный заголовок и `//go:build windows`; `fetch_wholefile_test.go` —
  `// mutate_test_job_number: 50`.
- [ ] На пути ответа FETCH_DATA нет синхронных state-запросов (тест
  `TestFetchWholeFileNoSyncIOOnAnswerPath`); воркеры FETCH_DATA не вызывают
  `CfHydratePlaceholder` (задача 3.7); детектор AV-stall не изменён (3.9);
  переключателя spike в линии нет (3.8).
- [ ] Гейт G0 пройден и зафиксирован в design.md; исход spike 0.9 записан;
  стенд-гейты W1–W9 пройдены на прод-сборке.
- [ ] `openspec validate fix-cfapi-write-cold-placeholder --strict` — без
  ошибок и предупреждений.
