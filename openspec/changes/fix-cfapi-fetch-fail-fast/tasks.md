# Tasks

Все команды — из корня ворктри
`C:/Users/iobukhov/github/juicefs.worktrees/feature/fix-cfapi-fetch-fail-fast`,
Windows. Обозначения тегов:

- `T` = `cfapionly,nosqlite,nogspt,nogateway,nowebdav`
- `T-OBJ` = `cfapionly,nosqlite,nogspt,nogateway` (без `nowebdav`: тесты `pkg/object`
  с этим тегом не собираются — базовая линия оркестратора на чистом 86c1b2ba).

Владение файлами (для параллельных исполнителей): группы 1–3 независимы от групп
4–6 и друг от друга; `pkg/cfprovider/fetch.go` правит только задача 5.2;
`cmd/clouddrive.go` — задача 6.2; `pkg/cfprovider/ingest.go` и `events_apply.go` —
только задача 5.4 (по одной строке вызова); `pkg/object/s3.go` — задачи 1.3 и 1.6.
Существующие тесты не переписываются:
в `pkg/cfprovider/fetch_test.go` добавляются поле и метод `fakeFetchFile`, в
`pkg/vfs/reader_test.go` и `pkg/cfprovider/stateview_test.go` — новые функции, в
`pkg/vfs/owner_override_test.go` — только build-конструкция (задача 3.4).

Новые `.go`-файлы начинаются с заголовка Apache 2.0 (шаблон — `main.go`); в шапке
новых тест-файлов — `// mutate_test_job_number: N` (очередной свободный номер по
`grep -rn mutate_test_job_number --include=*_test.go .`); файлы `pkg/cfprovider` и
`cmd` — с `//go:build windows`.

## 1. Сентинел и object-клиент

- [x] 1.1 `pkg/utils/errors.go`: добавить `ErrObjectNotFound = errors.New("object not found")`
      в существующий `var`-блок с комментарием design.md D1. Проверка:
      `go build -tags T ./pkg/utils/`.
- [x] 1.2 Новый `pkg/object/notfound.go`: `NotFoundError` (Key, Status, Code, Err;
      `Error`, `Unwrap`, `Is` → `utils.ErrObjectNotFound`), `notFound`
      (design.md D1; хелпер `IsNotFound` снят по ревью итерации 1 — достаточно
      `errors.Is`). Новый `pkg/object/notfound_test.go`:
      `TestNotFoundErrorChain` — `errors.Is(err, utils.ErrObjectNotFound)` и
      `errors.As(err, &nf)` ( `nf *NotFoundError`) через обёртку `fmt.Errorf("get %s: %w", …)`,
      `Unwrap` возвращает исходную ошибку, `Is(err, os.ErrNotExist)` ложен.
      Проверка: `go test -tags T-OBJ -run 'TestNotFoundErrorChain' -count=1 ./pkg/object/`.
- [x] 1.3 `pkg/object/s3.go`: импорты `net/http`, `github.com/aws/smithy-go`;
      `s3MissingCode(err) (string, bool)` и ветка в `s3client.Get` (:133-138) по
      design.md D1. `pkg/object/mem.go`: `Get` на отсутствующий ключ (:87) возвращает
      `notFound(key, http.StatusNotFound, "", errors.New("not exists"))`. Новый
      `pkg/object/s3_notfound_test.go` (`//go:build !nos3`): `httptest.NewServer` как
      S3-endpoint (`newS3(srv.URL+"/bucket", "ak", "sk", "")`, `t.Setenv("AWS_REGION", …)`
      как в s3_test.go:88-90).
      `TestS3GetMissingObjectIsTypedNotFound` — ответ 404 с XML `NoSuchKey`:
      `errors.Is(err, utils.ErrObjectNotFound)`, `errors.As` → `*NotFoundError`
      (Key, Status 404, Code `NoSuchKey`).
      `TestS3GetOtherErrorsAreNotTypedNotFound` — таблица: 404 `NoSuchBucket`,
      403 `AccessDenied`, 500 `InternalError`, 404 с телом без XML — сентинелу не
      удовлетворяют. Проверка:
      `go test -tags T-OBJ -run 'TestS3GetMissingObjectIsTypedNotFound|TestS3GetOtherErrorsAreNotTypedNotFound|TestMemGetMissingKeyIsTypedNotFound' -count=1 ./pkg/object/`
      (`TestMemGetMissingKeyIsTypedNotFound` — в файле задачи 1.2: `CreateStorage("mem", …)`,
      `Get` отсутствующего ключа даёт тип, `Head` по-прежнему `os.ErrNotExist`).
- [x] 1.4 `pkg/object/restful.go`: в `RestfulStorage.Get` (:350-354) ответ 404 →
      `notFound(key, resp.StatusCode, http.StatusText(resp.StatusCode), err)`.
      `TestRestfulStorageGetStatusClassification` в `pkg/object/notfound_test.go`
      (подменная `RestfulStorage{endpoint: srv.URL, signer: func(…){}}` как в
      context_cancellation_test.go:60-73): 404 → `*NotFoundError` со Status 404 и
      Key; 403, 500 → сентинелу не удовлетворяют. Проверка:
      `go test -tags T-OBJ -run 'TestRestfulStorageGetStatusClassification' -count=1 ./pkg/object/`.
- [x] 1.5 Шлюз группы: `go test -tags T-OBJ -count=1 ./pkg/object/` — новые тесты зелёные,
      полный пакет — ровно 7 базовых падений Windows (TestDisk2, TestSQLite,
      TestListPrefixBoundary, TestSQLitePutOverwrite, TestListAllWithDelimiterDeepStart,
      TestDirStorage, TestParseSftpEndpoint; то же на чистой базе).
