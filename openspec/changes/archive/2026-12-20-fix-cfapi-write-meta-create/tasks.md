# Tasks — fix-cfapi-write-meta-create

Порядок групп обязателен: 1 → 2 → 3 → 4 → 5 → 6 → 7 → 8 (группа 3 запускает цикл
reconciler'а, на который опираются группы 4 и 5). Change применяется в ветке
`feature/fix-cfapi-clockwork-ingest` ПОСЛЕ `fix-cfapi-replay-idempotency`: его механизмы уже в
коде и только используются (`queueUpload` помечает задачи `originScan`; намерение `OpUpload`
в журнале; гвард полноты источника; финализирующий повтор). В журнале меняется только ветка
«источник отсутствует» функции `executeUploadOp` (группа 6); `finalizeFlushedOp`,
`runJournalReplay`, `ReplaceUploadWithDelete`, `executeDeleteOp` и порядок `runIngest` не меняются.

Ссылки `path:line` — как в design.md (код worktree на момент проектирования); при apply
номера строк `ingest.go` и `journal.go` сверяются по именам функций.

Конвенции (AGENTS.md репозитория): заголовок Apache 2.0 в каждом новом `.go`; логгер
`pkg/utils` (`logger`); `syscall.Errno` для кодов ошибок; таблицы-тесты; новые тесты — по
конвенции соседних тестов пакета `pkg/cfprovider` (харнесс `newIngestTestProvider`,
`newJournalTestProvider`, `newTestProvider`, `newReconcileProvider`, `fakeBackend`,
`newFakeStore`, `newFakeClock`, `logCapture`, `waitFor`, `startReplay`).

## Команды (Git Bash, теги выпускного рецепта)

```sh
TAGS="cfapionly,nosqlite,nogspt,nogateway,nowebdav"
# BUILD  — сборка движка
CGO_ENABLED=0 go build -tags "$TAGS" .
# VET — затронутые пакеты (cmd — пакет изменённого clouddrive.go)
CGO_ENABLED=0 go vet -tags "$TAGS" ./pkg/cfprovider/... ./pkg/cfapi/... ./cmd
# GOFMT — формат изменённых файлов
gofmt -l pkg/cfprovider cmd/clouddrive.go
# TEST — зелёная базовая линия Windows (pkg/vfs тесты не собираются pre-existing)
go test -tags "$TAGS" ./pkg/cfprovider/... ./pkg/cfapi/... ./pkg/fs/... -count=1
# TEST1 — точечный тест
go test -tags "$TAGS" ./pkg/cfprovider/ -run '<ИмяТеста>' -count=1
# CMD — срез ./cmd/... (полный пакет падает pre-existing: нужен локальный redis)
go test -tags "$TAGS" ./cmd/... -run 'Clouddrive|CloudDrive|Hydrate' -count=1
# LINT — только если golangci-lint v2 установлен на машине запуска
golangci-lint run --build-tags "$TAGS" ./pkg/cfprovider/...
```

Ниже «Проверка: TEST1 X» означает точечный прогон перечисленных тестов; «Проверка: BUILD» —
сборку. Групповые гейты — в каждой группе последним пунктом.

## 1. Классификатор plain-файла вне индекса (дефект D1 — proposal.md)

- [x] 1.1 Создать `pkg/cfprovider/scanplain.go` (заголовок Apache 2.0): тип
      `scanPlainDecision` с константами `scanPlainUpload`, `scanPlainKeep`, `scanPlainHeld`,
      `scanPlainUnproven`, `scanPlainReadOnly`; метод `(p *Provider) classifyScanPlain(rel
      string, inHub bool, hubErr error) scanPlainDecision` по блоку кода design.md §1
      (`p.readOnly` → ReadOnly; `p.uploadPendingOrActive(rel) || (p.journal != nil &&
      p.journal.HasOpsFor(rel))` → Held; `hubErr != nil` → Unproven; `inHub` → Keep; иначе
      Upload); метод `(s *localScanStats) noteScanPlain(rel string, d scanPlainDecision)` со
      строками маркеров `[scan_plain_kept] reason=name_in_hub`, `[scan_plain_held]`,
      `[scan_plain_unproven]`; тип `localScanStats` (счётчики `dirs`, `entries`,
      `queuedUpload`, `queuedDelete`, `adopted`, `createdDirs`, `plainKept`, `journalHeld`,
      `unproven`, `startedAt`). Размер и mtime в классификаторе не читаются. Файлы:
      `pkg/cfprovider/scanplain.go`.
      Проверка: BUILD.
- [x] 1.2 Тест `TestClassifyScanPlain` (`pkg/cfprovider/scanplain_test.go`, новый файл,
      таблица): провайдер `newIngestTestProvider`; для вариантов версии — локальный файл на
      диске и запись `fakeBackend.dirs` (mtime локали — `os.Chtimes`); журнал —
      `withJournal(t, p)` (`events_walk_test.go:112`); активная выгрузка —
      `p.trackUpload(key, &uploadHandle{})`. Случаи → ожидание: имени нет в hub → Upload;
      имя есть, версии равны → Keep; имя есть, локаль новее на 10 c при равном размере →
      Keep; имя есть, локаль новее на 10 c при другом размере → Keep; имя есть, локаль новее
      на 4 суток → Keep (случай стенда); имя есть, локаль старше на 10 c → Keep; имя есть,
      размер разошёлся при |Δmtime| ≤ 2 c → Keep; ошибка листинга hub → Unproven; в журнале
      ожидает `OpUpload` по пути → Held; идёт выгрузка пути (журнала нет) → Held; в журнале
      `OpDelete` по пути → Held; `p.readOnly = true` → ReadOnly.
      Проверка: TEST1 TestClassifyScanPlain.
- [x] 1.3 `pkg/cfprovider/walk.go`, `localScanDir`: параметры `ctx` и `stats
      *localScanStats`; для `identityPlain` заменить безусловный `p.queueUpload` (сегодня
      `walk.go:713-715`) на решение `classifyScanPlain` по design.md §1: первый вызов — с
      `inHub=false, hubErr=nil` (гард журнала и read-only до листинга); если он вернул Upload —
      ленивый листинг `p.backend.List(ctx, dir)` (один вызов на каталог, только при первом
      plain-файле; кэш — локальные переменные функции; имя ищется по `strings.ToLower`) и
      второй вызов с фактом листинга; Upload → `queueUpload` с ключом `strings.ToLower(rel)`
      и `stats.queuedUpload++`; иначе `stats.noteScanPlain`. Вызов в `RunLocalScan` обновить.
      Файлы: `pkg/cfprovider/walk.go`.
      Проверка: BUILD.
- [x] 1.4 Тесты в `pkg/cfprovider/scanplain_test.go` (провайдер `newTestProvider`,
      `fakeBackend`, `newFakeStore`, перехват задач через `p.ingestDb = newIngestDebouncer(...)`,
      чтение `db.reqs` — образец `TestLocalScanQueuesUploadKeyedByPath`,
      `events_walk_test.go:305`):
      `TestRunLocalScanPlainHubNameKept` — plain-файл вне индекса, имя в hub, size+mtime равны
      → задач нет, журнал пуст, записи индекса нет, конверсий 0, `listCalls == 1`, локальный
      файл (содержимое и mtime) не изменён; повторный скан — без изменений, `listCalls` тот же;
      `TestRunLocalScanPlainHubNameNeverQueued` — инвариант-тест, таблица: локаль новее на 10 c
      при равном размере; локаль новее на 10 c при другом размере; локаль новее на 4 суток
      (случай стенда) → в каждом случае задач в `db.reqs` нет, журнал пуст,
      `backend.creates == 0`, по одной строке `[scan_plain_kept] reason=name_in_hub` на файл;
      `TestRunLocalScanListingOncePerDirectory` — три plain-файла в двух каталогах →
      `listCalls == 2`; каталог только с known-плейсхолдерами листингов не даёт.
      Проверка: TEST1 TestRunLocalScanPlainHubNameKept, TestRunLocalScanPlainHubNameNeverQueued,
      TestRunLocalScanListingOncePerDirectory.
- [x] 1.5 `pkg/cfprovider/reconcile.go`, `reconcileDir`: ветка «имени нет в hub» для
      plain-файла (сегодня `reconcile.go:146-149`) — `classifyScanPlain(rel, false, nil)`:
      Upload → `p.queueUpload`; Held → Debug-строка `[scan_plain_held]`, без постановки. Ветка
      «имя в hub, inode неизвестен индексу» (`reconcile.go:106-108`) — без изменений.
      Файлы: `pkg/cfprovider/reconcile.go`.
      Проверка: BUILD.
- [x] 1.6 Тест `TestReconcilePlainHubNameNeverQueued` (`pkg/cfprovider/reconcile_test.go`,
      таблица; провайдер `newReconcileProvider` + `p.backend = &fakeBackend{dirs: ...}`, вызов
      `populateDirectory(ctx, p, "/", entries)`): локаль новее при другом размере; версии
      равны; локаль старше → в каждом случае журнал пуст, `backend.creates == 0`,
      `res.conflicts == 1` (конфликт walk как прежде), `listCalls == 0`; случай «в журнале
      ожидает `OpUpload` по пути без записи hub» — `populateDirectory(ctx, p, "/", nil)` не
      добавляет задачу, одна строка `[scan_plain_held]`. Существующий
      `TestReconcileConflictNotTouched` остаётся зелёным без правки ожиданий.
      Проверка: TEST1 TestReconcilePlainHubNameNeverQueued, TestReconcileConflictNotTouched,
      TestReconcilePlainFileQueued.
- [x] 1.7 Уточнить фикстуры существующих тестов (`pkg/cfprovider/events_walk_test.go`) под
      листинг каталога с plain-файлом: `TestRunLocalScanQueuesPlainAndOutOfSync` —
      `fakeBackend.dirs` получает ключ `"/"` с пустым списком, ожидание `listCalls` 0 → 1
      (повторный скан путь удерживает журнал — листинга нет); `TestLocalScanQueuesUploadKeyedByPath`
      — ключ `"/a"` с пустым списком. Ожидания по задачам не меняются.
      Проверка: TEST1 TestRunLocalScanQueuesPlainAndOutOfSync,
      TestLocalScanQueuesUploadKeyedByPath, TestRunLocalScanSuspectQueuesUpload,
      TestProviderWithoutEventsStartsWalk, TestLocalScanSkipsTouchedEntries.
- [x] 1.8 Тест `TestScanQueuedUploadHonorsSourceGuard` (`pkg/cfprovider/scanplain_test.go`;
      запуск пула — образец `TestIngestPoolEndToEnd`, `ingest_test.go:1655`): plain-файл в
      корне, имени нет в hub, журнал подключён, `p.journalRetryBase = 10ms`; проба
      `ingestWriterProbe` заменена на «писатель есть» по пути (восстановление — `defer`);
      `p.RunLocalScan(ctx)` → задача → ожидание через `waitFor`: `backend.creates == 0`, строка
      `ingest_source_unstable`, `p.journal.HasPending(OpUpload, "/witness.bin")`; повторный
      `p.RunLocalScan(ctx)` — новых задач нет, в строке итога `journal-held=1`; после
      восстановления пробы — файл выгружен (`backend.content` байт-в-байт). Тест-хуков в
      обход гварда в код не добавлять.
      Проверка: TEST1 TestScanQueuedUploadHonorsSourceGuard.
- [x] 1.9 Гейт группы: TEST (пакеты `pkg/cfprovider`, `pkg/cfapi`, `pkg/fs`).

## 2. Локальные каталоги вне индекса (дефект D2)

- [x] 2.1 `pkg/cfprovider/scanplain.go`: `(p *Provider) scanLocalOnlyDir(ctx, rel string) bool`
      и `(p *Provider) scanLocalSubtree(ctx, rel string)` по design.md §2: гард `p.ibackend ==
      nil` / `walkSkipTouched` / `p.journal.HasOpsUnder(rel)`; `backendEntryStat(ctx, rel)` —
      файл в hub → Warn `[scan_local_dir]`, false; каталог в hub → `idx.Put(e.Inode, rel)` без
      конверсии, true; ошибка, отличная от `os.ErrNotExist` → Warn, false; нет в hub →
      `propagateDirCreate(ctx, rel)`: успех → true; отказ → Warn `[scan_local_dir]` и правило
      журнала `notifyDirCreate` (`ingest.go:2832-2843`: перманентная — без журнала, прочая —
      `journalAdd(OpMkdir)`), false. Файлы: `pkg/cfprovider/scanplain.go`.
      Проверка: BUILD.
- [x] 2.2 `pkg/cfprovider/walk.go`, `localScanDir`: ветка каталога без записи в индексе
      (сегодня `walk.go:698-709`): `identityPlain` → `scanLocalOnlyDir`, при true путь
      добавляется в `*dirs`; `identityForeign`/`identityUnknown` — прежний Warn «skipped».
      `pkg/cfprovider/reconcile.go`, `reconcileDir`: ветка «имени нет в hub» — локальный
      каталог без записи в индексе (тип — `p.store.StatOf`, `os.Lstat`) → `scanLocalOnlyDir`,
      при true → `scanLocalSubtree(ctx, rel)`. Файлы: `pkg/cfprovider/walk.go`,
      `pkg/cfprovider/reconcile.go`.
      Проверка: BUILD.
- [x] 2.3 Тест `TestScanLocalOnlyDirOutcomes` (`pkg/cfprovider/scanplain_test.go`, таблица).
      Нужен составной подменный hub (одна карта каталогов за `backendLister` и `ingestBackend`:
      `List` и `Mkdir`/`Stat` согласованы) — тест-тип в этом файле. Случаи: каталога нет в hub →
      true, `mkdirs == 1`, одна конверсия `MARK_IN_SYNC`, запись в индексе; каталог есть в hub →
      true, запись в индексе, конверсий 0; имя занято файлом hub → false, мутаций 0; `Mkdir`
      вернул `EIO` → false, в журнале `OpMkdir`; `Mkdir` вернул `EACCES` → false, журнал пуст;
      в журнале ожидает `OpMkdir` → false, вызова `Mkdir` нет; `p.ibackend == nil` → false.
      Проверка: TEST1 TestScanLocalOnlyDirOutcomes.
- [x] 2.4 Тесты спуска: `TestRunLocalScanDescendsLocalOnlyDir` (`scanplain_test.go`: два уровня
      новых каталогов, в глубине файл с именем вне ASCII размером `p.ingestBlockSize()+1`;
      после `RunLocalScan` — задание с ключом полного пути, оба каталога в hub и в индексе,
      листинг каждого каталога не более одного раза); `TestWalkLocalOnlyDirScanned`
      (`reconcile_test.go`: `populateDirectory(ctx, p, "/", entries)` без каталога `loc` в
      листинге, локально `loc/plain.txt` → `mkdirs == 1`, в журнале `OpUpload /loc/plain.txt`,
      `res.conflicts == 0`).
      Проверка: TEST1 TestRunLocalScanDescendsLocalOnlyDir, TestWalkLocalOnlyDirScanned.
- [x] 2.5 Регрессионный сквозной `TestRunLocalScanOfflineCreatedFileUploadedAfterStart`
      (`scanplain_test.go`; образец запуска пула — `TestIngestPoolEndToEnd`): при незапущенном
      движке созданы `witness.bin` в корне, `offline/a.bin` и `offline/sub/данные.bin` в новых
      каталогах; составной hub с пустым корнем; `p.stop`-канал и `p.startIngestPool(ctx, d)`;
      затем `p.RunLocalScan(ctx)`; ожидание через `waitFor`: содержимое backend байт-в-байт
      для всех трёх файлов, записи индекса для файлов и каталогов, пути отмечены
      плейсхолдерами в `fakeStore.local`; остановка — `p.wg.Wait()` после закрытия `p.stop`.
      Проверка: TEST1 TestRunLocalScanOfflineCreatedFileUploadedAfterStart.
- [x] 2.6 Гейт группы: TEST.

## 3. Цикл reconciler'а: компенсирующий rescan и точечная сверка каталога

- [x] 3.1 `pkg/cfprovider/provider.go`: поля `rescanMu`, `rescanWake` (канал ёмкости 1),
      `rescanPending`, `rescanReason`, `rescanDirs`, `rescanDirReason`, `rescanLastEnd`,
      `rescanUnprovenPasses`; `localScanRunning` (под `p.mu`, рядом с `walkRunning`); настраиваемые
      `localRescanInterval`, `localRescanMinInterval`, `dropPollInterval`; счётчики
      `watchOverflowCnt`, `localRescanCnt`, `dirReconcileCnt` (`atomic.Int64`). Инициализация — в
      `New` (`provider.go:360-416`). Файлы: `pkg/cfprovider/provider.go`.
      Проверка: BUILD.
- [x] 3.2 Создать `pkg/cfprovider/rescan.go` (заголовок Apache 2.0): константы
      `localRescanInterval = 15 * time.Minute`, `localRescanMinInterval = time.Minute`,
      `localRescanUnprovenMax = 3`; `requestLocalRescan(reason)`, `requestDirReconcile(dir,
      reason)`, `pendingRescan()`, `takeDirRequests()`, `runReconcileLoop(ctx, stop)`,
      `reconcileDirFromHub(ctx, dir, reason)` по design.md §3 (пауза — `p.sleepJournal`, часы
      провайдера; скан — контекст, отменяемый закрытием `stop`; `walkOrScanRunning()` — запрос
      снимается, Debug-строка). Файлы: `pkg/cfprovider/rescan.go`.
      Проверка: BUILD.
- [x] 3.3 `pkg/cfprovider/walk.go`: `RunLocalScan(ctx)` → `p.runLocalScan(ctx, "startup")`;
      `runLocalScan(ctx, reason)` — эксклюзивность под `p.mu` (`localScanRunning`/`walkRunning`:
      занято → Debug-строка, возврат nil), накопление `localScanStats` (передаётся в
      `localScanDir`), итоговая строка INFO
      `local scan: reason=%s dirs=%d entries=%d queued-upload=%d queued-delete=%d adopted=%d
      created-dirs=%d plain-kept=%d journal-held=%d unproven=%d elapsed=%s` ровно одна за
      проход; при `unproven > 0` — `rescanUnprovenPasses++` и, пока он меньше
      `localRescanUnprovenMax`, `requestLocalRescan("unproven-retry")`; при `unproven == 0` —
      сброс счётчика. Файлы: `pkg/cfprovider/walk.go`.
      Проверка: BUILD.
- [x] 3.4 `pkg/cfprovider/ingest.go`, `startIngestPool`: запуск `runReconcileLoop` (через
      `p.wg`) до `p.startFileWatcher` (`ingest.go:4026`). Файлы: `pkg/cfprovider/ingest.go`.
      Проверка: BUILD; TEST1 TestIngestPoolEndToEnd (остановка пула по-прежнему завершает все
      горутины).
- [x] 3.5 Тесты в новом `pkg/cfprovider/rescan_test.go` (провайдер `newIngestTestProvider`,
      интервалы сокращаются: `p.localRescanInterval = 30ms`, `p.localRescanMinInterval = 10ms`,
      цикл — `go p.runReconcileLoop(ctx, stop)` с `p.stop`-каналом; маркеры — `logCapture`):
      `TestReconcileLoopPeriodicRescan` — без запросов `localRescanCnt ≥ 2` за 200 мс, строки с
      `reason=periodic`;
      `TestReconcileLoopCoalescesRescanRequests` — 10 запросов подряд → ровно 1 скан;
      `TestReconcileLoopMinInterval` — `p.localRescanMinInterval = 200ms`, два запроса с интервалом
      1 мс → второй скан не раньше 200 мс после окончания первого;
      `TestReconcileLoopSkipsWhileWalkRunning` — при `p.walkRunning == true` запрос не даёт скана,
      после сброса — даёт;
      `TestReconcileLoopRetriesUnproven` — plain-файл в корне и листинг hub с ошибкой → после
      первого скана (`unproven=1`) повтор следует с `reason=unproven-retry`; после трёх подряд
      таких проходов четвёртый по этой причине не запрашивается;
      `TestReconcileLoopStopsWithProvider` — закрытие `stop` завершает цикл за 1 с;
      `TestReconcileLoopReadOnlyQueuesNothing` — `p.readOnly = true`: ни задач, ни операций
      журнала;
      `TestRunLocalScanExclusive` — первый скан удержан в `hookLocalLister`
      (`events_walk_test.go:388`), второй `RunLocalScan` возвращает nil без обхода, строка итога
      одна;
      (итерация 2 ревью) `TestRunLocalScanStopsBetweenDirs` — закрытие stop-канала
      провайдера посреди скана при живом ctx прерывает проход между каталогами;
      `TestWalkStartsAfterScanYields` — обход, запрошенный под живым сканом, не выполняет
      BFS параллельно и стартует после уступки скана (инвариант «обход и скан не
      пересекаются»);
      `TestDirReconcileRetriesTransientListError` / `TestDirReconcileRetriesCeiling` —
      точечная сверка при транзиентном отказе листинга возвращается в очередь с паузой и
      потолком `dirReconcileRetriesMax`;
      `TestLocalScanSummaryLine` — 2 каталога, 6 записей: 1 plain-файл с именем вне hub поставлен
      в выгрузку, 2 с именем в hub оставлены, 1 удержан журналом (`OpUpload`), 2 известных
      in-sync записи без задач → ровно одна строка
      `local scan: reason=startup dirs=2 entries=6 queued-upload=1 ... plain-kept=2 journal-held=1 unproven=0`
      (ключи в порядке формата).
      Проверка: TEST1 TestReconcileLoopPeriodicRescan, TestReconcileLoopCoalescesRescanRequests,
      TestReconcileLoopMinInterval, TestReconcileLoopSkipsWhileWalkRunning,
      TestReconcileLoopRetriesUnproven, TestReconcileLoopStopsWithProvider,
      TestReconcileLoopReadOnlyQueuesNothing, TestRunLocalScanExclusive,
      TestLocalScanSummaryLine.
- [x] 3.6 Гейт группы: TEST.

## 4. Watcher: супервизор перезапуска и переполнение буфера (дефект D3)

- [x] 4.1 `pkg/cfprovider/watcher.go`: точки подмены `watchOpenRoot` (CreateFile каталога) и
      `watchGetOverlapped` (`windows.GetOverlappedResult`); тело `runFileWatcher` вынести в
      `watchOnce`; `startFileWatcher` запускает `runFileWatcherSupervisor` (константы
      `watcherRetryBase = time.Second`, `watcherRetryMax = 30 * time.Second`; пауза —
      `p.sleepJournal`); маркеры `[watcher_degraded]` (Warn на каждый отказ) и
      `[watcher_recovered]` (Info только при восстановлении + `requestLocalRescan("watcher-recovered")`);
      ветка `ERROR_NOTIFY_ENUM_DIR`/`ERROR_MORE_DATA` (`watcher.go:355-360`): маркер
      `[watcher_overflow]`, `p.watchOverflowCnt.Add(1)`, `requestLocalRescan("watcher-overflow")`,
      `continue`. Выход по `ctx`/`stop` и `ERROR_OPERATION_ABORTED` — без повтора. Файлы:
      `pkg/cfprovider/watcher.go`.
      Проверка: BUILD; TEST1 TestWatcherRealDirectory (существующий).
- [x] 4.2 Тесты в `pkg/cfprovider/watcher_test.go` (реальный каталог `t.TempDir()`, как
      `TestWatcherRealDirectory`; часы — `newFakeClock`):
      `TestWatcherOverflowRequestsLocalRescan` — подмена `watchGetOverlapped` возвращает
      `ERROR_NOTIFY_ENUM_DIR` один раз → одна строка `[watcher_overflow]`,
      `pendingRescan() == ("watcher-overflow", true)`, созданный после файл даёт задание в `db.out`;
      `TestWatcherRetriesOpenAndRecovers` — root отсутствует при старте → `[watcher_degraded]`;
      после создания root и сдвига часов → `[watcher_recovered]`, запрос скана
      `watcher-recovered`, файл даёт задание;
      `TestWatcherStopDuringRetryBackoff` — root отсутствует, `stop` закрыт в паузе → горутина
      завершается за 1 с, попыток открытия ровно 1;
      `TestWatcherBackoffCapsAtMax` — подмена `watchOpenRoot` всегда отказывает → паузы
      1, 2, 4, 8, 16, 30 с (снимок таймеров `fakeClock`).
      Проверка: TEST1 TestWatcherOverflowRequestsLocalRescan, TestWatcherRetriesOpenAndRecovers,
      TestWatcherStopDuringRetryBackoff, TestWatcherBackoffCapsAtMax.
- [x] 4.3 Гейт группы: TEST.

## 5. Роутер, финализация, терминальные исходы

- [x] 5.1 `pkg/cfprovider/ingest.go`, `ingestRouter`: тикер `p.dropPollInterval` (по умолчанию
      2 с); рост `d.Dropped()` → Warn `dispatcher dropped %d job(s) (total %d) [notify_dropped]`
      и `requestLocalRescan("queue-overflow")`. Файлы: `pkg/cfprovider/ingest.go`.
      Проверка: BUILD.
- [x] 5.2 `pkg/cfprovider/ingest.go`, `finalizeIngest`, ветка `default` цепочки пересоздания
      (`ingest.go:3634-3644`): после `settleSelfMutation` — для отказа и для `errSourceStuck`
      вызвать `p.requestDirReconcile(path.Dir(task.fsPath), "recreate-failed")`; текст Warn —
      `recreate placeholder: %v (content uploaded; placeholder restore queued)`. Ветки
      `removeUploadedLocal == false` и `resultExists` не менять. `runIngest`, выход `fi.IsDir()`
      (`ingest.go:3182-3184`): Debug-строка с путём. Файлы: `pkg/cfprovider/ingest.go`.
      Проверка: BUILD.
- [x] 5.3 Тест `TestIngestRouterRequestsRescanOnDispatcherDrop` (`pkg/cfprovider/ingest_test.go`;
      `p.dropPollInterval = 5ms`, диспетчер `cfapi.NewDispatcher` с `DirectoryCreated: 1`,
      роутер в горутине, переполнение очереди `DirectoryCreated`) → одна строка `[notify_dropped]`,
      запрос скана `queue-overflow`.
      Проверка: TEST1 TestIngestRouterRequestsRescanOnDispatcherDrop.
- [x] 5.4 Тест `TestFinalizeRecreateFailureRequestsDirReconcile` (`pkg/cfprovider/ingest_test.go`;
      образец `TestIngestRecreateFailureKeepsBackend`, `ingest_test.go:1767`, store
      `convertFailStore` по пути): после отказа в очереди точечных сверок — `/` с причиной
      `recreate-failed`; `ingestFailed == 1`. Тест
      `TestReconcileLoopDirReconcileRestoresPlaceholder` (`pkg/cfprovider/rescan_test.go`): тот же
      сценарий, затем `p.store` — чистый `fakeStore`, составной hub содержит выгруженную запись;
      `requestDirReconcile` + такт цикла → плейсхолдер создан (`fakeStore.local[local]`),
      пара (inode, путь) в индексе, строка `[dir_reconcile]`; при ошибке листинга — Warn
      `[dir_reconcile]`, цикл продолжает работу. Комментарий теста
      `TestIngestRecreateFailureKeepsBackend` обновить («повторит следующий close/рестарт» →
      «плейсхолдер восстанавливает точечная сверка каталога»).
      Проверка: TEST1 TestFinalizeRecreateFailureRequestsDirReconcile,
      TestReconcileLoopDirReconcileRestoresPlaceholder, TestIngestRecreateFailureKeepsBackend,
      TestIngestRecreateExistsConflict.
- [x] 5.5 Тест `TestIngestNewFileTerminalOutcomes` (`pkg/cfprovider/ingest_test.go`, таблица;
      `logCapture` + `withJournal(t, p)`): успех → строка `uploaded <N> bytes, in sync`, запись
      индекса, журнал пуст; `flushErr` → Warn с путём и `OpUpload`; `writeGate`-отказ записи →
      Warn и `OpUpload`; файл удалён до открытия → Warn `open local` с путём, `backend.creates
      == 0`; после прохода replayer'а (`p.backend = &fakeBackend{dirs: {"/": {}}}`,
      `p.journalRetryBase = 10ms`, `startReplay(t, p)`) выгрузка по пути снята со строкой INFO
      `reason=source_gone_no_entry`; источник занят (3 × sharing violation) → `OpUpload` и
      `[ingest_source_blocked]`.
      Проверка: TEST1 TestIngestNewFileTerminalOutcomes.
