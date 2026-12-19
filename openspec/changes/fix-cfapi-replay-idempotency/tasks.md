# Tasks: fix-cfapi-replay-idempotency

Ссылки: мотивация — `proposal.md`, требования — `specs/domain-cfapi-provider/spec.md`,
устройство — `design.md`. Все производственные файлы ниже имеют `//go:build windows`.

Обозначения:

- `T` = `cfapionly,nosqlite,nogspt,nogateway,nowebdav` — теги движка.
- Базовая линия тестов на Windows (чистое дерево 86c1b2ba): `pkg/cfprovider`, `pkg/cfapi`,
  `pkg/fs` — зелёные; `cmd` — зелёный только в срезе
  `go test -tags T -run 'Clouddrive|CloudDrive|Hydrate' -count=1 ./cmd/`; `pkg/vfs`,
  `pkg/object` и полный `./cmd/` с этими тегами не собираются/падают по pre-existing
  причинам — в DoD не входят.
- Имена новых тестов совпадают со строками `Verified-by` спеки один в один; менять их
  без правки спеки нельзя.
- Новые тесты: таблицы по AGENTS.md (Testing), Apache 2.0-заголовок в новых `.go`-файлах.
  Аннотация `// mutate_test_job_number: N` в `pkg/cfprovider` НЕ ставится: в соседних
  тестах пакета её нет — конвенция файла главнее (ревью 1 NIT 19; уточнение к
  формулировке AGENTS.md).
- Порядок применения (решение оркестратора 2026-12-18): change реализуется в той же ветке
  ПЕРВЫМ, до `fix-cfapi-write-meta-create`; механизм намерения не зависит от его классификатора
  (привязан к точке `runIngest` до `Create`/`OpenWrite`). Регистрация в индексе,
  терминальные состояния выгрузки, стартовый скан и страховочный rescan — зона
  `fix-cfapi-write-meta-create`.

## 1. Журнал операций: идемпотентная запись на диске

Файлы: `pkg/cfprovider/journal.go`, `pkg/cfprovider/journal_test.go`. Зависимостей нет.

- [x] 1.1 В `Journal` добавить карту `diskOps` (последняя записанная на диск операция по
      ключу) и `sameJournalPayload(a, b JournalOp) bool` (все поля, кроме `Ts`);
      `appendLocked` не пишет строку, если `diskOps[key]` совпадает по содержимому.
      Проверка: `go test -tags T -run 'TestJournalAddDuplicateKeySingleLine' ./pkg/cfprovider/`
      — N (N ≥ 2) вызовов `Add` с тем же ключом и содержимым дают в файле одну строку
      (`countJournalLines`-помощник теста), `Len()` == 1.
- [x] 1.2 `load` считает прочитанные строки; `NewJournal` при `linesRead > len(ops)`
      до открытия дескриптора append пишет tmp-файл с одной строкой на ключ (порядок
      `order`, содержимое — последняя строка ключа), переименовывает и логирует
      `journal_load_compact`; отказ компакции — Warn, работа продолжается. Проверка:
      `go test -tags T -run 'TestJournalLoadCompactsDuplicates' ./pkg/cfprovider/` —
      файл с 214 606 строками `upload` на 290 ключей и битой строкой загружается в 290
      операций, после `NewJournal` в файле 290 строк.
- [x] 1.3 Счётчик `linesSinceCompact` (инкремент в `appendLocked`, обнуление в
      `rewriteLocked`), `LinesSinceCompact()`, `CompactIfDirty()`, константа
      `journalCompactThreshold = 1024`; `runJournalReplay` после каждого прохода вызывает
      `CompactIfDirty` при превышении порога; `Close` компактирует до закрытия дескриптора.
      Проверка: `go test -tags T -run 'TestJournalCompactThresholdBoundsLines|TestJournalReplayFailuresDoNotGrowFile' ./pkg/cfprovider/`
      — отказующая операция при N повторах replayer'а даёт одну строку на ключ; после
      принудительного превышения порога файл содержит по одной строке на ожидающую
      операцию; существующие `TestJournalAddAckReload`, `TestJournalAckTsGuard`,
      `TestJournalRotationNonBlocking` остаются зелёными.