- [x] 1.6 (добавлена после старта apply; над результатом задачи 1.3)
      `pkg/object/s3.go` по design.md D1: перечень
      `var s3MissingCodes = []string{"NoSuchKey"}` — `s3MissingCode` сверяет код с
      перечнем вместо литерала (расширение для S3-совместимого хранилища — одна
      строка списка). Warn-маркер фактического кода ответа 404 в `s3client.Get`:
      при ошибке SDK со статусом 404 (способность `interface{ HTTPStatusCode() int }`
      — `s3.ResponseError` в aws-sdk-go-v2 v1.99.0 статуса не несёт,
      api_client.go:1055-1060) вызвать `logS3NotFound(key, status, err, proven)` —
      `S3_GET_NOT_FOUND key=%s status=%d code=%q xml=%t proven=%t`, один раз на код за
      процесс (`s3NotFoundLogged sync.Map`, импорт `sync`). Доказательство ужено
      по ревью итерации 1: код из перечня И тело ошибки в формате S3-XML
      (`s3XMLErrorBody` — `HTTPResponse() *smithyhttp.Response`, Content-Type
      содержит `xml`); 404 с HTML/пустым телом даёт `xml=false proven=false` и
      сентинелу не удовлетворяет. В
      `pkg/object/s3_notfound_test.go` (харнесс `s3NotFoundTestServer`,
      `newS3NotFoundTestClient`; перехват лога — hook на пакетном `logger`
      (`*utils.LogHandle` встраивает `logrus.Logger`, pkg/utils/logger.go:35-36;
      образец `logCapture` — pkg/cfprovider/backendpath_test.go:155-157, хелпер
      локальный); в начале теста очистить `s3NotFoundLogged` через
      `Range`/`Delete`) новая функция `TestS3GetNotFoundAnswerLoggedOnce`: ответы
      404 `NoSuchKey` → 404 `NotFound` → снова 404 `NoSuchKey` дают ровно две
      Warn-строки `S3_GET_NOT_FOUND` — `code="NoSuchKey" xml=true proven=true` и
      `code="NotFound" xml=true proven=false`; добавлен
      `TestS3GetNotFoundCodeWithoutXMLBodyIsNotTyped` (404 `NotFound` с телом
      `text/html` — не типизировано; форма маркера `xml=false proven=false` закреплена
      этим же тестом через hook — NIT ревью итерации 2, выполнено в интеграции).
      Дедупликация маркера — по паре (код, формат тела): кейс «пустое тело» в таблице
      `TestS3GetOtherErrorsAreNotTypedNotFound`; отдельный тест
      `TestS3GetNotFoundMarkerDeduplicatedByCodeAndBodyFormat` (NIT ревью итерации 2).
      Проверка:
      `go test -tags T-OBJ -run 'TestS3GetNotFoundAnswerLoggedOnce|TestS3GetOtherErrorsAreNotTypedNotFound|TestS3GetMissingObjectIsTypedNotFound|TestS3GetNotFoundCodeWithoutXMLBodyIsNotTyped|TestS3GetNotFoundMarkerDeduplicatedByCodeAndBodyFormat' -count=1 ./pkg/object/`,
      `go vet -tags T-OBJ ./pkg/object/` и повтор шлюза 1.5.

## 2. Chunk store

- [x] 2.1 `pkg/chunk/cached_store.go` по design.md D4: `loadRange` — перед
      `return 0, errTryFullRead` (:879-880) выход
      `if errors.Is(err, utils.ErrObjectNotFound) { return 0, fmt.Errorf("get %s: %w", key, err) }`;
      `load` (:940) и `loadCiphertext` (:996) — `%s` → `%w`. Новый
      `pkg/chunk/cached_store_notfound_test.go` (фейк вида `dStore`,
      cached_store_test.go:496-504, с счётчиком GET и типизированной ошибкой):
      `TestStoreLoadNotFoundTyped` — `load` и `loadCiphertext` возвращают ошибку с
      типом после одного GET; `TestReadAtRangeNotFoundNoFullReadFallback` —
      `NewCachedStore(...).NewReader(1, 1<<20).ReadAt(ctx, page, 100)` при `len(page) <= blockSize/4`
      идёт через `loadRange`: тип сохранён, GET ровно 1;
      `TestReadAtKeepsFallbackForOtherErrors` — нетипизированная ошибка range-GET
      даёт второй, полный GET (счётчик 2) — прежнее поведение сохранено.
      Проверка: `go test -tags T -gcflags="all=-N -l" -run 'TestStoreLoadNotFoundTyped|TestReadAtRangeNotFoundNoFullReadFallback|TestReadAtKeepsFallbackForOtherErrors|TestStoreRetry' -count=1 ./pkg/chunk/`
      (`TestStoreRetry` — существующий, регрессия).

## 3. Читатель vfs и хендл fs

- [x] 3.1 `pkg/vfs/reader.go` по design.md D2/D3: `ReadErrorCause`; поле `cause error`
      у `fileReader` и `ReadCause()`; `dataReader.Read`/`readManySlices` возвращают
      `(int, error)` и принимают `abort func()` (приоритет типизированной ошибки,
      `abort()` при её получении, `break SLICES`, ожидание всех горутин);
      `sliceReader.run` — `rctx, abort := context.WithCancel(s.ctx)`, ветка
      `errors.Is(rerr, utils.ErrObjectNotFound)` → `f.cause = rerr; s.done(syscall.EIO, 0)`
      до лестницы ретраев. Проверка: `CGO_ENABLED=0 go build -tags T .` (pkg/vfs
      компилируется в бинарник).
- [x] 3.2 `pkg/fs/fs.go`: `func (f *File) ReadCause() error` (design.md D2). Новый
      `pkg/fs/fs_notfound_test.go`: `TestFilePreadMissingObjectFailsFastWithCause` —
      файловая система как `createTestFS` (fs_test.go:691-723), но поверх `mem`-хранилища с
      счётчиком GET; создать `/lost.bin` с данными, `Fsync`, закрыть (блоки
      выгружены в хранилище),
      удалить объекты `chunks/…` из хранилища, открыть на чтение: `Pread` возвращает
      `syscall.EIO`, `f.ReadCause()` удовлетворяет `errors.Is(…, utils.ErrObjectNotFound)`,
      GET ровно 1, длительность `Pread` меньше 3 с (лестница ретраев заняла бы ~13.5 с);
      до первого чтения `ReadCause()` возвращает nil. Проверка:
      `go test -tags T -run 'TestFilePreadMissingObjectFailsFastWithCause' -count=1 ./pkg/fs/`.
