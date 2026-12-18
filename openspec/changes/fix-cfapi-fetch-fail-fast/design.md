# Design

Related Requirements: domain-cfapi-provider (ADDED-дельта этого change:
«Терминал FETCH по достоверному отсутствию объекта», «Тип „объект отсутствует“
проводится от object-клиента до fs без потери», «Метка „битый“ ставится только по
доказанному отсутствию объекта», «Мгновенный отказ FETCH по метке», «Удержание
планировщика при терминале по отсутствию объекта», «Реестр битых плейсхолдеров
персистентен», «Снятие метки „битый“», «Маркер постановки метки „битый“», «Ограничение
частоты диагностики мгновенных отказов», «Строка
Broken в status», «Публичный контракт реестра для подсистем движка»),
clouddrive-broken (подкоманда `broken`). Соблюдаются без правок SoT-инварианты
«Гидратация по требованию» (spec.md:201), «Терминальность FETCH-гидрации» (:1357),
«fetch-job-diagnostics» (:1819) и неархивированная дельта add-fetch-worker-release-
antihang («Backoff файла после abandon и отвергнутых ответов», «Зависшая без
прогресса fetch-джоба освобождает воркер»). Строки кода — HEAD 86c1b2ba.

## Architectural Context

Цепочка гидрации: `FETCH_DATA` → `serveFetchJob` (pkg/cfprovider/fetch.go:484) →
`fetchOrRead` (:1003) → `readFetch` (:1068) → `openFetchFile` (:975) →
`fsFetchBackend.Open` (:103) → `fs.File.Pread` (pkg/fs/fs.go:1363) → `File.pread`
(:1374) → `fileReader.Read` (pkg/vfs/reader.go:685) → `waitForIO` (:646) →
`sliceReader.run` (:165) → `dataReader.Read` (:927) → `readSlice` (:878) →
`rSlice.ReadAt` (pkg/chunk/cached_store.go:86) → `loadRange` (:830) / `load` (:883)
/ `readEncryptedBlock` (:180) → `loadCiphertext` (:958) → `storage.Get` под
`utils.WithTimeout` (pkg/utils/utils.go:110, `GetTimeout`).

Где теряется тип (сверено по коду):

1. **object-клиент.** `s3client.Get` (pkg/object/s3.go:120-151) возвращает сырую
   ошибку SDK. В aws-sdk-go-v2 v1.99.0 `GetObject` на код `NoSuchKey` даёт
   типизированный `*types.NoSuchKey`, на прочие коды — `*smithy.GenericAPIError`;
   ответ завёрнут в `*smithy.OperationError` → `*s3shared.ResponseError` →
   `awshttp.ResponseError` → `smithyhttp.ResponseError` (модуль в GOMODCACHE:
   service/s3@v1.99.0/deserializers.go:6434-6478). `os.ErrNotExist` маппится только
   в `Head` (s3.go:104-107). `RestfulStorage.Get` (restful.go:341-360) превращает
   404 в строку `parseError` (:283-289).
2. **chunk store.** `loadRange` любую ошибку, кроме отмены и таймаута, заменяет на
   `errTryFullRead` (cached_store.go:876-880): на 404 range-запроса выполняется
   второй, полный GET. `load` (:940) и `loadCiphertext` (:996) оборачивают ошибку
   через `fmt.Errorf("get %s: %s", …)` — цепочка рвётся.
3. **vfs.** `readSlice` возвращает ошибку как есть (:916-920), но
   `dataReader.Read`/`readManySlices` возвращают только `int` (:927-966,
   :968-1022); `sliceReader.run` видит лишь `n != need` и идёт по лестнице ретраев:
   `f.tried++`, `retry_time` = `(n-1)*300мс+1` (:158-163), `maxRetries =
   Meta.Retries` (:783).
4. **fs.** `File.pread` передаёт наружу значение типа `syscall.Errno`
   (fs.go:1396-1403) — типизированной причины у вызывающего нет.
5. **cfprovider.** `fetchStatusOf` (fetch.go:1436) маппит errno таблицей
   `StatusFromErrno` (pkg/cfapi/status.go:65): `EIO` → `StatusIODeviceError`.

Поправка к карте explorer: бесконечного перезапуска `sliceReader` после
исчерпания ретраев нет — `done()` при `err != 0` ставит `f.err`, `shouldStop()`
истинна и переводит слайс в `INVALID` без `delay(0)` (reader.go:116-156, :642-644).
«Минуты» на стенде складываются из лестницы ретраев (~13.5 с бэкоффа) и латентности
каждой попытки (висящие GET до `GetTimeout`, до двух GET на попытку) до abandon по
first-byte (5m) и последующего пере-запроса платформой. `fetchOutcomeOf`
(fetch.go:433-441) уже относит отказ чтения к исходу OK — пауза полос после EIO не
начинается.

Переиспользуется без изменений: единый путь ответа `serveFetchJob` (ровно один
`CfExecute`; отказ несёт запрошенный диапазон — fetch.go:689-708); журналы JSONL в
state-dir (pkg/cfprovider/index.go:42-51, :83-146; journal.go:76-95); сброс
состояния при смене видения (stateview.go:48-81); `Index.Path`/`LookupPath`
(index.go:313-329); `revalidatePlaceholder` (events_apply.go:812-873) — общая точка
«обновление до серверной версии» для применителя событий и сверки свежести;
финализация выгрузки (ingest.go:3294-3388); фейковый харнесс fetch-тестов
(fetch_test.go:53-146).

## Component Map

| Слой | Файл | Изменение |
|---|---|---|
| сентинел | `pkg/utils/errors.go` | `ErrObjectNotFound` |
| object | `pkg/object/notfound.go` (новый) | `NotFoundError`, `notFound` |
| object | `pkg/object/s3.go` | `Get`: распознавание кодов перечня `s3MissingCodes` при теле ошибки S3-XML (`s3MissingCode`, `s3XMLErrorBody`); Warn-маркер `S3_GET_NOT_FOUND … xml= proven=` (задача 1.6) |
| object | `pkg/object/restful.go` | `Get`: HTTP 404 → `NotFoundError` |
| object | `pkg/object/mem.go` | `Get`: типизированная ошибка вместо строки (:87) |
| chunk | `pkg/chunk/cached_store.go` | `loadRange`: тип без полного GET; `load`/`loadCiphertext`: `%w` |
| vfs | `pkg/vfs/reader.go` | `ReadErrorCause`, `fileReader.cause` + `ReadCause`; `dataReader.Read`/`readManySlices` → `(int, error)`; обрыв соседних слайсов |
| fs | `pkg/fs/fs.go` | `(*File).ReadCause` |
| provider | `pkg/cfprovider/broken.go` (новый) | `BrokenRegistry`, журнал `broken.journal` |
| provider | `pkg/cfprovider/broken_cli.go` (новый) | `RunBrokenReport`, `RunBrokenClear`, `BrokenStatusLine` |
| provider | `pkg/cfprovider/fetch.go` | `fetchMissingCause`, `fetchReadFailure`; вставки в `serveFetchJob`, `fetchOrRead`, `readFetch`, `readFetchPortioned`, `openFetchFile` |
| provider | `pkg/cfprovider/broken.go` | константы `broken*`, `clearBrokenMark`, `pruneBroken` (размещение — правка ревью итерации 1); `fetchBroken` и `markPlaceholderBroken` — в `fetch.go` |
| provider | `pkg/cfprovider/fetch_diagnostics.go` | поля `fetchDiag`, причина `broken`, тексты `FETCH_BROKEN`, уровень терминальной записи |
| provider | `pkg/cfprovider/provider.go` | поле `broken`, `WithBrokenRegistry` |
| provider | `pkg/cfprovider/events_apply.go` | снятие метки после успешного `Update` в `revalidatePlaceholder` |
| provider | `pkg/cfprovider/ingest.go` | `noteUploadSynced` + один вызов на успешной финализации |
| provider | `pkg/cfprovider/stateview.go` | `BrokenJournalName` в списке сброса (:62) |
| CLI | `cmd/clouddrive.go` | флаг `--clear`, подкоманда `broken`, строка `Broken:` в `status <путь>`, `WithBrokenRegistry` в serve |
| интеграция | `pkg/cfprovider/broken.go` (`Blocked`), `pkg/cfprovider/dehydrate.go` (`DehydrateCodePlaceholderBroken`), `cmd/clouddrive.go` (`cloudDriveDehydrateOps.Blocked`) | стык `dehydrateBlocker` с дегидрат-примитивом — группа 9, worktree интеграции (D13) |

## Execution Flow