- [x] 5.6 Гейт группы: TEST.

## 6. Очистка записи неподтверждённой выгрузки (дефект D5 — proposal.md)

- [x] 6.1 `pkg/cfprovider/journal.go`, `executeUploadOp` (`journal.go:912-942`): проверку идущей
      выгрузки (`errUploadInFlight`) перенести до проверки источника; в ветке `os.IsNotExist`:
      `op.Flushed` → прежний `permanentOpErrorf("local file %s is gone; upload dropped")`; иначе —
      новый метод `(p *Provider) retireUnconfirmedUpload(ctx context.Context, fsPath string) error`
      по блоку кода design.md §7: `p.backend == nil` → Warn `reason=source_gone_listing_failed`,
      снятие; `backendEntryStat(ctx, fsPath)`: `os.ErrNotExist` либо `be.IsDir` → Info
      `reason=source_gone_no_entry`, снятие; `classifyListError(err) == listPermanent` → Warn
      `reason=source_gone_listing_failed`, снятие; прочая ошибка → возврат ошибки (транзиентный
      повтор); запись-файл → `p.journal.ReplaceUploadWithDelete(fsPath, be.Inode)`, Warn
      `reason=source_gone`, `return nil`. Маркер строк — `[journal_source_gone]`.
      `finalizeFlushedOp`, `runJournalReplay`, `ReplaceUploadWithDelete`, `executeDeleteOp` и
      формат `ops.journal` не менять. Файлы: `pkg/cfprovider/journal.go`.
      Проверка: BUILD.