- [x] 3.3 Новые функции в `pkg/vfs/reader_test.go` (харнесс `readerTestMeta`,
      `readerTestStore`, `newReaderTestFile`, `startReaderTestSlice`,
      `awaitReaderTest` — reader_test.go:155-244):
      `TestReaderMissingObjectFailsWithoutRetries` — store возвращает
      `&object.NotFoundError{Key: "chunks/0/0/1_0_4096", Status: 404, Err: errors.New("NoSuchKey")}`:
      `Read` → `EIO`, `ReadCause()` с типом, вызовов `ReadAt` ровно 1;
      `TestReaderTransientErrorStillRetries` — store возвращает нетипизированную
      ошибку: вызовов `ReadAt` равно `maxRetries+1` (4 при харнессе), errno `EIO`,
      `ReadCause()` nil;
      `TestReaderMissingObjectAbortsSiblingSlices` — мета отдаёт два слайса: один
      сразу возвращает типизированную ошибку, второй ждёт `ctx.Done()`; чтение
      завершается с `EIO` и типизированной причиной раньше отпущения второго слайса,
      контекст второго отменён. Проверка (Windows, после 3.4):
      `go test -tags T -run 'TestReaderMissingObject|TestReaderTransientErrorStillRetries' -count=1 ./pkg/vfs/`.
      Факт оркестратора: три vfs-теста прогнаны на Linux (WSL Ubuntu, Go 1.26.5) — PASS; ×20 PASS; под `-race` PASS; полный `pkg/vfs` с тегами движка на Linux обрывается pre-existing `FATAL: Invalid meta driver: sqlite3` одинаково на чистой базе и с change; с `-skip` sqlite/redis-зависимых тестов — ok на обоих; `CGO_ENABLED=0 GOOS=linux go vet -tags T ./pkg/vfs/` — чисто.
- [x] 3.4 Enabler тестов `pkg/vfs` на Windows: добавить в
      `pkg/vfs/owner_override_test.go` первой строкой `//go:build !windows`
      (причина базовой линии: `:37: v.SetAttr undefined` — `SetAttr` объявлен только
      в vfs_unix.go). Стоп-условие: если после этого пакет тестов всё ещё не
      собирается на Windows по иным причинам — ничего больше не чинить, зафиксировать
      ошибку в отчёте apply и подтвердить тесты задачи 3.3 на Linux:
      `go test -run 'TestReaderMissingObject|TestReaderTransientErrorStillRetries' -count=1 ./pkg/vfs/`.
      Проверка: `go vet -tags T ./pkg/vfs/` собирается, либо зафиксирован стоп-случай.

## 4. Реестр битых плейсхолдеров

- [x] 4.1 Новый `pkg/cfprovider/broken.go` по design.md D8/D9: `BrokenJournalName`,
      `BrokenReasonObjectMissing`, `ErrBrokenReadOnly`, `BrokenMark`, `brokenRecord`,
      `BrokenRegistry` и методы `BrokenJournalPath`, `NewBrokenRegistry`,
      `LoadBrokenRegistry`, `LookupIno`, `LookupPath`, `List`, `Len`, `Mark`,
      `ClearIno`, `ClearPath`, `ClearAll`, `Sync`, `SyncIfDue`, `Prune`,
      `NoteRefusal`, `Close`, `clearBrokenMark`. Новый `pkg/cfprovider/broken_test.go`:
      `TestBrokenRegistryPersistence` (Mark → Close → NewBrokenRegistry: метка на
      месте; ClearIno/ClearPath/ClearAll → после повторного открытия меток нет);
      `TestBrokenRegistryClearPathClearAll` (снятие по пути без учёта регистра,
      возврат числа снятых, no-op без записи при отсутствии меток);
      `TestBrokenRegistrySkipsTruncatedLine` (обрезанная последняя строка
      пропускается с Warn, прочие метки загружены);
      `TestBrokenRegistryPrunesOrphans` (сироты сняты надгробиями, живые остались);
      `TestBrokenRegistrySyncPicksUpExternalClear` (реестр A ставит метку; реестр B
      на том же каталоге снимает её; `A.Sync()` → `LookupIno` ложен);
      `TestBrokenRegistryReadOnlyLoad` (`LoadBrokenRegistry` видит метку);
      `TestBrokenRegistryReadOnlyRejectsWrites` (все методы записи возвращают
      `ErrBrokenReadOnly`, файл не изменён). Проверка:
      `go test -tags T -run 'TestBrokenRegistry' -count=1 ./pkg/cfprovider/`.
- [x] 4.2 `pkg/cfprovider/provider.go`: поле `broken *BrokenRegistry` (в `New` —
      реестр в памяти, без файла), `WithBrokenRegistry(r *BrokenRegistry) *Provider`
      (рядом с `WithJournal`, :422), вызов
      `p.pruneBroken()` в `Start` после `hasDataPath()` (:726) и строка старта при
      `Len() > 0`: `broken placeholders loaded: %d`. `pruneBroken` — по design.md D6.
      Проверка: `go build -tags T ./pkg/cfprovider/ && go vet -tags T ./pkg/cfprovider/`.
- [x] 4.3 `pkg/cfprovider/stateview.go:62`: список сброса
      `[]string{indexJournalName, opsJournalName, BrokenJournalName}`. Новая функция
      `TestResetStateView_WipesBrokenJournal` в `pkg/cfprovider/stateview_test.go`
      (харнесс `writeStateFile`/`stateFileExists`, :28-46; образец
      `TestResetStateView_ViewChangedWipesState`, :107): при смене видения
      `broken.journal` удалён, при том же видении — сохранён. Проверка:
      `go test -tags T -run 'TestResetStateView' -count=1 ./pkg/cfprovider/`.

## 5. Провайдер: терминал, метка, мгновенный отказ

