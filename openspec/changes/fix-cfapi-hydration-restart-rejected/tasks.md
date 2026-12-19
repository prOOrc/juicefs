# Tasks: fix-cfapi-hydration-restart-rejected

Обозначения: `[НОВЫЙ]` — файл, тип или функция, которых в репозитории нет.
Строки — по дереву `98a2cbce`. Новый `.go`-файл начинается лицензионным
заголовком Apache 2.0 (как pkg/cfprovider/dehydrate.go:1-18) и строками
`//go:build windows` / `// +build windows`; в новом тестовом файле — комментарий
`// mutate_test_job_number: 65` (занятые значения — grep-ом по
`mutate_test_job_number:`: 1–17, 23–32, 40, 41, 50, 60–64). Комментарии — на
русском, как вокруг; фигурные скобки всегда.

Коммиты: код и тесты — ОДИН коммит (группы 1–3), откатывается revert'ом;
артефакты change — отдельный. Владение файлами (для параллельных
исполнителей): `pkg/cfprovider/hydration.go` — задачи 1.1–1.4;
`pkg/cfprovider/fetch_diagnostics.go` — задача 1.5; `pkg/cfprovider/fetch.go`
— задача 1.6; `pkg/cfprovider/placeholders_test.go` — задача 1.7;
`pkg/cfprovider/fetch_restart_rejected_test.go` — группа 2; правки
существующих тестов — группа 3. Файлы `fetch_run.go`, `fetch_lanes.go`,
`avstall.go`, `fetch_wholefile*.go`, `fetch_aggregator.go`, `pkg/cfapi` не
правятся.

Команды проверки (общие):

```text
BUILD : CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .
VET   : go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...
TEST  : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/
DET   : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'FetchWiden|FetchOnTheFly|FetchRestart|Hydrat|SessionDelivery|FetchBroken|FetchOutcome|WholeFile|FetchAggResetOnSession' -count=1 ./pkg/cfprovider/
RACE  : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -race -run 'FetchRestartRejected|FetchExplicitSession|HydrationSessionWidening|FetchOnTheFly|FetchWiden' -count=1 ./pkg/cfprovider/
LINT  : golangci-lint run --build-tags cfapionly,nosqlite,nogspt,nogateway,nowebdav --new-from-rev=<база change> ./pkg/cfprovider/...
```

## Group 1. Код (design.md «Эскизы кода», решения D1–D6)

- [x] 1.1 `pkg/cfprovider/hydration.go` — `hydrationSession.widening` (:134-150):
      в guard первой строкой добавить `!s.onTheFly ||` (перед `!s.effective`);
      комментарий функции переписать: widening — только сессия-на-лету;
      сессия потока `osStore.Hydrate` не расширяет никогда (поддиапазоны
      выбрал движок, RESTART платформа отвергает — 0x8007017c, стенд 19.12).
      Остальное тело без изменений. Проверка: BUILD, VET, DET
      (`TestHydrationSessionWideningOnlyOnTheFly` после 2.2).
- [x] 1.2 `pkg/cfprovider/hydration.go` — новый метод `hydrationSession.wideningOff(reason string)`
      `[НОВЫЙ]` (под `mu`; `effective = false`, если было `true`; Debug
      `hydration session [%d,%d): widening disabled: %s`); в
      `hydrationRegistry.add` (:217-223) до добавления сессии — обход
      `r.sessions[fileKey]`: для сессий-на-лету (`cur.isOnTheFly()`),
      перекрытых диапазоном `[start, end)` (`cur.start < end && start < cur.end`),
      вызвать `cur.wideningOff(fmt.Sprintf("overlapped by explicit hydration
      session [%d,%d)", start, end))`. Комментарий `add` дополнить правилом и
      порядком блокировок (mu реестра → mu сессии). Проверка: BUILD, VET, DET
      (`TestFetchExplicitSessionDisablesOnTheFlyWidening` после 2.3).
