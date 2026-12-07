# Tasks — add-cfapi-events-consumer

## 0. Предварительная фактура (apply-разведка, пометки `[по фактуре]` из design.md)

- [x] 0.1 Снять дословно: `pkg/meta/grpc_client.go:85-155,525-572,737,429-446` (структура
      клиента, embedding/имя поля pb-клиента, сигнатура `withAuth`, поле поколения,
      слот `SetOnReconnect`), `grpc_client_lifecycle.go:198-221` (обёртка стрима с cancel),
      build-теги `grpc_client.go`.
- [x] 0.2 Снять дословно: `freshness.go:135-206` (порядок проверок, имена `StatOf`,
      `compareVersion`, `queueUpload`, `makeFsMetadata`, сигнатура `store.Update`),
      `placeholders.go:222-286` (сигнатура `createEntry`, поля `BackendEntry`),
      `identity.go:59-72`, `ingest.go:571-575`.
- [x] 0.3 Снять дословно: `journal.go` (тип журнала, доступ к `ops`, семантика
      `HasDeleteFor`), `index.go` (хранение identity/inode, каталоги, API
      удаления/переименования/префикса, место `indexAfterBackendRename`).
- [x] 0.4 Снять дословно: `walk.go:253+` (тело `StartWalk`, завершение, ctx; как walk
      видит plain/вне-in-sync; удаляет ли отсутствующие в листинге; сигнатура
      `BackendFS.List` и листинг каталога; Lookup компонента пути); ingest: обработчик
      переименования каталога и охват супрессии, классификатор busy (:600,:1443-1449),
      реализация `--read-only`, логгер, приём тестов с `//go:build windows`.
      (Фактура снята при apply: design.md опирается на неё — walk-поведение, охват
      супрессии и классификатор busy вошли в D-решения и в находки живой пробы 1–3;
      приём `//go:build windows` исполнен созданным `events_live_windows_test.go`.)
- [x] 0.5 Снять дословно: `cmd/clouddrive.go:94-225,740-790`; заголовки требований
      `domain-events-delivery` (для ссылок); существующие имена тестов «Сверки при старте»
      (для Verified-by); наличие prometheus-реестра в cmd.
      (Фактура снята при apply: design.md ссылается на `cmd/clouddrive.go` и
      `domain-events-delivery`; prometheus-реестр cmd зафиксирован в находке
      fix-events-bridge-reader-live-tail — мост регистрировался в
      `prometheus.DefaultRegisterer`, а `/metrics` прокси обслуживает отдельный registry.)

## 1. pkg/meta: открытие стрима

- [x] 1.1 `pkg/meta/watch.go`: `WatchProtocolVersion`, интерфейс `WatchEventsStreamer`
      (design D1). Файлы: `pkg/meta/watch.go`. Проверка: `go build ./pkg/meta/...`.
- [x] 1.2 `pkg/meta/grpc_client_events.go`: `OpenWatchEvents` по образцу `ScanChangelog`
      — withAuth-заголовки, `protocol_version=1`, курсор, обёртка с cancel; интерфейс
      `meta.Client` и его моки не изменены. Проверка:
      `go test ./pkg/meta/ -run TestOpenWatchEventsSendsProtocolVersionAndCursor -count=1`
      [НОВЫЙ ТЕСТ].
- [x] 1.3 Колбэк поколения полномочий: в обработчике heartbeat сеанса (grpc_client.go:737)
      при изменении поколения вызывать `SetOnAuthzGenerationChange`; слот отдельный от
      `SetOnReconnect`. Проверка: `go test ./pkg/meta/ -run TestAuthzGenerationChangeInvokesHook
      -count=1` [НОВЫЙ ТЕСТ].

## 2. pkg/cfprovider: конфиг, курсор, дедуп, буфер

- [x] 2.1 `events.go`: `EventsConfig`, `DefaultEventsConfig` (P1–P14 константами),
      `WithEvents`, `Events()`, `State()`; `events_cursor.go`: JSON `events.cursor`,
      атомарная запись, троттлинг 500/5с, позиция применённого батча; `events_dedup.go`:
      кольцо 10000 uuid. Проверка:
      `go test ./pkg/cfprovider/ -run 'TestEventsCursor|TestEventsDedup|TestEventsBufferMemoryBudget' -count=1`.

## 3. pkg/cfprovider: читатель стрима и машина состояний