- [x] 5.1 `pkg/cfprovider/fetch_diagnostics.go`: поля `fetchDiag` — `missing error`,
      `broken *BrokenMark`, `fsPath string`, `quietTerminal bool`; в `fetchCauseOf`
      после существующих проверок `(diag.broken != nil || diag.missing != nil) → "broken"`;
      `logFetchJob` (:190-204) — `&& !diag.quietTerminal` в условии Warn; функции
      `fetchBrokenMarkedText`, `fetchBrokenRefusedText`, `truncateRunes`
      (design.md D10). Проверка: `go build -tags T ./pkg/cfprovider/`.
- [x] 5.2 `pkg/cfprovider/fetch.go` по design.md D5/D6: `fetchMissingCause`,
      `fetchReadFailure`; в `openFetchFile` при успехе `diag.fsPath = path`; в ветках
      ошибки `Pread` (`readFetch` :1178-1184, `readFetchPortioned` :1283-1289) —
      `fetchReadFailure`; в ветках abandon после `Pread` (:1175-1177, :1280-1282) —
      захват `diag.missing` до `abandonAnswer`; в `serveFetchJob` — `broken` перед
      lookup сессии (:563) и `!broken` в двух условиях, `term.errText` из
      `diag.missing`, после `finish()` — `markPlaceholderBroken` и пропуск
      FETCH-пробы; в `fetchOrRead` (:1003) — возврат по `diag.broken`; функции
      `fetchBroken`, `markPlaceholderBroken` — в `fetch.go`; константы `brokenDetailMax`,
      `brokenSyncInterval`, `brokenRefusalLogInterval`, `clearBrokenMark` и `pruneBroken` —
      в `broken.go` (размещение — правка ревью итерации 1, design.md D6). В
      `pkg/cfprovider/fetch_test.go` у `fakeFetchFile` — поле `cause error` и метод
      `ReadCause() error` (только добавление). Проверка:
      `go build -tags T ./pkg/cfprovider/ && go vet -tags T ./pkg/cfprovider/`.
- [x] 5.3 Новый `pkg/cfprovider/fetch_broken_test.go` (харнесс `newFetchTestProvider`,
      `fetchJob`, `fakeFetchBackend.fileHook`, `logCapture`):
      `TestFetchMissingObjectFailsFastAndMarks` (поле `cause` фейка + `readErr = syscall.EIO`:
      один ответ `StatusObjectNameNotFound` на запрошенный диапазон, `Pread` один,
      `bufs.Busy()==0`, `ActiveFetch()==0`, метка Ino/Path/Reason/Since/Detail, Warn
      `FETCH_JOB phase=failed cause=broken status=0xc0000034`);
      `TestFetchMissingObjectPortionedCoversRemainder` (джоба 10 МиБ, отказ на второй
      порции: доставленные порции не перекрыты, финальный ответ —
      `StatusObjectNameNotFound` на остаток);
      `TestFetchMissingObjectAfterAbandonStillMarks` (через `runFetchJob` с коротким
      `WithFetchFirstByteTimeout`; блокировка первого чтения через `fileHook`
      (`readErr = EIO` + типизированная причина, отпускается каналом):
      ответ отмены, метка поставлена);
      `TestFetchBrokenMarkIsIdempotent` (второй терминал не меняет Since, Warn
      `marked broken` один);
      `TestFetchBrokenNotMarkedOnOpenError` (`openErr = syscall.ENOENT`: ответ
      `StatusObjectNameNotFound`, метки нет);
      `TestFetchBrokenNotMarkedOnTransientErrors` (таблица: `EIO` без причины,
      `io.EOF`, `context.Canceled`, `utils.ErrFuncTimeout`, нетипизированная ошибка
      503 — статус по `fetchStatusOf`, метки нет, следующее задание открывает
      backend; отдельный случай — abandon по часам без типизированной причины:
      харнесс `TestFetchMissingObjectAfterAbandonStillMarks` с фейком без `cause` —
      ответ отмены, метки нет);
      `TestFetchBrokenPlaceholderRefusedInstantly` (второе задание: один ответ
      `StatusObjectNameNotFound`, открытий и `Pread` — 0, `bufs.Busy()==0`,
      `fetch-phase=probe` в логе нет, терминал `phase=failed cause=broken`);
      `TestFetchBrokenRefusalBypassesAggregatorAndWidening`
      (`WithFetchAggregate(true)` и сессия `p.hydration.add(job.FileKey, 0, size, block)`:
      ответ `StatusObjectNameNotFound`, `RestartHydration` не вызывался, backend не
      открывался);
      `TestFetchBrokenCanceledJobAnswersCanceled` (отменённое задание помеченного
      inode → `StatusCloudFileRequestCanceled`);
      `TestFetchBrokenRefusalEndsAfterExternalClear` (реестр провайдера из
      `NewBrokenRegistry(dir)` с `syncEvery = 0`; второй реестр снимает метку через
      `ClearPath`; следующее задание читает backend);
      `TestFetchBrokenTerminalReleasesLaneBackoff` (образец
      `TestFetchLanesBackoffNoHoldOnReadError`, fetch_lanes_antihang_test.go:229:
      `fetchOutcomeOf` для терминала `StatusObjectNameNotFound` = OK, записи backoff нет);
      `TestFetchBrokenMarkedLoggedOnce` (ровно одна Warn-строка `FETCH_BROKEN … marked broken`);
      `TestBrokenRefusalLogRateLimited` (подмененные часы реестра: три отказа в
      окне — Warn один, `FETCH_JOB phase=failed` на Warn один, прочие на Debug; после
      `brokenRefusalLogInterval` — Warn снова). Проверка:
      `go test -tags T -run 'TestFetchMissingObject|TestFetchBroken|TestBrokenRefusalLogRateLimited' -count=1 ./pkg/cfprovider/`.
