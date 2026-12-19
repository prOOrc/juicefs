# Tasks: fix-cfapi-hydration-restart-rejected

Обозначения: `[НОВЫЙ]` — файл, тип или функция, которых в репозитории нет.
Строки — по дереву `98a2cbce` (группы 1–5) и `1fcac821` (группа 6 — итерация
2). Новый `.go`-файл начинается лицензионным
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
существующих тестов — группа 3. Итерация 2 (стенд G-R6) — отдельный КОМИТ 2
(группа 6), откатывается revert'ом независимо от коммита 1 (design.md
«Rollback»); владение: `pkg/cfprovider/hydration.go` — задача 6.1,
`pkg/cfprovider/fetch_diagnostics.go` — 6.2, `pkg/cfprovider/fetch.go` — 6.3,
`pkg/cfprovider/fetch_restart_rejected_test.go` — 6.4–6.9. Файлы
`fetch_run.go`, `fetch_lanes.go`, `avstall.go`, `fetch_wholefile*.go`,
`fetch_aggregator.go`, `pkg/cfapi` не правятся.

Команды проверки (общие):

```text
BUILD : CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .
VET   : go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...
TEST  : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/
DET   : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'FetchWiden|FetchOnTheFly|FetchRestart|FetchExplicit|FetchSessionStateOf|Hydrat|SessionDelivery|FetchBroken|FetchOutcome|WholeFile|FetchAggResetOnSessionRemove' -count=1 ./pkg/cfprovider/
RACE  : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -race -run 'FetchRestartRejected|FetchExplicitSession|FetchExplicitJob|FetchSessionStateOf|HydrationSessionWidening|FetchOnTheFly|FetchWiden' -count=1 ./pkg/cfprovider/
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
- [x] 4.4 Сверить design.md (Architectural Context, Component Map, Testing)
      с кодом после коммита 1; перенести результаты гейтов группы 5 в design.md
      «Stand Gates» и Open Questions O2.
      Результат (19.12): сверено по коммитам 2 (a947a154) и артефактов
      (ea15b78e, влито 09192c8c): design.md — «Итерация 2 (стенд G-R6)»,
      «Stand Gates» с результатами группы 5, Open Questions O2 и O5.
- [x] 4.5 `openspec validate fix-cfapi-hydration-restart-rejected --strict` —
      без ошибок (основная сессия).
      Результат (19.12 18:57, линия 929ac8c1): `valid`.

## Group 5. Стенд (Windows 26300) — гейты приёмки

Замена бинарника и рестарт движка — только по объявлению. Условия, ожидания и
общие критерии — design.md «Stand Gates». Все гейты — на сборке коммита 1.

- [x] 5.1 **G-R1** — повтор W2c: write-open холодного 64 МиБ. Ожидание:
      `Flush` ≤ 40 с без ошибки платформы; `HYDRATE_SUMMARY … size=67108864
      ranges=6 … restarts=0 widening=na result=ok` (dur ≈ 11-15 с; было
      490291 мс); `FETCH_WHOLE_FILE … result=ok`; по файлу ни одного
      `FETCH_RESTART`, `phase=restarted`, `restart hydration failed`,
      `FETCH_RESTART_REJECTED`, `CANCEL_FETCH_DATA … class=timeout`,
      `FETCH_AV_STALL`, `fetch-first-byte` / `fetch-watchdog`; каждый
      `phase=started` закрыт `phase=completed … hresult=0x0`.
      PASS (сборка 6ac4a1ff): `HYDRATE_SUMMARY … ranges=6 dur=11946ms
      jobs=6 restarts=0 widening=na result=ok`, `FETCH_WHOLE_FILE …
      result=ok`; RESTART / REJECTED / timeout-отмен по файлу нет.
- [x] 5.2 **G-R2** — повтор W7c: sequential-scan mmap холодного 64 МиБ. Те же
      критерии; dur ≈ 11-15 с (было 302762 мс); без ошибки 426.
      PASS (6ac4a1ff): `dur=10804ms … result=ok`, ошибки 426 нет.
- [x] 5.3 **G-R3** — развёртка write-open: 48, 96, 128, 160 МиБ. Те же
      критерии для каждого размера; `T_max` — 30 / 60 / 80 / 100 с; 48 МиБ —
      поддиапазон ровно P (монолит 8388608).
      PASS (6ac4a1ff): 48 / 96 / 128 / 160 МиБ — `dur=4528ms` / `12394ms`
      / `22426ms` / `30095ms`, все `jobs=6 restarts=0 widening=na
      result=ok`.
- [x] 5.4 **G-R4** — контроли 16 и 256 МиБ (write-open): `ranges=1` / `ranges=6`,
      `restarts=0 widening=na result=ok`, время сопоставимо с контролем
      (1,5-2,8 с / 42-56 с).
      PASS (6ac4a1ff): 16 МиБ `ranges=1 … result=ok`; 256 МиБ `ranges=6
      dur=46680ms … result=ok`.
- [x] 5.5 **G-R5** — pin-driven session-on-the-fly (если воспроизводим):
      widening сохранён — `FETCH_RESTART … block=33554432`, терминалы
      `phase=restarted … hresult=0x0`, ни одного `FETCH_RESTART_REJECTED`.
      Появление отказа — первое живое свидетельство по O2: проверить ответ
      данными после отказа и записать в design.md.
      НЕ ВЫПОЛНЯЛСЯ по сценарию: «не воспроизводим на стенде» (19.12,
      6ac4a1ff и e4c13966) — pin через CLI не запускает платформенную
      pin-гидрацию: FETCH_DATA по файлу нет ни за 3 с, ни за 300 с (задачи
      6.12 и DoD G-R5/G-R6). Widening сессий-на-лету закреплён
      юнит-тестами группы 2; принятого RESTART стенд не видел ни для
      одного класса джоб (design.md H4).
- [x] 5.6 **G-R6** — pin-revalidate класса (если воспроизводим): запиненный
      64 МиБ с серверным обновлением → `REVALIDATE … step=hydrate-end` без
      `err=`, `HYDRATE_SUMMARY … ranges=6 restarts=0 widening=na result=ok`,
      ни `FETCH_RESTART`, ни `FETCH_RESTART_REJECTED`.
      FAIL на 6ac4a1ff (первая явная джоба создала сессию-на-лету →
      `FETCH_RESTART` / `FETCH_RESTART_REJECTED`, файл гидрирован
      страховкой D3) — закрыт итерацией 2; повтор на сборке линии 929ac8c1
      — G-R7 PASS (задача 6.11).
- [x] 5.7 Результаты гейтов — в tasks.md (этот раздел) и design.md «Stand
      Gates»; при любом `FETCH_RESTART_REJECTED` на явных джобах — эскалация
      (значит, найден путь в widening, не закрытый D1/D2).
      Результаты — в этом разделе и design.md «Stand Gates»; эскалация
      состоялась: `FETCH_RESTART_REJECTED` на явных джобах (G-R6) →
      решение D9, итерация 2 (группа 6).

Результаты прогона 19.12 на сборке `6ac4a1ff` (коммит 1; по отчёту стенда,
строки — `serve-int2d.log.err`, подробности — design.md «Stand Gates» и
«Итерация 2 (стенд G-R6)»):

- 5.1 G-R1 — PASS: `HYDRATE_SUMMARY … ranges=6 dur=11946ms jobs=6 restarts=0
  widening=na result=ok` (:6090), `FETCH_WHOLE_FILE … result=ok` (:6091).
- 5.2 G-R2 — PASS: `dur=10804ms … result=ok` (:7996).
- 5.3 G-R3 — PASS: 48 / 96 / 128 / 160 МиБ — `dur=4528ms` / `12394ms` /
  `22426ms` / `30095ms`, все `jobs=6 restarts=0 widening=na result=ok`
  (:6361, :6702, :7129, :7639).
- 5.4 G-R4 — PASS: 16 МиБ `ranges=1 … result=ok` (:11204); 256 МиБ `ranges=6
  dur=46680ms … result=ok` (:12626).
- 5.5 G-R5 — не воспроизводим: pin через CLI приложения не дал
  платформенных FETCH_DATA за 3 с (:11741-11747).
- 5.6 G-R6 — FAIL: стенд исполнил смешанный случай pinmix (pin +
  `clouddrive hydrate`); первая явная джоба создала сессию-на-лету
  (:11751) и получила `FETCH_RESTART` (:11753) / `FETCH_RESTART_REJECTED`
  (:11755); файл гидрирован страховкой D3. Закрыт итерацией 2 (группа 6),
  повтор — задачи 6.11–6.13.
- 5.7 — эскалация состоялась: решение D9 — design.md «Итерация 2 (стенд
  G-R6)».
- Прочие FAIL отчёта (сетевые пороги W9-256, W8s1, W3; W5k-1) — вне change,
  факты в design.md «Наблюдения стенда».

Отметки `[x]` в этом разделе — за основной сессией.

## Group 6. Итерация 2 — явные джобы вне widening (стенд G-R6)

Основание — design.md «Итерация 2 (стенд G-R6)»: факты F9–F13, решение D9
(D9a — `sessionOnTheFly` → nil для явной джобы; D9b — `lookupFor` пропускает
сессии-на-лету для явной джобы; D9c — `session=` по тому же правилу), D10 —
отдельный коммит 2. Строки — по дереву `1fcac821`. D9a и D9b идут одним
коммитом: guard создания без правки поиска оставляет пути П2/П3.

- [x] 6.1 `pkg/cfprovider/hydration.go` — `lookup` (:310-322) заменить
      обёрткой над новым `lookupFor(fileKey, offset int64, explicit bool)
      *hydrationSession` `[НОВЫЙ]`: тело прежнего `lookup` с условием
      `offset >= s.start && offset < s.end && !(explicit && s.isOnTheFly())`;
      комментарии — по эскизу design.md (род джобы; порядок блокировок mu
      реестра → mu сессии, как в `add`). `fetchSessionStateOf` (:357-368):
      параметр `explicit bool`, внутри `reg.lookupFor(fileKey, offset,
      explicit)`; комментарий дополнить. Комментарий `add` (:241-245)
      переписать: гашение widening перекрытых сессий-на-лету — правило для
      НЕявных мелких джоб файла на время явной гидратации (явные джобы после
      D9 сессий-на-лету не обслуживают). Проверка: BUILD, VET.
      Результат: коммит 2 a947a154 (`pkg/cfprovider/hydration.go`:
      `lookupFor`, обёртка `lookup`, `fetchSessionStateOf(…, explicit)`).
- [x] 6.2 `pkg/cfprovider/fetch_diagnostics.go` — `fetchExplicitOf(job
      *cfapi.FetchDataJob) bool` `[НОВЫЙ]` после `fetchInitiatorOf`
      (:97-105), комментарий по эскизу; `logFetchJob` (:220) —
      `fetchSessionStateOf(p.hydration, job.FileKey, job.RequiredOffset,
      fetchExplicitOf(job))`; комментарий `session=` (:217-219) дополнить
      («сессия, обслуживающая джобу»). Вычисление флага в `fetchJobText`
      (:182-185) не трогать. Проверка: BUILD, VET.
      Результат: a947a154 (`fetchExplicitOf`, `logFetchJob` передаёт род
      джобы).
- [x] 6.3 `pkg/cfprovider/fetch.go` — `serveFetchJob`: перед поиском сессии
      (:582) `explicit := fetchExplicitOf(job)` с комментарием «род джобы
      (итерация 2)»; `sess := p.hydration.lookupFor(job.FileKey,
      job.RequiredOffset, explicit)`; комментарий блока сессии (:571-581)
      дополнить: явная джоба сессию-на-лету не создаёт и сессией-на-лету не
      обслуживается. `sessionOnTheFly` (:917-920): в первое условие добавить
      `|| fetchExplicitOf(job)` с комментарием строки («до любого I/O»);
      комментарий функции (:903-916) дописать. Условие создания (:600-602) не
      менять — для явной джобы вызов вернёт nil. Проверка: BUILD, VET, TEST.
      Результат: a947a154 (`serveFetchJob`, `sessionOnTheFly` — guard для
      явной джобы до любого I/O).
- [x] 6.4 `pkg/cfprovider/fetch_restart_rejected_test.go` (тот же файл,
      `// mutate_test_job_number: 65`):
      `TestFetchExplicitJobDoesNotCreateOnTheFlySession` — форма G-R6:
      `p.ownConnKey = cfapi.ConnectionKey{Internal: 1}`, файл 64 МиБ запинен
      (`onTheFlyFile(…, 6508, "no-otf.bin", 64<<20, cfapi.PinStatePinned)`),
      реестр пуст, `captureOnTheFlyLog`. Прямая проверка:
      `p.sessionOnTheFly(explicitJob(6508, 8508, 0, 8388608))` = nil,
      `registrySessionCount(p.hydration, fileKey)` = 0,
      `standardOfCallsSnapshot(store)` = 0. Затем `handleFetchData` той же
      джобы (`Path` = локальный путь): `restartCalls` пуст; `transferCalls` —
      ровно один SUCCESS `[0, 8388608)` с данными backend; `handleFetchData`
      = nil; `fetchLines(hook, "FETCH_JOB", "session=off", "explicit=1",
      "phase=completed", "status=0x0", "respLen=8388608", "hresult=0x0")` — 1;
      `fetchLines(hook, "phase=restarted")`, `hook.count("on-the-fly
      hydration session")`, `hook.count("FETCH_RESTART fileID=")`,
      `hook.countWarn("FETCH_RESTART_REJECTED")`, `hook.count(onTheFlyToken)`,
      `hook.count("FETCH_WHOLE_FILE")` — все 0; `standardOfCallsSnapshot`
      = 0; `hydrateDone=1`, `hydrateFailed=0`, `bufs.Busy()==0`. Проверка:
      DET, RACE.
      Результат: a947a154,
      `TestFetchExplicitJobDoesNotCreateOnTheFlySession` — DET, RACE
      зелёные.