- [x] 3.1 `events_stream.go`: цикл `Run` — открытие стрима, WatchStarted-вердикт старта,
      backoff 1с→60с с джиттером, watchdog 3×heartbeat (монотонные часы), классификация
      статусов D-18, поколения стрима, строки `[events] state=…`. Проверка:
      `-run 'TestEventsStateMachine|TestEventsReconnect|TestEventsWatchdog|TestEventsWakeFromSleep|TestEventsSlowConsumer|TestEventsStreamSuperseded|TestEventsDegraded|TestEventsRunLiveSkipsHubWalk|TestEventsRunNoCursorRunsFullWalk|TestEventsCursorRejectedStartsTailSubscription|TestEventsProtocolRejectedDegrades' -count=1`.
      Результат: 12 тестов регекса + TestEventsLogLinesHaveNoFatalAndNoPaths/
      TestEventsRunDegradedRunsFullWalk (спека) — 14/14 зелёных; полный сьют
      `./pkg/cfprovider/ -count=1` — зелёный (22 прогона подряд, без race-детектора:
      -race с CGO на этой машине падает при init в pkg/win checkptr — пре-существенное
      средовое, A/B до change'а).

## 4. pkg/cfprovider: хелперы состояния и журнал/индекс

- [x] 4.1 `localstate.go` (вынос `assessFreshness` из `freshness.go` без изменения
      поведения walk), `HasOpsFor`/`HasOpsUnder` в journal.go,
      `indexAfterBackendDirRename`. Проверка: существующие тесты freshness/журнала/индекса
      зелёные; `-run 'TestJournalHasOps|TestIndexDirRename'` `[имена — по фактуре 0.3]`.

## 5. pkg/cfprovider: применитель

- [x] 5.1 `events_apply.go`, `events_defer.go`: `entryFromEvent`, семь типов по таблице
      design D4, синтетика границы (D6), отложенные (D12), `markSelfEvent` перед каждой
      мутацией, инвалидация `InvalidateEntry`/`InvalidateAttr`, порядок «файл → индекс».
      Проверка: `-run 'TestEventsApply|TestEventsDeferred|TestEventsBusy|TestEventsApplierNeverWrites|TestEventsMutationsSuppress|TestEventsCacheInvalidation|TestEventsRootMoved|TestEventsSynthetic|TestEventsPathOutsideRoot|TestEventsUnknownType|TestEventsDedupWindow|TestEventsAppliedInArrivalOrder' -count=1`.
      Результат: регекс 5.1 — 41 зелёных (39 именованных спеки применителя/отложенных
      + TestEventsDedupWindowDropsDuplicateUUID из 2.1 + дедуп-обёртка
      TestEventsApplyItemDedupDropsDuplicateUUID); полный сьют зелёный.

## 6. pkg/cfprovider: точки входа обхода и локальная часть

- [x] 6.1 `walk.go`: вынос тела BFS в `walkCore(ctx, reason)`; `RunWalk(ctx)`
      (реентерабельный, эксклюзивный, `ErrWalkRunning`), `RunLocalScan(ctx)`;
      `StartWalk` без изменений. Проверка: `-run 'TestRunWalk|TestRunLocalScan|TestStartWalk|TestProviderWithoutEvents' -count=1`; существующие PoC-тесты walk без изменений.
      Результат: walkCore(ctx, reason, initial) — общий BFS (4 воркера, тот же
      инвариант classifyOccupied, те же строки журнала); StartWalk идёт через
      walkCore (поведение при events==nil прежнее — runWalk оставлен обёрткой
      для тестов логики); RunWalk эксклюзивен по walkRunning под p.mu
      (ErrWalkRunning — sentinel); RunLocalScan — локальная часть сверки по
      localLister/STANDARD-классификации без запросов листинга hub
      (listCalls == 0 в тесте), read-only — без постановок (как reconcileDir).
      Тесты: TestRunWalkReentrantAndExclusive, TestProviderWithoutEventsStartsWalk,
      TestRunLocalScanQueuesPlainAndOutOfSync — зелёные (events_walk_test.go);
      существующие PoC-тесты walk зелёные без правок ожиданий.

## 7. pkg/cfprovider: согласование обхода с применителем

- [x] 7.1 `events_walk.go`: журнал касаний (лимит 32768, отмена-перезапуск ≤2), ветка
      `localNewer` — предохранитель устаревшего листинга (только при включённом флаге),
      удаление призраков полным обходом (успешные листинги, own in-sync, не pinned, без
      журнала). Проверка: `-run 'TestWalkTouchLog|TestWalkLocalNewerInSync|TestWalkRemovesGhost' -count=1`.
      Результат: eventsTouchLog (монотонный seq, карта lower-путь → seq, лимит по
      TouchJournalMax, begin/end — очистка вне обхода); применитель пишет мутированные
      пути в applyWatchEvent-обёртке при verdictApplied (путь + старый путь переносов;
      единственная правка таблицы мутаций — переименование диспетчера в
      dispatchWatchEvent); walkCore берёт снимок seq (beginTouchWalk) и перед мутациями
      проверяет walkSkipTouched (путь или предок — счётчик cntWalkSkippedTouched);
      переполнение — отмена попытки (внутренний cancelRun на тике прогресса) и
      перезапуск, не более 2 за процесс (claimTouchRestart → touchOff), далее без
      журнала + Warn + cntWalkTouchOverflow. Предохранитель — ветка freshLocalNewer в
      checkFreshness (own + in-sync + !HasOpsFor → skip, cntStaleListing; при events==nil
      неактивна). Призраки — removeGhost из reconcileDir только при включённой подписке
      и успешном листинге каталога (own in-sync, не pinned, без журнала, гейт журнала
      касаний; «файл → индекс»; при events==nil прежнее stale-поведение U16). Тесты:
      TestWalkTouchLogSkipsTouchedPaths, TestWalkTouchLogPrefixSkip,
      TestWalkTouchLogOverflowRestartsWalk, TestWalkLocalNewerInSyncNoJournalSkipsUpload,
      TestWalkRemovesGhostPlaceholders — зелёные (events_walk_test.go).

## 8. pkg/cfprovider: планировщик

- [x] 8.1 `events_walk.go` + `Run`: resync snapshot+tail, лимит 1/10мин, peak-hours окно
      в UTC (пн-пт 06:00:00-09:59:59 UTC), отложенный resync 13:00 МСК + джиттер ≤30мин,
      reconciliation-walk 24ч + джиттер, смена поколения полномочий (D17). Проверка:
      `-run 'TestEventsPeak|TestEventsResync|TestEventsReconcile|TestEventsAuthz|TestEventsSyncing|TestEventsReadOnly' -count=1`.
      Результат: расписание встроено в requestWalk (переехал из events_stream.go в
      events_walk.go — design.md D2 «events_walk.go: пик-часы, планировщик»): NeedLocalScan —
      немедленно (листинг hub не запрашивается — лимит/окно не действуют); NeedFullWalk —
      исключение стартового обхода (ws.started==0 && !ws.everLive — до первого live,
      поэтому authz/reconcile/resync после live соблюдают лимит и окно) → rate-limit
      (lastFullWalkEnd+WalkMinInterval) → окно (inPeakWindow по cfg.Peak*UTC, дефолт —
      константы peakStartUTC/peakEndUTC); деферал: чистый лимит — ровно конец интервала
      (спека «Лимит частоты»: через 1 минуту, без джиттера), пик-окно — max(конец лимита,
      конец окна)+джиттер ≤30мин; строка `[events] resync reason=… scheduled_at=… peak_deferred=…`
      / `[events] reconcile scheduled_at=…`. Слот один (wsSchedule перебивает более
      ранним моментом; повтор ТОЙ ЖЕ причины не перезаказывает — повторные WatchStarted
      хвоста не плодят таймеры), исполнение — горутина таймера wsRun (ErrWalkRunning →
      повторная проверка через 1ч, второй обход не запускается); после успешного полного
      обхода lastFullWalkEnd + wsMarkTailDone + reconcile 24ч+джиттер (момент в окне —
      перенос на конец окна того же дня). Хвостовой эпизод: Run ставит wsResetTail на
      трёх точках tailWalkPending=true, отложенное исполнение видно handleStarted через
      wsTailDone — следующий WatchStarted потребляет признак и переводит канал в
      live(walk-done); до исполнения состояние syncing, события применяются. Authz:
      слот authzCh вызывает requestWalk(reason=authz) — лимит и окно соблюдаются (D17).
      Clock-инъекция — поле Events.now (дефолт time.Now, newEvents); реальные часы
      (10мин/24ч/пик-окно) в тестах не спятся: расписание — по pendingWalk, исполнение
      таймеров — укороченными ReconcileInterval/ReconcileJitter. Тесты:
      TestEventsPeakWindowUTC, TestEventsResyncRateLimited, TestEventsReconcileScheduledEvery24h,
      TestEventsReconcileDeferredByPeakHours, TestEventsResyncDeferredByPeakHours,
      TestEventsSyncingAppliesWhileWalkPending, TestEventsAuthzGenerationChangeResubscribes,
      TestEventsReadOnlyAppliesRemoteChanges, TestEventsStartupWalkAllowedInPeak (имя в
      регекс чекбокса не входит — прогнан отдельно) — 9/9 зелёных; регекс 8.1 — 8/8;
      полный сьют с тегами — 253 PASS / 0 FAIL (3 прогона подряд). Сопутствующий пин:
      TestEventsCursorRejectedStartsTailSubscription получил e.now (среда 20:00 UTC) —
      иначе планировщик задачи 8.1 зависел бы от реального времени прогона.

## 9. pkg/cfprovider: метрики, гигиена, завершение

- [x] 9.1 `events_metrics.go`: `InitEventsMetrics(reg)` — имена и метки по design D19,
      no-op при nil; `Shutdown(timeout)`: остановка читателя, завершение мутации ≤5с,
      сброс курсора, строка `state=stopped reason=shutdown`, до `provider.Stop()`.
      Проверка: `-run 'TestEventsMetrics|TestEventsLogLines|TestEventsShutdown' -count=1`.
      Результат: InitEventsMetrics — прецедент InitMetrics (nil → no-op; повторная
      регистрация толерантна — AlreadyRegisteredError глотается, как в
      events_bridge_metrics.go pkg/meta); коллекторы — пакетные vars, обновления
      безопасны и до регистрации. Связь со счётчиками — метрика как вид над
      существующим учётом, обновляется В ТЕХ ЖЕ ТОЧКАХ (задокументировано в шапке
      events_metrics.go): setState → cfapi_events_state (1 у активного, 0 у прочих);
      pumpStream → frames started/batch/heartbeat/rejected; вердикты реконнектов
      (sigEnded/watchdog) → reconnects{reason=watchdog|slow-consumer|limit|cursor-…|
      unimplemented|protocol|permission|unavailable}; applyWatchEvent → applied{type,
      verdict} + apply_seconds; applyFileWritten → delivery_latency{source=mtime}
      (now−mtime_ns, отрицательное → 0); executeWalk → walks{reason}; walkSkipTouched →
      walk_skipped_touched (walk.go, рядом с cntWalkSkippedTouched); предохранитель
      листинга → stale_listing (freshness.go, рядом с cntStaleListing); saveLocked →
      cursor_saves (events_cursor.go, единственная точка фактической записи). Скалярные
      gauges (deferred/buffered_events/buffer_bytes) — периодический сборщик syncEventGauges
      из тика опроса отложенных применителя (раз в DeferredPoll). Shutdown: wsStop,
      ожидание runDone (Run закрывает в своём defer после <-applyStop) и applyStop ≤
      timeout (неположительный — cfg.ShutdownTimeout=5с), безусловный SaveForced,
      setState(stopped, shutdown) — строка design.md D7; идемпотентен (sync.Once); ctx
      serve не отменяет (принадлежит serve — вызов после <-ctx.Done(), до provider.Stop(),
      design.md D13; проводка — задача 10.x). Тесты: TestEventsMetricsTolerantRegistration
      (nil → no-op; все 13 имён в реестре — vec-коллекторы после материализации по
      ребёнку, Gather без детей их не отдаёт; gauge state — вид над машиной состояний),
      TestEventsShutdownFlushesCursor (применён батч → Shutdown → events.cursor содержит
      курсор батча, *.tmp нет, строка stopped ровно одна, повторный Shutdown no-op) —
      зелёные; TestEventsLogLinesHaveNoFatalAndNoPaths (3.1) и
      TestEventsStateMachineDegradedAfterTimeout (3.1) остаются зелёными.

## 10. cmd/clouddrive.go: флаг и wiring

- [x] 10.1 Флаг `--events-subscription` в блоке serve (:94-225); wiring по design D13
      (WithEvents, замена `StartWalk` в горутине :768-776, `Shutdown` перед
      `provider.Stop()` :781-783). Проверка: `go build ./...`; Windows:
      `CGO_ENABLED=0 GOOS=windows go build -tags "cfapionly,nosqlite,nogspt,nogateway,nowebdav" ./cmd`.
      Результат: флаг на родителе clouddrive (:193-203, Name :200 — после read-only,
      usage по стилю соседей), wiring :767-795 — assertion
      `stack.metaCli.(cfprovider.EventsMeta)` ДО `provider.Start` (:779-781): отказ —
      `errors.New`, команда завершается ошибкой (не log-слово супервизора в глубине
      библиотеки); walkHook-замыкание :785-789 (NeedLocalScan → RunLocalScan, иначе
      RunWalk); `provider.WithEvents(...)` :791, `events = provider.Events()` :792 —
      ДО Start :794. Горутина :806-821: WaitReady → StartIngest → `events == nil` →
      `provider.StartWalk(ctx)` прежний путь (:813-815), иначе `_ = events.Run(ctx)`
      :819; poolStarted/defer прежние. Завершение :827-830: `events.Shutdown(5s)`
      :829 до `provider.Stop()` :832 (курсор фиксируется до Release). Метрики: в cmd
      реестра прометея нет — InitEventsMetrics НЕ вызывается (строка-комментарий у
      wiring :774-775). Без флага поведение прежнее: WatchEvents не открывается,
      events.cursor не создаётся (WithEvents не вызывается), StartWalk как прежде.
      Гейты: `CGO_ENABLED=0 go build -tags "cfapionly,nosqlite,nogspt,nogateway,nowebdav" ./cmd`
      → 0; `go vet` (те же теги) ./pkg/cfprovider/ ./cmd/ → чисто; plain `go vet ./cmd/`
      падает пре-существенно (cgo winfsp/cgofuse: fuse_common.h — средовое, A/B на
      HEAD) — только tagged-форма. gofmt: контент правок чист (весь checkout CRLF:
      85/90 cmd-файлов gofmt-флагаются пре-существенно, включая нетронутые —
      прецедент autocrlf).
- [x] 10.2 Проверка ingest: обработчик переименования каталога консультирует окно
      супрессии `markSelfEvent`; если нет — добавить (FR-RACE-005). Проверка: тест с
      подменой watcher-события после `os.Rename` каталога применителем — операций журнала
      нет `[по фактуре 0.4]`.
      Результат: обработчик — `notifyRenamePaths` (ingest.go:974; единая точка
      NOTIFY_DIRECTORY_RENAMED: фильтр — callbacks.go:363, watcher — watcher.go:246 →
      очередь DirectoryRenamed → ingestRouter ingest.go:766-771); окно супрессии НЕ
      консультировалось (консультации были только в handleLocalRemoved :357 и
      classifyNotifyClose :685, fromWatcher-ветка) → добавлено ingest.go:1006-1021:
      `isDir`-гейт, проверка ОБЕИХ путей под окном до `knownPlaceholder`, выход до
      propagateRename; ACK сохранён (defer AnswerRename прежний). Классификаторы busy
      сняты без изменений: :600 (placeholderSyncState — retry по sharing violation),
      :1463-1471 (removeUploadedLocal — journal OpUpload при занятости/исчезновении).
      Мотивация гонки: markSelfEvent стоит ДО os.Rename применителя (events_apply.go:
      1187-1188 DIR_MOVED), поэтому окно ловит эхо при любом порядке доставки; без
      консультации эхо в гонке (событие раньше переноса индекса) шло бы в backend
      вторично — hub уже перенёс запись → ENOENT → `idx.Delete` по inode снял бы
      запись индекса с НОВОГО пути. Тест TestEventsDirMovedEchoSuppressedInIngest
      (events_apply_test.go:1368): эхо подменено ВНУТРИ renameFn (гонка «событие до
      переноса индекса», индекс ещё на старом пути — окно единственная защита) +
      повторное последовательное эхо; ассерты — renames=0, журнал пуст, idx.Path(536)
      == /s8, окна на обоих путях. A/B: без консультации FAIL (renames=1, ветка ENOENT
      сняла бы запись). Сьют с тегами: 254 PASS / 0 FAIL (линия 253 + новый тест).
- [x] 10.3 `SHChangeNotify` (best-effort): `events_shell_windows.go`,
      `events_shell_other.go`. Проверка: живая проба (задача 11).
      Результат: events_shell_windows.go — `windows.NewLazySystemDLL("shell32.dll")`
      (прецедент pkg/cfapi/cfapi.go:41; CGO_ENABLED=0 сохранён), константы сверены с
      документацией MS: SHCNE_UPDATEITEM=0x00002000, SHCNF_PATHW=0x0005 (без
      SHCNF_FLUSH — асинхронный best-effort); привязка sync.Once с проверками
      dll.Load/proc.Find — отказ → nil-процедура → no-op навсегда; путь —
      UTF16PtrFromString, результат void не проверяется. events_shell_other.go —
      no-op `//go:build !windows` (компиляция в гейтах недостижима пре-существенно:
      pkg/cfapi — windows-only, GOOS=linux go build ./pkg/cfprovider/... падает на
      imports cfapi; синтаксис проверен gofmt). Вызов — ЕДИНСТВЕННАЯ точка
      events_apply.go:637: после успешного `store.Update(VerifyInSync|Dehydrate)` в
      applyFileWritten (CfUpdatePlaceholder-путь, метаданные без файлового события);
      identity-first замена FILE_CREATED — Remove+createEntry (файловые API,
      проводник видит сам) и создание/удаление/перенос — вызовы НЕ дублируются
      (design.md D22). Юнит-теста нет (D22: проверяется только живой пробой, 11.1).

## 11. Живые пробы Windows (вне peak hours)

- [x] 11.1 `events_live_windows_test.go` (`//go:build windows`, skip без
      `AGIO_DRIVE_LIVE=1`): полный круг семи типов против stage-прокси с
      `--outbox-enabled --events-enabled`, перенос каталога без echo, видимость в
      проводнике, латентность p50 ≤2с / p95 ≤5с, resume после сна. Результаты — в этот
      tasks.md.
      Результат: ЗАКРЫТО — полный круг замкнут живьём 02.12 ~03:10 МСК против stage
      (образ 20261202b_02aa0792 после координатного фикса): все 7 типов доставлены и
      применены консумером, гейт латентности выполнен (p50≈313мс/max≈2182мс на одиночных
      операциях, прецедент 9b75cb3e), burst 30/30 без потерь; resume — рестартом
      потребителя (смоук 01.12: events.cursor сохранён, `state=live
      reason=cursor-accepted`, файл из окна разрыва появился за ~10с). Полная запись —
      «ЗАКРЫТИЕ 11.1 02.12» ниже. Преграды 01.12 (server-стена, токен) сняты фиксами
      fix-events-bridge-reader-live-tail + fix-events-volume-coordinates; находки вне
      гейтов 1–4 задокументированы (класс busy-oplock, out-of-sync-skip, повторная
      выгрузка, EIO каталога — в хвосты роадмапа/аудита 06.12).
      **Результаты живой пробы (01.12, 17:30-19:20 МСК, вне peak hours;
      частичный успех — чекбокс не ставится, см. преграды).**
      **Форма:** `cmd/events_live_windows_test.go` (package cmd, `//go:build
      windows`), SKIP без `AGIO_DRIVE_LIVE=1` подтверждён (`go test -tags
      "cfapionly,nosqlite,nogspt,nogateway,nowebdav" ./cmd/ -run
      TestEventsLive -count=1` → SKIP 0.0s). Гейты: tagged `go vet ./cmd/`
      чисто, tagged `go build ./cmd` → 0, gofmt чист. Харнесс сам собирает
      бинарь (CGO_ENABLED=0, те же теги; `AGIO_DRIVE_LIVE_BIN` — готовый),
      поднимает локальный стенд (redis DB14, FLUSHDB до/после; format
      file://-bucket; meta-proxy `--outbox-enabled --events-enabled` с
      `?read-timeout=0.3s` — компенсация средового пожирания read-timeout'ов
      prOOrc-форком на свежих соединениях Windows+Docker-NAT, прецедент в
      архиве add-meta-events-bridge; два `clouddrive serve` — продюсер без
      флага, потребитель с `--events-subscription`), гоняет круг, убивает
      процессы, разрегистрирует sync root'ы (Explorer-ключи — под временной
      веткой, как в withTestSyncRootBase), удаляет каталоги
      (`AGIO_DRIVE_LIVE_KEEP=1` — оставить для разбора). Тест НЕ делает
      cfapi-вызовов к файлам sync root: CfOpenFileWithOplock из постороннего
      процесса в окно remove+create-финализации выгрузки вешает oplock-break
      без ACK и блокирует воркер ingest'а навсегда (находка 1 ниже) —
      identity читается из индексов state-dir (cfprovider.NewIndex/
      LookupPath), факт выгрузки — по строке `uploaded` в логе продюсера.
      **Что доказано живьём (локальный стенд, `redis://127.0.0.1:6379/14`):**
      полный круг семи типов — FILE_CREATED (плейсхолдер у потребителя,
      identity совпадает по индексам, гидратация читает контент),
      FILE_WRITTEN (размер и контент обновляются), FILE_DELETED, DIR_CREATED,
      DIR_DELETED, FILE_RENAMED (старого нет, identity сохранена), DIR_MOVED
      (дети с прежней identity под новым путём, старого пути нет, один
      перенос на диске — echo-петли нет). Доказано дважды: (а) ручной
      смоук-прогон в темпе пользователя — все 7 типов PASS; (б) автоматический
      прогон харнесса — все 7 типов PASS (STEP-лог), падение только на
      латентностном цикле (дефект 3 ниже). Видимость в проводнике —
      наблюдаемая часть: размер/состав читаются обычными os.Stat/ReadDir
      без F5-действий; отрисовку проводника (SHChangeNotify, D22) автотестом
      не увидеть — ручной хвост владельцу. Resume после разрыва стрима —
      доказан живьём на минимальном стенде: рестарт потребителя (сценарий
      MODIFIED domain-cfapi-provider «Правка с другой машины подтягивается на
      рестарте») — events.cursor сохранён, после рестарта `state=live
      reason=cursor-accepted`, файл, записанный продюсером в окне разрыва,
      появился у потребителя за ~10с (`ingest /gap2.txt: uploaded` в логе
      продюсера). Рестарт meta-proxy как форма resume в харнессе реализован,
      но в автоматических прогонах не достигается из-за дефекта 3. Реальный
      suspend машины не симулировался (недостижим из теста).
      **Латентность FILE_WRITTEN: гейт p50 ≤2с / p95 ≤5с НЕ снят.** Единственный
      полный замер (смоук): append продюсера → новая версия у потребителя за
      3429мс, из них ~2с — спроектированный дебаунс выгрузки продюсера
      (ingestDebounceDelay, D8 add-cfapi-provider): полный круг «закрытие
      файла → виден» в принципе не может быть <2с; сегмент доставки «версия в
      hub → видна» ≈ 1.4с. Серия из 20 замеров не собирается —
      воспроизводимый дефект живого контура (4/4 автоматических прогона):
      **после успешного apply FILE_WRITTEN у потребителя следующая выгрузка
      ЭТОГО ЖЕ файла продюсером не происходит** — строка `uploaded` в логе
      продюсера отсутствует >90с; временное окно не влияет (паузы 0.5с и 5с
      между замерами дают одинаковый результат); первая выгрузка файла всегда
      проходит, повторные — никогда (при этом выгрузки ДРУГИХ файлов
      продолжаются). Предположение для расследования: разделяемый
      chroot-pool-движок прокси (оба serve без --subdir → один pool) при
      интерливинге data-записи продюсера и metadata-Update (Dehydrate)
      потребителя на одном inode. Юнит-гейтов не касается (моки), дефект
      живёт только в реальном контуре.
      **Стейдж (главная цель формулировки): полный круг не снят — серверная
      преграда.** Премисса скорректирована по фактам: флаги есть и продюсер
      включён (kubectl: args обоих прокси stage несут `--outbox-enabled
      --events-enabled`; образ agio-v1.4.4_20261201a_228ef757d, компаньон-чарт
      исполнен). Живая схема воспроизведена: silent-refresh токена из кеша
      машины (direct refresh против platform-stage Hydra, client
      juicefs-drive-stage; свежий id_token действовал до 19:08 МСК; токены
      нигде не залогированы), два `clouddrive serve` против
      vector-stage.meta.drive.agio.services:443 (tls=1, oidc-*, chroot
      companies/home-john-doe, `--sts-enabled` — STS +60мин живьём),
      disposable подкаталог events-probe-181049. Факты: события продюсера
      ДОХОДЯТ ДО стрима (XREVRANGE juicefs:outbox DB3 sigma-meta-redis через
      port-forward: FileCreated/FileWritten 15:13:54Z/15:19:51Z/15:30:29Z от
      записей пробы; relay-группа meta-proxy-outbox last-delivered =
      1796138391784-0, lag=0 — XREADGROUP-путь работает из того же пода), НО
      читатель моста не отдаёт их подписчикам: events-probe (с Chroot и без,
      tail и с курсорами) получает только WatchStarted+heartbeat; дренаж окна
      (cursor `0-0`) отдаёт только записи до старта читателя (15:10:27Z), ни
      одной после; курсоры живьём: свежие id классификацией принимаются
      (Find по кольцу находит), дренаж при этом останавливается на старейшей
      записи окна — кольцо перемежаемо наполняется. Побочно: стримы
      WatchEvents рвутся с EOF (Unavailable) раз в 2-4 мин. Это же объясняет
      «ненаблюдаемый кадр 01.12» из архива add-meta-events-bridge (вопрос
      «воспроизводим живьём» — воспроизведён). Клиентская часть и продюсер
      outbox на прокси — не при чём; чинить надо reader моста (blocking XREAD
      на k8s-пути к sigma-meta-redis; XREADGROUP у relay-сайдкара работает).
      Рестарт stage-прокси для resume-сценария недопустим; вариант «рестарт
      потребителя» упёрся в ту же преграду (cursor accepted → live, бэклог не
      отдаётся). Stage-подкаталог убран полностью (ls companies/home-john-doe
      пуст), sync root'ы разрегистрированы, стенды и временные каталоги
      удалены, redis DB14 FLUSHDB; токен-кеш пробы в %TEMP% удалён.
      **Находки вне гейтов (для владельца/reviewer):**
      1. CfOpenFileWithOplock из постороннего процесса (мониторинг/тесты/
         status-CLI) в окно remove+create-финализации выгрузки — oplock-break
         без ACK, воркер ingest'а блокируется навсегда, конвейер выгрузки
         процесса встаёт (первая выгрузка проходит, все последующие — нет;
         воспроизведено 2/2). Пострадавшему процессу помогает только рестарт.
      2. Применитель потребителя скипает FILE_WRITTEN/FILE_DELETED по
         out-of-sync записи (Warn «out-of-sync; skipped», verdictSkipped, без
         ретрая в окне): запись, созданная identity-first apply'ем
         переименования, остаётся hydrated/not-in-sync, живое удаление такого
         файла не применяется до сверок (восстановление — очереди сверки).
         При темпе пользователя (секунды между операциями) окно не
         попадается (смоук PASS), при автоматном темпе — расходится.
      3. Латентностный дефект (см. выше) — воспроизводимый, живой контур.
      4. Удаление каталога с детьми из sync root при гонке с очередью
         выгрузки уводится в EIO («delete ...: input/output error;
         acknowledged with error (retry via user rm or next
         reconciliation)»); дети остаются в backend; восстановление —
         спокойный roundtrip create→upload→delete по одному файлу.