- [x] 6.2 Тест `TestJournalReplaySourceGoneQueuesDelete` (`pkg/cfprovider/journal_test.go`,
      таблица; харнесс `newJournalTestProvider` + `fakeBackend`-листер + `logCapture`; локальный
      файл по пути не существует; для перманентной ошибки листинга — тест-листер в этом файле,
      возвращающий `&permanentListError{...}`). Случаи → ожидание:
      «запись есть» (`backend.files`, `backend.inodes` = 41, запись в листинге с `Inode: 41`) →
      `executeUploadOp` = nil, `OpUpload` по пути нет, ожидает `OpDelete` с `Ino == 41`, одна
      Warn-строка `[journal_source_gone] reason=source_gone` с путём; затем `executeJournalOp`
      удаления → nil, записи в `backend.files` нет, `backend.deletes == 1`;
      «записи нет» (листинг корня пуст) → `isPermanentOpError`, строка INFO
      `reason=source_gone_no_entry`, `OpDelete` нет, `backend.deletes == 0`;
      «листинг транзиентно недоступен» (`failNum = 1`) → ошибка не перманентная, операция
      остаётся, `OpDelete` нет; повторный вызов при успешном пустом листинге снимает операцию;
      «листинг недоступен постоянно» → `isPermanentOpError`, Warn
      `reason=source_gone_listing_failed`, `OpDelete` нет;
      «имя занято каталогом» (запись `IsDir: true`) → снятие, INFO, `OpDelete` нет;
      «квитанция стоит» (`flushedUploadOp`, запись в backend и листинге) → `isPermanentOpError`,
      `OpDelete` нет, `backend.deletes == 0`;
      «выгрузка пути идёт» (`p.trackUpload("/ghost.bin", &uploadHandle{})`, снятие регистрации
      в конце) → `errors.Is(err, errUploadInFlight)`, операция остаётся, `OpDelete` нет;
      «локальная запись появилась снова» (после замены на удаление создан файл по пути) →
      `executeJournalOp` удаления — перманентная ошибка «exists again», `backend.deletes == 0`,
      запись backend на месте.
      Проверка: TEST1 TestJournalReplaySourceGoneQueuesDelete.