**A. Первое задание файла (обнаружение).** `Pread` → chunk store возвращает
типизированную ошибку (один GET) → читатель слайса завершается без ретраев: errno
`EIO`, причина сохранена в `fileReader.cause` → `fs.File.Pread` возвращает `EIO` →
`readFetch` вызывает `fetchReadFailure(f, err)` → статус
`StatusObjectNameNotFound`, `diag.missing` заполнен → общий путь ответа
`serveFetchJob`: ровно один `CfExecute(TRANSFER_DATA)` на запрошенный диапазон →
`fetchOutcomeOf` = OK (удержание полос снимается) → Warn `FETCH_JOB phase=failed
cause=broken` → `finish()` → после ответа `markPlaceholderBroken`: метка в реестре,
Warn `FETCH_BROKEN … marked broken`, сброс окон агрегатора файла. FETCH-проба
пропускается.

**Б. Повторные задания.** В начале `serveFetchJob` (до выбора сессии) `fetchBroken`
находит метку по `job.FileID` (с ограниченным по частоте `SyncIfDue` против записей
CLI) → `fetchOrRead` сразу возвращает `StatusObjectNameNotFound` без `Open`/`Pread`
→ общий путь ответа. Без сессии явной гидратации, без RESTART, без агрегатора, без
пробы.

**В. 404 после срабатывания часов.** Ветка abandon после `Pread` сначала захватывает
типизированную причину в `diag.missing`. Ответ остаётся статусом отмены на остаток
(контракт «Зависшая без прогресса fetch-джоба освобождает воркер»), метка ставится —
следующее задание файла получает мгновенный отказ.

**Г. Снятие метки.** `revalidatePlaceholder` после успешного `Update` (события
FILE_WRITTEN и сверка свежести); `runIngest` после успешной финализации
(`noteUploadSynced`); `clouddrive broken … --clear` дописывает надгробие, serve
подхватывает его через `SyncIfDue`. Сироты (inode нет в индексе) снимаются при
старте и при постановке новой метки (`pruneBroken`).

## Invariants

- **I1.** Каждое задание FETCH_DATA завершается ровно одним `CfExecute`: терминал
  по отсутствию объекта и мгновенный отказ идут общим путём ответа `serveFetchJob`.
- **I2.** Отказ несёт запрошенный диапазон (fetch.go:689-693); в порционном пути —
  остаток от доставленного (:699-708).
- **I3.** Метка ставится только при `errors.Is(cause, utils.ErrObjectNotFound)`
  независимо от того, каким был ответ фильтру (в том числе после abandon по часам —
  поток В). Таймаут, 5xx, сеть, 403, `NoSuchBucket`, отмена, abandon без
  типизированной причины, `io.EOF`, ошибка `Open` метки не дают.
- **I4.** Для транзиентных ошибок лестница ретраев vfs и подстраховочный полный GET
  chunk store не меняются.
- **I5.** errno-контракт `vfs.FileReader.Read`/`fs.File.Pread` не меняется: `EIO`
  остаётся `EIO`; тип живёт в `ReadCause()`.
- **I6.** `FileID == 0` не помечается и не отказывает по метке — тот же критерий,
  что у `noteFetchOutcome` (fetch.go:448).
- **I7.** Мгновенный отказ не занимает буфер пула, не открывает backend, не читает
  данные; слот воркера освобождается по ответу.
- **I8.** Обходы (walk, events, reconcile, скан) не читают данные и не ставят и не
  снимают метку по расписанию: метка — следствие fetch-отказа; снятие — следствие
  свидетельства смены данных или команды.
- **I9.** Журнал меток — append-only: ни serve, ни CLI не переписывают и не усекают
  `broken.journal` (кроме удаления при смене видения, stateview.go:62-75).
- **I10.** Формат записи `FETCH_JOB` и маркеров `[progress]` не меняется: новый
  только значение причины `broken` и строки `FETCH_BROKEN`.
- **I11.** Отменённое задание отвечает статусом отмены при любом состоянии метки.
- **I12.** Битый плейсхолдер не дегидрируется: реализация стыка `dehydrateBlocker`
  (change add-cfapi-dehydrate-primitive) над реестром отвечает отказом до гейтов
  и любых операций цели и читает `broken.journal` только на чтение (D13).

## Decisions & Rationale

### D1. Сентинел в `pkg/utils`, тип — в `pkg/object`; доказательство — `NoSuchKey` для S3 и HTTP 404 для RESTful

`pkg/utils` — низший общий слой (его импортируют object, chunk, vfs, fs,
cfprovider) и место пользовательских ошибок по конвенции AGENTS.md. Типизированный
носитель живёт рядом с источником (`pkg/object`): провайдеру нужны ключ объекта и
статус для метки и лога.

```go
// pkg/utils/errors.go
var (
	ErrNotSUP      = errors.New("not supported")
	ErrFuncTimeout = errors.New("function timeout")
	ErrSkipped     = errors.New("skipped")
	ErrExtlink     = syscall.Errno(1000)
	// ErrObjectNotFound — доказанный ответ хранилища «объект данных отсутствует»
	// на чтение (S3: код NoSuchKey; RESTful: HTTP 404). Носитель —
	// *object.NotFoundError. Таймаут, 5xx, сеть, 403, NoSuchBucket и отмена этому
	// сентинелу не удовлетворяют.
	ErrObjectNotFound = errors.New("object not found")
)
```

```go
// pkg/object/notfound.go
package object

// NotFoundError — ответ хранилища «объект отсутствует» на Get: ключ объекта,
// HTTP-статус, код ошибки сервиса и исходная ошибка клиента (доступна через Unwrap).
type NotFoundError struct {
	Key    string
	Status int
	Code   string
	Err    error
}

func (e *NotFoundError) Error() string {
	return fmt.Sprintf("object %q not found (status %d, code %q): %v", e.Key, e.Status, e.Code, e.Err)
}
func (e *NotFoundError) Unwrap() error        { return e.Err }
func (e *NotFoundError) Is(target error) bool { return target == utils.ErrObjectNotFound }

func notFound(key string, status int, code string, err error) error {
	return &NotFoundError{Key: key, Status: status, Code: code, Err: err}
}

// Отдельный хелпер вида IsNotFound не вводится (правка ревью итерации 1):
// доказанность проверяется только errors.Is(err, utils.ErrObjectNotFound).
```

```go
// pkg/object/s3.go — s3client.Get, ветка ошибки GetObject
		var re s3.ResponseError
		if errors.As(err, &re) {
			attrs.SetRequestID(re.ServiceRequestID())
		}
		// Задача 1.6: фактический код ответа 404 — на Warn (s3.ResponseError в
		// этой версии SDK статуса не несёт, поэтому отдельная способность).
		var hs interface{ HTTPStatusCode() int }
		if errors.As(err, &hs) && hs.HTTPStatusCode() == http.StatusNotFound {
			_, proven := s3MissingCode(err)
			logS3NotFound(key, hs.HTTPStatusCode(), err, proven)
		}
		if code, ok := s3MissingCode(err); ok {
			return nil, notFound(key, http.StatusNotFound, code, err)
		}
		return nil, err

// s3MissingCodes — коды ошибки API S3, доказывающие отсутствие объекта (оба
// носителя — типизированный *types.NoSuchKey и GenericAPIError — реализуют
// smithy.APIError). Для S3-совместимого хранилища, отвечающего иначе (например,
// NotFound), перечень расширяется одной строкой — единственная точка изменения.
// NoSuchBucket и 404 с чужим или пустым кодом (маршрут до не-S3 endpoint'а)
// доказательством не считаются.
var s3MissingCodes = []string{"NoSuchKey"}

// s3XMLErrorBody — ошибка SDK несёт HTTP-ответ в формате S3-XML
// (Content-Type application/xml). Прокси и неверные endpoint'ы отвечают
// HTML/пустым телом, из которого SDK выводит код из HTTP-статуса — тот же
// NotFound, что у S3 с <Code>NotFound</Code>: без этой проверки расширение
// перечня сделало бы любой не-S3 404 «доказанным отсутствием».
func s3XMLErrorBody(err error) bool {
	var re interface{ HTTPResponse() *smithyhttp.Response }
	if !errors.As(err, &re) {
		return false
	}
	resp := re.HTTPResponse()
	if resp == nil || resp.Response == nil {
		return false
	}
	return strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "xml")
}

func s3MissingCode(err error) (string, bool) {
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return "", false
	}
	if !s3XMLErrorBody(err) {
		return "", false
	}
	for _, code := range s3MissingCodes {
		if strings.EqualFold(apiErr.ErrorCode(), code) {
			return apiErr.ErrorCode(), true
		}
	}
	return "", false
}

// s3NotFoundLogged — коды ответов 404, уже отмеченные маркером S3_GET_NOT_FOUND
// (один раз на код за процесс: лестница ретраев даёт десятки ответов 404).
var s3NotFoundLogged sync.Map // string → struct{}

// logS3NotFound — Warn-маркер фактического кода ответа 404 object-клиента:
// единственное место, где код SDK виден на уровне INFO+ (app-управляемый движок
// пишет INFO+; текст ошибки SDK в fetch.go:1182 — Debug). xml — тело ошибки
// в формате S3-XML; proven — код в перечне s3MissingCodes при xml-теле.
func logS3NotFound(key string, status int, err error, proven bool) {
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return
	}
	if _, loaded := s3NotFoundLogged.LoadOrStore(apiErr.ErrorCode(), struct{}{}); loaded {
		return
	}
	logger.Warnf("S3_GET_NOT_FOUND key=%s status=%d code=%q xml=%t proven=%t", key, status, apiErr.ErrorCode(), s3XMLErrorBody(err), proven)
}
```