- [x] 5.4 `pkg/cfprovider/events_apply.go`: в `revalidatePlaceholder` после
      `logRevalidateStep(entry.Inode, "update", entry.Size, nil)` (:842) —
      `p.clearBrokenMark(entry.Inode, "revalidate")`. `pkg/cfprovider/ingest.go`:
      `noteUploadSynced(ino uint64)` и единственный вызов в `runIngest` перед
      `p.progress.ingestDone.Add(1)` (:3385). В `fetch_broken_test.go`:
      `TestRevalidatePlaceholderClearsBrokenMark` (`p.revalidatePlaceholder(entry, rel, local, false)`
      с `fakeStore` — `Update` записан, метка снята),
      `TestRevalidatePlaceholderKeepsMarkOnUpdateFailure` (фикстура с ошибкой `Update` —
      метка остаётся),
      `TestUploadSyncedClearsBrokenMark` (метка → `p.noteUploadSynced(ino)` → метки
      нет; для чужого inode — no-op). Проверка:
      `go test -tags T -run 'TestRevalidatePlaceholder.*BrokenMark|TestUploadSyncedClearsBrokenMark' -count=1 ./pkg/cfprovider/`;
      `grep -n "noteUploadSynced" pkg/cfprovider/ingest.go` — ровно одна точка вызова
      в `runIngest`; `grep -n "clearBrokenMark" pkg/cfprovider/events_apply.go` —
      ровно одна точка вызова.
- [x] 5.5 Шлюз группы: `go test -tags T -count=1 ./pkg/cfprovider/ ./pkg/cfapi/ ./pkg/fs/`
      — зелёные (базовая линия оркестратора).

## 6. CLI

- [x] 6.1 Новый `pkg/cfprovider/broken_cli.go` (design.md D11): `RunBrokenReport`,
      `RunBrokenClear`, `BrokenStatusLine`; коды `outside_root`, `state_dir`.
      Новый `pkg/cfprovider/broken_cli_test.go` (реестры в `t.TempDir()`):
      `TestBrokenReportListsMarks` (две метки: `broken placeholders: 2` и строки
      `inode … since … reason=chunks-missing path=…` в порядке путей; без журнала —
      `broken placeholders: 0`, файл не создан);
      `TestBrokenReportSinglePath` (`broken=yes …` с иным регистром PATH; `broken=no`);
      `TestBrokenClearPathAndAll` (`cleared path=… marks=1`, повторно `marks=0`;
      `cleared all marks=<N>`; реестр serve после `Sync` метки не видит);
      `TestBrokenStatusLine` (`chunks missing (since …)`, `no`, `n/a (pass --state-dir or --volume-name to look up)`).
      Проверка: `go test -tags T -run 'TestBrokenReport|TestBrokenClearPathAndAll|TestBrokenStatusLine' -count=1 ./pkg/cfprovider/`.
- [x] 6.2 `cmd/clouddrive.go`: BoolFlag `clear` на родителе (после `pin`, :316-318);
      подкоманда `broken` (`ArgsUsage: "[PATH] [--clear]"`) после `hydrate` (:434-443);
      `cloudDriveBroken` по design.md D11; в `cloudDriveStatusPath` после `State:`
      (:801) — `fmt.Printf("Broken:     %s\n", cfprovider.BrokenStatusLine(stateDir, indexPath))`;
      в `cloudDriveServe` — реестр и `.WithBrokenRegistry(broken)` (:1127-1147).
      Новый `cmd/clouddrive_broken_test.go` (`//go:build windows`; харнесс
      `cloudDriveTestContext`/`captureStdout`, clouddrive_windows_test.go:81-99):
      `TestClouddriveBrokenRegistered`, `TestClouddriveBrokenFlagSurface`,
      `TestClouddriveBrokenRejectsTwoPaths`, `TestClouddriveBrokenOutsideRoot`,
      `TestClouddriveBrokenReport` (state-dir в `t.TempDir()`: список и один путь),
      `TestClouddriveBrokenClear` (`--clear` дописывает надгробие — проверяется
      `LoadBrokenRegistry`). Проверка:
      `go test -tags T -run 'Clouddrive|CloudDrive|Hydrate' -count=1 ./cmd/`
      (базовая линия: полный пакет падает pre-existing — нужен локальный redis).
- [x] 6.3 `grep -n 'Broken:' cmd/clouddrive.go` — строка печатается в
      `cloudDriveStatusPath`; `grep -n 'WithBrokenRegistry' cmd/clouddrive.go` —
      ровно одна точка в `cloudDriveServe`.

## 7. Шлюз сборки и тестов (локально, без стенда)

- [x] 7.1 Сборка движка: `CGO_ENABLED=0 go build -tags T .` — без ошибок.
- [x] 7.2 `go vet -tags T ./pkg/cfprovider/... ./pkg/cfapi/... ./pkg/fs/... ./pkg/chunk/... ./pkg/utils/... ./cmd/`
      и `go vet -tags T-OBJ ./pkg/object/...` — без замечаний (`pkg/vfs` — по
      исходу задачи 3.4).
- [x] 7.3 Тесты по матрице Windows (базовая линия чистого 86c1b2ba):
      `go test -tags T -count=1 ./pkg/cfprovider/ ./pkg/cfapi/ ./pkg/fs/`;
      `go test -tags T-OBJ -count=1 ./pkg/object/`;
      `go test -tags T -run 'Clouddrive|CloudDrive|Hydrate' -count=1 ./cmd/`;
      `go test -tags T -gcflags="all=-N -l" -run 'TestStoreLoadNotFoundTyped|TestReadAtRangeNotFoundNoFullReadFallback|TestReadAtKeepsFallbackForOtherErrors|TestStoreRetry' -count=1 ./pkg/chunk/`;
      `pkg/vfs` — по исходу задачи 3.4 (Windows после enabler либо Linux).
      Известные pre-existing (не чинить, только зафиксировать в отчёте): полный
      `./cmd/` нужен redis; полный `./pkg/chunk/` падает на disk_cache-тестах;
      `go test -race ./pkg/cfprovider/` падает на init (checkptr в pkg/win/sid.go —
      заметка архива 2026-12-12-cfapi-delete-fetch-terminal).
- [x] 7.4 `golangci-lint run --build-tags "cfapionly,nosqlite,nogspt,nogateway,nowebdav" ./pkg/cfprovider/... ./pkg/cfapi/... ./pkg/fs/... ./pkg/chunk/... ./pkg/object/... ./pkg/vfs/... ./pkg/utils/... ./cmd/...`
      (конфигурация `.golangci.yml` v2; если линтер не установлен на хосте —
      зафиксировать в отчёте apply, прогон переносится в CI, v2.6).