- [x] 1.4 Регресс всей группы: `go test -tags T -run 'TestJournal|TestPermanentJournalErrno' ./pkg/cfprovider/`
      и `go vet -tags T ./pkg/cfprovider/`.

## 2. Намерение выгрузки в журнале

Файлы: `pkg/cfprovider/ingest.go`, `pkg/cfprovider/journal.go`,
`pkg/cfprovider/ingest_test.go`, `pkg/cfprovider/journal_test.go`. Зависит от группы 1.

- [x] 2.1 Ввести `ingestOrigin` (`originEvent`, `originScan`, `originReplay`) и поле
      `ingestTask.origin`; `queueUpload` ставит `originScan`, `executeUploadOp` передаёт
      `originReplay`; в `runIngest` `trackUpload` выполняется до `uploadPathLock`,
      `untrackUpload` — после снятия мьютекса. Проверка:
      `go build -tags T ./pkg/cfprovider/` и `go test -tags T -run 'TestDebouncer|TestUserDeleteOfPlacedObjectWithinWindowPropagates|TestSelfMutationGate_RemovedEchoConsumedOnce' ./pkg/cfprovider/`.
- [x] 2.2 Метод `(*Journal).Intent(op JournalOp) (*JournalOp, error)` (снимок готовой
      либо добавленной операции) и `(*Journal).Pending(opType, fsPath string) (*JournalOp, bool)`;
      `runIngest` ставит намерение `OpUpload` до `Create`/`OpenWrite` и снимает его
      (`Ack` своего снимка) на успехе финализации и на каждом выходе «нечего делать»
      (перечень выходов — design.md, Execution Flow 1). Проверка:
      `go test -tags T -run 'TestRunIngestIntentAckedOnSuccess|TestRunIngestIntentLeftOnFailure' ./pkg/cfprovider/`
      — после успешной выгрузки `HasPending(OpUpload, path)` ложен и строки в файле нет;
      после отказа `Flush` операция остаётся.
- [x] 2.3 Сентинел `errUploadInFlight`; `executeUploadOp` возвращает его при живой
      выгрузке пути (`activeUploads`); `runJournalReplay` обрабатывает его как паузу цикла
      (`passFailed = true`) без Warn `moved to tail` и без счётчика ротаций. Проверка:
      `go test -tags T -run 'TestJournalReplaySkipsInFlightUpload' ./pkg/cfprovider/`.
- [x] 2.4 Отмена удалением после открытия backend-сессии: если запись создана этой
      задачей (`Create` вернул успех), `runIngest` вызывает
      `ReplaceUploadWithDelete(task.fsPath, uint64(f.Inode()))`. Проверка:
      `go test -tags T -run 'TestRunIngestCancelAfterCreateQueuesDelete' ./pkg/cfprovider/`
      — в журнале `OpDelete` с inode созданной записи, `OpUpload` пути нет; повтор
      `executeDeleteOp` удаляет запись с тем же inode и не трогает запись с другим inode.
- [x] 2.5 Регресс группы: `go test -tags T -run 'TestRunIngest|TestJournalReplay|TestIngest' ./pkg/cfprovider/`.

## 3. Квитанция полноты источника при коммите

Файлы: `pkg/cfprovider/ingest.go`, `pkg/cfprovider/ingest_test.go`. Зависит от группы 2.