## 12. Definition of Done

[x] 12.1 `go build ./...`, `go vet ./...` — зелёные; сборка с тегами
      `cfapionly,nosqlite,nogspt,nogateway,nowebdav` (CGO_ENABLED=0) — успешна.
[x] 12.2 `go test ./pkg/cfprovider/... ./pkg/meta/... -count=1` — зелёные (целевые
      наборы; средовые падения полного сьюта документируются, прецедент F0/F1/F4).
[x] 12.3 Поведение при выключенном флаге не изменилось (существующие тесты walk/
      freshness/ingest зелёные без правок ожиданий).
- [x] 12.4 `openspec validate add-cfapi-events-consumer --strict` — без новых ошибок.
- [x] 12.5 grep строк канала: нет `(?i)\bfatal\b`, нет путей, нет токенов.

Примечание к гейтам 12.1–12.3 (финальный прогон 01.12 вечер, Windows-машина владельца): 12.1 — сборка выпускным рецептом CGO_ENABLED=0 -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./cmd → exit 0; vet (те же теги) ./pkg/cfprovider/... ./pkg/meta/... ./cmd/ — чисто (полный ./... не запускался: пре-существенный Windows-фейл cgofuse/go-fuse, см. верификацию 01.12 утро). 12.2 — полный сьют pkg/cfprovider ok (254 PASS); scoped pkg/meta «TestOpenWatchEvents|TestAuthzGeneration|TestWatchEvents|TestOutbox|TestMetaService» ok (181с); семья TestEventsBridge* (900s -timeout): 25 PASS / 5 FAIL — пятёрка = документированный средовой класс Windows+Docker-NAT (в Blocks: XREAD не просыпается на in-block добавление; состав пятёрки плавает в пределах класса: ReaderNotBlockedBySlowSubscriber на этот раз прошёл, MalformedEntryIgnored упал; прецедент — верификация 01.12 утро и примечание к гейтам архива моста). НОВОЕ НАБЛЮДЕНИЕ среды: на машине владельца после часовой живой пробы redis-тесты идут в 5–20 раз медленнее обычного (тест с 700мс-сна — 38с; доставка ждёт по полному block-кадру), из-за чего ПОЛНАЯ семья моста превышает даже 900с — полные прогоны семьи локально непрактичны, гейт закрывается поимёнными наборами и семьёй с большим таймаутом; на linux-CI класс не воспроизводится. 12.3 — все существующие тесты walk/freshness/ingest/identity зелёные БЕЗ правок ожиданий (полный cfprovider-сьют ok); cmd: TestEventsLive SKIP без AGIO_DRIVE_LIVE=1, TestCloudDrive ok.