- [x] 6.3 Тест `TestJournalReplaySourceGoneCleansCreatedEntry` (`pkg/cfprovider/journal_test.go`,
      сквозной; `newJournalTestProvider`): локальный файл; `backend.flushErr` (отказ `Flush` —
      намерение без квитанции, запись создана); листинг объявляет созданную запись
      (`backend.inodeOf`); `p.runIngest(...)` → запись в `backend.files`, в журнале `OpUpload` без
      квитанции; удалить локальный файл; `startReplay(t, p)`; `clock.advance(time.Second)`;
      ожидание `waitFor`: записи в `backend.files` нет, `j.Len() == 0`, строка
      `reason=source_gone`.
      Проверка: TEST1 TestJournalReplaySourceGoneCleansCreatedEntry.
- [x] 6.4 Гейт группы: TEST (в том числе тесты соседа без правки ожиданий:
      TestJournalReplaySkipsInFlightUpload, TestJournalReplayShorterStaleSourceRefused,
      TestJournalReplayLongerSourceUploads, TestJournalReplayFlushedOpFinalizesWithoutUpload,
      TestRunIngestIntentLeftOnFailure).

## 7. Диагностика plain-файла в `clouddrive status <путь>`

- [x] 7.1 `pkg/cfprovider/scanplain.go`: `func PlainHubStatus(size int64, mtime time.Time,
      inHub bool, e BackendEntry, err error) string` по блоку кода design.md §6 (строки
      байт-в-байт: `name in hub; local newer|equal|older|same time, different size; not
      uploaded by the scan (...)`, `name not in hub; the scan uploads it as a new file`, `name
      in hub is a directory; not uploaded by the scan`, `not checked (hub listing failed: %v);
      ...`). Файлы: `pkg/cfprovider/scanplain.go`.
      Проверка: BUILD.