- [x] 6.5 Тот же файл: `TestFetchExplicitJobSkipsOnTheFlySession` — файл 64
      МиБ запинен, `otf := p.hydration.addOnTheFly(fileKey, 0, 64<<20,
      hydrationBlock)`. Явная джоба `[0, 8388608)`: `restartCalls` пуст; один
      SUCCESS `[0, 8388608)` с данными; `otf.summaryState()` = `(0, 0, "on")`;
      терминал `session=off explicit=1 phase=completed … hresult=0x0`;
      `hook.count(onTheFlyToken)` = 0; `standardOfCallsSnapshot` = 0. Затем
      НЕявная `widenJob(6509, fileKey, 8388608, 4096)` (`Path` = локальный
      путь): `restartCalls` — ровно один (flags NONE); терминал
      `session=on explicit=0 … phase=restarted`; `otf.summaryState()` =
      `(1, 1, "on")`; `waitFor(… onTheFlyToken == 1)`;
      `standardOfCallsSnapshot` = 1. Проверка: DET, RACE.
      Результат: a947a154, `TestFetchExplicitJobSkipsOnTheFlySession` —
      DET, RACE зелёные.
- [x] 6.6 Тот же файл: `TestFetchExplicitJobMixedCountsOnExplicitSession` —
      файл 64 МиБ запинен; `otf := p.hydration.addOnTheFly(fileKey, 0, 64<<20,
      hydrationBlock)`, затем `exp := p.hydration.add(fileKey, 0, 64<<20,
      hydrationBlock)`. Явная джоба `[0, 8388608)`: `restartCalls` пуст; один
      SUCCESS `[0, 8388608)`; `exp.summaryState()` = `(1, 0, "na")`,
      `otf.summaryState()` = `(0, 0, "off")`; терминал `session=on
      explicit=1 phase=completed … hresult=0x0`; `hook.count(onTheFlyToken)`
      = 0. Затем неявная `widenJob(6510, fileKey, 8388608, 4096)`: один
      SUCCESS `[8388608, 8392704)` с данными, `restartCalls` по-прежнему
      пуст; `otf.summaryState()` = `(1, 0, "off")`, `exp.summaryState()` =
      `(1, 0, "na")`; `waitFor(… onTheFlyToken == 1)`. Проверка: DET, RACE.
      Результат: a947a154,
      `TestFetchExplicitJobMixedCountsOnExplicitSession` — DET, RACE
      зелёные.
