# Tasks: add-fetch-worker-release-antihang

Все команды — из корня ворктри
`C:/Users/iobukhov/github/juicefs.worktrees/feature/fix-cfapi-followups`, Windows.

Владение файлами (для параллельных исполнителей): группа 1 — `pkg/cfprovider/fetch.go`,
`fetch_run.go`; группа 2 — `pkg/cfprovider/provider.go`; группа 3 —
`pkg/cfprovider/fetch_lanes.go`; группа 4 — `pkg/cfapi/cfapi.go`; группа 6 —
`pkg/cfprovider/hydrate_cli.go`, `pkg/cfapi/operations.go`. `cmd/clouddrive.go` правят
задачи 2.2 и 6.4 — выполнить их одним исполнителем или последовательно. Хуки групп 3 и 4
в `fetch.go` вносит задача 1.2 (одна строка каждая, контракт в design.md «Changes»).

## 1. Часы прогресса и abandon
- [ ] 1.1 Создать `pkg/cfprovider/fetch_run.go` по design.md D1/D2: `fetchRun`
      (`newFetchRun`, `arm`, `progress`, `bindCancel`, `isAbandoned`, `abandonCh`,
      `stopClock`, `onExpire`), `errFetchAbandoned`, чистые функции текстов
      `fetchFirstByteText(job, d, phase)` / `fetchStallText(job, d, phase)` (токены
      `fetch-first-byte` и `fetch-watchdog`, подстрока `worker released`).
      Проверка: `go build ./pkg/cfprovider/`.
- [ ] 1.2 `pkg/cfprovider/fetch.go`: `fetchHooks`; `runFetchJob(ctx, job, yield)` (D3);
      тело `handleFetchData` → `serveFetchJob(ctx, p, job, run, hooks)`: `jctx` + `bindCancel`
      (D6), взвод часов на read-фазе, `run.progress(n, false)` после `Pread` с `n > 0`,
      `run.progress(len, true)` после успешной передачи порции, проверки `isAbandoned` в
      точках design.md «Changes» (порядок после Pread и `abandonedCancel` — там же) с
      ответом `StatusCloudFileRequestCanceled` на остаток и `cause=watchdog` на терминале;
      на терминале — `noteOutcome` (группа 3); счётчик живых джоб файла (группа 4):
      `+1` в начале выполнения при `job.FileID != 0`, `−1` там же, где снимается
      `hydrateActive` — в `finish()` и в ветке уступки (fetch.go:484-491);
      `handleFetchData(ctx, p, job, yld...)` — синхронный вход без обёртки (существующие
      вызовы не меняются). Старый `time.AfterFunc`-сторож (fetch.go:384-394) удаляется.
      Проверка: `go build ./pkg/cfprovider/ && go vet ./pkg/cfprovider/`.
- [ ] 1.3 Воркеры: `fetchLanesWorker` (fetch.go:272-299) → `runFetchJob` с фабрикой хука
      уступки по design.md D5; `lanes.done(lj)` ровно один раз на взятие, в том числе после
      `errFetchAbandoned`; `fetchWorker` (fetch.go:226-238) → `runFetchJob` без уступки.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestFetchPool|TestFetchLanes'`.
- [ ] 1.4 Новый `pkg/cfprovider/fetch_run_test.go` (фейки fetch_test.go: `newFetchTestProvider`
      :131, `waitFor` :149, `stalledFetchBackend` :1205, `logCapture`):
      `TestFetchRunAbandonReleasesWorkerSlot` (workers=1, lanes, stuck-Pread: после тика
      слот свободен, HIGH-джоба берётся и отвечает SUCCESS; после отпускания фейка — ровно
      один cancel-ответ оставленной, без паники, `bufs.Busy()==0`, `hydrateActive==0`);
      `TestFetchRunAbandonSingleAnswerAndTerminal` (терминал `phase=canceled cause=watchdog`,
      ровно один Warn, `d.ActiveFetch()` вернулось к исходному, счётчик `active` снапшота
      полос упал на 1 и не меняется после позднего возврата);
      `TestFetchFirstByteAbandonsStalledRead`; `TestFetchFirstByteProgressRearms`;
      `TestFetchStallProgressRearms` (порции доставляются чаще предела простоя, вся
      джоба дольше предела — не оставлена); `TestFetchStallWatchdogAbandonsAfterFirstPortion`
      (порционный гигант > 8 МиБ: первая порция доставлена, второй Pread замирает);
      `TestFetchAbandonCompatHandleFetchData`; `TestFetchFirstByteDefaultAndSetter`.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestFetchRun|TestFetchFirstByte|TestFetchStall|TestFetchAbandon'`.