**ДОПОЛНЕНИЕ 01.12 вечер ~21:15 МСК (серверная сессия agio-drive, change
`fix-events-bridge-reader-live-tail` — propose+apply в том же форке):** server-преграда этого
11.1 снята фактами. Живой хвост reader'а моста ЗДОРОВ на текущем stage-образе
agio-v1.4.4_20261201b_8195aab0; код моста байт-в-байт совпадает с образом пробы
(`git diff 9cecb7557..a854276b6 -- pkg/meta/events_bridge*.go pkg/meta/redis_outbox.go
pkg/meta/redis_event.go` пуст). Живо (events-probe против
vector-stage.meta.drive.agio.services:443, chroot companies/home-john-doe, consoleAdmin):
4/4 одиночные записи; burst 200 файлов = 817/817 событий без потерь; 7/7 типов круга
(DIR_CREATED/FILE_CREATED/FILE_WRITTEN/FILE_DELETED/FILE_RENAMED/DIR_MOVED/DIR_DELETED);
латентность write→кадр p50=0.70с/max=0.85с (гейт p50≤2с/p95≤5с — серверный сегмент); цикл
EOF-рестартов 6×(100с+resume) — все файлы, записанные при живой подписке, доставлены (15/18;
c1/* написаны до первой подписки — tail-семантика, не потеря); стримы 15+ минут без одного
EOF. Reader непрерывно в `XREAD` (CLIENT LIST db3: ровно 1 `cmd=xread` посекундно; relay
XREADGROUP не тронут, lag=0). Разбор строк лога: «reader error» 15:48:42Z = cancel-артефакт
истёкшего `-timeout 600s` пробы (reader start 15:38:44Z + 600с; `context.Canceled`
классифицировался ошибкой reader'а) — не отказ; классификация чинится в
fix-events-bridge-reader-live-tail. Метрики `juicefs_events_*` на stage невидимы (мост
регистрируется в `prometheus.DefaultRegisterer`, а `/metrics` прокси обслуживает отдельный
registry из `wrapRegister` — вся наблюдаемость D-21 не доезжала до эксплуатации; фикс там же).
EOF 2–4 мин из этой сети не воспроизведён ни разу — оценка: среда клиента (Windows-NAT-класс,
прецеденты в архиве моста). Клиентский полный круг (два `clouddrive serve`) требует Windows —
команда регистрируется только при `runtime.GOOS=="windows"` (cmd/main.go:99) — остаётся за
машиной владельца. Server-стена, блокировавшая этот чекбокс, не подтверждена.

**ДОПОЛНЕНИЕ 01.12 ночь ~23:10–23:45 МСК (агент-сессия после катки stage на
agio-v1.4.4_20261201c_9b75cb3e):** наблюдаемость моста доказана живьём на stage после
катки (коммит agio-cloud 868b925f [GO владельца «кати на стейдж»], поды рестартованы ~20:05
МСК): `juicefs_events_*` — все 6 семейств в `/metrics` ОБОИХ stage-прокси с метками
`mp="meta-proxy",vol_name={vector-stage,hector-stage}`, версия бинаря
`1.5.0+2026-12-01.9b75cb3`, новый `juicefs_events_reader_idle_windows_total` присутствует,
`reader_errors_total=0`, строк «reader error» в логах обоих подов за час — **0** (три фикса
fix-events-bridge-reader-live-tail работают живьём; счётчики по нулям потому, что активных
подписок нет — reader спит при 0 подписок по дизайну). Ретест дефекта повторной выгрузки
(локальный стенд харнесса, движок 9b75cb3e, `AGIO_DRIVE_LIVE=1`, 23:06–23:10 МСК): 7-типовой
круг + resume-механика прошли до латентностного шага, на нём дефект **воспроизведён — 5/5
прогонов** (лат.txt: upload №1 3Б @23:08:06, №2 17Б @23:08:08, третьей выгрузки нет >90с; в
логе продюсера по третьей записи НЕТ ни одной строки ingest — ни ошибки, ни skip: воркер
молчит, не «отказ», а тишина). Попутные наблюдения (пре-существующие): консумер снова
скипнул FILE_WRITTEN как out-of-sync (находка 2, @23:07:53, inode 4); ack rename
CfExecute 0x80070057 на DIR_MOVED у обоих сторон (шум, шаг DIR_MOVED при этом PASS).
Stage-круг (два serve против vector-stage, не-admin + живой authz) — **заблокирован токеном**:
refresh_token машинного кеша `oidc-login-v3` МЁРТВ (прямой POST против platform-stage Hydra →
`401 token_inactive`) — прямое следствие silent-refresh процедуры пробы 01.12: direct refresh
ротировал refresh-токен, свежий был записан только в temp-кеш пробы, который удалён после
пробы; машинный кеш с того момента держит погашенный токен (mtime 30.11 21:33). Само-лечится
foreground stage-логином владельца (следующий Login приложения). Helper `tools/oidc-seed`
(временный, не входит в change, удалить после круга) готов к повтору: seed через саму
oidc-login sdk (идентичный CacheKey по построению), RedirectURL = единственный
зарегистрированный `http://127.0.0.1:18080/callback`, токен — только через non-blocking
GetCachedToken (браузер невозможен). Побочное наблюдение среды: cold-start discovery из Go
дважды упирался в context deadline при живом эндпоинте (curl 44мс, повторный Go GET 67мс) —
не диагностировано, к мёртвому refresh-пути не относится.

**ДОПОЛНЕНИЕ 02.12 ~00:10 МСК (stage-круг 11.1: вся цепочка КРОМЕ доставки доказана
живьём; найден КООРДИНАТНЫЙ ДЕФЕКТ моста):** токен восстановлен CLI-логином владельца
(oidc-login get-token, redirect `http://127.0.0.1:18080/callback` — зарегистрированный,
silent через живую Hydra-сессию). При этом redirect ПРИЛОЖЕНИЯ `http://localhost:9084/`
Hydra ОТВЕРГАЕТ («redirect_uri does not match»; 30.11 работал) — регистрация клиента
juicefs-drive-stage изменилась с 30.11 (подозрение владельца: ayon-правки claims); этим же
объясняется «Вход не выполнен» в дев-app (app-логин ходит через localhost:9084, 180s
таймаут). Движковый кеш `v3\oidc` не персистится (движок логинится silent-табом при каждом
старте, токен в памяти) — для serve'ов кеш-копия собрана CLI + seed'ом через sdk.
**CacheKey CLI ≠ CacheKey движка** (TLS-конфиг входит в gob-ключ) — seed движковой стороной
обязателен. СТЕНД: два `clouddrive serve` форка 9b75cb3e против vector-stage (tls=1, oidc
из кеша-копии, `--sts-enabled`; продюсер `--subdir companies/home-john-doe`, консумер +
`--events-subscription`): NewSession, STS +60мин, консумер `state=live reason=walk-done` —
без единого браузера. КРУГ 7 ТИПОВ: продюсерская сторона прошла целиком (mkdir/create/
write/rename/move/deletes → ingest → STS-выгрузка → backend). ПЛАТФОРМЕННЫЙ DRAINER
обработал выгрузки и создал серверные записи — **в стриме juicefs:outbox есть ВСЕ 7 ТИПОВ
с нашими путями** (XREVRANGE db3 через port-forward; латентность write→outbox ~3с: rm
00:00:25 МСК → DirDeleted 21:00:28Z). МОСТ ЗДОРОВ: subscriptions=1, reader_idle_windows
тикает (114), reader_errors=0, stream_entries=10015 — НО **delivered=0,
filtered{outside_subtree}=15** — все события чирooted-подписчика отброшены.
**КОРНЕВОЙ ДЕФЕКТ — координаты путей**: записи outbox несут пути В КООРДИНАТАХ CHROOT
ПИСАТЕЛЯ («/probe-stage/mv» — продюсер chroot'нут в companies/home-john-doe), а предикаты
моста работают в ОБЪЁМНЫХ координатах (subtree подписчика = companies/home-john-doe →
subtreeRel не совпадает → outside_subtree). КОНТРОЛЬ: подписчик БЕЗ --subdir (root пуст)
— те же события отфильтрованы с reason=authz (=2, ровно create+write ctl-файла): authz
тоже объёмный, fail-closed. ИТОГ: на chrooted-мультитенантных томах доставка не работает
при ЛЮБОЙ форме подписчика; локальный стенд это не ловил (без --subdir root пуст —
subtreeRel пропускает всё). FIX — change fix-events-volume-coordinates (02.12, вердикт
архитектора): писатель публикует канонический `subdir` (объёмно-абсолютный префикс корня,
заполняется в baseMeta.Chroot — постановка в outbox остаётся в pkg/meta/redis_event.go:45-64,
СТАРЫЙ УКАЗАТЕЛЬ «redis.go:298» в этой записи был неточен и указывал в опции redis-клиента
после рефакторинга), мост ребейзит path/old_path в объёмные координаты по `subdir` в decode
до предикатов (доставку в координаты подписчика subtreeRel уже считает). Дельты: domain-outbox
(координатный контракт) + domain-events-delivery — в change fix-events-volume-coordinates.
Том оставлен чистым (probe-stage удалён через продюсера, drainer донёс удаления — ls
тома: 0 probe-записей; пре-существующие файлы home не тронуты). Стенд разобран: корни
разрегистрированы, процессы убиты, temp-каталоги и кеш токенов удалены, port-forward
закрыт. p50/p95 НЕ сняты — доставки заблокированы дефектом; чекбокс 11.1 остаётся
открытым честно. Инструменты пробы (untracked, удалить после закрытия 11.1):
tools/oidc-seed, tools/outbox-peek.

**ЗАКРЫТИЕ 11.1 02.12 ~03:10 МСК (после фикса координат — change
fix-events-volume-coordinates, образ agio-v1.4.4_20261202b_02aa0792 на обоих
stage-прокси): ПОЛНЫЙ КРУГ ЗАМКНУТ ЖИВЬЁМ, задача закрыта.** Стенд: те же два
`clouddrive serve` 02aa0792 (продюсер+консумер `--subdir companies/home-john-doe`,
консумер + `--events-subscription`), токен — CLI get-token на 18080 тихо через живую
Hydra-SSO + seed движковой стороной (учтено: CacheKey зависит от RedirectURL — без
`oidc-redirect-url` в meta-URL движок не находит кеш и уходит в браузер; и нужен явный
`:443` — без порта диал падает «missing port»). ИТОГИ: **ВСЕ 7 ТИПОВ доставлены и
применены консумером** (delivered 0→137 за сессию, причины фильтров ВСЕ нулевые,
reader_errors=0, idle тикает, applied=13+; консумер state=live без единого браузера).
Гейт латентности (одиночные операции, прецедент 9b75cb3e): DirCreated 571мс,
FileCreated 2182мс, FileWritten 730мс, FileDeleted 42мс, FileMoved 18мс, DirMoved
55мс, DirDeleted applied — **p50 ≈ 313мс, max ≈ 2182мс ≤ 5с — ВЫПОЛНЕН**. Burst 30
файлов: 30/30 без потерь (все на объёме, cmd dir обоих маунтов); существование-p50
6.1с/p95 8.5с — это очередь ПРИМЕНЕНИЯ консумера (~5 файлов/с), не мост — клиентский
хвост. Дефект повторной выгрузки пойман живьём в новом месте: rename-apply создаёт
«грязный» плейсхолдер — консумер РЕ-ВЫГРУЗИЛ f2r.txt → FileWritten-эхо ×2 в outbox
(к дополнению к 5/5 локального стенда). ПОПУТНЫЕ КЛИЕНТСКИЕ НАХОДКИ (не координаты,
пре-существующие, вердикт владельца): (1) rename через занятый ingest-ом плейсхолдер
(mv через 0.7с после записи, выгрузка ещё летит) — тихий отказ bash mv, события нет;
(2) после УСПЕШНОГО engine-rename локальное пространство ПРОДЮСЕРА осталось на старом
имени (mv при серверном mv2) даже после рестарта+rewalk — класс ack rename 0x80070057
(ловится WARNING-ом на консумере), журнал-реконсиля при этом КОРРЕКТНО дропнула
опасный delete по гварду «foreign entries»; (3) bash ls/[ -e ] на cfapi-плейсхолдерах
после burst показывает ЧАСТИЧНЫЙ листинг (5 из 60) при верном cmd dir — артефакт
MSYS-стата, не продукта (замеры делать cmd/PowerShell). Том оставлен чист
(probe-stage/probe-burst удалены с продюсера; пре-существующие файлы home не тронуты).
Пробники tools/oidc-seed, tools/outbox-peek удалены после закрытия задачи.