- [x] 6.7 Тот же файл: `TestFetchSessionStateOfExplicitJob` — чистый реестр:
      только `addOnTheFly(8509, 0, 4<<20, hydrationBlock)` →
      `fetchSessionStateOf(reg, 8509, 0, false)` = `on`, `(…, true)` = `off`;
      после `add(8509, 0, 4<<20, hydrationBlock)` — `on` / `on`, при этом
      `lookupFor(8509, 0, true)` возвращает сессию `add`, `lookupFor(8509, 0,
      false)` и `lookup(8509, 0)` — сессию-на-лету; реестр только с сессией `add`
      (ключ 8510) — `on` / `on`; `fetchSessionStateOf(nil, 1, 0, true)` и
      `(reg, 0, 0, true)` = `na`, `lookupFor(nil, 1, 0, true)` = nil.
      Добавляется вместе с задачами 6.1–6.3 (новая сигнатура). Проверка: DET.
      Результат: a947a154, `TestFetchSessionStateOfExplicitJob` — DET
      зелёный.
- [x] 6.8 Правка `TestFetchExplicitSessionDisablesOnTheFlyWidening`
      (:223-264): джоба на пути сессии-на-лету — НЕявная (`widenJob(6502,
      fileKey, 0, 11182080)` вместо `explicitJob`); комментарий теста
      (:218-222) и комментарий перед джобой (:244-245) переписать: D2 — для
      неявных джоб, явная джоба обслуживается сессией `osStore.Hydrate`
      (покрыто 6.6). Проверки (0 RESTART, две порции `[0, P)` и
      `[P, 11182080)` с данными, `waitFor(… onTheFlyToken == 1)`) без
      изменений. Проверка: DET, RACE.
      Результат: a947a154,
      `TestFetchExplicitSessionDisablesOnTheFlyWidening` переведён на
      неявную джобу — DET, RACE зелёные.