Задача 1.3 реализует ветку и `s3MissingCode`; задача 1.6 — перечень
`s3MissingCodes` и маркер. Маркер нужен стенд-гейту: код стендового
S3-хранилища заранее неизвестен (design.md «Open Questions», вопрос 3), а
`proven=false` показывает, что доказательство не сработало. Различие даёт поле
`xml=` (правка ревью итерации 1): `xml=true proven=false` — код вне перечня при
теле ошибки S3-XML, расширить список одной строкой; `xml=false` — ответ не в
формате S3 (HTML-страница прокси, пустое тело), перечень не расширять — иначе
любой не-S3 404 стал бы «доказанным отсутствием».

В `s3.go` добавляются импорты `net/http` и `github.com/aws/smithy-go`; задачей 1.6 — `sync`
и `github.com/aws/smithy-go/transport/http` (`smithyhttp`).

```go
// pkg/object/restful.go — RestfulStorage.Get
	if resp.StatusCode != 200 && resp.StatusCode != 206 {
		err := parseError(resp)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return nil, notFound(key, resp.StatusCode, http.StatusText(resp.StatusCode), err)
		}
		return nil, err
	}
```

Альтернативы: (а) маппить на `os.ErrNotExist`, как `Head` (s3.go:104-107), —
отклонено: `os.ErrNotExist` проверяют потребители `Get` в gateway и sync, их
поведение изменилось бы; (б) считать доказательством любой HTTP 404 — отклонено:
прокси или неверный `BaseEndpoint` отвечают 404 с чужим телом, получилась бы
массовая ложная постановка меток. `memStore.Get` (mem.go:87) переведён на
типизированную ошибку: иначе сквозной тест `pkg/fs` на `mem`-хранилище невозможен;
на текст ошибки `mem`-хранилища тесты не опираются (grep «not exists» по
`*_test.go` пуст).

### D2. Errno остаётся `EIO`, тип доставляется способностью `ReadCause`

Интерфейс `vfs.FileReader.Read` возвращает `syscall.Errno` (reader.go:69-73); его
потребители — `vfs.Handle.Read` (vfs.go:847-849) и `fs.File.pread` (fs.go:1396).
Замена ошибки цепочкой или смена сигнатуры меняет контракт для FUSE/WinFsp/gateway/
sync, поэтому типизированная причина идёт рядом:

```go
// pkg/vfs/reader.go
// ReadErrorCause — необязательная способность FileReader: типизированная причина
// последнего отказного чтения (nil — errno не имеет доказанной причины).
type ReadErrorCause interface{ ReadCause() error }

// fileReader: поле cause error (protected by f)
func (f *fileReader) ReadCause() error {
	f.Lock()
	defer f.Unlock()
	return f.cause
}
```

```go
// pkg/fs/fs.go
// ReadCause — типизированная причина последнего отказного чтения хендла
// (utils.ErrObjectNotFound — данные объекта отсутствуют); nil — причины нет.
func (f *File) ReadCause() error {
	c, ok := f.rdata.(vfs.ReadErrorCause)
	if !ok {
		return nil
	}
	return c.ReadCause()
}
```

### D3. Читатель: без ретраев, с обрывом соседних слайсов и приоритетом типа

`dataReader.Read`/`readManySlices` — внутренние функции пакета, единственный
вызывающий — `sliceReader.run` (reader.go:221); смена сигнатуры внешних эффектов
не имеет. Тип обязан побеждать «последнюю» ошибку (сегодня `err = e` в цикле сбора
— reader.go:957-959, :1009-1011) и обрывать ожидание соседних слайсов блока: иначе
быстрый 404 ждал бы висящий GET соседнего слайса.

```go
func (r *dataReader) Read(ctx context.Context, abort func(), page *chunk.Page, slices []meta.Slice, offset uint32, f *fileReader) (int, error)
func (r *dataReader) readManySlices(ctx context.Context, abort func(), page *chunk.Page, slices []meta.Slice, offset uint32, f *fileReader) (int, error)
```

Правила в обеих функциях: ошибка из `errs`, удовлетворяющая
`errors.Is(e, utils.ErrObjectNotFound)`, — вызвать `abort()`, запомнить как
приоритетную (последующие ошибки её не перезаписывают), в `readManySlices` —
прервать запуск новых слайсов (`break SLICES`); дождаться всех запущенных горутин
(правило «wait for all goroutine to return» сохраняется); вернуть `(0, err)`, где
`err` — приоритетная либо последняя полученная ошибка.

```go
// pkg/vfs/reader.go — sliceReader.run, после f.Unlock()/defer p.Release()
	rctx, abort := context.WithCancel(s.ctx) // s.ctx — контекст этого слайса (newSlice, :366)
	defer abort()
	ctx := context.WithValue(rctx, meta.CtxKey("inode"), inode)
	n, rerr := f.r.Read(ctx, abort, p, slices, (uint32(s.block.off))%meta.ChunkSize, f)

	f.Lock()
	if s.state != BUSY || f.shouldStop() {
		s.done(0, 0)
	}
	if n == int(need) {
		// … как раньше: READY, f.tried = 0 …
	}
	s.currentPos = 0 // start again from beginning
	err = syscall.EIO
	if rerr != nil && errors.Is(rerr, utils.ErrObjectNotFound) {
		// Доказанное отсутствие объекта: повтор бессмыслен — один вызов чтения store.
		f.cause = rerr
		s.done(err, 0)
	}
	f.tried++
	_ = f.r.m.InvalidateChunkCache(meta.Background(), inode, indx)
	if f.tried > f.r.maxRetries {
		s.done(err, 0)
	} else {
		s.done(0, retry_time(f.tried))
	}
```

`done(EIO, 0)` и сегодня терминален (`f.err`, `INVALID`); меняется только число
попыток — одна вместо `maxRetries+1`. Альтернатива — вернуть `ENOENT`, как ветка
меты (reader.go:184-185): отклонено, чтобы не менять errno для FUSE/WinFsp-потребителей
и чтобы провайдер различал «слайс отсутствует в мете» и «объект отсутствует в
хранилище».

### D4. Chunk store: `%w` и выход без полного GET

```go
// pkg/chunk/cached_store.go — loadRange, перед «fall back to full read» (:879-880)
	if errors.Is(err, utils.ErrObjectNotFound) {
		return 0, fmt.Errorf("get %s: %w", key, err)
	}
// load (:940) и loadCiphertext (:996): "%s" → "%w"
	return fmt.Errorf("get %s: %w", key, err)
```

`utils.WithTimeout` возвращает ошибку функции как есть (utils.go:123),
`Controller.Execute` (pkg/chunk/singleflight.go:39-65) — тоже: тип доходит до
`readSlice` без дополнительных правок. Обёртки `pkg/object` (`encrypted`,
`chunkedEncrypted`, `withPrefix`, `sharded`) передают ошибку `Get` без изменений
(encrypt.go:322-326, encrypt_chunked.go:88-101, prefix.go:169-174, sharding.go:65-67).

### D5. NTSTATUS терминала — `StatusObjectNameNotFound`

```go
// pkg/cfprovider/fetch.go
// fetchMissingCause — доказанное отсутствие объекта данных у файла джобы: либо
// ошибка Pread несёт сентинел (подменные backend'ы тестов), либо файл раскрыл
// типизированную причину через ReadCause (*fs.File).
func fetchMissingCause(f fetchFile, err error) error {
	if errors.Is(err, utils.ErrObjectNotFound) {
		return err
	}
	if c, ok := f.(interface{ ReadCause() error }); ok {
		if cause := c.ReadCause(); errors.Is(cause, utils.ErrObjectNotFound) {
			return cause
		}
	}
	return nil
}

// fetchReadFailure — статус ответа и типизированная причина ошибки чтения.
func fetchReadFailure(f fetchFile, err error) (cfapi.NTStatus, error) {
	if cause := fetchMissingCause(f, err); cause != nil {
		return cfapi.StatusObjectNameNotFound, cause
	}
	return fetchStatusOf(err), nil
}
```

Точка решения — только ветка ошибки `Pread` в `readFetch` (:1178-1184) и
`readFetchPortioned` (:1283-1289):