- [x] 3.1 Реальная проба `probeNoWriter(path string) error`
      (`windows.CreateFile`: `GENERIC_READ`, `FILE_SHARE_READ`, `OPEN_EXISTING`; отказ
      совместного доступа → ошибка класса `isSharingViolation`) и точка подмены
      `ingestWriterProbe` уровня пакета; сентинел `errSourceUnstable`; исход
      `unstableSourceOutcome` — кулдаун пути (`ingestBlockedMark`), `journalAdd(OpUpload)`
      (идемпотентно), маркер `ingest_source_unstable` с reason, возврат `errSourceUnstable`.
      Проверка: `go test -tags T -run 'TestRunIngestWriterProbeDefersUpload' ./pkg/cfprovider/`
      — при отказе пробы до чтения содержимое не читается, `Create`/`OpenWrite` не
      вызываются, в `opLog` нет записей, операция в журнале, маркер reason=writer; две
      повторные задачи того же пути оставляют в файле журнала одну строку и
      `p.ingestSnapshot().queued` учитывает операцию (сценарий «Файл с постоянно открытым
      дескриптором»; `progress.go:108-130`).
- [x] 3.2 В `runIngest`: проба после открытия источника (до `Create`/`OpenWrite`); после
      цикла чтения — `srcOf.Stat()`, сверка с `fi` на открытии (размер и mtime), вторая
      проба; `Truncate(mctx, uint64(off))`. Несовпадение — закрыть backend-сессию без
      `Truncate`/`Flush` и вернуть `unstableSourceOutcome`. Проверка:
      `go test -tags T -run 'TestRunIngestUnstableSourceNotCommitted|TestRunIngestStableSourceCommitsBytesRead' ./pkg/cfprovider/`
      — таблица (grew / mtime / writer-after-read): в `opLog` нет `truncate:` и `flush:`,
      `finalizeIngest` не вызывался, маркер с reason; стабильный источник: `truncate:<path>:<bytes>`
      и `flush:<path>` есть. Рост источника моделируется подменённым `ingestFile`, чья
      первая `Pwrite` дописывает байты в локальный источник / меняет его mtime.
- [x] 3.3 Существующие тесты гвардов и бюджетов остаются зелёными:
      `go test -tags T -run 'TestUploadSizeGuardTable|TestRunIngestInSync|TestRunIngestNotACloudFile|TestRunIngestTimeout|TestRunIngestSuspect|Stuck|Blocked|Budget' ./pkg/cfprovider/`.

## 4. Гвард регресса версии и квитанция коммита

Файлы: `pkg/cfprovider/ingest.go`, `pkg/cfprovider/journal.go`,
`pkg/cfprovider/ingest_test.go`, `pkg/cfprovider/journal_test.go`. Зависит от группы 3.

- [x] 4.1 Гвард регресса в `runIngest` для `origin != originEvent` после открытия
      источника и до `Create`/`OpenWrite`: `backendEntryStat`; запись длиннее источника и
      mtime источника не новее mtime записи более чем на `freshMtimeSlack` → без записи в
      backend, `Ack` намерения, предупреждение Warn с путём и маркером
      `upload-guard-refused reason=version-regression` (в строке — размеры и mtime
      источника и записи backend). Ошибка или отсутствие записи backend — прежние правила.
      Проверка:
      `go test -tags T -run 'TestRunIngestOriginRegressionGuardTable|TestJournalReplayShorterStaleSourceRefused|TestJournalReplayLongerSourceUploads' ./pkg/cfprovider/`
      — таблица происхождений (`originEvent`/`originScan`/`originReplay`) × (короче-не-новее,
      короче-новее, длиннее, записи нет, ошибка листинга).
- [x] 4.2 Поля `JournalOp.Size`, `JournalOp.SrcMtimeNs`, `JournalOp.Flushed` (JSON
      `size`, `src_mtime_ns`, `flushed`, `omitempty`); `(*Journal).MarkFlushed(fsPath,
      size, srcMtimeNs)` — обновляет содержимое ожидающей операции, сохраняет `Ts`,
      дописывает строку. Проверка:
      `go test -tags T -run 'TestJournalAddAckReload|TestJournalReplaySecondPassNoop' ./pkg/cfprovider/`
      — строка без новых полей читается как операция без квитанции.