- [x] 6.9 Красный-до/зелёный-после: на дереве `1fcac821` с задачами 6.4–6.6
      (без 6.7 — не компилируется до правки сигнатуры) DET — красные: 6.4
      («sessionOnTheFly создал сессию для явной джобы»), 6.5 («RESTART'ов =
      1, ожидается 0»), 6.6 («jobs сессии osStore.Hydrate = 0, ожидается 1»);
      после 6.1–6.3 и до 6.8 — `TestFetchExplicitSessionDisablesOnTheFlyWidening`
      красный («условие не выполнено за 3 c»: явная джоба больше не запускает
      pin-наблюдателя); после 6.7–6.8 — DET, RACE, TEST зелёные.
      Результат (a947a154): красный-до на `1fcac821` — «sessionOnTheFly
      создал сессию для явной джобы», «RESTART'ов = 1, ожидается 0», «jobs
      сессии osStore.Hydrate = 0, ожидается 1»; после 6.1–6.3 красный
      «условие не выполнено за 3 c» у переведённого теста; после 6.7–6.8 —
      DET (96 тестов), RACE, TEST зелёные.
- [x] 6.10 Сверка: `grep -n "\.lookup(" pkg/cfprovider/*.go` — только
      `fetch_onthefly_test.go`, `hydrate_explicit_test.go` и тест 6.7
      (`fetch_restart_rejected_test.go`: обёртка сверена с `lookupFor`; в
      не-тестовом коде вызовов `lookup` нет); `grep -n "lookupFor(" pkg/cfprovider/*.go`
      — `lookup` (обёртка), `fetchSessionStateOf`, `serveFetchJob`, тест 6.7;
      `grep -n "fetchSessionStateOf(" pkg/cfprovider/*.go` — определение и
      `fetch_diagnostics.go`; `git diff 1fcac821 --stat -- pkg/ cmd/` —
      изменены только `pkg/cfprovider/hydration.go`, `fetch.go`,
      `fetch_diagnostics.go`, `fetch_restart_rejected_test.go`;
      `git diff 1fcac821 -- pkg/cfprovider/fetch_run.go pkg/cfprovider/fetch_lanes.go pkg/cfprovider/avstall.go "pkg/cfprovider/fetch_wholefile*.go" pkg/cfprovider/fetch_aggregator.go pkg/cfapi/`
      — пусто.
      Результат (19.12 19:00, сверен по линии): `.lookup(` — только
      `fetch_onthefly_test.go`, `hydrate_explicit_test.go` и тест 6.7, в
      не-тестовом коде вызовов нет; `lookupFor(` — обёртка `lookup`,
      `fetchSessionStateOf`, `serveFetchJob`, тест 6.7; `git diff 1fcac821
      a947a154 --stat -- pkg/ cmd/` — только `hydration.go`, `fetch.go`,
      `fetch_diagnostics.go`, `fetch_restart_rejected_test.go`; прочие
      файлы — пусто.