- [ ] 1.5 Переписать `TestFetchWatchdogKillsStalledFetch` (pkg/cfprovider/fetch_test.go:1273)
      под abandon-семантику (единственная правка существующего теста): по истечении
      настроенного дедлайна первого байта (50 мс) — слот свободен не позднее предела + 1 с,
      один ответ со статусом отмены, ровно одно предупреждение `fetch-first-byte`
      (предел короче сторожевого — причина first-byte, Testing-таблица design.md),
      отпускание фейка второго ответа не даёт, буфер возвращён.

## 2. Флаг `--fetch-first-byte-timeout`
- [ ] 2.1 `pkg/cfprovider/provider.go`: `DefaultFetchFirstByteTimeout = 30 * time.Second`
      (рядом с :60), поле `fetchFirstByteTimeout` (рядом с :166), дефолт в `New` (:367),
      `WithFetchFirstByteTimeout(d)` (`d <= 0` → дефолт, рядом с :460).
      Проверка: `go build ./pkg/cfprovider/`.
- [ ] 2.2 `cmd/clouddrive.go`: DurationFlag `--fetch-first-byte-timeout` сразу после
      `--fetch-watchdog-timeout` (:185-195), `Value: cfprovider.DefaultFetchFirstByteTimeout`,
      usage требует единицу; цепочка serve (:1037) — `.WithFetchFirstByteTimeout(c.Duration("fetch-first-byte-timeout"))`
      сразу после `WithFetchWatchdogTimeout`; строка старта `startFetchPool` (fetch.go:131)
      дополняется `, fetch first byte timeout %s` (подстрока `fetch watchdog timeout`
      сохраняется дословно).
- [ ] 2.3 Тесты: `cmd/clouddrive_flag_test.go::TestFetchFirstByteTimeoutFlagRegistered`
      (новая функция в существующем файле — существующие функции не правятся);
      `fetch_run_test.go::TestFetchFirstByteTimeoutValueReachesProvider`; лог старта —
      гейт 7.1. Проверка: `go test ./cmd/ -run TestFetchFirstByte`.

## 3. Полосы: дедупликация и пауза файла
- [ ] 3.1 `pkg/cfprovider/fetch_lanes.go`: `running []*laneJob` (в `pickLocked` — добавить,
      в `done`/`yieldBack` — снять), `overlapBlockedLocked(lj)` по design.md D7 (тот же
      `FileID`, пересечение обязательных диапазонов, одинаковый класс размера 4 МиБ,
      `R.lane == HIGH || R.lane == lj.lane`); `popReadyLocked` пропускает перекрытые с
      оставлением в полосе; `pickLocked`, `pickableLocked` согласованы; `shouldYield`
      берёт первую берущуюся HEAD и считает берущиеся; `ageTick` переносит только
      неперекрытую голову LOW.
- [ ] 3.2 Там же: `backoff map[uint64]fetchBackoff`, константы `fetchBackoffBase/Max/IdleTTL`,
      `heldLocked(now, fileID)`, `noteOutcome(fileID, fetchOutcome)` с удалением записей
      старше IdleTTL и `signal()`; `popReadyLocked` не берёт джобы файлов в паузе.
- [ ] 3.3 Там же: `laneJob.yieldPending` (ставится в `shouldYield`, снимается в `yieldBack`),
      компенсация `yielding--` в `done` при живом флаге (design.md D5). Поведение
      `acquire(afterYield=true)` не меняется.
- [ ] 3.4 Новый `pkg/cfprovider/fetch_lanes_antihang_test.go` (паттерны fetch_lanes_test.go,
      фейковые часы `l.now`): `TestFetchLanesOverlapBlocked` (таблица: та же полоса;
      HIGH ждёт HIGH; HIGH не ждёт LOW; LOW ждёт HIGH; мелкая не ждёт гиганта; без
      пересечения; чужой файл), `TestFetchLanesOverlapReleasedByAbandon`,
      `TestFetchLanesBackoffHoldsAndResets` (2/4/8 с; сброс `completed`; TTL),
      `TestFetchLanesBackoffNoHoldOnReadError`, `TestFetchLanesYieldingCompensationOnAbandon`.
      Проверка: `go test ./pkg/cfprovider/ -run TestFetchLanes`.