- [x] 7.2 Тест `TestPlainHubStatus` (`pkg/cfprovider/scanplain_test.go`, таблица): локаль новее
      → `name in hub; local newer` и суффикс `not uploaded by the scan (only a change made while
      serve is running is uploaded)`; равны → `local equal`; старше → `local older`; размер
      разошёлся в допуске → `local same time, different size`; имени нет → `name not in hub`;
      запись hub — каталог → `name in hub is a directory`; ошибка листинга → `not checked (hub
      listing failed`.
      Проверка: TEST1 TestPlainHubStatus.
- [x] 7.3 `cmd/clouddrive.go`: `cloudDriveStatusPath` — при `cfapi.IsNotAPlaceholder(ierr)` в
      ветке `state == 0` выводить `plain` (прочие ошибки запроса — прежний текст
      `placeholder state query failed (...)`) и строку `Hub:` после `State:`;
      `cloudDrivePlainHubLine(c, indexPath, fi)` по design.md §6 (второй аргумент `META-URL` не
      задан → `not checked (pass META-URL as the second argument to compare the name with the
      hub)`; задан → `buildCloudDriveStack`, листинг родителя
      `cfprovider.NewBackendFS(stack.fsys).List`, поиск без учёта регистра,
      `cfprovider.PlainHubStatus`); `ArgsUsage` команды — `[PATH] [META-URL]`. Вывод для
      плейсхолдеров, `status` без пути и форматы существующих строк (`Path:`, `Index path:`,
      `Index:`, `State:`) не менять. Файлы: `cmd/clouddrive.go`.
      Проверка: BUILD; VET; CMD.
- [x] 7.4 Гейт группы: BUILD, VET, CMD.

## 8. Верификация

- [x] 8.1 Сборка и vet: BUILD и VET — exit 0. Замечания VET в `./cmd` вне изменённого
      `clouddrive.go` — pre-existing: зафиксировать в этом файле, не чинить.
- [x] 8.2 Тесты по матрице: TEST — `ok` для `pkg/cfprovider`, `pkg/cfapi`, `pkg/fs`; CMD — `ok`
      (срез `Clouddrive|CloudDrive|Hydrate`). `pkg/vfs` в гейты не входит (не собирается
      pre-existing: `owner_override_test.go` → unix-only `SetAttr`).
- [x] 8.3 GOFMT — пусто (`gofmt -l pkg/cfprovider cmd/clouddrive.go`).
- [x] 8.4 LINT — если golangci-lint v2 установлен на машине запуска: без замечаний по новым и
      изменённым файлам (конфиг `.golangci.yml` версии 2). Если не установлен — зафиксировать
      факт в этом файле; обязательная проверка в любом случае — GOFMT (пусто) и VET (без
      замечаний); другой версией golangci-lint не подменять.
- [x] 8.5 Grep-критерии (вывод приложить к tasks.md при apply):
      `grep -n 'local changes are detected by close notifications only' pkg/cfprovider/watcher.go`
      — 0 совпадений (выход без повтора удалён);
      `grep -n '\[watcher_overflow\]\|\[watcher_degraded\]\|\[watcher_recovered\]\|\[notify_dropped\]\|\[scan_plain_kept\]\|\[scan_plain_held\]\|\[scan_plain_unproven\]\|\[scan_local_dir\]\|\[dir_reconcile\]' pkg/cfprovider/*.go`
      — каждый из девяти маркеров встречается в не-тестовом файле;
      `grep -n 'local scan %s: local file without placeholder; upload queued' pkg/cfprovider/walk.go`
      — 0 совпадений (безусловная постановка удалена);
      `grep -n 'placeholder restore queued' pkg/cfprovider/ingest.go` — 1 совпадение;
      `grep -n 'compareVersion' pkg/cfprovider/scanplain.go` — встречается только внутри
      `PlainHubStatus` (сверка версий не участвует в решении скана);
      `grep -n 'journal_source_gone' pkg/cfprovider/journal.go` — 4 совпадения маркера при 3
      различных reason (`source_gone`, `source_gone_no_entry`,
      `reason=source_gone_listing_failed` × 2 — листер не подключён и листинг перманентно
      недоступен, ветки design §7);
      `grep -n 'retireUnconfirmedUpload' pkg/cfprovider/journal.go` — 3 совпадения (объявление,
      вызов и doc-комментарий функции).