- [x] 6.11 **G-R7** — повтор pinmix на сборке коммита 2: запиненный
      дегидрированный файл 64 МиБ → `clouddrive hydrate`. Критерии: CLI
      `state=ok`, время ≤ 40 с (19.12 — ~9,3 с); по файлу нет записей
      `on-the-fly hydration session`, `on-the-fly pin-probe`, `FETCH_RESTART`,
      `FETCH_RESTART_REJECTED`, `fetch-phase=restart`, `phase=restarted`,
      `widening disabled`; каждая явная джоба — `FETCH_JOB … session=off
      explicit=1 … phase=completed … hresult=0x0`; `CANCEL_FETCH_DATA …
      class=timeout` нет.
      PASS (сборка линии 929ac8c1, 19.12 18:25,
      `gates/int2c-int2e-pinmix-182549.log`): CLI `state=ok` за 8,78 с (≤
      40); 9 явных джоб — `session=off explicit=1 … phase=completed
      status=0x0 hresult=0x0` (9/9); записей `on-the-fly hydration
      session`, `on-the-fly pin-probe`, `FETCH_RESTART`,
      `FETCH_RESTART_REJECTED`, `phase=restarted`, `widening disabled`,
      `CANCEL_FETCH_DATA … class=timeout` — 0.
- [x] 6.12 **G-R8** — pinotf: одиночный pin дегидрированного файла движковым
      CLI `clouddrive pin`, без `hydrate`. Обязательно записать в протокол
      `flags=` и `len=` платформенных джоб pin-гидрации и исход каждой.
      Джобы явные — критерий G-R7; неявные — `FETCH_RESTART` закрыт терминалом
      `phase=restarted … hresult=0x0` либо `FETCH_RESTART_REJECTED` +
      `phase=completed … hresult=0x0`; файл гидрирован; `CANCEL_FETCH_DATA …
      class=timeout` и `FETCH_AV_STALL` нет. Не воспроизводится — отметить с
      причиной.
      НЕ ВЫПОЛНЯЛСЯ по сценарию: «не воспроизводим на стенде» (сборка
      линии e4c13966, 19.12 20:46-20:51,
      `gates/int2c-int2h-pineng-204617.log`, PASS=6 FAIL=1). `clouddrive
      pin` — exit=0 (pin установлен), но платформенной pin-гидрации нет:
      за 306 с по файлу 118786 ни одной FETCH_DATA (`serve-int2h.log.err`:
      только NOTIFY_FILE_CLOSE_COMPLETION 20:46:34.978 и удаление
      20:51:41). FAIL — единственный критерий, требующий гидрации («file
      fully hydrated within 300 s»); прочие: rejected=0 failedText=0
      timeouts=0 avstall=0. `flags=` и `len=` джоб pin-гидрации записать
      не из чего (джоб нет) — O5 остаётся открытым. Тот же исход на
      6ac4a1ff (pinotf, 300 с).