```go
		if err != nil {
			logger.Debugf(/* без изменений */)
			status, missing := fetchReadFailure(f, err)
			diag.readErr = err
			diag.missing = missing
			return status, nil, 0, 0, release // в Portioned: nil, delivered, delivered, release
		}
```

`openFetchFile` при успехе заполняет `diag.fsPath = path` (:993). Ошибка `Open`
(:988-992 → `StatusFromErrno(ENOENT)`) метки не даёт: путь исчез в backend — это
удаление, а не потеря данных; удаление распространит применитель событий.

Выбор кода: `StatusFromErrno` менять нельзя и новый NTSTATUS вводить нельзя
(Non-goals). `StatusObjectNameNotFound` (0xC0000034 → `ERROR_FILE_NOT_FOUND`)
приложения не ретраят, тогда как `StatusIODeviceError` (`ERROR_IO_DEVICE`) даёт
диалоги «Повторить/Пропустить» и повторы; код уже применяется провайдером для
ENOENT-путей, то есть известен фильтру. Живое поведение фильтра на этот статус при
гидрации проверяет стенд-гейт G1; смена кода — одна константа в `fetchReadFailure`.

### D6. Мгновенный отказ: место в `serveFetchJob`

```go
// pkg/cfprovider/fetch.go — serveFetchJob, перед lookup сессии (:563)
	// Мгновенный отказ по метке «битый»: только для живого задания — отменённое
	// отвечает отменой в readFetch (I11).
	broken := !job.Cancel.Load() && p.fetchBroken(job, diag)
	sess := p.hydration.lookup(job.FileKey, job.RequiredOffset)
	if sess == nil && !job.Cancel.Load() && !broken && p.initiatorOf(job.ConnectionKey) == "self" {
		sess = p.sessionOnTheFly(job)
	}
	if sess != nil && !job.Cancel.Load() && !broken {
		// … widening/RESTART без изменений …
	}
```

```go
// pkg/cfprovider/fetch.go — fetchOrRead, до гварда агрегатора (:1004)
	if diag.broken != nil {
		return cfapi.StatusObjectNameNotFound, nil, 0, 0, func() {}
	}
```

```go
// pkg/cfprovider/fetch.go — serveFetchJob, терминальная запись (:733-735)
	if diag.readErr != nil {
		term.errText = diag.readErr.Error()
	}
	if diag.missing != nil {
		term.errText = truncateRunes(diag.missing.Error(), brokenDetailMax)
	}
```

```go
// pkg/cfprovider/fetch.go — serveFetchJob, после finish() (:785)
	finish()
	if diag.missing != nil {
		p.markPlaceholderBroken(job, diag) // вне пути ответа
	}
	if diag.broken == nil && diag.missing == nil {
		go func() { /* FETCH-проба без изменений */ }()
	}
```

Веткам abandon после `Pread` (:1175-1177 и :1280-1282) предшествует захват
доказательства:

```go
		if run.isAbandoned() {
			if cause := fetchMissingCause(f, err); cause != nil {
				diag.missing = cause // свидетельство переживает abandon: метка будет поставлена
			}
			return abandonAnswer(run, diag, 0, release)
		}
```

Часы (`run.arm`, :547) на мгновенном отказе остаются взведёнными на микросекунды:
`stopClockIfActive()` (:634) истинен, ответ идёт общим путём. `markPlaceholderBroken`
и `fetchBroken`. Размещение (правка ревью итерации 1): константы `broken*`, `clearBrokenMark`
и `pruneBroken` живут в `broken.go` рядом с реестром; `fetchBroken` и
`markPlaceholderBroken` — в `fetch.go`; сниппеты ниже описывают поведение,
а не раскладку по файлам.

```go
const (
	brokenDetailMax          = 160         // руны в Detail метки и err= записи FETCH_JOB
	brokenSyncInterval       = time.Second // SyncIfDue — не чаще
	brokenRefusalLogInterval = time.Minute // окно Warn мгновенных отказов на inode
)

func (p *Provider) fetchBroken(job *cfapi.FetchDataJob, diag *fetchDiag) bool {
	if job.FileID == 0 || p.broken == nil {
		return false
	}
	_ = p.broken.SyncIfDue() // подхват надгробий CLI --clear
	mark, ok := p.broken.LookupIno(job.FileID)
	if !ok {
		return false
	}
	diag.broken = &mark
	if p.broken.NoteRefusal(job.FileID) {
		logger.Warnf("%s", fetchBrokenRefusedText(job, mark))
	} else {
		logger.Debugf("%s", fetchBrokenRefusedText(job, mark))
		diag.quietTerminal = true // терминальная FETCH_JOB — на Debug
	}
	return true
}

func (p *Provider) markPlaceholderBroken(job *cfapi.FetchDataJob, diag *fetchDiag) {
	if job.FileID == 0 || p.broken == nil || diag.missing == nil {
		return
	}
	mark := BrokenMark{
		Ino:    job.FileID,
		Path:   diag.fsPath,
		Reason: BrokenReasonObjectMissing,
		Since:  time.Now(),
		Detail: truncateRunes(diag.missing.Error(), brokenDetailMax),
	}
	added, err := p.broken.Mark(mark)
	switch {
	case err != nil:
		logger.Warnf("%s (mark not persisted: %v)", fetchBrokenMarkedText(job, mark), err)
	case added:
		logger.Warnf("%s", fetchBrokenMarkedText(job, mark))
	}
	if p.fetchAgg != nil {
		p.fetchAgg.resetByIno(job.FileID) // окна файла с недостающими данными не нужны
	}
	p.pruneBroken()
}

// pruneBroken — снять метки, чей inode больше не в индексе (без обращений к meta).
func (p *Provider) pruneBroken() {
	if p.broken == nil || p.idx == nil {
		return
	}
	if n, err := p.broken.Prune(func(ino uint64) bool {
		_, ok := p.idx.Path(ino)
		return ok
	}); err != nil {
		logger.Warnf("broken registry prune: %v", err)
	} else if n > 0 {
		logger.Debugf("broken registry: pruned %d marks of unknown inodes", n)
	}
}
```

`pruneBroken` вызывается также в `Provider.Start` после `hasDataPath()` (provider.go:726).

### D7. Полосы: исход OK, без новой паузы

`fetchOutcomeOf` не меняется: статус не отмены и без ошибки `CfExecute` →
`fetchOutcomeOK` → `delete(l.backoff, fileID)` (fetch_lanes.go:691-692).
Удержание превратило бы микросекундный отказ в ожидание приложением. Поток
пере-запросов наблюдаем ограниченными по частоте строками `FETCH_BROKEN`
(D10; отдельный счётчик не вводится — правка ревью итерации 1).

### D8. Реестр: append-only JSONL `broken.journal`, надгробия, подхват чужих записей

Формат повторяет `placeholders.journal` и `ops.journal` (index.go:42-51,
journal.go:76-95): одна JSON-строка на запись, обрезанный хвост пропускается с
предупреждением. Закрытие обрыва при открытии на append решается по флагу
«оборван» из applyJournal, а не по размеру файла: готовая запись, дописанная
другим процессом в окно между чтением журнала и проверкой, полна — её применит
следующий Sync (правка ревью итерации 2, `closeTruncatedTail`). Два писателя
(serve и CLI `--clear`) не конфликтуют: обе стороны
только дописывают строки в режиме append, файл не уменьшается, потеря чужих строк
исключена; serve читает прирост файла. Чтение прироста доступно и read-only
реестрам подсистем движка: CLI-дегидрация подчитывает метки и снятия из `Blocked`
(`SyncIfDue`, D13), файл при этом не изменяет. Компакция не вводится: 2157 меток ≈ 0.5 МБ.

```go
// pkg/cfprovider/broken.go
const BrokenJournalName = "broken.journal"
const BrokenReasonObjectMissing = "chunks-missing"

var ErrBrokenReadOnly = errors.New("cfprovider: broken registry is open read-only")

type BrokenMark struct {
	Ino    uint64    `json:"ino"`
	Path   string    `json:"path"`
	Reason string    `json:"reason"`
	Since  time.Time `json:"since"`
	Detail string    `json:"detail,omitempty"`
}

// brokenRecord — строка журнала. Метка: Ino и Path непусты, Clear ложен.
// Надгробие: Ino непуст, Path пуст — снять метку inode; Ino == 0, Path непуст —
// снять метку пути; Clear — снять все метки.
type brokenRecord struct {
	BrokenMark
	Clear bool `json:"clear,omitempty"`
}

type brokenEntry struct {
	BrokenMark
	lastWarn time.Time // окно Warn отказов, не персистится
}

type BrokenRegistry struct {
	mu        sync.Mutex
	jPath     string
	file      *os.File            // nil — чтение (LoadBrokenRegistry) или память; иначе O_APPEND
	readOnly  bool
	byIno     map[uint64]brokenEntry
	byPath    map[string]uint64   // lower(path) → ino
	readOff   int64               // применённая часть журнала
	lastSync  time.Time
	syncEvery time.Duration       // SyncIfDue — не чаще (тесты: 0)
	logEvery  time.Duration       // окно NoteRefusal (дефолт brokenRefusalLogInterval)
	now       func() time.Time    // тесты подменяют
}
```