- [x] 4.3 Сигнатура `finalizeIngest(ctx, task, isPlaceholder, ino uint64, size, mtime,
      snap)`; `MarkFlushed` после успешного `Flush` в `runIngest`. Финализирующий повтор в
      `executeUploadOp` для `op.Flushed` (совпадение размера записи backend, размера и
      mtime локали с квитанцией — только финализация; иначе обычный путь); маркер
      `journal_upload_noop` на выходах без записи в backend. Проверка:
      `go test -tags T -run 'TestJournalReplayFlushedOpFinalizesWithoutUpload|TestJournalReplaySecondPassNoop|TestJournalReplayFlushedOpChangedSourceUploads|TestJournalReplayUploadOffline' ./pkg/cfprovider/`
      — в `opLog` нет `create:`/`open:`/`write:`/`truncate:`/`flush:`; второй проход —
      ни одного обращения к backend, новых строк в файле нет.
- [x] 4.4 Регресс группы: `go test -tags T -run 'TestJournalReplay|TestRunIngest|TestJournal' ./pkg/cfprovider/`
      и `go vet -tags T ./pkg/cfprovider/`.

## 5. Постоянство регистра незакоммиченных гидратаций

Файлы: `pkg/cfprovider/needsresize.go`, `pkg/cfprovider/provider.go`,
`pkg/cfprovider/needsresize_test.go`, `cmd/clouddrive.go`. Зависит от группы 3.

- [x] 5.1 `needsResizeRegistry`: необязательный файл (`needsResizeJournalName`,
      `NeedsResizeJournalPath(stateDir)`), `attachFile` — загрузка с отбрасыванием
      просроченных по `needsResizeTTL` записей и открытием append; `Record` дописывает
      строку (`key`, `declared`, `backend`, `recorded_at_ns`) идемпотентно — повтор с теми
      же `declared`/`backend` строку не добавляет (то же правило, что задача 1.1); `Commit`
      и ленивое истечение переписывают файл (tmp+rename под мьютексом реестра, как
      `rewriteLocked` у `ops.journal`). Без файла — поведение в памяти без изменений.
      Проверка: `go test -tags T -run 'TestNeedsResizePersistedAcrossRestart|TestNeedsResizeFileRecordIdempotent|TestNeedsResizeRegistry' ./pkg/cfprovider/`
      — запись переживает закрытие и новый `attachFile`; коммит и просроченная запись
      после загрузки отсутствуют; N регистраций одного пути дают в файле одну строку.
- [x] 5.2 `(*Provider).WithNeedsResizeFile(path string) *Provider`; проводка в
      `cmd/clouddrive.go` в цепочке построения провайдера (после `WithJournal`).
      Проверка: `go build -tags T ./cmd/...` и
      `go test -tags T -run 'Clouddrive|CloudDrive|Hydrate' -count=1 ./cmd/`.
- [x] 5.3 Гвард «Гвард размера перед выгрузкой» по восстановленной записи: тест
      `TestUploadSizeGuardAfterRestart` (харнесс `newJournalTestProvider`: `Record` →
      закрытие реестра → новый провайдер с тем же файлом → `runIngest` при локали S_p и
      записи S_b). Проверка:
      `go test -tags T -run 'TestUploadSizeGuardAfterRestart|TestUploadSizeGuard' ./pkg/cfprovider/`
      — тело не читается и не выгружается, запись backend не меняется, маркер
      `upload-guard-refused (reason=hydration-echo)`.

## 6. Walk: запрет дегидратации при незавершённой выгрузке

Файлы: `pkg/cfprovider/freshness.go`, `pkg/cfprovider/walk.go`,
`pkg/cfprovider/ingest.go`, `pkg/cfprovider/freshness_test.go`. Зависит от группы 2.