- [x] 6.13 **G-R9** — pinmix-live: на запиненном файле с живой сессией-на-лету
      (сразу после G-R8) — `clouddrive hydrate`: явные джобы `session=off
      explicit=1 … phase=completed … hresult=0x0`; новых `FETCH_RESTART` /
      `FETCH_RESTART_REJECTED` / `widening disabled` от явных джоб нет;
      последующая неявная мелкая джоба файла расширяется, как в G-R8.
      PASS (сборка линии e4c13966, 19.12 20:54:20,
      `gates/int2c-int2h-pinlive-205142.log`, 12/12): `clouddrive hydrate`
      — `state=ok` за 14,35 с (≤ 40); 9 явных джоб `session=off explicit=1
      phase=completed status=0x0 hresult=0x0`; после начала CLI-гидрации
      сессий-на-лету не создано (`sessionsCreatedAfter=0`),
      `FETCH_RESTART_REJECTED` — 0; timeout-отмен и `FETCH_AV_STALL` — 0.
      Живой сессии-на-лету к моменту гидратации не было (G-R8 не
      воспроизвёл её), неявных джоб по файлу не пришло (0/0 — файл
      гидрирован явными) — критерий «последующая неявная мелкая джоба
      расширяется» не упражнён; widening неявных джоб закреплён
      юнит-тестами группы 2 и G-R5/G-R6 (не воспроизводимы).
- [x] 6.14 **G-R10** — дым без регрессии коммита 1: W2c (write-open 64 МиБ)
      и W7c (mmap 64 МиБ) — явные джобы `session=on explicit=1
      phase=completed`, `HYDRATE_SUMMARY … ranges=6 restarts=0 widening=na
      result=ok`, `dur` ≈ 11-12 с.
      PASS (сборка линии 929ac8c1, 19.12 18:34,
      `gates/int2c-int2e-gr10-183421.log`): W2c — Flush 22,999 с,
      `HYDRATE_SUMMARY … size=67108864 ranges=6 dur=14030ms jobs=6
      restarts=0 widening=na result=ok`, 6 явных джоб `session=on
      explicit=1 phase=completed`; W7c — map 24,081 с, `dur=13524ms …
      result=ok`, те же 6 джоб. По всему логу сессии `FETCH_RESTART` — 0.