API (эталон для исполнителя; все методы потокобезопасны):

```go
func BrokenJournalPath(stateDir string) string
func NewBrokenRegistry(stateDir string) (*BrokenRegistry, error)  // serve и CLI --clear: загрузка + O_APPEND
func LoadBrokenRegistry(stateDir string) (*BrokenRegistry, error) // отчёты и дегидратация: только чтение
func (r *BrokenRegistry) LookupIno(ino uint64) (BrokenMark, bool)
func (r *BrokenRegistry) LookupPath(path string) (BrokenMark, bool) // путь — без учёта регистра
func (r *BrokenRegistry) List() []BrokenMark                        // сортировка по Path
func (r *BrokenRegistry) Len() int
func (r *BrokenRegistry) Mark(m BrokenMark) (bool, error)           // false — метка уже была
func (r *BrokenRegistry) ClearIno(ino uint64) (bool, error)         // false — метки не было
func (r *BrokenRegistry) ClearPath(path string) (bool, error)
func (r *BrokenRegistry) ClearAll() (int, error)                    // число снятых
func (r *BrokenRegistry) Sync() error                               // применить прирост журнала (в том числе read-only реестрам)
func (r *BrokenRegistry) SyncIfDue() error                          // Sync не чаще syncEvery
func (r *BrokenRegistry) Prune(alive func(ino uint64) bool) (int, error)
func (r *BrokenRegistry) NoteRefusal(ino uint64) bool               // true — логировать Warn сейчас
func (r *BrokenRegistry) Close() error
func (r *BrokenRegistry) Blocked(fsPath string) (reason string, blocked bool) // стык dehydrateBlocker — задача 9.1 (worktree интеграции)
```

Семантика:

- `Mark` уже стоящей метки не меняет (`Since` первой постановки сохраняется) и
  строку в журнал не пишет. Отказ записи в журнал не снимает метку из памяти
  (провайдер логирует `mark not persisted`).
- `ClearIno`/`ClearPath`/`ClearAll` при отсутствии меток — no-op без записи.
- `Sync`: `os.Stat`; размер больше `readOff` — дочитать с `readOff` и применить;
  размер меньше — перечитать файл целиком; файл отсутствует — no-op. Ошибка
  `Stat` — no-op (возврат ошибки только ошибкам чтения). Файл не изменяется —
  в том числе при оборванном хвосте: закрытие хвоста делает только реестр
  записи при открытии (`closeTruncatedTail`). Ошибка чтения — липкая
  (`syncErr`): `SyncIfDue` возвращает её и между due-вызовами (fail-closed
  держится, пока чтение не удастся; частота чтений serve не меняется —
  `lastSync` при ошибке не сбрасывается), успешное чтение прироста сбрасывает;
  Warn один раз на эпизод, повторные — Debug.
- `Prune` снимает метки, для которых `alive(ino)` ложен, надгробиями по inode.
- `NoteRefusal`: Warn, если записи `lastWarn` нет или прошло не меньше `logEvery`;
  записывает время.
- Read-only реестр: методы записи возвращают `ErrBrokenReadOnly`, файл не трогают;
  `Sync`/`SyncIfDue` читают прирост журнала, не изменяя файл.

Альтернативы: (а) переписывать файл целиком при каждом изменении — отклонено: гонка
с CLI и потеря чужих строк; (б) слушатель в `Index` — отклонено: ~45 точек
`idx.Put/Delete/…` по пакету, изменение `Index` вне границ change; сироты чистятся
предикатом по `Index.Path`; (в) sentinel-файл в духе `hydration-paused` (fetch_lanes.go:85)
— отклонено: не несёт inode.

### D9. Снятие метки: только свидетельство или команда; без TTL

```go
// pkg/cfprovider/events_apply.go — revalidatePlaceholder, после успешного Update (:842)
	logRevalidateStep(entry.Inode, "update", entry.Size, nil)
	p.clearBrokenMark(entry.Inode, "revalidate")
```

```go
// pkg/cfprovider/broken.go
// clearBrokenMark — снятие метки свидетельством смены данных (обновление до
// серверной версии, успешная выгрузка); отказ журнала — только в лог.
func (p *Provider) clearBrokenMark(ino uint64, point string) {
	if p.broken == nil || ino == 0 {
		return
	}
	if _, err := p.broken.ClearIno(ino); err != nil {
		logger.Warnf("%s: clear broken mark (inode %d): %v", point, ino, err)
	}
}
```

```go
// pkg/cfprovider/ingest.go
// noteUploadSynced — выгруженная версия заменила данные inode: метка снимается.
func (p *Provider) noteUploadSynced(ino uint64) { p.clearBrokenMark(ino, "ingest") }
```

Единственный вызов `noteUploadSynced` — в `runIngest` на успешной финализации,
непосредственно перед `p.progress.ingestDone.Add(1)` (ingest.go:3385). Неудачный
`Update` в `revalidatePlaceholder` возвращается раньше (:831-841) — метка остаётся.

```go
// pkg/cfprovider/stateview.go:62
	journals := []string{indexJournalName, opsJournalName, BrokenJournalName}
```

Без TTL: битые файлы не перепроверяются сами (перепроверка «класса зависаний»
стоила бы слота воркера на срок до first-byte). Метка — утверждение о версии
данных inode, поэтому переименование (тот же inode) её сохраняет, а замена
плейсхолдера на новый inode метки не касается (ключ — inode старой записи; сирота
снимается `pruneBroken`). Без TTL — решение оркестратора (Open Questions, вопрос 1).

### D10. Лог: маркеры `FETCH_BROKEN` и ограничение частоты

```go
// pkg/cfprovider/fetch_diagnostics.go
func fetchBrokenMarkedText(job *cfapi.FetchDataJob, m BrokenMark) string {
	return fmt.Sprintf("FETCH_BROKEN fileID=%d path=%s: data object missing (reason=%s detail=%q): placeholder marked broken",
		job.FileID, m.Path, m.Reason, m.Detail)
}

func fetchBrokenRefusedText(job *cfapi.FetchDataJob, m BrokenMark) string {
	return fmt.Sprintf("FETCH_BROKEN fileID=%d path=%s: instant refusal (since=%s reason=%s)",
		job.FileID, m.Path, m.Since.UTC().Format(time.RFC3339), m.Reason)
}
```

`fetchDiag` получает поля `missing error`, `broken *BrokenMark`, `fsPath string`,
`quietTerminal bool`. В `fetchCauseOf` после существующих проверок (filter-cancel,
deadline, shutdown, watchdog) добавляется `(diag.broken != nil || diag.missing != nil)
→ "broken"`: причина `watchdog` у оставленной джобы сохраняется, а отказ по метке и
терминал обнаружения получают `cause=broken`. В `logFetchJob`:

```go
	warn := (phase == "canceled" || phase == "failed" || (term != nil && term.hrFail)) && !diag.quietTerminal
```

Требование SoT «fetch-job-diagnostics» не модифицируется: его сценарий «джоба
упала» описывает ошибку чтения; уровень терминальной записи мгновенного отказа (без чтения)
задаёт ADDED-требование «Ограничение частоты диагностики мгновенных отказов». Формат `[progress]`
не меняется; поток мгновенных отказов виден диагностикой и стенд-гейтом
через строки `FETCH_BROKEN`.

### D11. CLI: `clouddrive broken [PATH] [--clear]` и строка `Broken:` в `status`

Логика — в `pkg/cfprovider/broken_cli.go` (тестируется без cldapi), `cmd` — тонкая
обвязка по образцу `cloudDriveRepair` (cmd/clouddrive.go:915-965) и
`cloudDriveStatusPath` (:726-760):

```go
// pkg/cfprovider/broken_cli.go
// RunBrokenReport: fsPath == "" — отчёт всех меток, иначе — состояние одного пути.
func RunBrokenReport(reg *BrokenRegistry, fsPath string, out io.Writer) (int, error)
// RunBrokenClear: fsPath == "" — снять все, иначе — снять метку пути.
func RunBrokenClear(reg *BrokenRegistry, fsPath string, out io.Writer) (int, error)
// BrokenStatusLine — значение строки `Broken:` команды status; stateDir == "" — n/a.
func BrokenStatusLine(stateDir, fsPath string) string
```

Вывод (грамматика — capability `clouddrive-broken`):