- [x] 7.5 Границы change (`git diff --stat`): нет правок `pkg/cfapi/dispatcher.go`,
      `pkg/cfapi/status.go`, `pkg/cfapi/errorclass.go`,
      `pkg/cfprovider/fetch_lanes.go`, `fetch_run.go`, `fetch_aggregator.go`,
      `journal.go`, `index.go`, `hydration.go`, `pkg/meta`; из существующих тестов
      изменены только `pkg/cfprovider/fetch_test.go` (добавление у `fakeFetchFile`),
      `pkg/vfs/reader_test.go`, `pkg/cfprovider/stateview_test.go` (новые функции) и
      `pkg/vfs/owner_override_test.go` (build-конструкция). В существующих
      тест-функциях — ноль правок тел.

## 8. Стенд-гейты (Windows; выполняет основная сессия)

- [x] 8.0 **Предпроверка кода хранилища (на новом движке, вживую; INFO+).** Открыть
      один cold-плейсхолдер с мёртвыми чанками и найти в логе serve Warn-строку
      `S3_GET_NOT_FOUND key=<…> status=<…> code=<код SDK> xml=<true|false> proven=<true|false>`
      (pkg/object/s3.go, задача 1.6; пишется один раз на код за процесс). Зафиксировать
      в отчёте `code=`, `xml=` и `proven=`: при `proven=true` (ожидается `NoSuchKey`) —
      переходить к G1; при `xml=true proven=false` (код вне перечня, например
      `NotFound`, в теле S3-XML) — оркестратор расширяет `s3MissingCodes` одной
      строкой (design.md D1), пересборка и повтор 8.0; при `xml=false proven=false`
      (тело не в формате S3: HTML прокси, пустое) перечень НЕ расширять —
      разбирается маршрут запроса; при отсутствии строки — ответ не является HTTP 404
      либо запрос не дошёл до объекта: снять Debug-лог одного чтения (строка
      `read error after`, pkg/cfprovider/fetch.go:1182) и зафиксировать класс
      ошибки.
      НЕ ВЫПОЛНЯЛСЯ по основному сценарию: в логах всех сессий стенда
      строки `S3_GET_NOT_FOUND` нет — доступный образец другого класса
      («запись backend удалена», чтение завершается до запроса объекта).
      Класс «мета есть, чанки удалены» требует серверного удаления слайса
      (админ-шаг) — на стенде не изготавливался; `code=`, `xml=`,
      `proven=` не наблюдены.
- [x] 8.1 **G1 — гейт владельца.** Открыть cold-плейсхолдер с мёртвыми чанками
      (TARALLUCCI_30Sec и 2–3 файла из 2157): ошибка приложению получена не позже
      2 с (а не через минуты); в логе serve `FETCH_BROKEN … marked broken` и
      `FETCH_JOB … phase=failed cause=broken status=0xc0000034`; повторное открытие —
      `FETCH_BROKEN … instant refusal` без чтения; плейсхолдер не удалён фильтром;
      по этому файлу нет `fetch-first-byte`/`fetch-watchdog`.
      ЧАСТИЧНО (сборки 9afb487c 12:56, 98a2cbce 15:13, 929ac8c1 18:36 —
      одинаково; `gates/int2c-int2e-failfast-183611.log`): холодный
      плейсхолдер с мёртвыми данными — отказ за 415 мс (первое открытие) и
      432 мс (повторное), `fetch-first-byte` / `fetch-watchdog` — 0,
      плейсхолдер фильтром не удалён: «мгновенная ошибка, а не висяк»
      подтверждена для класса «запись backend удалена». Проверки реестра
      `broken` (`FETCH_BROKEN … marked broken`, `instant refusal`,
      `phase=failed cause=broken status=0xc0000034`) к этому классу
      неприменимы — на стенде НЕ упражнены; закрыты юнит-тестами change.
- [x] 8.2 **G2 — нет шторма.** За минуту удержания файла открытым число записей
      `FETCH_JOB` по нему ограничено числом попыток приложения (не растёт
      бесконтрольно); `[progress] hydrate: active=0` между попытками; чтение
      здорового cold-файла идёт без очереди.
      PASS по существу (929ac8c1, 18:36): 6 чтений за минуту удержания —
      все отказывают быстро, `FETCH_BROKEN` 0, watchdog 0, шторма нет;
      чтение здорового cold-файла (1 МиБ) за 1362 мс без очереди;
      `clouddrive hydrate` мёртвого плейсхолдера завершается
      (`hydrate-tree: file index=0 state=failed code=hydrate_failed`, exit
      1) — зависшей задачи нет. Проверка `active=0` реестра — не упражнена
      (реестр для этого класса не ведётся).
- [x] 8.3 **G3 — реестр и CLI.** `clouddrive status <путь>` печатает
      `Broken:     chunks missing (since …)`; `clouddrive broken` — `broken placeholders: N`;
      рестарт serve — метки сохраняются (`broken placeholders loaded: N`); при
      работающем serve `clouddrive broken <путь> --clear` — следующее открытие снова
      читает backend и помечает заново.
      НЕ ВЫПОЛНЯЛСЯ (реестр `broken` на стенде не упражнён — класс образца
      иной): `clouddrive status` строку `Broken:` не печатает, `clouddrive
      broken` → `broken=no`; строка `broken placeholders loaded: N` после
      рестарта serve не наблюдена. Закрыто юнит-тестами change.
- [x] 8.4 **G4 — регрессия.** Здоровый cold-файл гидрируется, `clouddrive hash`
      совпадает с контрольной суммой; краткий разрыв сети (3–5 с) при чтении не
      ставит метку и читается после восстановления; после выгрузки локально
      перезаписанного битого файла `clouddrive broken <путь>` печатает `broken=no`.
      ЧАСТИЧНО (929ac8c1): здоровый cold-файл гидрируется, `clouddrive
      hash` отвечает (exit 0, SHA-256 напечатан). Часть «после выгрузки
      локально перезаписанного битого файла `broken` печатает `broken=no`»
      — НЕ упражнена (реестр не задействован).