- [x] 1.3 `pkg/cfprovider/hydration.go` — `hydrationSession.summaryState`
      (:163-167): для сессии не-на-лету возвращать `"na"`; комментарий
      дополнить значением `na`. `wideningStateOf` не трогать. Проверка: BUILD,
      VET, DET (`TestHydrationSummaryLog` после 3.4).
- [x] 1.4 `pkg/cfprovider/hydration.go` — только комментарии: заголовок пакета
      (:20-33: «мелкие FETCH_DATA сессии расширяются … с guard'ами» → widening
      только сессий-на-лету), `hydrationSession` (:76-80), `Hydrate`
      (:350-364: «Сессия widening'а регистрируется ДО вызовов и снимается
      после (fetch'и сессии расширяются RESTART_HYDRATION, см. fetch.go)» →
      «Сессия регистрируется … её джобы доставляются порциями, widening
      неприменим»). Кода не касается. Проверка: `git diff` — только строки
      комментариев; BUILD, VET.
- [x] 1.5 `pkg/cfprovider/fetch_diagnostics.go` — чистая функция
      `fetchRestartRejectedText(job *cfapi.FetchDataJob, block int64, hresult uint32, hrKnown bool) string`
      `[НОВЫЙ]` рядом с `fetchRestartText` (:232-235): текст
      `FETCH_RESTART_REJECTED fileID=%d xfer=%s off=%d len=%d block=%d hresult=%s`
      (`hresult` — `%#x` кода либо `na`); `fetchXferOf` для `xfer`. Проверка:
      BUILD, VET, DET.
- [x] 1.6 `pkg/cfprovider/fetch.go` — ветка RESTART в `serveFetchJob` (:603-643):
      после `p.store.RestartHydration` (:613) при `rerr == nil` — прежний путь
      принятого рестарта (терминал `phase=restarted`, `noteFetchOutcome`,
      `watchOnTheFlyPin`, `return nil`); при `rerr != nil` вместо
      `hydrateFailed.Add(1)`, терминала с `hrFail` и `return nil` (:615-641):
      `sess.wideningOff(fmt.Sprintf("restart rejected off=%d len=%d", …))`;
      `logger.Warnf("%s", fetchRestartRejectedText(job, n, hr, hrKnown))`;
      `phase.Store("read")`; Debug `fetch %s: fetch-phase=restart-rejected
      off=%d len=%d: serving data`; `run.arm(run.limitOf())` — и выход из
      widening-блока в общий путь обслуживания (без `return`). Комментарий
      блока сессии (:571-578) и комментарий ветки отказа переписать (эскиз —
      design.md). Удаляемую строку Warn `restart hydration failed` не
      сохранять. Проверка: BUILD, VET, TEST.
- [x] 1.7 `pkg/cfprovider/placeholders_test.go` — в `fakeStore` (:79-127) поле
      `restartErr error` с комментарием; `RestartHydration` (:256-267)
      возвращает `f.restartErr` вместо `nil`. Существующие тесты
      (`restartErr` не задан) без изменений. Проверка: BUILD, TEST.
- [x] 1.8 (добавлена решением оркестратора по O3 design.md) — только
      комментарии: устаревшие формулировки «сессия widening'а» вне change —
      `pkg/cfprovider/fetch_wholefile.go` (заголовок пакета, комментарий
      `runWholeFileHydrate`), `pkg/cfprovider/placeholders.go` (комментарий
      `Hydrate` интерфейса, `osStore` — заголовок и поле `sessions`),
      `pkg/cfprovider/events_apply.go` (резерв Pinned). Кода не касается.
      Проверка: `git diff` — только строки комментариев; BUILD, VET.

## Group 2. Новые тесты (детали — design.md «Testing»)

- [x] 2.1 Создать `pkg/cfprovider/fetch_restart_rejected_test.go` `[НОВЫЙ]`
      (`// mutate_test_job_number: 65`):
      `TestFetchExplicitSessionSmallJobServedWithoutRestart` — сессия
      `p.hydration.add(fileKey, 0, 64<<20, hydrationBlock)` (как
      `osStore.Hydrate`), explicit-джобы (`Flags |= CallbackFetchDataFlagExplicitHydration`,
      backend 24 МиБ): таблица «поддиапазон 64 МиБ/F» — off 0 и 11182080, len
      11182080: 0 RESTART, две порции `[off, off+8388608)` и
      `[off+8388608, off+11182080)` с данными байт-в-байт; «поддиапазон
      48 МиБ/F» — off 8388608, len 8388608 (сессия [0, 48 МиБ)): один
      `TRANSFER_DATA` (монолит, len == P); терминал `FETCH_JOB … session=on
      explicit=1 phase=completed … hresult=0x0` (`diagHook`), записей
      `phase=restarted` нет; `hydrateDone` по числу джоб, `hydrateFailed=0`,
      `p.bufs.Busy()==0`. Проверка: DET.
- [x] 2.2 Тот же файл: `TestHydrationSessionWideningOnlyOnTheFly` — реестр
      `newHydrationRegistry()`: сессия `add` — `widening(0, 4096)` и
      `widening(11182080, 11182080)` → `(false, 0)`, `summaryState` →
      `restarts=0`, `na`; сессия `addOnTheFly` того же диапазона —
      `widening(0, 4096)` → `(true, hydrationBlock)`, `summaryState` → `on`;
      `wideningOff` на уже отключённой — no-op. Проверка: DET.
- [x] 2.3 Тот же файл: `TestFetchExplicitSessionDisablesOnTheFlyWidening` —
      файл в backend и индексе (12 МиБ), `captureOnTheFlyLog`; реестр:
      `otf := p.hydration.addOnTheFly(fileKey, 0, 64<<20, hydrationBlock)`,
      затем `p.hydration.add(fileKey, 0, 64<<20, hydrationBlock)`; у `otf`
      `widening(0, 4096)` → false, `summaryState` → `off`; explicit-джоба
      `[0, +11182080)`: `restartCalls` пуст, порции с данными ровно
      диапазона; `waitFor(hook.count(onTheFlyToken) == 1)` (pin-наблюдатель
      сессии-на-лету). Проверка: DET, RACE.
- [x] 2.4 Тот же файл: `TestFetchRestartRejectedServesData` —
      `onTheFlyFile(…, PinStatePinned)`, `p.hydration.addOnTheFly(fileKey, 0,
      size, hydrationBlock)`, `store.restartErr = &cfapi.HRESULTError{Call:
      "CfExecute", Code: cfapi.HRESULT(-2147024516)}`; хук лога — один
      `captureOnTheFlyLog` (уровень Debug: видны и Debug-терминал, и Warn);
      джоба 4096 на off 0:
      `restartCalls` — 1 (flags NONE); `transferCalls` — 1: SUCCESS, off 0,
      len 4096, данные байт-в-байт; `hook.countWarn("FETCH_RESTART_REJECTED")
      == 1` и строка содержит `off=0 len=4096 block=33554432
      hresult=0x8007017c`; терминал `FETCH_JOB … phase=completed … status=0x0
      respLen=4096 hresult=0x0` (Debug), `phase=restarted` нет;
      `hydrateDone=1`, `hydrateFailed=0`; `hook.count("worker released")==0`,
      `hook.count("fetch-first-byte")==0`; `handleFetchData` = nil;
      `waitFor(… onTheFlyToken == 1)`. Проверка: DET, RACE.
- [x] 2.5 Тот же файл: `TestFetchRestartRejectedDisablesWideningAndKeepsServing` —
      продолжение 2.4: джоба 4096 на off 4096 — `restartCalls` по-прежнему 1,
      ответ `[4096, 8192)` с данными; `summaryState` сессии → `off`;
      `waitFor(… onTheFlyToken == 2)`. Проверка: DET, RACE.
- [x] 2.6 Тот же файл: `TestFetchRestartRejectedRearmsFirstByteClock` —
      `p.WithFetchFirstByteTimeout(50 * time.Millisecond)`, `p.fbackend =
      &stalledFetchBackend{inner: backend, release: make(chan struct{})}`
      (fetch_test.go:1211), отказ RESTART как в 2.4; джоба 4096 на off 0:
      `handleFetchData` = `errFetchAbandoned`; `transferCalls` — 1: статус
      `StatusCloudFileRequestCanceled`, off 0, len 4096, без данных;
      `hook.count("fetch-first-byte") == 1`; терминал `FETCH_JOB … phase=canceled
      cause=watchdog`; `FETCH_RESTART_REJECTED` — 1; `close(release)` в
      cleanup; `waitFor(… onTheFlyToken == 1)`. Проверка: DET, RACE.
- [x] 2.7 Тот же файл: `TestFetchRestartRejectedLaneOutcomeFollowsFinalAnswer` —
      подтесты (полосы: `p.WithFetchLanes(true, "")`, `lanes :=
      p.newFetchLanesIfEnabled()`, `p.fetchLanesPtr.Store(lanes)` —
      fetch_run_test.go:775-777): (а) отказ RESTART, успешный
      `TRANSFER_DATA` — записи `lanes.backoff[fileID]` нет (под `lanes.mu`);
      (б) отказ RESTART + `transferFailStore` (fetch_wholefile_test.go:186) —
      одна попытка `TRANSFER_DATA`, запись `lanes.backoff[fileID]` есть,
      терминал несёт `hresult` отказа (Warn). Оба — с ожиданием
      pin-наблюдателя. Проверка: DET, RACE.
- [x] 2.8 Красный-до/зелёный-после: на дереве до задач группы 1 (с задачей
      1.7 и методом `wideningOff` из 1.2 — он нужен компиляции тестов и не
      маскирует ассерты) прогон DET — красные по причинам design.md
      «Testing»: 2.1 (`RESTART'ов = 2, ожидается 0`), 2.2 (`widening … =
      (true,33554432), ожидается (false,0)`), 2.3 (`widening сессии-на-лету
      прошёл после открытия перекрывающей сессии`), 2.4 (`ответов = 0,
      ожидается один SUCCESS`), 2.5 (`RESTART'ов = 2, ожидается 1`), 2.6
      (`err = <nil>, ожидается errFetchAbandoned`), 2.7(а) (`ответов = 0` —
      падение до проверки паузы); после группы 1 — все зелёные (детали — в
      отчёте задачи).

## Group 3. Правка существующих тестов (сессии widening-сценариев — на-лету)

Правило: сессия widening-сценария — `p.hydration.addOnTheFly(fileKey, 0, end,
hydrationBlock)`; в тестах с провайдером — `captureOnTheFlyLog(t)` и в конце
`waitFor(t, func() bool { return hook.count(onTheFlyToken) == <число
сессионных терминалов> })`. Ожидания ответов (`restartCalls`,
`transferCalls`, данные) не меняются.

- [x] 3.1 `pkg/cfprovider/fetch_widen_test.go`:
      `TestFetchWideningDecision` (:62), `TestFetchWideningTailAndLarge`
      (:116), `TestFetchWideningOnePerOffset` (:159), `TestFetchWideningCanceledJob`
      (:187) — `add` → `addOnTheFly`, лог-хук и ожидание наблюдателя;
      комментарий файла (:20-27) дополнить: widening — только сессии-на-лету
      (change fix-cfapi-hydration-restart-rejected).
      `TestFetchWideningIneffectiveGuard` (:218, :239) и `TestFetchWideningBudget`
      (:254) — сессии `newHydrationRegistry().addOnTheFly(1, 0, <диапазон>,
      hydrationBlock)` вместо `newHydrationSession`. Проверка: DET.
- [x] 3.2 `pkg/cfprovider/fetch_run_test.go`: `TestFetchRestartStopsProgressClock`
      (:870) — `add` → `addOnTheFly`, `captureOnTheFlyLog`, ожидание одного
      наблюдателя; комментарий теста — «сессия-на-лету». Проверка: DET.
- [x] 3.3 `pkg/cfprovider/fetch_broken_test.go`:
      `TestFetchBrokenRefusalBypassesAggregatorAndWidening` (:512) —
      `add` → `addOnTheFly` (иначе «0 RESTART» выполняется тривиально),
      `captureOnTheFlyLog`, ожидание одного наблюдателя. Проверка: DET.
- [x] 3.4 `pkg/cfprovider/hydrate_explicit_test.go`: `TestHydrationSummaryLog`
      (:303) — ключ `"widening=on"` → `"widening=na"` (комментарий:
      расширение к потоку `osStore.Hydrate` неприменимо);
      `TestHydrateExplicitBeforeRead` (:174) — только комментарий
      («сессия открыта в момент вызовов: порционная доставка, `session=on`;
      widening неприменим»). Проверка: DET.
- [x] 3.5 Без правок (регрессия widening сессий-на-лету и порционной доставки):
      `fetch_onthefly_test.go` (все тесты), `fetch_diagnostics_test.go`
      (`TestSessionDelivery*`), `fetch_wholefile_test.go`,
      `fetchagg_test.go::TestFetchAggResetOnSessionRemove`,
      `fetch_run_test.go::TestFetchOutcomeOf` — зелёные до и после. Проверка:
      TEST.

## Group 4. Сверка

- [x] 4.1 `git diff 98a2cbce --stat -- pkg/ cmd/` — изменены только:
      `pkg/cfprovider/hydration.go`, `fetch.go`, `fetch_diagnostics.go`,
      `placeholders_test.go`, `fetch_restart_rejected_test.go`,
      `fetch_widen_test.go`, `fetch_run_test.go`, `fetch_broken_test.go`,
      `hydrate_explicit_test.go`, плюс файлы задачи 1.8 (только комментарии):
      `pkg/cfprovider/fetch_wholefile.go`, `placeholders.go`,
      `events_apply.go`.
- [x] 4.2 `grep -n "restart hydration failed" -r pkg/` — пусто;
      `grep -n "hydrateFailed.Add(1)" pkg/cfprovider/fetch.go` — две строки
      (переполнение очереди и финальный статус общего пути), в ветке RESTART
      нет; `grep -n "FETCH_RESTART_REJECTED" -r pkg/` — fetch_diagnostics.go
      (текст), fetch.go (вызов), тест.
- [x] 4.3 `git diff 98a2cbce -- pkg/cfprovider/fetch_run.go pkg/cfprovider/fetch_lanes.go pkg/cfprovider/avstall.go "pkg/cfprovider/fetch_wholefile*.go" pkg/cfprovider/fetch_aggregator.go pkg/cfapi/` — пусто, КРОМЕ строк
      комментариев fetch_wholefile.go (задача 1.8, решение оркестратора по
      O3); код этих файлов не менялся.
- [ ] 4.4 Сверить design.md (Architectural Context, Component Map, Testing)
      с кодом после коммита 1; перенести результаты гейтов группы 5 в design.md
      «Stand Gates» и Open Questions O2.
- [ ] 4.5 `openspec validate fix-cfapi-hydration-restart-rejected --strict` —
      без ошибок (основная сессия).

## Group 5. Стенд (Windows 26300) — гейты приёмки

Замена бинарника и рестарт движка — только по объявлению. Условия, ожидания и
общие критерии — design.md «Stand Gates». Все гейты — на сборке коммита 1.

- [ ] 5.1 **G-R1** — повтор W2c: write-open холодного 64 МиБ. Ожидание:
      `Flush` ≤ 40 с без ошибки платформы; `HYDRATE_SUMMARY … size=67108864
      ranges=6 … restarts=0 widening=na result=ok` (dur ≈ 11-15 с; было
      490291 мс); `FETCH_WHOLE_FILE … result=ok`; по файлу ни одного
      `FETCH_RESTART`, `phase=restarted`, `restart hydration failed`,
      `FETCH_RESTART_REJECTED`, `CANCEL_FETCH_DATA … class=timeout`,
      `FETCH_AV_STALL`, `fetch-first-byte` / `fetch-watchdog`; каждый
      `phase=started` закрыт `phase=completed … hresult=0x0`.
- [ ] 5.2 **G-R2** — повтор W7c: sequential-scan mmap холодного 64 МиБ. Те же
      критерии; dur ≈ 11-15 с (было 302762 мс); без ошибки 426.
- [ ] 5.3 **G-R3** — развёртка write-open: 48, 96, 128, 160 МиБ. Те же
      критерии для каждого размера; `T_max` — 30 / 60 / 80 / 100 с; 48 МиБ —
      поддиапазон ровно P (монолит 8388608).
- [ ] 5.4 **G-R4** — контроли 16 и 256 МиБ (write-open): `ranges=1` / `ranges=6`,
      `restarts=0 widening=na result=ok`, время сопоставимо с контролем
      (1,5-2,8 с / 42-56 с).
- [ ] 5.5 **G-R5** — pin-driven session-on-the-fly (если воспроизводим):
      widening сохранён — `FETCH_RESTART … block=33554432`, терминалы
      `phase=restarted … hresult=0x0`, ни одного `FETCH_RESTART_REJECTED`.
      Появление отказа — первое живое свидетельство по O2: проверить ответ
      данными после отказа и записать в design.md.
- [ ] 5.6 **G-R6** — pin-revalidate класса (если воспроизводим): запиненный
      64 МиБ с серверным обновлением → `REVALIDATE … step=hydrate-end` без
      `err=`, `HYDRATE_SUMMARY … ranges=6 restarts=0 widening=na result=ok`,
      ни `FETCH_RESTART`, ни `FETCH_RESTART_REJECTED`.
- [ ] 5.7 Результаты гейтов — в tasks.md (этот раздел) и design.md «Stand
      Gates»; при любом `FETCH_RESTART_REJECTED` на явных джобах — эскалация
      (значит, найден путь в widening, не закрытый D1/D2).

## Definition of Done

- [x] `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .` — успех.
- [x] `go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...` — без замечаний.
- [x] `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/` — зелёные (cfapi 0.29s, cfprovider 29.6s).
- [x] DET и RACE — зелёные; красный-до зафиксирован по задаче 2.8.
      Оговорка RACE: дословная команда `-race` падает на этом окружении
      ДО запуска тестов — `fatal error: checkptr` в `vfs.init` →
      `x/sys/windows.getSidSubAuthorityCount` (воспроизведено на чистом
      дереве 98a2cbce во временной worktree — к change не относится). Детектор
      гонок прогнан с `-gcflags="all=-d=checkptr=0"` — ok, DATA RACE нет
      (cfprovider 3.5s).
- [x] `golangci-lint run --build-tags cfapionly,nosqlite,nogspt,nogateway,nowebdav --new-from-rev=<база change> ./pkg/cfprovider/...` — без новых замечаний по диффу change («0 issues», v2.1.6).
- [x] Существующие тесты `fetch_onthefly_test.go`, `TestSessionDelivery*`,
      `TestFetchOutcomeOf`, `fetch_wholefile_test.go`,
      `TestFetchAggResetOnSessionRemove` зелёные без правки ожиданий.
- [x] Задачи 4.1–4.3 (сверка диффа) выполнены.
- [x] Новый тестовый файл содержит лицензионный заголовок, `//go:build windows`
      и `// mutate_test_job_number: 65`.
- [ ] Стенд-гейты G-R1 … G-R4 пройдены; G-R5/G-R6 — пройдены либо отмечены
      «не воспроизводим на стенде» с причиной.
- [ ] `openspec validate fix-cfapi-hydration-restart-rejected --strict` — без ошибок.