| Вызов | stdout | Код |
|---|---|---|
| `broken` | `broken placeholders: N`, затем `inode <ino> since <RFC3339 UTC> reason=<reason> path=<fs путь>` на метку | 0 |
| `broken PATH` | `path=<fs путь> broken=no` или `path=<fs путь> broken=yes inode=<ino> since=<RFC3339> reason=<reason>` | 0 |
| `broken PATH --clear` | `cleared path=<fs путь> marks=<0\|1>` | 0 |
| `broken --clear` | `cleared all marks=<N>` | 0 |
| PATH вне `--root` | `error code=outside_root path=<PATH>` | 1 |
| более одного PATH | usage | ненулевой, без обращений к ФС |
| ошибка чтения/записи state-dir | `error code=state_dir` | 1 |

В `cmd/clouddrive.go`: BoolFlag `clear` на родителе (после `pin`, :316-318, тот же
приём parent-chain); подкоманда `broken` (`ArgsUsage: "[PATH] [--clear]"`) после
`hydrate` (:434-443); `cloudDriveBroken` резолвит PATH через
`cloudDriveResolveLocalPath` (:1772), проверяет `repairPathInsideRoot`
(pkg/cfprovider/repair.go:246), fs-путь строит как `cloudDriveStatusPath`
(:736-739), state-dir — `--state-dir` либо `DefaultStateDir(--volume-name)`
(:741-744). Отчёты открывают `LoadBrokenRegistry`; `--clear` при ненулевом числе
меток открывает `NewBrokenRegistry` и дописывает надгробие. В `cloudDriveStatusPath`
после строки `State:` (:801) печатается `Broken:     <BrokenStatusLine>`.

Коды `outside_root` и отказ «более одного пути» повторяют подкоманду `hydrate`
(capability `clouddrive-hydrate`); отчёты всегда завершаются с кодом 0 (в том
числе для битой записи), чтобы `broken PATH` можно было использовать как
предпроверку перед `--clear`.

### D12. Подключение в serve и счётчики

```go
// cmd/clouddrive.go — после NewJournal (:1127-1135)
	broken, err := cfprovider.NewBrokenRegistry(stateDir)
	if err != nil {
		return err
	}
	defer func() {
		if err := broken.Close(); err != nil {
			logger.Warnf("close broken registry: %v", err)
		}
	}()
	provider := cfprovider.New(root, volume, nil, cfapi.NewDispatcher(cfapi.DefaultQueueOptions())).
		WithData(stack.fsys, idx).WithJournal(journal).WithBrokenRegistry(broken) /* …остальная цепочка без изменений… */
```

`Provider.broken` в `New` — реестр в памяти (`newBrokenRegistry("", false)` без
файла), чтобы тесты без state-dir не проверяли nil; `WithBrokenRegistry(r)` заменяет
его до `Start` (тот же порядок «опции — до Start», что у `WithJournal`). Строка
старта: при `Len() > 0` — `logger.Infof("broken placeholders loaded: %d", n)`.

### D13. Стык с дегидрат-примитивом: блокер по реестру (группа 9)

Примитив дегидратации (change add-cfapi-dehydrate-primitive, его design.md D11)
объявил необязательный стык: если `ops` удовлетворяет `dehydrateBlocker`
(`Blocked(fsPath) (reason, bool)`), `Dehydrate` возвращает отказ до гейтов и
любых операций цели (dehydrate.go:196-202, :361-365); обёртка `backendListCache`
в `RunDehydrate` делегирует стык (dehydrate_cli.go:129-139). Реализация стыка и
код причины — этот change: у плейсхолдера с меткой облачные слайсы отсутствуют,
локальная копия может быть единственной — снять локальные данные значило бы
потерять файл.

```go
// pkg/cfprovider/dehydrate.go — блок failed-кодов (dehydrate.go:82-94)
	// placeholder_broken — цель с меткой «битый» в broken.journal.
	DehydrateCodePlaceholderBroken = "placeholder_broken"

// pkg/cfprovider/broken.go
var _ dehydrateBlocker = (*BrokenRegistry)(nil)

// Blocked — реализация стыка dehydrateBlocker: цель с меткой не дегидрируется.
// fsPath — путь цели в стиле fs (DehydrateTarget.FsPath: классификация строит его
// через DehydrateFsPath(root, localPath)); поиск метки — без учёта регистра.
func (r *BrokenRegistry) Blocked(fsPath string) (reason string, blocked bool) {
	if r == nil {
		return "", false
	}
	if _, ok := r.LookupPath(fsPath); ok {
		return DehydrateCodePlaceholderBroken, true
	}
	return "", false
}
```

```go
// cmd/clouddrive.go
type cloudDriveDehydrateOps struct {
	root    string
	idx     *cfprovider.Index          // OpenIndexReadOnly — только чтение
	pending map[string]bool            // LoadPendingOpPaths — только чтение
	backend *cfprovider.BackendFS
	broken  *cfprovider.BrokenRegistry // LoadBrokenRegistry — только чтение
}

// Blocked — стык dehydrateBlocker: помеченная цель не дегидрируется. Перед
// проверкой реестр подчитывает прирост журнала (SyncIfDue): метки и снятия,
// сделанные живым serve по ходу прогона, видны блокеру; липкая ошибка чтения
// держит fail-closed между due-вызовами. Ошибка чтения журнала блокирует
// цель: состояние цели не доказано, ни одна мутация недопустима (Debug с
// путём цели — Warn об эпизоде ошибки пишет сам реестр, один раз).
func (o cloudDriveDehydrateOps) Blocked(fsPath string) (reason string, blocked bool) {
	if o.broken != nil { // SyncIfDue на nil-реестре не вызывается (метод разыменовал бы приёмник)
		if err := o.broken.SyncIfDue(); err != nil {
			logger.Debugf("sync broken registry before dehydrate %s: %v", fsPath, err)
			return cfprovider.DehydrateCodePlaceholderBroken, true
		}
	}
	return o.broken.Blocked(fsPath) // метод nil-безопасен: ops без реестра — не blocked
}

// cloudDriveDehydrate — после OpenIndexReadOnly(stateDir). Ошибка чтения реестра —
// fail-closed: состояние целей не доказано, ни одна цель не мутируется.
	broken, err := cfprovider.LoadBrokenRegistry(stateDir)
	if err != nil {
		logger.Warnf("load broken registry %s read-only: %v", stateDir, err)
		fmt.Println(cfprovider.DehydrateFatal("state_dir_unavailable", path))
		return cli.Exit("", 1)
	}
	defer func() {
		if cerr := broken.Close(); cerr != nil {
			logger.Warnf("close broken registry: %v", cerr)
		}
	}()
	// внутри withCloudDriveStack:
		ops := cloudDriveDehydrateOps{root: root, idx: idx, pending: pending, backend: cfprovider.NewBackendFS(stack.fsys), broken: broken}
```

Решения:

- **Логика — в `pkg/cfprovider`, cmd только делегирует.** `(*BrokenRegistry).Blocked`
  проверяется без hub-стека и без файлов-плейсхолдеров; cmd-тест подтверждает
  реальный тип `cloudDriveDehydrateOps` на входе в `Dehydrate`.
- **Только чтение.** CLI-процесс дегидратации не пишет в state-dir (инвариант I5
  того change) — реестр открыт `LoadBrokenRegistry`; ошибку чтения не глушим:
  не прочитанный `broken.journal` — недоказанное состояние цели.
- **Путь.** Примитив передаёт `DehydrateTarget.FsPath` — тот же пересчёт в стиле
  fs, что у индекса (`LookupIndex` через `DehydrateFsPath`); метки хранят fs-путь
  файла (`openFetchFile`), `LookupPath` нечувствителен к регистру — дополнительных
  пересчётов в блокере нет. В тестах путь метки строится тем же `DehydrateFsPath`.
- **Снятая метка.** Надгробие в журнале убирает метку; реестр только для чтения
  читает файл при открытии, поэтому на момент запуска `dehydrate` видны и снятия,
  сделанные `clouddrive broken … --clear` ранее. Метки и надгробия, появившиеся
  уже по ходу прогона, подхватываются read-only реестром на пути блокера:
  `cloudDriveDehydrateOps.Blocked` перед проверкой вызывает `SyncIfDue`
  (чтение журнала доступно реестрам без права записи). Ошибка `Sync` — цель
  блокируется (`placeholder_broken`, fail-closed — состояние цели не доказано);
  ошибка липкая (`syncErr` реестра): она возвращается и между due-вызовами,
  пока чтение журнала не удастся — под длительной блокировкой журнала
  блокируется каждая цель, а не одна в секунду; успешное чтение прироста
  сбрасывает. Лог: Warn один раз на эпизод ошибки (пишет реестр), в блокере —
  Debug с путём цели.
- **Порядок работ.** `dehydrate.go` есть только в ветке
  add-cfapi-dehydrate-primitive — группа 9 выполняется в worktree интеграции
  после merge обоих change'ов; fail-fast архивируется последним.

## Integration Points