- [x] 8.5 Отчёт в coord: исход 8.0 (код ошибки хранилища), исходы G1–G4, команды
      7.1–7.5, список pre-existing.
      Результат (20.12 05:55): отчёт опубликован в coord/handoff agio-drive
      (коммит 8c8c949): исход 8.0 (не выполнялся по основному сценарию -
      строки S3_GET_NOT_FOUND на стенде нет, доступный образец класса «запись
      backend удалена»), исходы G1-G4 на сборках 19.12 и на v8
      1.5.0+20261220.69c914ee (gates/v8app-failfast-053413.log: G1 - отказ
      408/376 мс без watchdog, G2 - шторма нет, G3 - не выполнялся, G4 -
      частично: здоровый cold-файл 1112 мс, hash совпал, сосед дегидрируется
      state=ok), команды 7.1-7.5 - зелёные, список pre-existing, дефекты
      гейт-скрипта (исправлены 05:40). В отчёт включена просьба к стороне mac
      / владельцу изготовить образец класса «мета есть, чанки удалены» либо
      принять закрытие юнит-тестами.

## 9. Интеграция с дегидрат-примитивом

Группа выполняется ПОСЛЕ merge обоих change'ов (`add-cfapi-dehydrate-primitive` и
`fix-cfapi-fetch-fail-fast`) в одну ветку — в worktree интеграции, НЕ в этой ветке:
в ветке этого change нет `pkg/cfprovider/dehydrate.go`. Реализация стыка —
design.md D13; номера строк соседнего change — по его worktree
(`feature/fix-cfapi-clockwork-fetch`) на момент написания. Существующие
тест-функции обоих change'ов не переписываются.

- [x] 9.0 Предусловие (в worktree интеграции):
      `grep -n "dehydrateBlocker" pkg/cfprovider/dehydrate.go pkg/cfprovider/dehydrate_cli.go` —
      интерфейс (dehydrate.go:196-202), проверка в `Dehydrate` (:361-365) и
      делегирование в обёртке `RunDehydrate` (dehydrate_cli.go:129-139) на месте;
      `cloudDriveDehydrateOps` объявлен в `cmd/clouddrive.go`; `BrokenRegistry` —
      в `pkg/cfprovider/broken.go`.
- [x] 9.1 `pkg/cfprovider`: константа `DehydrateCodePlaceholderBroken = "placeholder_broken"`
      в блоке failed-кодов `dehydrate.go` (:82-94, рядом с `DehydrateCodeNotInIndex`);
      в `broken.go` — утверждение типа `var _ dehydrateBlocker = (*BrokenRegistry)(nil)`
      и метод `(*BrokenRegistry).Blocked(fsPath) (reason string, blocked bool)`
      (nil-безопасный, `LookupPath` без учёта регистра — design.md D13; ВАЖНО: `fsPath`
      приходит с регистром как на диске — путь, выведенный классификацией от корня,
      а не канонический путь индекса (dehydrate.go:212, :222; design.md D11 соседнего
      change) — поэтому сравнение строго регистронезависимое); комментарий
      интерфейса (dehydrate.go:192-198) — «реализация: реестр битых плейсхолдеров
      (broken.go)». Новый `pkg/cfprovider/broken_dehydrate_test.go` (`//go:build windows`,
      Apache 2.0, `// mutate_test_job_number` — очередной свободный):
      `TestBrokenRegistryDehydrateBlocker` — реестр записи ставит метку `/tree/a.bin`;
      ops — `struct{ *fakeDehydrateOps; *BrokenRegistry }` (харнесс dehydrate_test.go,
      `setupDehydrateTree`, образец — `TestRunDehydrateBlockerRefusedThroughWrapper`,
      dehydrate_cli_test.go:533) с реестром только для чтения (`LoadBrokenRegistry`):
      `RunDehydrate` → код 1, строка `file index=0 state=failed code=placeholder_broken`,
      по заблокированной цели нет вызовов `open_gate`/`snapshot`/`update`/`unpin`/`convert`,
      сосед обработан (`state=ok`); путь метки в ином регистре (`/TREE/A.BIN`)
      блокируется; файл `broken.journal` побайтно не изменён; после `ClearPath` реестром
      записи цель не блокируется и уходит общим гейтам примитива;
      `(*BrokenRegistry)(nil).Blocked(…)` — не blocked. Проверка:
      `go test -tags T -run 'TestBrokenRegistryDehydrateBlocker|TestBrokenRegistry|TestRunDehydrateBlockerRefusedThroughWrapper|TestRunDehydrateStateDirUntouched' -count=1 ./pkg/cfprovider/`.
- [x] 9.2 `cmd/clouddrive.go`: поле `broken *cfprovider.BrokenRegistry` у
      `cloudDriveDehydrateOps` и метод `Blocked` (делегирование, nil-безопасное); в
      `cloudDriveDehydrate` после `OpenIndexReadOnly` —
      `broken, err := cfprovider.LoadBrokenRegistry(stateDir)`; ошибка —
      `DehydrateFatal("state_dir_unavailable", path)`, код 1, ни одной мутации
      (fail-closed); `defer broken.Close()`; поле `broken` — в конструкторе ops
      внутри `withCloudDriveStack`. Новый `cmd/clouddrive_dehydrate_broken_test.go`
      (`//go:build windows`): `TestClouddriveDehydrateBlockedByBrokenRegistry` —
      state-dir в `t.TempDir()`, метка `/dir/file.bin`;
      `ops := cloudDriveDehydrateOps{root: root, broken: <LoadBrokenRegistry>}`;
      `fsPath := cfprovider.DehydrateFsPath(root, filepath.Join(root, "dir", "FILE.bin"))`;
      `ops.Blocked(fsPath)` → (`placeholder_broken`, true);
      `cfprovider.Dehydrate(ctx, ops, DehydrateTarget{Path: <локальный путь>, FsPath: fsPath, Class: DehydrateClassPlaceholder, Size: 100})`
      → `DehydrateFailed` / `placeholder_broken` (гейты не достигнуты — `idx` и
      `backend` не заданы); после снятия метки вторым реестром и `Sync()` — `Blocked`
      не блокирует, код результата `Dehydrate` не равен `placeholder_broken`; ops без
      `broken` — не blocked. Проверка:
      `go test -tags T -run 'Clouddrive|CloudDrive|Hydrate' -count=1 ./cmd/`;
      `grep -n "LoadBrokenRegistry" cmd/clouddrive.go` — точка вызова в `cloudDriveDehydrate`.