- [x] 3.5 Амендимент D8 17.12 — эскалация backoff при повторных abandon'ах (живая
      фактура стенда: ~7 перманентных серверных висяков на meta-Read ретраились
      каждые ~60 с вечно и держали ~7 прокси-слотов → конгестия): в `noteOutcome`
      первые 3 исхода серии — 2/4/8 с (кап 30 с), с 4-го кап удваивается за каждый
      abandon — 60/120/240/480 с до `fetchBackoffLongCap` 10 минут и ДЕРЖИТСЯ
      стабильно (итерация 2 ревью: серия продолжается, пока исходы приходят не
      позже IdleTTL от КОНЦА паузы — гвард по `lastFailure` сбрасывал серию
      8-го исхода собственным потолком; после `until + IdleTTL` тишины запись
      вычищается, следующий abandon — новая серия с базы); OK, чтение-отказы
      (EIO/EOF/NotFound) и RESTART снимают серию, как completed
      (fetchOutcomeOf → OK — запись удаляется); TTL-чистка не трогает запись с
      живым `until` (`fetch_lanes.go`). Тесты:
      `TestFetchLanesBackoffEscalatesAfterRepeatedAbandons` (12 abandons с
      продвижением часов — паузы 2/4/8/60/120/240/480/600×5, сброса на 2 с нет;
      completed → сброс к базе),
      `TestFetchLanesBackoffLongCapBeatsIdleTTL` (живая пауза переживает
      TTL-чистку; тишина `> until + IdleTTL` — вычищена; исход после тишины —
      новая серия с базы). Маркер `[progress] queue` не меняется.
      Проверка: `go test ./pkg/cfprovider/ -run TestFetchLanesBackoff`.

## 4. Проба FETCH
- [ ] 4.1 `pkg/cfapi/cfapi.go`: `placeholderQueryOpenMode(isDir)` (GENERIC_READ;
      `FILE_SHARE_READ|FILE_SHARE_WRITE|FILE_SHARE_DELETE`; `FILE_FLAG_BACKUP_SEMANTICS`
      только каталогам), `openPlaceholderQueryHandle`; `PlaceholderStandardInfoByPath`
      (:426) переведён на него. `openPlaceholderHandle` (:373-389) не меняется.
      Проверка: `go build ./pkg/cfapi/`.
- [ ] 4.2 Новый `pkg/cfapi/cfapi_query_test.go`: `TestPlaceholderQueryOpenMode` (таблица);
      `TestPlaceholderStandardInfoNoSharingViolation` (temp-файл, открытый тестом с
      `FILE_SHARE_READ` без WRITE/DELETE: `PlaceholderStandardInfoByPath` возвращает ошибку,
      отличную от ERROR_SHARING_VIOLATION). Проверка: `go test ./pkg/cfapi/ -run 'TestPlaceholderQuery|TestPlaceholderStandardInfo'`.
- [ ] 4.3 Счётчик живых джоб файла в `Provider` и скип пробы — вносятся задачей 1.2
      (`fetchLive` под отдельным мьютексом; горутина пробы fetch.go:629-640 при счётчике > 0
      пишет Debug `fetch-phase=probe-skip` и выходит). Тест
      `fetch_run_test.go::TestFetchProbeSkippedWhileFileHydrating` (fakeIngestStore считает
      вызовы `PlaceholderFacts`): у FileID жива вторая джоба — вызовов 0 и `fetch-probe-failed`
      нет; последняя джоба пробует.

## 5. Шлюз движка
- [ ] 5.1 `go build ./...`, `go vet ./...`, `go test ./...` — зелёные.
- [ ] 5.2 `go test -race ./pkg/cfprovider/ ./pkg/cfapi/` — если детектор гонок на хосте
      прогоняем (архив add-fetch-watchdog-timeout отмечал checkptr-крэш pkg/win/sid.go:334
      при init pkg/vfs); иначе гонобезопасность оценена анализом (design.md D3-D6, I1-I4).
- [ ] 5.3 `git diff --stat`: нет правок `pkg/cfapi/dispatcher.go`, `fetch_aggregator.go`,
      `pkg/meta`, `pkg/fs`; из существующих `*_test.go` изменён только
      `TestFetchWatchdogKillsStalledFetch` (и добавлены новые функции в
      `cmd/clouddrive_flag_test.go`).