- **`pkg/cfprovider` → `pkg/fs`/`pkg/vfs`/`pkg/chunk`/`pkg/object`/`pkg/utils`:**
  только чтение — `fs.File.Pread`/`ReadCause`, сентинел `utils.ErrObjectNotFound`.
  Импорт `pkg/cfprovider` → `pkg/object` не добавляется: ключ объекта и статус
  провайдер берёт из текста причины.
- **change add-cfapi-dehydrate-primitive — стык `dehydrateBlocker`:** примитив
  объявил необязательный стык (dehydrate.go:196-202, проверка до гейтов — :361-365,
  делегирование в обёртке `RunDehydrate` — dehydrate_cli.go:129-139); реализацию
  подключает этот change (D13, задачи группы 9, worktree интеграции):
  `cloudDriveDehydrateOps` реализует `Blocked(fsPath)` поверх
  `LoadBrokenRegistry(stateDir)` — только чтение, как индекс и журнал операций в
  CLI-процессе дегидратации; `SyncIfDue` перед проверкой подхватывает метки и
  снятия живого serve, ошибка чтения — fail-closed. Код причины —
  `DehydrateCodePlaceholderBroken` (`placeholder_broken`), объявляется рядом с
  остальными `DehydrateCode*`. Цель с
  меткой не дегидрируется: данные backend такой записи отсутствуют, локальная
  копия может быть единственной. Файл `broken.journal` — новый, форматы
  `placeholders.journal`/`ops.journal` не меняются.
- **change fix-cfapi-replay-idempotency:** `journal.go` не затрагивается; сброс
  видения получает третье имя файла в списке (stateview.go:62).
- **change fix-cfapi-write-meta-create:** в ingest-путь добавляется один вызов
  `noteUploadSynced` на успешной финализации.
- **change add-fetch-worker-release-antihang (активен):** контракты соблюдены без
  правок — оставленная джоба отвечает отменой на остаток (`abandonAnswer`), причина
  `watchdog` сохраняется в её терминальной записи; чтение-отказ снимает удержание
  полос.
- **walk/events/reconcile:** не читают данные и не обращаются к реестру на чтение;
  единственная точка событий — снятие метки после успешного `Update` в
  `revalidatePlaceholder` (вызывается из событий — events_apply.go:769 и из сверки
  свежести — freshness.go:272, :286).
- **`clouddrive hydrate` / `CfHydratePlaceholder`:** гидрация битого файла
  завершается отказом сразу; отдельный код пропуска — вне change.
- **Приложение:** читающий процесс получает `ERROR_FILE_NOT_FOUND` на первый же
  запрос данных; supervision-контракт (argv + stdout-маркеры) не меняется — новый
  маркер `[progress]` не вводится.

## Risks / Trade-offs

- [Поведение cldflt на `STATUS_OBJECT_NAME_NOT_FOUND` в ответе FETCH_DATA живьём не
  проверено: возможен пере-запрос гидрации фильтром] → статус принят оркестратором
  (Open Questions, вопрос 4); стенд-гейт G1 (число `FETCH_JOB` на файл за минуту,
  отсутствие удаления плейсхолдера фильтром); метка гарантирует микросекундный ответ
  каждому пере-запросу; смена кода — одна константа в `fetchReadFailure`.
- [Шторм пере-запросов от приложения/фильтра по битому файлу грузит CPU] → отказ
  без I/O и без буфера; Warn/Debug ограничены (D10); наблюдение на стенде G2.
- [Ложная метка при «правдоподобном» 404, не означающем отсутствие данных] →
  доказательство сужено до `NoSuchKey` (S3) и 404 (RESTful); `NoSuchBucket` и 404 с
  чужим телом не считаются; средство снятия — `clouddrive broken --clear`.
- [S3-совместимое хранилище стенда отвечает на отсутствующий ключ кодом, отличным
  от `NoSuchKey` (у части реализаций — `NotFound`)] → доказательство не срабатывает,
  поведение остаётся прежним (EIO после ретраев), метка не ставится, гейт G1 не
  закрывается. Код заранее неизвестен: app-управляемый движок пишет INFO+, а текст
  ошибки SDK в fetch.go:1182 — Debug. Поэтому первый ответ 404 с каждым кодом
  отмечается Warn-маркером `S3_GET_NOT_FOUND … code=<код> xml=<true|false> proven=<true|false>`
  (D1, задача 1.6); предпроверка 8.0 читает его на новом движке вживую, при
  `xml=true proven=false` перечень `s3MissingCodes` расширяется одной строкой по
  решению оркестратора (Open Questions, вопрос 3); при `xml=false` (ответ не в
  формате S3) перечень не расширяется — доказательство остаётся строгим.
- [Восстановление объектов теми же ключами без события в мете не снимает метку] →
  без TTL единственный путь — команда; сценарий редок (перезапись файла даёт новые
  слайсы и событие FILE_WRITTEN → `revalidatePlaceholder`); отсутствие TTL —
  принятое решение (Open Questions, вопрос 1).
- [Множество писателей state-dir] → append-only и надгробия: потеря строк исключена;
  serve видит снятие в пределах `brokenSyncInterval` (только при запросе файла).
- [Рост `broken.journal`] → нет компакции; 2157 меток ≈ 0.5 МБ, надгробия — только
  по факту снятия; компакция — follow-up при необходимости.
- [ENOENT из меты не помечает] → этот путь и сегодня завершается без ретраев
  (reader.go:184-185) ответом `STATUS_OBJECT_NAME_NOT_FOUND`; помечать этот путь
  отклонено (Open Questions, вопрос 2).
- [Изменение `pkg/vfs` затрагивает FUSE/WinFsp-путь] → errno не меняется (I5),
  меняется только число попыток для одного класса ошибок; транзиентные ошибки
  покрыты `TestReaderTransientErrorStillRetries`, полный GET —
  `TestReadAtKeepsFallbackForOtherErrors`.
- [Правка тестового enabler `pkg/vfs/owner_override_test.go` вскроет иные Windows-
  поломки тестов пакета] → задача со стоп-условием: чинится только этот файл,
  прочее не правится, vfs-тест подтверждается на Linux.