- [x] 9.3 Шлюз интеграции (в worktree интеграции): `CGO_ENABLED=0 go build -tags T .`;
      `go vet -tags T ./pkg/cfprovider/... ./cmd/`;
      `go test -tags T -count=1 ./pkg/cfprovider/ ./pkg/cfapi/ ./pkg/fs/` и срез
      `./cmd/` — зелёные; тесты соседнего change без регрессии
      (`-run 'TestRunDehydrate|TestDehydrate|TestClouddriveDehydrate'`).
      Факт: все команды 9.3 зелёные (cfprovider 19.0s, cfapi, fs; cmd-срез
      `Clouddrive|CloudDrive|Hydrate|Broken`; тесты соседа без регрессии); отмечены 9.0–9.3,
      9.4 — стенд, не выполнялся. Номера `mutate_test_job_number`: 16
      (broken_dehydrate_test.go), 17 (clouddrive_dehydrate_broken_test.go).
- [x] 9.4 **G5 — стенд (Windows).** Для помеченного плейсхолдера
      `clouddrive dehydrate META-URL <путь>` печатает строку цели
      `file index=0 state=failed code=placeholder_broken` и завершается с кодом 1; локальные
      данные на месте, `clouddrive broken <путь>` показывает `broken=yes`;
      здоровый сосед в том же прогоне обработан как обычно. Проводка поля
      `broken: broken` в `cloudDriveDehydrate` юнит-тестом не защищена (нужен
      meta-стек) и проверяется только этим стендом.
      НЕ ВЫПОЛНЯЛСЯ: для образца `dehydrate` дал exit 0 при alloc=0 (файл
      не гидрирован — дегидрировать нечего); проверки `state=failed
      code=placeholder_broken` / exit 1 / «здоровый сосед обработан» не
      упражнены — нужен образец класса 404 NoSuchKey (серверное удаление
      слайса). По tasks.md проводка поля `broken` юнит-тестом не защищена
      — остаточный риск до появления такого образца.

## Workflow follow-up

- `openspec validate fix-cfapi-fetch-fail-fast --strict` (основная сессия, до apply).
- Группа 9 — в worktree интеграции после merge `add-cfapi-dehydrate-primitive` и
  `fix-cfapi-fetch-fail-fast` в одну ветку; этот change архивируется последним.
- После реализации и стенд-гейтов — `openspec archive fix-cfapi-fetch-fail-fast --yes`.
- Follow-up вне change: TTL/эскалирующая перепроверка метки; типизация 404 в
  остальных backend'ах `pkg/object`; код пропуска битых файлов в `clouddrive hydrate`;
  Prometheus-метрики битых плейсхолдеров (design.md, Open Questions).

## Follow-up финального интеграционного ревью (выполнено в worktree fix-cfapi-followups)

- Компакция `ops.journal` × читатель дегидратации: `LoadPendingOpPaths` — CreateFile
  с FILE_SHARE_DELETE и ретрай 32/5; ретрай rename у писателя журнала — в tasks.md
  change fix-cfapi-replay-idempotency.
- Время жизни метки: `pruneBroken` после успешного удаления журналом; CLI-блокер
  дегидратации и строка `Broken:` в `status` сверяют inode метки с записью индекса.
- Skip `already_dehydrated` раньше блокера (D13) — записан в Risks design.md; порядок
  проверок примитива не менялся.

## Definition of Done

1. Сборка: `CGO_ENABLED=0 go build -tags T .` — зелёная.
2. Vet: команды задачи 7.2 — без замечаний.
3. Тесты: все именованные в tasks.md и delta-спеках тесты (список — design.md
   «Test Plan») написаны и зелёные; команды задачи 7.3 зелёные в объёме базовой
   линии Windows; `pkg/vfs`-тесты подтверждены на Windows (после enabler) либо на
   Linux с зафиксированным стоп-случаем.
4. golangci-lint: задача 7.4 выполнена либо перенос в CI зафиксирован в отчёте.
5. Границы change (задача 7.5) соблюдены; существующие тесты не переписаны.
6. Стенд-гейты G1–G4 (задачи 8.1–8.4) пройдены; DoD владельца «открыть
   cold-плейсхолдер с мёртвыми чанками = мгновенная ошибка, а не висяк» закрыт
   гейтом G1.
7. `openspec validate fix-cfapi-fetch-fail-fast --strict` — без ошибок.
8. Группа 9 (стык с дегидрат-примитивом) выполнена в worktree интеграции после
   merge обоих change'ов: задачи 9.0–9.3 зелёные, стенд-гейт G5 (задача 9.4)
   пройден — до `openspec archive`.
   Состояние (20.12 05:55, оркестратор): пункты 1-5 и 7 выполнены; пункт 6 — не буквально: DoD владельца «мгновенная
   ошибка, а не висяк» подтверждён гейтом G1 для класса «запись backend удалена» (408 и 376 мс на v8
   `1.5.0+20261220.69c914ee`; 415 и 432 мс 19.12), G2 — по существу; G3 и части G4 (разрыв сети,
   выгрузка перезаписанного битого файла) на стенде не упражнены. Пункт 8 — задачи 9.0-9.3 зелёные, G5 (9.4)
   не выполнялся: нужен образец класса 404 NoSuchKey. Живой путь реестра `broken` и маппинг кода 404 на
   стенде не подтверждены (8.0), проводка поля `broken` в `cloudDriveDehydrate` юнит-тестом не защищена.
   Архивация change отложена до решения владельца: изготовить образец класса «мета есть, чанки удалены»
   (серверное удаление слайсов одноразового тест-файла — вне прав агента) либо принять закрытие
   юнит-тестами; просьба — в отчёте coord 8c8c949.