## 6. CLI `clouddrive hydrate` (исполнитель пакетной гидратации приложения)
- [ ] 6.1 `pkg/cfapi/operations.go`: `HydrateRangeByPath(path string, off, length int64) error`
      рядом с `SetPinStateByPath` (:447): `CfOpenFileWithOplock` → `CfHydratePlaceholder` →
      `CloseHandle`. Проверка: `go build ./pkg/cfapi/`.
- [ ] 6.2 Новый `pkg/cfprovider/hydrate_cli.go` по design.md D10: константы, `HydrateOps`,
      `HydrateOptions`, `RunHydrate` (границы корня — тот же приём, что
      `repairPathInsideRoot`, repair.go:246; классификация; `Parallel` исполнителей;
      диапазоны 8 МиБ последовательно; маркеры грамматики `[progress] hydrate-tree:` через
      `opt.Out`; предел `Stall`; код выхода 0 ⇔ `failed == 0`).
- [ ] 6.3 Новый `pkg/cfprovider/hydrate_cli_test.go` на фейковых `HydrateOps`:
      `TestRunHydrateRejectsOutsideRootAndDirWithoutRecursive`,
      `TestRunHydrateSkipsHydratedAndNonPlaceholders`, `TestRunHydrateRangesAreSequential8MiB`
      (диапазоны файла 20 МиБ: [0,8), [8,16), [16,20); параллельные файлы не пересекают
      диапазоны одного файла), `TestRunHydrateMarkerGrammar` (строки `begin/skip/file/
      progress/done` дословно), `TestRunHydrateExitCodeFollowsFailures` (отказ диапазона →
      `state=failed`, остальные файлы обработаны, код 1), `TestRunHydrateStall` (`Range` не
      возвращается → `error code=stall`, код 1), `TestRunHydrateContextCancelled`.
      Проверка: `go test ./pkg/cfprovider/ -run TestRunHydrate`.
- [ ] 6.4 `cmd/clouddrive.go`: подкоманда `hydrate` (`ArgsUsage: "PATH [--recursive]"`,
      `Action: cloudDriveHydrate`) после `repair` (:409-417); `cloudDriveHydrate` по образцу
      `cloudDriveRepair` (:889-939): `setup(c, 1)`, путь относительно `--root`
      (`cloudDriveResolveLocalPath` :1662), реальные ops (`GetFileAttributesEx` как
      `cloudDriveRepairOps.Lstat` :800, `PlaceholderStandardInfoByPath`, `HydrateRangeByPath`),
      `RunHydrate` → `cli.Exit("", code)`; usage флага `--recursive` (:273) упоминает hydrate.
      Новый `cmd/clouddrive_hydrate_test.go`: `TestClouddriveHydrateRegistered`.
      Проверка: `go test ./cmd/ -run TestClouddriveHydrate`.
- [ ] 6.5 Повторный шлюз 5.1 после группы 6.

## 7. Стенд-гейты (Windows; выполняет основная сессия)
- [ ] 7.1 Лог старта: `hydration pool: workers=12, fetch watchdog timeout 1m0s, fetch first
      byte timeout 30s`; `clouddrive serve x --fetch-first-byte-timeout nope` — явная ошибка
      парсинга.
- [ ] 7.2 Стартовый шторм: после старта движка `[progress] queue: active=` не держится на
      12 дольше first-byte + пауза; записи `FETCH_JOB … phase=canceled cause=watchdog` и
      `fetch-first-byte … worker released`; пользовательский фетч получает слот без очереди.
- [ ] 7.3 `clouddrive status <путь>` и FETCH-проба на гидрируемом файле без
      `ERROR_SHARING_VIOLATION`; `fetch-probe-failed` при параллельной гидратации отсутствует.
- [ ] 7.4 Abandon зависшего FETCH: терминал `cause=watchdog` появляется в течение секунд
      после `worker released` (отмена контекста доходит до meta-Read).
- [ ] 7.5 `clouddrive hydrate <каталог> --recursive --root <корень>` при работающем serve:
      строки `begin/file/progress/done`, повторный запуск — `skip reason=already_hydrated`,
      `done … failed=0`, код выхода 0.

## Definition of Done
Сборка, vet и тесты зелёные (`go build ./...`, `go vet ./...`, `go test ./...`);
существующие тесты не изменены, кроме переписанного `TestFetchWatchdogKillsStalledFetch`;
инварианты I1-I8 (design.md) покрыты тестами групп 1, 3, 4; стенд-гейты 7.1-7.5 пройдены.