- [x] 6.1 `(*Provider).uploadPendingOrActive(rel string) bool` (`HasPending(OpUpload,
      rel)` или живая выгрузка по ключу); в `checkFreshness` ветки `freshBackendNewer` —
      проверка ДО веток pinned и обычной ревалидации: пропуск без мутаций, Warn
      `walk_upload_pending`, счётчик `uploadPending`. Проверка:
      `go test -tags T -run 'TestCheckFreshnessBackendNewerPendingUploadSkips|TestCheckFreshnessBackendNewer' ./pkg/cfprovider/`
      — `Update` и `SetPinState` не вызывались (в т. ч. для pinned), счётчик увеличен;
      `TestCheckFreshnessBackendNewerRevalidates` и
      `TestCheckFreshnessBackendNewerPinnedRevalidates` без операции журнала остаются
      зелёными.
- [x] 6.2 Поле `freshCounters.uploadPending` в `add` и `total`; строка
      `walk fresh: … out-of-sync=%d upload-pending=%d` в `walkStats.logFresh`.
      Проверка: `go test -tags T -run 'TestWalk|TestCheckFreshness' ./pkg/cfprovider/`
      и `go vet -tags T ./pkg/cfprovider/`.

## 7. Верификация

- [x] 7.1 Сборка и статика: `CGO_ENABLED=0 go build -tags T .`;
      `go vet -tags T ./pkg/cfprovider/... ./pkg/cfapi/... ./pkg/fs/... ./cmd/...`;
      `gofmt -l pkg/cfprovider cmd` — пусто. Проверка: все команды с кодом 0.
      Примечание исполнителя: build и vet — 0; gofmt -l на этом чекауте не пуст
      pre-existing (git autocrlf=true — весь worktree в CRLF, помечены и
      неизменённые файлы: 177 в worktree против 78 в базовом клоне). Содержимое
      всех изменённых файлов gofmt-чисто (проверка после нормализации CRLF;
      ingest.go приведён gofmt -w).
- [x] 7.2 Тесты по базовой матрице:
      `go test -tags T -count=1 ./pkg/cfprovider/... ./pkg/cfapi/... ./pkg/fs/...` и
      `go test -tags T -run 'Clouddrive|CloudDrive|Hydrate' -count=1 ./cmd/`. Проверка:
      `ok` для всех перечисленных пакетов; новых пропусков/падений нет.
      Примечание исполнителя: TestEventsRunDegradedRunsFullWalk флаки pre-existing
      (~20% на чистой базе 86c1b2ba — 2/10 прогонов; на дереве с change — тот же
      порядок); в матричном прогоне 7.2 — ok.
- [x] 7.3 Линт (недоступен: golangci-lint нет в PATH — пропущен по указанию
      Выполнено 2026-12-19 (golangci-lint v2.1.6 доступен): `golangci-lint run --build-tags T
      --new-from-rev=7f687aae ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...` по всей волне — 0 замечаний
      (полный прогон — 21 пре-существующее замечание вне строк change).
      оркестратора): `golangci-lint run --build-tags T ./pkg/cfprovider/... ./pkg/cfapi/...`
      (конфигурация `.golangci.yml`). Проверка: новых замечаний по изменённым файлам нет.
- [x] 7.4 Сличение имён: `grep -n "Verified-by" openspec/changes/fix-cfapi-replay-idempotency/specs/domain-cfapi-provider/spec.md`
      — каждый тест с пометкой `[НОВЫЙ ТЕСТ` существует
      (`grep -rn "^func <имя>(" pkg/cfprovider/*_test.go`). Проверка: список пустых
      совпадений отсутствует.

## Definition of Done