- [x] 8.6 Живой стенд Windows (основная сессия / владелец; требует зарегистрированного sync
      root и движка). Контрольные числа зонда 17:50: 1750 plain-файлов вне индекса, из них
      1163 новее по mtime, 72 равны, 15 старше (итого 1250 с именами в hub), 500 в 151 каталоге
      отсутствуют в hub. Проверки после запуска `serve`:
      (а) строка `local scan:` — ровно одна за проход; `plain-kept=1250`; ни одной строки
      `ingest <путь>` для путей из 1250 (шторма выгрузок нет); при `--log-level debug` число
      строк `[scan_plain_kept] reason=name_in_hub` за проход равно 1250;
      (б) для 2–3 plain-файлов с именами в hub команда `juicefs clouddrive status <путь>
      META-URL` выводит `State: ... plain ...` и строку `Hub: ... name in hub; local
      newer|equal|older ...; not uploaded by the scan`; без META-URL — `Hub: ... not checked`;
      для плейсхолдера строка `Hub:` не выводится; строки `Path:`, `Index path:`, `Index:` —
      прежнего формата;
      (в) свидетели владельца (`clockwork-3-1GB.bin`, `clockwork-3-1GB.bin.sha256`,
      `pangoccioli_30s_play-now.mov`) — `juicefs clouddrive status <путь>` сообщает
      «плейсхолдер, in-sync», `hash` совпадает с SHA-256 локального файла до замены;
      (г) 500 local-only файлов (151 каталог) выгружаются как новые — ожидаемый эффект первого
      старта; ход — по `[progress] ingest:`;
      (д) в каталоге, созданном при остановленном `serve`, файл выгружается после старта;
      (е) cold-плейсхолдеры in-sync не получают задач выгрузки.
      Отмечено оркестратором 2026-12-20 00:33 (Integration #2, часть 3 и
      после неё; app-режим, сборка линии `2c26169c`; таблица —
      `integration-2-results.md`, раздел «write-meta-create, задача
      8.6»). Контрольные числа дрейфовали с зонда 17:50 (стенд живой):
      сейчас `plain-kept=1178` при `queued-upload=0`, и это же число
      строк `[scan_plain_kept] reason=name_in_hub` на проход (1178 и
      1178 в двух проходах ручного сеанса int2h, 2356 и 4712 за два
      прохода); строка `local scan:` — ровно одна за проход; пересечение
      `ingest <путь>` (1409 строк) с сохранёнными файлами — 0, все
      `ingest /clockwork/…` — тестовые (а). `status` трёх plain-файлов с
      именем в hub (`.xml`, `.exr`, `.prproj`): без META — `Hub: not
      checked`; с META — `State: plain (0x00000000)`, `Hub: name in hub;
      local older|newer; not uploaded by the scan …`; `Path:`, `Index
      path:`, `Index:` прежнего формата; у плейсхолдера строки `Hub:`
      нет — 12/12 (б). Свидетели владельца в `_clockwork_test`: `status`
      — `State: placeholder, dehydrated (in-sync)`, `Broken: no`; сверка
      `clouddrive hash` с сайдкарами 3/3 — `clockwork-2-1GB.bin` =
      `clockwork-2.sha256` (`f93701b9…`), `clockwork-3-1GB.bin` =
      `clockwork-3-1GB.bin.sha256` (`1dcbbc8d…`),
      `clockwork-test-1GB.bin` = `clockwork-test.sha256` (`26b86e68…`),
      124–142 с на 1 ГиБ (`gates-witness-hash.ps1`, `app2-witness.log`);
      после сверки файлы возвращены в холодное состояние командой
      `dehydrate` (в). Local-only файлы выгружены при первом старте:
      18.12 23:20:39 первый скан `queued-upload=102 adopted=5
      journal-held=2`, за час 23 — 500 файлов и 14 каталогов
      `/04_projects/…` (`ingest …: uploaded … in sync`), далее
      `queued-upload=0` (г). Файл, созданный при остановленном serve
      (`clockwork\mc-230038\stopped.bin`, 1 МиБ, 23:00:38): `ingest …:
      uploaded 1048576 bytes, in sync` в 23:01:28 (5 с после
      готовности), `status` — плейсхолдер in-sync (inode 123906),
      `clouddrive hash` = sha256 локального файла до старта (д).
      `queued-upload=0` в каждом скане при 1178 plain и тысячах холодных
      плейсхолдеров (е). Попутно: `clouddrive hash` требует путь
      относительно корня (с абсолютным Windows-путём отвечает `FATAL:
      open /C:/…`).

## Definition of Done

- BUILD — exit 0; VET — без замечаний.
- TEST — зелёный для `./pkg/cfprovider/... ./pkg/cfapi/... ./pkg/fs/...` (теги
  `cfapionly,nosqlite,nogspt,nogateway,nowebdav`); CMD — зелёный в срезе
  `-run 'Clouddrive|CloudDrive|Hydrate'`. Известные pre-existing провалы вне матрицы (`./cmd/...`
  целиком, тесты `pkg/vfs`) change не чинит и не скрывает.
- Все тесты, на которые ссылается `specs/domain-cfapi-provider/spec.md` (строки `Verified-by`
  с пометкой `[НОВЫЙ ТЕСТ]`), существуют под теми же именами в тех же файлах и зелёные.
- Существующие тесты, не перечисленные в 1.7 и 5.4, зелёные без правки ожиданий; если правка
  понадобится — она объясняется в этом файле.
- GOFMT пусто; VET без замечаний — обязательные проверки. LINT — если golangci-lint v2 доступен
  на машине запуска; его отсутствие фиксируется в этом файле.
- Grep-критерии 8.5 выполнены, вывод приложен.
- 8.6 выполнен на стенде либо явно перенесён владельцем с записью в этот файл.
- Границы соблюдены: `pkg/cfapi`, `pkg/fs`, `pkg/meta`, `openspec/specs/` не изменены; `cmd/` —
  только функции `cloudDriveStatus`, `cloudDriveStatusPath` и новый хелпер строки `Hub:` в
  `cmd/clouddrive.go`; `executeUploadOp` изменён только в ветке «источник отсутствует» и
  порядком проверки идущей выгрузки; `finalizeFlushedOp`, `runJournalReplay`,
  `ReplaceUploadWithDelete`, `executeDeleteOp`, формат `ops.journal` и порядок `runIngest` не
  изменены.

## Workflow follow-up

- `openspec validate fix-cfapi-write-meta-create --strict` — запускает оркестратор (единственное
  ожидаемое предупреждение: описание MODIFIED «Сверка при старте» длиннее 500 символов —
  пре-существующий класс SoT, не чинить в этом change).
- После реализации и ревью — `openspec archive fix-cfapi-write-meta-create --yes`.
- Согласовано с `fix-cfapi-replay-idempotency` (design.md, Integration Points): инвариант
  «backend подтверждает только полный и неподвижный источник»; скан его не обходит; случай
  «после `Flush` удаление занято» ведёт replay-change (намерение остаётся, повтор — только
  финализация по квитанции); открытый вопрос соседа «пустая запись у оборванной выгрузки при
  исчезнувшем источнике» закрыт этим change (группа 6).
- Передать владельцу вопросы design.md (Open Questions): конфликтная копия для plain-файла с
  именем в hub (офлайн-правка не выгружается автоматически); файловые символические ссылки при
  скане; удаление записи при исчезнувшем источнике только по отметке «создана этой выгрузкой»;
  снятие без удаления операции с квитанцией при исчезнувшем источнике. Follow-up: вынос
  классификации из цикла watcher'а.
- Follow-up финального интеграционного ревью (worktree fix-cfapi-followups): `status [PATH]`
  не гидрирует — state-запрос атрибутным доступом (`cfapi.PlaceholderStateByPath` через
  `placeholderQueryOpenMode`; дефект найден на стенде 18.12 23:41, Risks design.md;
  `TestPlaceholderStateByPathAttributesOnly` + хук `placeholderQueryCreateFile` в pkg/cfapi).