- [x] 6.15 Результаты гейтов — в tasks.md (этот раздел) и design.md «Stand
      Gates (итерация 2)»; исход G-R8 — в Open Questions O5. При любом
      `FETCH_RESTART` или `FETCH_RESTART_REJECTED` на явной джобе —
      эскалация.
      Результат (19.12 20:55, сборка линии e4c13966): G-R7 — PASS 12/12
      (`gates/int2c-int2h-pinmix-205421.log`: CLI `state=ok` за 11,37 с; 9
      явных джоб `session=off explicit=1 phase=completed`; ready=0
      pin-probe=0; restarts=0 wideningDisabled=0); G-R8 — «не
      воспроизводим на стенде» (6.12); G-R9 — PASS 12/12 (6.13); G-R10 —
      PASS 2/2 на e4c13966 (21:21:38, `gates/int2c-int2h-gr10-211956.log`:
      W2c — Flush 29,160 с, `ranges=6 dur=19183ms jobs=6 restarts=0
      widening=na result=ok`; W7c — map 20,723 с, `dur=11789ms`; за всю
      сессию `FETCH_RESTART` — 0). Ни одного `FETCH_RESTART` /
      `FETCH_RESTART_REJECTED` на явных джобах ни в одном гейте —
      эскалации нет. Записано в design.md «Stand Gates (итерация 2)» и
      Open Questions O5.
- [x] 6.16 `openspec validate fix-cfapi-hydration-restart-rejected --strict` —
      без ошибок (основная сессия).
      Результат (19.12 18:57, линия 929ac8c1): `valid`.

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
- [x] Стенд-гейты G-R1 … G-R4 пройдены; G-R5/G-R6 — пройдены либо отмечены
      «не воспроизводим на стенде» с причиной (G-R6 закрыт итерацией 2 —
      повтор G-R7).
  Результат (19.12): G-R1–G-R4 — PASS (6ac4a1ff); G-R5 — «не воспроизводим
  на стенде»: pin через CLI не запускал платформенную pin-гидрацию
  (FETCH_DATA по файлу нет ни за 3 с на 6ac4a1ff, ни за 300 с ожидания в
  прогоне pinotf на 6ac4a1ff); G-R6 — закрыт итерацией 2, повтор G-R7 —
  PASS (929ac8c1). Итог G-R8/G-R9 на сборке с итерацией 5 — задачи 6.12,
  6.13.
- [x] Итерация 2 (коммит 2): BUILD, VET, TEST, DET, RACE (с оговоркой выше),
      LINT зелёные на сборке коммита 2; красный-до зафиксирован по задаче 6.9.
  Результат (a947a154): BUILD, VET, TEST (pkg/cfapi, pkg/cfprovider), DET
  (96 тестов), RACE (`-race -gcflags=all=-d=checkptr=0`), golangci-lint
  `--new-from-rev=1fcac821` (0 issues), gofmt — зелёные; ревью APPROVED.
- [x] Итерация 2: ни одного `FETCH_RESTART` / `FETCH_RESTART_REJECTED` на
      явных джобах в логах гейтов G-R7 … G-R10; сессии-на-лету для CLI-гидрации
      не создаются (G-R7 — PASS); G-R8/G-R9 пройдены либо «не воспроизводим на
      стенде» с причиной.
  Результат (19.12, сборки линии 929ac8c1 и e4c13966): в логах G-R7 …
  G-R10 записей `FETCH_RESTART` и `FETCH_RESTART_REJECTED` нет; G-R7 —
  PASS (929ac8c1 18:25 и e4c13966 20:54, 12/12); G-R8 — «не воспроизводим
  на стенде» с причиной (6.12); G-R9 — PASS 12/12 (6.13); G-R10 — PASS
  (6.14).
- [x] Итерация 2: задача 6.10 (сверка диффа) выполнена.
- [x] `openspec validate fix-cfapi-hydration-restart-rejected --strict` — без ошибок.
  Результат (19.12 18:57, линия 929ac8c1): `valid`.