- `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .` — успех.
- `go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfprovider/... ./pkg/cfapi/... ./pkg/fs/... ./cmd/...` — успех.
- `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfprovider/... ./pkg/cfapi/... ./pkg/fs/...` — `ok`.
- `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'Clouddrive|CloudDrive|Hydrate' -count=1 ./cmd/` — `ok`.
- `golangci-lint run --build-tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfprovider/... ./pkg/cfapi/...` — без новых замечаний.
- Все сценарии delta-спеки покрыты тестами из `Verified-by`; каждый новый тест падает
  без соответствующей правки и проходит с ней.
- `pkg/vfs`, `pkg/object` и полный `./cmd/` в DoD не входят (pre-existing состояние
  базовой линии); если правка change затрагивает их — остановиться и эскалировать.

## Workflow follow-up

- Живая проверка на стенде (основная сессия): снять регистрации слайсов по `<inode>`-ключам
  и число строк `ops.journal` до рестарта; `StopForce` → запуск; сличить — списки слайсов
  идентичны, новых строк для завершённых выгрузок нет; повторить второй рестарт подряд.
- Проверить первый старт на state-dir с `ops.journal.pre-sync-20261218-0505` (копию
  под именем `ops.journal`): в логе `journal_load_compact`, в файле 290 строк.
- Живая проверка условия инварианта I-8 (основная сессия): писатель открывает файл в sync
  root, пишет, закрывает — выгрузка запускается watcher-событием `MODIFIED`
  (`watcher.go:86-89`, `:402-415`) без участия других событий; если событие на закрытии не
  доставляется, фиксируется в отчёте — страховкой служит rescan change
  `fix-cfapi-write-meta-create`. Файл с постоянно открытым дескриптором: одна строка в
  `ops.journal`, маркер `[progress] ingest:` с ненулевым `queued`.
- Follow-up change'ы (вне этого, решения оркестратора 2026-12-18): формулировка SoT
  «Атомарность версии файла при выгрузке» (расхождение с фактом — proposal.md, Non-goals);
  коалесценция компакции журнала при росте нагрузки; трек events-capable прокси (политика
  старых `FILE_WRITTEN`, персистентное кольцо дедупликации).
- `openspec validate fix-cfapi-replay-idempotency`, затем apply и
  `openspec archive fix-cfapi-replay-idempotency --yes` после реализации.

Семантический merge с fix-cfapi-write-meta-create выполнен: executeUploadOp — один
снимок `snap := *op` (Ops() — копии) + живая копия Pending под j.mu; finalizeFlushedOp
получает &snap и сохраняет TryLock/errFinalizePending/backoff/Warn-once; правило D5
write-meta (inode из индекса) действует в retire; «open local: gone» — воркер снимает
свое намерение ackIntent (чужое остаётся replayer'у, ts-гвард); queueUpload — origin
задаёт вызывающий (scan-очереди write-meta с originScan); provider.go — finalizeWarned
+ поля write-meta; journal_test.go — тесты обоих change'ов без дублей имён.

## Follow-up финального интеграционного ревью (выполнено в worktree fix-cfapi-followups)

- Ретрай rename при компакции журнала на Windows (32 ERROR_SHARING_VIOLATION /
  5 ERROR_ACCESS_DENIED, до 10×20 мс, `renameJournal`) — точки `rewriteLocked`/
  `compactOnLoad`; стресс ревьюера: «Access is denied» под читателем дегидратации
  (4751/4899 Ack с ошибкой). Читатель (FILE_SHARE_DELETE + ретрай) — tasks.md
  change fix-cfapi-fetch-fail-fast.
- Сброс видения (`ResetStateIfViewChanged`) включает `needsresize.journal` —
  уточнено в design.md; тест `TestResetStateView_WipesNeedsResizeJournal`.
- Таблица-тест `origin == originScan` для трёх scan-точек `localScanDir` в
  `walk.go` (suspect / out-of-sync / identityPlain —
  `TestLocalScanQueuedUploadsOriginScan`): мутанты «origin-поле снято» убиты.