## Apply-заметки (исполнитель, 2026-12-18)

- 8.4: golangci-lint v2 на машине запуска недоступен — LINT не выполнялся;
  обязательные проверки GOFMT (эквивалент `diff <(gofmt <file>) <(tr -d '
  ' <file)`
  по каждому изменённому/новому .go — пусто) и VET (exit 0) — выполнены.
- 8.4 (дополнение 2026-12-19, Integration #2): golangci-lint v2.1.6 доступен. Прогон
  `golangci-lint run --build-tags T --new-from-rev=7f687aae ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...`
  по всей волне: единственные новые замечания — pkg/cfprovider/rescan.go (errcheck: непроверенная
  ошибка `runLocalScan` в горутине точечных пересканов; unused: `pendingDirReconciles` — тестовый
  хелпер в производственном коде, `.golangci.yml` `run.tests: false`). Устранены follow-up-коммитом
  (ревью APPROVED): ошибка логируется Debug (наружу `runLocalScan` отдаёт только отмену ctx, отказы
  скана логирует сама), хелпер перенесён в rescan_test.go без изменений; `--new-from-rev` — 0 замечаний.
  Остальные замечания линтера в пакете — пре-существующие, вне строк change.
- 8.5: текст критериев приведён в соответствие с кодом (4 вхождения
  `journal_source_gone` / 3 `retireUnconfirmedUpload`, итерация 2 ревью).
- 1.4, уточнение «повторный скан — listCalls тот же»: повторный проход
  переоценивает plain-файлы (design.md Risks: «каждые 15 минут они лишь
  переоцениваются») и листит каталог по одному разу за КАЖДЫЙ проход
  (спека MODIFIED «Сверка при старте»: «не более одного на каталог за
  проход скана»). В TestRunLocalScanPlainHubNameKept за два прохода
  listCalls == 2; новых задач и мутаций при повторе нет (сценарий
  «Повторный проход без изменений»).
- Мутационные пробы (тест реально падает без правки, файл восстановлен):
  - правило `name_in_hub` (scanplain.go, Keep→Upload): падают
    TestClassifyScanPlain, TestRunLocalScanPlainHubNameKept,
    TestRunLocalScanPlainHubNameNeverQueued;
  - гард `journal-held` (scanplain.go, убран HasOpsFor): падает
    TestClassifyScanPlain/journal_delete->_held;
  - потолок `unproven-retry` (walk.go, потолок снят): падает
    TestReconcileLoopRetriesUnproven («сканов = 14, ожидается 3»);
  - терминальное правило D5 (journal.go, молчаливое снятие без
    ReplaceUploadWithDelete): падают TestJournalReplaySourceGoneQueuesDelete
    и TestJournalReplaySourceGoneCleansCreatedEntry.
- 8.6 (живой стенд Windows) — не выполнялся исполнителем: переносится
  владельцу/основной сессии (стенд-гейт).
- Пред-существующие замечания VET вне изменённых файлов — не обнаружены
  (VET по ./pkg/cfprovider/... ./cmd — exit 0); тест `pkg/vfs` и полный
  `./cmd/...` — pre-existing провалы вне матрицы, не трогались. Флаки
  `TestEventsRunDegradedRunsFullWalk` (~20%) — pre-existing, вне change.

### Вывод grep-критериев 8.5 (apply 2026-12-18)
```
$ grep -n 'local changes are detected by close notifications only' pkg/cfprovider/watcher.go
(пусто — 0 совпадений)

$ grep -n '\[watcher_overflow\]\|\[watcher_degraded\]\|\[watcher_recovered\]\|\[notify_dropped\]\|\[scan_plain_kept\]\|\[scan_plain_held\]\|\[scan_plain_unproven\]\|\[scan_local_dir\]\|\[dir_reconcile\]' pkg/cfprovider/*.go (без _test)
pkg/cfprovider/rescan.go:233:// Ошибка листинга — Warn [dir_reconcile], цикл продолжает работу.
pkg/cfprovider/rescan.go:236:		logger.Warnf("dir reconcile %s: backend lister unavailable (%s) [dir_reconcile]", dir, reason)
pkg/cfprovider/rescan.go:241:		logger.Warnf("dir reconcile %s: list: %v (%s) [dir_reconcile]", dir, err, reason)
pkg/cfprovider/rescan.go:246:	logger.Infof("dir reconcile %s: completed (%s) [dir_reconcile]", dir, reason)
pkg/cfprovider/scanplain.go:109:		logger.Debugf("local scan %s: plain file, name in hub; kept as is [scan_plain_kept] reason=name_in_hub", rel)
pkg/cfprovider/scanplain.go:112:		logger.Debugf("local scan %s: plain file; journal or active upload holds the path; skipped [scan_plain_held]", rel)
pkg/cfprovider/scanplain.go:115:		logger.Debugf("local scan %s: plain file, hub listing failed; not proven [scan_plain_unproven]", rel)
pkg/cfprovider/scanplain.go:147:		logger.Warnf("local scan %s: name occupied by a backend file; conflict, skipped [scan_local_dir]", rel)
pkg/cfprovider/scanplain.go:152:			logger.Warnf("local scan %s: adopt: %v [scan_local_dir]", rel, perr)
pkg/cfprovider/scanplain.go:160:		logger.Warnf("local scan %s: backend stat: %v; not proven [scan_local_dir]", rel, err)
pkg/cfprovider/scanplain.go:168:		logger.Warnf("local scan %s: create in backend: %v [scan_local_dir]", rel, err)
pkg/cfprovider/reconcile.go:174:				logger.Debugf("reconcile %s: plain file; journal or active upload holds the path; skipped [scan_plain_held]", rel)
pkg/cfprovider/ingest.go:1887:				logger.Warnf("dispatcher dropped %d job(s) (total %d) [notify_dropped]", cur-lastDropped, cur)
pkg/cfprovider/watcher.go:209:// [watcher_degraded] и повтор через нарастающую паузу watcherRetryBase →
pkg/cfprovider/watcher.go:221:		logger.Warnf("watcher %s: stopped; restart in %s [watcher_degraded]", p.root, delay)
pkg/cfprovider/watcher.go:324:// Info [watcher_recovered] и запрос локального скана (первый запуск за
pkg/cfprovider/watcher.go:373:	// [watcher_recovered] — один раз на попытку восстановления, при первом
pkg/cfprovider/watcher.go:402:			logger.Infof("watcher %s: recovered after failure [watcher_recovered]", p.root)
pkg/cfprovider/watcher.go:420:				logger.Warnf("watcher %s: notification buffer overflow, some events lost; rescan requested [watcher_overflow]", p.root)

$ grep -n 'local scan %s: local file without placeholder; upload queued' pkg/cfprovider/walk.go
(пусто — 0 совпадений)

$ grep -n 'placeholder restore queued' pkg/cfprovider/ingest.go
3666:			logger.Warnf("ingest %s: recreate placeholder: %v (content uploaded; placeholder restore queued)", task.fsPath, rerr)

$ grep -n 'compareVersion' pkg/cfprovider/scanplain.go
207:// выгружает plain-файл с именем в hub». compareVersion — только описание,
219:	switch compareVersion(size, mtime, e) {

$ grep -n 'journal_source_gone' pkg/cfprovider/journal.go
972:		logger.Warnf("journal upload %s: source gone before confirmation; backend lister unavailable; upload dropped [journal_source_gone] reason=source_gone_listing_failed", fsPath)
978:		logger.Infof("journal upload %s: source gone before confirmation; no backend entry; upload dropped [journal_source_gone] reason=source_gone_no_entry", fsPath)
981:		logger.Warnf("journal upload %s: source gone before confirmation; parent listing failed permanently (%v); upload dropped [journal_source_gone] reason=source_gone_listing_failed", fsPath, err)
989:	logger.Warnf("journal upload %s: source gone before confirmation; entry queued for delete by inode %d [journal_source_gone] reason=source_gone", fsPath, be.Inode)

$ grep -n 'retireUnconfirmedUpload' pkg/cfprovider/journal.go
949:		return p.retireUnconfirmedUpload(ctx, fsPath)
962:// retireUnconfirmedUpload — источник операции без квитанции исчез (change
970:func (p *Provider) retireUnconfirmedUpload(ctx context.Context, fsPath string) error {
```

## Итерация 2 (ревью): изменения и новые тесты

Правки кода: `executeUploadOp` — перечитывание живой записи по квитанции (M2) и запрос
точечной сверки в ветке квитанции (M4); `retireUnconfirmedUpload` — inode из индекса, вне
индекса — 0 (M1); `MarkFlushed` — append до памяти с восстановлением (NIT 16); `runLocalScan` —
проверка stop-канала между каталогами (M3) и уступка запрошенному обходу; `beginWalk` —
эксклюзивность обхода со сканом с ограниченным ожиданием (M5); `reconcileDirFromHub` —
повторы точечной сверки с паузой и потолком + гейт walkOrScanRunning (M4, NIT 12); гейт
identityPlain для локального каталога в `reconcileDir` (M6); гард `uploadPendingOrActive` в
очередях удаления (M9); Warn с причиной отказа листинга hub — один на каталог за проход (M7);
сброс паузы супервизора watcher'а после успешного эпизода (NIT 10); гард тикера reconciler'а
(NIT 11); `PlainHubStatus` — отдельный текст для локального каталога (NIT 14).

Новые тесты: `TestJournalReplaySourceGoneStaleSnapshotSeesReceipt`,
`TestJournalMarkFlushedAppendFailureRestoresMemory`, подтесты «foreign hub inode kept» /
«matching inode» / «путь вне индекса» в `TestJournalReplaySourceGoneQueuesDelete`,
`TestRunLocalScanStopsBetweenDirs`, `TestWalkStartsAfterScanYields`,
`TestDirReconcileRetriesTransientListError`, `TestDirReconcileRetriesCeiling`,
`TestReconcileDirIdentityGate`, `TestDeleteQueueSkipsUploadPending`,
`TestRunLocalScanPlainHubDirNameKept`, подтесты «name in hub occupied by dir»
(`TestClassifyScanPlain`) и «convert failed» (`TestScanLocalOnlyDirOutcomes`),
`TestIngestFinalizeStuckRequestsDirReconcile`, `TestIngestStopDuringUploadKeepsIntent`;
негативные assertions: `[watcher_recovered]`/`[watcher_degraded]` == 0 в
`TestWatcherOverflowRequestsLocalRescan`, `[notify_dropped]` == 1 без приращения в
`TestIngestRouterRequestsRescanOnDispatcherDrop`, «hub listing failed» Warn в
`TestReconcileLoopRetriesUnproven`, повторный проход local-only каталога в
`TestRunLocalScanDescendsLocalOnlyDir`.

Семантический merge с fix-cfapi-replay-idempotency (2/2) выполнен: executeUploadOp —
один снимок `snap := *op` + живая копия Pending под j.mu для решения retire (нет чтений
op.Flushed по живому указателю; finalizeFlushedOp получает &snap; clearFinalizePendingWarn
в ветке «источник исчез»); воркер снимает только СВОЁ намерение на «open local: gone»
(ackIntent, ts-гвард); все scan-очереди (walk/reconcile) с явным `origin: originScan`;
fi.IsDir — и Debug-строка, и noopExit("directory-source"); provider.go — поля обоих
change'ов (rescan*/walkScanWaitBudget/dirReconcile* + finalizeWarned); journal_test.go —
хвосты обоих без дублей имён; handleLocalRemoved — wm-удаление при REMOVED не менялось,
replay-очистка clearFinalizePendingWarn сохранена.

Follow-up владельцу (ревью финал, п.7 — код НЕ меняется): маркер «backend тронут» в
записи `OpUpload` журнала — retire БЕЗ маркера снимает намерение и запрашивает точечную
сверку каталога, С маркером ставит OpDelete; закрывает residual-риск «исчезновение
источника не по удалению пользователя при незакрытом намерении и нетронутом backend →
при реплее удалится неповреждённая серверная версия» (design.md Risks). Требует
собственного дизайна и решения владельца; вне волны.

Мутационные пробы итерации 2 (реализация мутируется в temp-копии, тест обязан падать):
сужение D5 (inode не из индекса → чужая запись снова удаляется); перечитывание Flushed;
stop-канал в скане; гейт идентичности каталога; `uploadPendingOrActive` в очереди удаления;
«первый запуск без восстановления» (`[watcher_recovered]` на первом запуске); «имя в hub
занято каталогом» (hubNames только из файлов); «потерь нет» (Warn на каждый тик роутера).

## Итерация 3 (ревью финал): изменения и новые тесты

- MAJOR (walkPending): `beginWalk` возвращает `(bool, string)`; `walkPending` снимается на каждом выходе без слота и в зачистке скана (`walk.go`); бюджет — поле `p.walkScanWaitBudget` (дефолт `DefaultWalkScanWaitBudget`); `RunWalk` оборачивает `ErrWalkRunning` с причиной. Тест `TestWalkPendingClearedOnFailedStart` (отмена ctx; бюджет).
- MINOR (race в новых тестах): `createsCount()` под `backend.mu`; `scanHub.setListErr()` под `listMu`; `visited` читается после `<-walkDone`; `opens` → `atomic.Int64`. Гейты `-race -count=5` и `-shuffle=on -count=3` — зелёные.
- MINOR (покрытие): assertion «точечная сверка запрошена» в подтесте `flushed_receipt`; потолок ретраев закреплён (`n == dirReconcileRetriesMax+1`); новые тесты `TestWatcherPauseResetsAfterStableEpisode`, `TestDirReconcileRetryCounterResetsOnSuccess`, `TestDirReconcileSkipsWhileWalkRunning`.
- MINOR (Verified-by): delta-спека дополнена тестами итераций 2–3 (склеенные строки разнесены; ссылка на `TestIngestFinalizeStuckRequestsDirReconcile` у сценария «Зависание финализации»).
- NIT: `executeUploadOp` — снимок `snap := *op`, решения по `snap` и живой копии `Pending` под `j.mu`; `reconcileDirFromHub` — слот локальной активности (`acquireLocalActivity`/`releaseLocalActivity`), populate под слотом; ретрай без блокирующего sleep (`scheduleDirRetry`, `rescanDirNotBefore`, `time.AfterFunc` → `rescanWake`).
- РИСК D5 (решение оркестратора, код не менялся): правило симметрично живому пути `handleLocalRemoved`; residual-риск и follow-up «маркер backend тронут» — design.md (Risks, Open Questions) и Workflow follow-up.
- Мутации (temp-копия): f1 (сброс по бюджету), f2 (потолок ретраев), f3 (сброс паузы watcher), f4 (сброс счётчика), f5 (гейт слота), f6 (живая копия Flushed), f7 (запрос сверки в ветке квитанции), f8b (будильник) — убиты; f1c/g1/g3 (избыточные сбросы флага) — эквивалентные мутанты.
- Follow-up вне change (ревью итерации 3): `Stop()` при занятом слоте упирается в потолок ожидания (2 с, `[ingest_stop_cap]`; тот же класс на HEAD); стартовый `RunLocalScan` пропускается без повтора, если слот держит точечная сверка (ждёт периодического); счётчик `rescanDirRetries[dir]` не сбрасывается при дропе гейтом или перманентной ошибкой листинга; таймеры `time.AfterFunc` не останавливаются при Stop (одноразовые, ≤ 2 с, паники нет).