- [Стык с дегидрат-примитивом реализуется только после merge обоих change'ов] → в
  ветке этого change поведение «битый плейсхолдер не дегидрируется» не проверяется;
  группа 9 и стенд-гейт G5 обязательны до archive (Definition of Done).
- [Блокер защищает только помеченные записи] → метки ленивые (по факту
  fetch-отказа): плейсхолдер с погибшими слайсами, который никто не открывал после
  гибели, метки не имеет и может быть дегидрирован примитивом; обход с чтением
  данных вне change (Non-goals: walk, events, скан данные не читают).
- [Окно-гонка «чужая готовая запись между applyJournal и OpenFile в
  NewBrokenRegistry»] → тестовым швом не моделируется (правка ревью интеграции):
  решение о закрытии хвоста — по флагу truncated из applyJournal, а не по размеру,
  поэтому чужая полная запись не перескакивается (D8); сценарий покрыт чтением
  кода closeTruncatedTail, а
  TestBrokenRegistryReadyRecordAppendedInLoadWindow прогоняет те же шаги с
  реальным O_APPEND-хендлом (детерминированного шва в NewBrokenRegistry нет —
  чужая запись между чтением журнала и проверкой не инжектируется).
- [Sync живого писателя отбрасывает truncated] → хвост, оборванный другим
  процессом (упавший писатель CLI), живой serve не закрывает: `Sync` фиксирует
  флаг, но игнорирует его — следующая запись serve склеится с огрызком (строка
  пропускается загрузкой как невалидная, метки до склейки сохранены). Закрытие
  хвоста делает только реестр, открывшийся после обрыва
  (`closeTruncatedTail`). Follow-up вне этапа: закрытие оборванного хвоста
  в `Sync` реестра записи.
- [Компакция `ops.journal` под читателем дегидратации отказывает на Windows
  (стресс ревьюера: 4751/4899 Ack с «Access is denied», и с FILE_SHARE_DELETE, и без)] →
  двусторонняя защита (финальное интеграционное ревью M1, worktree
  fix-cfapi-followups): писатель — ретрай rename журнала на 32/5 (до 10×20 мс,
  `renameJournal` — change fix-cfapi-replay-idempotency); читатель CLI-дегидратации
  `LoadPendingOpPaths` — CreateFile с FILE_SHARE_DELETE (READ|WRITE|DELETE) и ретрай
  32/5 (3×20 мс), fail-closed остаётся для настоящего отказа. На сборке стенда rename
  под FILE_SHARE_DELETE-хендлом стабильно отказывает (проба в
  `TestJournalAckCompactionUnderSharedReader`) — доводка ретраем в окне между
  чтениями (`TestJournalRenameRetryRecoversAfterSharedReader`); окончательная неудача —
  прежнее поведение (serve: Warn + устаревшая строка, идемпотентный replay; CLI:
  state_dir_unavailable, выход 1).
- [Метка «битый» переживает удаление файла по пути: после удаления битого (ino 7) и
  выгрузки одноимённого (ino 8) дегидратация отказывала placeholder_broken до
  рестарта serve, `status` показывал «chunks missing»] → время жизни метки сужено
  (финальное ревью D13): `pruneBroken` после успешного удаления журналом и после
  снятия устаревшей записи identity-гартом (`executeDeleteOp`); CLI-блокер
  (`cloudDriveDehydrateOps.Blocked`) и строка `Broken:` (`BrokenStatusLine`) сверяют
  inode метки с записью индекса — метка чужого inode не блокирует и не показывается
  до снятия prune'ом. Прямые `idx.Delete` вне журнала (применитель событий, ingest)
  не прогоняют prune в этом заходе: их метки снимаются при следующей постановке
  метки (`markPlaceholderBroken`) или старте.
- [Примитив дегидратации: skip `already_dehydrated` раньше блокера (D13)] → цель,
  классифицированная уже дегидратированной (OnDiskDataSize == 0), отбрасывается
  классификацией до вызова `Dehydrate` и блокер не консультирует; у такой записи
  данных на диске нет — риск потери единственной копии отсутствует, поведение
  сознательное (порядок проверок примитива не менялся; заметка приложению).

## Migration Plan

- Развёртывание: обычная замена бинарного движка; новых флагов и обязательных
  аргументов нет. При первом старте `broken.journal` отсутствует — реестр пуст;
  метки ставятся лениво по первым отказам (на стенде — по мере открытий 2157
  cold-плейсхолдеров), обходы данных не читают.
- Откат на прежний бинарник: `broken.journal` игнорируется прежней версией (не
  читается), поведение возвращается к лестнице ретраев; файл можно оставить или
  удалить вручную.
- Эксплуатация: после восстановления данных в backend командой восстановления,
  не дающей событий, снять метки `juicefs clouddrive broken --clear` (или
  `broken PATH --clear` поштучно).

## Test Plan

Имена тестов совпадают со строками Verified-by delta-спек и с tasks.md.

| Слой | Файл | Тесты |
|---|---|---|
| object | `pkg/object/s3_notfound_test.go` (`//go:build !nos3`) | `TestS3GetMissingObjectIsTypedNotFound`, `TestS3GetOtherErrorsAreNotTypedNotFound` (включая кейс «пустое тело»), `TestS3GetNotFoundAnswerLoggedOnce`, `TestS3GetNotFoundCodeWithoutXMLBodyIsNotTyped`, `TestS3GetNotFoundMarkerDeduplicatedByCodeAndBodyFormat` |
| object | `pkg/object/notfound_test.go` | `TestRestfulStorageGetStatusClassification`, `TestMemGetMissingKeyIsTypedNotFound`, `TestNotFoundErrorChain` |
| chunk | `pkg/chunk/cached_store_notfound_test.go` | `TestStoreLoadNotFoundTyped`, `TestReadAtRangeNotFoundNoFullReadFallback`, `TestReadAtKeepsFallbackForOtherErrors` |
| vfs | `pkg/vfs/reader_test.go` (новые функции) | `TestReaderMissingObjectFailsWithoutRetries`, `TestReaderTransientErrorStillRetries`, `TestReaderMissingObjectAbortsSiblingSlices` |
| fs | `pkg/fs/fs_notfound_test.go` | `TestFilePreadMissingObjectFailsFastWithCause` |
| provider | `pkg/cfprovider/broken_test.go` | `TestBrokenRegistryPersistence`, `TestBrokenRegistryClearPathClearAll`, `TestBrokenRegistrySkipsTruncatedLine`, `TestBrokenRegistryTruncatedTailThenMark`, `TestBrokenRegistryReadyRecordAppendedInLoadWindow`, `TestBrokenRegistryMarkValidation`, `TestBrokenRegistryPrunesOrphans`, `TestBrokenRegistrySyncPicksUpExternalClear`, `TestBrokenRegistryReadOnlyLoad`, `TestBrokenRegistryReadOnlyRejectsWrites` |
| provider | `pkg/cfprovider/broken_cli_test.go` | `TestBrokenReportListsMarks`, `TestBrokenReportSinglePath`, `TestBrokenClearPathAndAll`, `TestBrokenStatusLine` |
| provider | `pkg/cfprovider/fetch_broken_test.go` | `TestFetchMissingObjectFailsFastAndMarks`, `TestFetchMissingObjectPortionedCoversRemainder`, `TestFetchMissingObjectAfterAbandonStillMarks`, `TestFetchBrokenMarkIsIdempotent`, `TestFetchBrokenNotMarkedOnOpenError`, `TestFetchBrokenNotMarkedOnTransientErrors`, `TestFetchBrokenPlaceholderRefusedInstantly`, `TestFetchBrokenRefusalBypassesAggregatorAndWidening`, `TestFetchBrokenCanceledJobAnswersCanceled`, `TestFetchBrokenRefusalEndsAfterExternalClear`, `TestFetchBrokenTerminalReleasesLaneBackoff`, `TestFetchBrokenMarkedLoggedOnce`, `TestBrokenRefusalLogRateLimited`, `TestRevalidatePlaceholderClearsBrokenMark`, `TestRevalidatePlaceholderKeepsMarkOnUpdateFailure`, `TestUploadSyncedClearsBrokenMark`, `TestBrokenMarkPrunesOrphans`, `TestStartPrunesBrokenOrphans`, `TestFinalizeIngestClearsBrokenMark` |
| provider | `pkg/cfprovider/stateview_test.go` (новая функция) | `TestResetStateView_WipesBrokenJournal` |
| cmd | `cmd/clouddrive_broken_test.go` (`//go:build windows`) | `TestClouddriveBrokenRegistered`, `TestClouddriveBrokenFlagSurface`, `TestClouddriveBrokenRejectsTwoPaths`, `TestClouddriveBrokenOutsideRoot`, `TestClouddriveBrokenReport`, `TestClouddriveBrokenClear` |
| интеграция | `pkg/cfprovider/broken_dehydrate_test.go` (`//go:build windows`; группа 9, worktree интеграции) | `TestBrokenRegistryDehydrateBlocker` |
| интеграция | `cmd/clouddrive_dehydrate_broken_test.go` (`//go:build windows`; группа 9, worktree интеграции) | `TestClouddriveDehydrateBlockedByBrokenRegistry` |

Матрица запуска на Windows (базовая линия оркестратора на чистом 86c1b2ba) — в
tasks.md «Definition of Done».

## Open Questions

Все вопросы закрыты решениями оркестратора (2026-12-18); зафиксированные здесь
дефолты остаются в силе. Нумерация — по списку вопросов из отчёта архитектора.

1. **TTL метки / автоперепроверка.** Решение: без автоперепроверки — снятие только
   командой или по свидетельству смены данных (D9). Самовосстановление без
   команды, если понадобится, — отдельный follow-up (ADDED-требование об
   эскалирующем интервале перепроверки, старт ≥ 1 часа).
2. **Помечать ли ENOENT из меты.** Решение: не помечать (Non-goal) — путь уже
   отвечает без ретраев.
3. **Фактический код ошибки стендового S3-хранилища на отсутствующий ключ.**
   Доказательство задаётся одним перечнем `s3MissingCodes` (по умолчанию
   `NoSuchKey`, D1). Код заранее неизвестен: app-управляемый движок пишет INFO+, а
   текст ошибки SDK в fetch.go:1182 — Debug. Решение: задача 8.0 фиксирует код
   вживую на новом движке по Warn-маркеру `S3_GET_NOT_FOUND` (задача 1.6); при
   `xml=true proven=false` (код вне перечня, например `NotFound`, в теле S3-XML)
   оркестратор расширяет `s3MissingCodes` одной строкой, пересборка, повтор 8.0 —
   до гейта G1; при `xml=false` ответ 404 идёт не от S3 (прокси, неверный
   endpoint) — перечень не расширяется, разбирается маршрут запроса.
4. **Статус терминала приложению.** Решение: `STATUS_OBJECT_NAME_NOT_FOUND`
   принят; живое поведение cldflt проверяет гейт G1.
5. **Отдельный код пропуска для битых файлов в `clouddrive hydrate`.** Решение:
   по умолчанию — без отдельного кода (`state=failed code=hydrate_failed` сразу).
6. **Типизация 404 в остальных backend'ах `pkg/object`** (ks3, ibmcos, oss, obs,
   tos, qingstor и др.). Решение: follow-up; в продукте используются
   S3-совместимые хранилища (ADR-004).
7. **Контур CLI.** Решение: `clouddrive broken [PATH] [--clear]` подтверждён
   (capability `clouddrive-broken`).
8. **Prometheus-метрики битых плейсхолдеров.** Решение: follow-up — в cmd нет
   реестра прометея, метрики сегодня не регистрируются.
