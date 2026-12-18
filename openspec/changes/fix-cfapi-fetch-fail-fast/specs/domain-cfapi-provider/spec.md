# Spec Delta

## ADDED Requirements

### Requirement: Терминал FETCH по достоверному отсутствию объекта

WHEN чтение backend в fetch-job получает от object-клиента доказанный ответ
«объект отсутствует» (S3 — код ошибки `NoSuchKey`; RESTful — HTTP 404), провайдер
SHALL ответить фильтру ровно одним `CfExecute(TRANSFER_DATA)` со статусом
`STATUS_OBJECT_NAME_NOT_FOUND` (0xC0000034) на запрошенный диапазон, не дожидаясь
пределов first-byte/watchdog. Повторные чтения внутри задания для этого случая
SHALL отсутствовать.

#### Scenario: отсутствующий объект в монолитном ответе
- **WHEN** `Pread` задания возвращает ошибку чтения, чья типизированная причина удовлетворяет `errors.Is(cause, utils.ErrObjectNotFound)`
- **THEN** передан ровно один ответ со статусом `STATUS_OBJECT_NAME_NOT_FOUND`, offset и length ответа равны запрошенным, буфер возвращён в пул, задание снято с учёта диспетчера, `Pread` файла вызван один раз
- **AND** в логе ровно одна Warn-запись `FETCH_JOB` с `phase=failed cause=broken status=0xc0000034`
- **Verified-by**: pkg/cfprovider/fetch_broken_test.go::TestFetchMissingObjectFailsFastAndMarks [НОВЫЙ ТЕСТ]

#### Scenario: отсутствующий объект в порционной доставке
- **WHEN** порционная джоба доставила фильтру k байт и очередной `Pread` вернул ошибку с типизированной причиной отсутствия объекта
- **THEN** доставленные порции не перекрываются, финальный ответ ровно один — статус `STATUS_OBJECT_NAME_NOT_FOUND` на остаток `[RequiredOffset+k, RequiredOffset+RequiredLength)`
- **Verified-by**: pkg/cfprovider/fetch_broken_test.go::TestFetchMissingObjectPortionedCoversRemainder [НОВЫЙ ТЕСТ]

#### Scenario: один запрос к хранилищу на блок
- **WHEN** object-клиент отвечает «объект отсутствует» на range-запрос блока
- **THEN** chunk store делает ровно один запрос GET к хранилищу и возвращает ошибку, удовлетворяющую `errors.Is(err, utils.ErrObjectNotFound)`; подстраховочный полный GET не выполняется
- **AND** сквозное чтение через `pkg/fs` завершается после ровно одного такого запроса
- **Verified-by**: pkg/chunk/cached_store_notfound_test.go::TestReadAtRangeNotFoundNoFullReadFallback [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/fs/fs_notfound_test.go::TestFilePreadMissingObjectFailsFastWithCause [НОВЫЙ ТЕСТ]

#### Scenario: ошибки, не доказывающие отсутствие объекта
- **WHEN** `Pread` возвращает ошибку без типизированной причины отсутствия объекта (`EIO`, `io.EOF`, отмена, таймаут)
- **THEN** статус ответа определяется прежней таблицей `fetchStatusOf`, повторные чтения для транзиентных ошибок выполняются как до этого требования
- **Verified-by**: pkg/cfprovider/fetch_broken_test.go::TestFetchBrokenNotMarkedOnTransientErrors [НОВЫЙ ТЕСТ]

### Requirement: Тип «объект отсутствует» проводится от object-клиента до fs без потери

Ошибки object-клиента, ответы chunk store и `fs.File.ReadCause()` SHALL сохранять
тип через `errors.Is(err, utils.ErrObjectNotFound)`; `fs.File.Pread` для этого
случая SHALL возвращать прежний errno `EIO`. Лестница ретраев читателя SHALL
применяться к ошибкам без этого типа; для типизированной ошибки читатель SHALL
сделать ровно один вызов чтения store и SHALL отменить контекст параллельных чтений
слайсов того же блока.

#### Scenario: S3 NoSuchKey
- **WHEN** `s3client.Get` получает от S3-совместимого хранилища ответ с кодом ошибки `NoSuchKey` в теле ошибки формата S3-XML
- **THEN** ошибка удовлетворяет `errors.As` к `*object.NotFoundError` и `errors.Is(err, utils.ErrObjectNotFound)`; поля Key, Status (404) и Code (`NoSuchKey`) заполнены, исходная ошибка SDK доступна через `Unwrap`
- **Verified-by**: pkg/object/s3_notfound_test.go::TestS3GetMissingObjectIsTypedNotFound [НОВЫЙ ТЕСТ]

#### Scenario: S3-ответы, не доказывающие отсутствие объекта
- **WHEN** `s3client.Get` получает ответ 404 с кодом `NoSuchBucket`, 403, 500, 404 с телом без кода `NoSuchKey` либо 404 с телом не в формате S3-XML (HTML-страница прокси, пустое тело)
- **THEN** ошибка не удовлетворяет `errors.Is(err, utils.ErrObjectNotFound)` и передаётся вызывающему как есть
- **Verified-by**: pkg/object/s3_notfound_test.go::TestS3GetOtherErrorsAreNotTypedNotFound [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/object/s3_notfound_test.go::TestS3GetNotFoundCodeWithoutXMLBodyIsNotTyped [НОВЫЙ ТЕСТ]

#### Scenario: RESTful-хранилище
- **WHEN** `RestfulStorage.Get` получает HTTP 404
- **THEN** возвращается `*object.NotFoundError` со Status 404 и Key запрошенного объекта
- **AND** ответы 403, 500 и сбои сети не удовлетворяют `errors.Is(err, utils.ErrObjectNotFound)`
- **Verified-by**: pkg/object/notfound_test.go::TestRestfulStorageGetStatusClassification [НОВЫЙ ТЕСТ]

#### Scenario: chunk store
- **WHEN** хранилище возвращает типизированную ошибку на GET блока
- **THEN** `load` и `loadCiphertext` возвращают ошибку с сохранённым типом после ровно одного запроса GET
- **AND** для ошибки без типа подстраховочный полный GET после range-запроса выполняется как до этого требования
- **Verified-by**: pkg/chunk/cached_store_notfound_test.go::TestStoreLoadNotFoundTyped [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/chunk/cached_store_notfound_test.go::TestReadAtKeepsFallbackForOtherErrors [НОВЫЙ ТЕСТ]

#### Scenario: читатель без ретраев
- **WHEN** читатель слайса получает от store типизированную ошибку отсутствия объекта
- **THEN** `Read` возвращает `EIO` после ровно одного вызова `ReadAt` store, `ReadCause()` возвращает ошибку, удовлетворяющую `errors.Is(err, utils.ErrObjectNotFound)`
- **Verified-by**: pkg/vfs/reader_test.go::TestReaderMissingObjectFailsWithoutRetries [НОВЫЙ ТЕСТ]

#### Scenario: транзиентная ошибка ретраится как раньше
- **WHEN** store возвращает ошибку без типа отсутствия объекта
- **THEN** число вызовов `ReadAt` store равно `maxRetries + 1`, итоговый errno `EIO`, `ReadCause()` возвращает nil
- **Verified-by**: pkg/vfs/reader_test.go::TestReaderTransientErrorStillRetries [НОВЫЙ ТЕСТ]

#### Scenario: соседние слайсы блока
- **WHEN** блок состоит из нескольких слайсов, один вернул типизированную ошибку, а другой ожидает данные
- **THEN** чтение блока завершается с `EIO` и типизированной причиной, контекст ожидавшего слайса отменён до возврата из чтения
- **Verified-by**: pkg/vfs/reader_test.go::TestReaderMissingObjectAbortsSiblingSlices [НОВЫЙ ТЕСТ]

### Requirement: Ответ 404 object-клиента отмечается в логе

`s3client.Get` SHALL логировать Warn-строкой `S3_GET_NOT_FOUND` каждый впервые
встреченный в процессе код ответа 404 с полями: `code`; `xml` (тело ответа —
ошибка в формате S3-XML); `proven` (`true` только при коде из перечня
`s3MissingCodes`, по умолчанию `NoSuchKey`, И теле S3-XML). Повторные ответы
с тем же кодом эту строку SHALL NOT писать. Перечень SHALL задаваться одним
списком.

#### Scenario: код ответа 404 виден в логе
- **WHEN** `s3client.Get` получает ответ 404 с кодом `NoSuchKey`, затем с кодом `NotFound`, затем снова с кодом `NoSuchKey`
- **THEN** логируются ровно две Warn-строки `S3_GET_NOT_FOUND` — с `code="NoSuchKey" xml=true proven=true` и с `code="NotFound" xml=true proven=false`
- **Verified-by**: pkg/object/s3_notfound_test.go::TestS3GetNotFoundAnswerLoggedOnce [НОВЫЙ ТЕСТ]

### Requirement: Метка «битый» ставится только по доказанному отсутствию объекта

После терминала по требованию «Терминал FETCH по достоверному отсутствию
объекта» провайдер SHALL поставить метку плейсхолдера (ключ — inode задания
`FileID`) с причиной `chunks-missing`, временем постановки и строкой-деталью
(объект, статус) и SHALL залогировать Warn `FETCH_BROKEN … marked broken` один раз
на постановку. По любому другому исходу задания метка SHALL NOT ставиться.

#### Scenario: первый доказанный 404
- **WHEN** задание файла завершается терминалом по достоверному отсутствию объекта
- **THEN** в реестре есть метка с Ino равным `FileID`, Path равным fs-пути файла, Reason `chunks-missing`, заполненными Since и Detail, и в логе ровно одна Warn-строка `FETCH_BROKEN` с подстрокой `marked broken`
- **Verified-by**: pkg/cfprovider/fetch_broken_test.go::TestFetchMissingObjectFailsFastAndMarks [НОВЫЙ ТЕСТ]

#### Scenario: повторы терминала по помеченному файлу
- **WHEN** ещё одно задание помеченного файла завершается терминалом по отсутствию объекта
- **THEN** метка остаётся одной, Since первой постановки не меняется, Warn-строка `marked broken` не пишется повторно
- **Verified-by**: pkg/cfprovider/fetch_broken_test.go::TestFetchBrokenMarkIsIdempotent [НОВЫЙ ТЕСТ]

#### Scenario: ошибка открытия
- **WHEN** открытие backend-файла задания возвращает `ENOENT`
- **THEN** ответ имеет статус `STATUS_OBJECT_NAME_NOT_FOUND`, метка не ставится
- **Verified-by**: pkg/cfprovider/fetch_broken_test.go::TestFetchBrokenNotMarkedOnOpenError [НОВЫЙ ТЕСТ]

#### Scenario: доказанный 404 после срабатывания часов
- **WHEN** задание оставлено по пределу first-byte, а вернувшийся `Pread` несёт типизированную причину отсутствия объекта
- **THEN** ответ задаётся требованием «Зависшая без прогресса fetch-джоба освобождает воркер» (статус отмены на остаток), метка ставится, следующее задание файла получает мгновенный отказ по метке
- **Verified-by**: pkg/cfprovider/fetch_broken_test.go::TestFetchMissingObjectAfterAbandonStillMarks [НОВЫЙ ТЕСТ]

#### Scenario: недоказанные исходы
- **WHEN** задание завершается ответом `STATUS_IO_DEVICE_ERROR` (сетевая ошибка, 5xx), `STATUS_END_OF_FILE` (`io.EOF`), `STATUS_CLOUD_FILE_REQUEST_CANCELED` (отмена), `STATUS_INTERNAL_ERROR` (таймаут) либо оставлено по часам без типизированной причины отсутствия объекта
- **THEN** метка не ставится, следующее задание файла читает backend
- **Verified-by**: pkg/cfprovider/fetch_broken_test.go::TestFetchBrokenNotMarkedOnTransientErrors [НОВЫЙ ТЕСТ]

### Requirement: Мгновенный отказ FETCH по метке

WHEN приходит FETCH_DATA для inode с меткой и задание не отменено фильтром,
провайдер SHALL ответить ровно одним `CfExecute(TRANSFER_DATA)` со статусом
`STATUS_OBJECT_NAME_NOT_FOUND` на запрошенный диапазон без открытия и чтения
backend, без RESTART-ответа сессии явной гидратации и без обращения к окну
агрегации. Отменённое задание SHALL отвечать статусом отмены, как до этого
требования.

#### Scenario: повторное задание помеченного файла
- **WHEN** приходит FETCH_DATA для inode с меткой
- **THEN** передан ровно один ответ со статусом `STATUS_OBJECT_NAME_NOT_FOUND` на запрошенный диапазон, открытий backend и вызовов `Pread` нет, занятых буферов пула нет, FETCH-проба после ответа не выполняется
- **AND** терминальная запись `FETCH_JOB` имеет `phase=failed cause=broken`
- **Verified-by**: pkg/cfprovider/fetch_broken_test.go::TestFetchBrokenPlaceholderRefusedInstantly [НОВЫЙ ТЕСТ]

#### Scenario: активные сессия и агрегатор
- **WHEN** для файла помеченного inode зарегистрирована сессия явной гидратации и включена агрегация мелких заданий
- **THEN** задание отвечает статусом `STATUS_OBJECT_NAME_NOT_FOUND` без RESTART-ответа, открытия файла и чтения backend
- **Verified-by**: pkg/cfprovider/fetch_broken_test.go::TestFetchBrokenRefusalBypassesAggregatorAndWidening [НОВЫЙ ТЕСТ]

#### Scenario: задание отменено фильтром
- **WHEN** приходит отменённое FETCH_DATA для inode с меткой
- **THEN** ответ имеет статус `STATUS_CLOUD_FILE_REQUEST_CANCELED`, как до этого требования
- **Verified-by**: pkg/cfprovider/fetch_broken_test.go::TestFetchBrokenCanceledJobAnswersCanceled [НОВЫЙ ТЕСТ]

#### Scenario: метка снята другим процессом
- **WHEN** CLI-процесс снял метку файла, интервал синхронизации реестра истёк и пришло новое FETCH_DATA файла
- **THEN** задание обслуживается чтением backend, отказ по метке не выполняется
- **Verified-by**: pkg/cfprovider/fetch_broken_test.go::TestFetchBrokenRefusalEndsAfterExternalClear [НОВЫЙ ТЕСТ]

### Requirement: Удержание планировщика при терминале по отсутствию объекта

Терминал по достоверному отсутствию объекта и мгновенный отказ по метке SHALL
классифицироваться исходом OK планировщика полос (снимать удержание файла) и SHALL
NOT начинать и SHALL NOT продлевать паузу файла. Слот воркера SHALL освобождаться
по ответу.

#### Scenario: следующая джоба без паузы
- **WHEN** задание файла завершается терминалом со статусом `STATUS_OBJECT_NAME_NOT_FOUND`
- **THEN** `fetchOutcomeOf` возвращает OK, записи паузы файла в планировщике нет, следующая джоба того же `FileID` берётся сразу
- **Verified-by**: pkg/cfprovider/fetch_broken_test.go::TestFetchBrokenTerminalReleasesLaneBackoff [НОВЫЙ ТЕСТ]

### Requirement: Реестр битых плейсхолдеров персистентен

Метки SHALL храниться в файле `broken.journal` каталога состояния (append-only
JSONL: запись метки — inode, путь, причина, время; надгробие — снятие по inode,
по пути или всех меток) и загружаться при старте движка. При смене видения тома
файл SHALL удаляться вместе с `placeholders.journal` и `ops.journal`. Метки, чей
inode отсутствует в индексе, SHALL сниматься при старте и при постановке новой
метки.

#### Scenario: рестарт движка
- **WHEN** реестр ставит метку, закрывается и открывается заново на том же каталоге состояния
- **THEN** `LookupIno` и `LookupPath` возвращают метку с исходными Ino, Path, Reason и Since
- **AND** после `ClearIno`, `ClearPath` или `ClearAll` и повторного открытия метки нет
- **Verified-by**: pkg/cfprovider/broken_test.go::TestBrokenRegistryPersistence [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/broken_test.go::TestBrokenRegistryClearPathClearAll [НОВЫЙ ТЕСТ]

#### Scenario: обрыв последней строки журнала
- **WHEN** последняя строка `broken.journal` обрезана
- **THEN** запись пропускается с предупреждением, прочие метки загружаются
- **Verified-by**: pkg/cfprovider/broken_test.go::TestBrokenRegistrySkipsTruncatedLine [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/broken_test.go::TestBrokenRegistryTruncatedTailThenMark [НОВЫЙ ТЕСТ]

#### Scenario: смена видения тома
- **WHEN** `ResetStateIfViewChanged` сбрасывает состояние прежнего видения
- **THEN** файл `broken.journal` удалён вместе с `placeholders.journal` и `ops.journal`
- **Verified-by**: pkg/cfprovider/stateview_test.go::TestResetStateView_WipesBrokenJournal [НОВЫЙ ТЕСТ]

#### Scenario: метки без записи в индексе
- **WHEN** реестр чистит метки по списку живых inode и в метках есть inode, которого в списке нет
- **THEN** такие метки сняты в памяти и в журнале (надгробие), остальные сохранены
- **Verified-by**: pkg/cfprovider/broken_test.go::TestBrokenRegistryPrunesOrphans [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_broken_test.go::TestBrokenMarkPrunesOrphans [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_broken_test.go::TestStartPrunesBrokenOrphans [НОВЫЙ ТЕСТ]

### Requirement: Снятие метки «битый»

Метка inode SHALL сниматься только: после успешного обновления плейсхолдера до
новой серверной версии (`revalidatePlaceholder` — события и сверка свежести);
после успешной финализации выгрузки файла (`runIngest`); командой `clouddrive
broken … --clear`. Автоматического снятия по времени SHALL NOT быть.

#### Scenario: обновление до новой серверной версии
- **WHEN** `revalidatePlaceholder` завершил обновление плейсхолдера (`Update` вернулся без ошибки)
- **THEN** метка inode снята в памяти и в журнале
- **Verified-by**: pkg/cfprovider/fetch_broken_test.go::TestRevalidatePlaceholderClearsBrokenMark [НОВЫЙ ТЕСТ]

#### Scenario: неудачное обновление
- **WHEN** `revalidatePlaceholder` вернул ошибку
- **THEN** метка inode остаётся
- **Verified-by**: pkg/cfprovider/fetch_broken_test.go::TestRevalidatePlaceholderKeepsMarkOnUpdateFailure [НОВЫЙ ТЕСТ]

#### Scenario: успешная выгрузка
- **WHEN** финализация выгрузки файла доведена до in-sync
- **THEN** вызов `noteUploadSynced` снимает метку inode выгруженного файла; точка вызова в `runIngest` — после успешной финализации
- **Verified-by**: pkg/cfprovider/fetch_broken_test.go::TestUploadSyncedClearsBrokenMark [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_broken_test.go::TestFinalizeIngestClearsBrokenMark [НОВЫЙ ТЕСТ]

#### Scenario: без свидетельства метка переживает рестарт
- **WHEN** метка поставлена и ни обновление, ни выгрузка, ни команда не выполнялись
- **THEN** после повторного открытия реестра метка остаётся
- **Verified-by**: pkg/cfprovider/broken_test.go::TestBrokenRegistryPersistence [НОВЫЙ ТЕСТ]

### Requirement: Маркер постановки метки «битый»

Постановка метки SHALL логироваться Warn-строкой
`FETCH_BROKEN fileID=<…> path=<…>: data object missing (reason=<…> detail=<…>): placeholder marked broken`
ровно один раз на inode — при первой постановке; повторный терминал по
помеченному inode эту строку SHALL NOT писать.

#### Scenario: постановка метки
- **WHEN** файл впервые помечается
- **THEN** в логе ровно одна Warn-строка `FETCH_BROKEN`, содержащая `fileID=`, `path=` и подстроку `marked broken`
- **Verified-by**: pkg/cfprovider/fetch_broken_test.go::TestFetchBrokenMarkedLoggedOnce [НОВЫЙ ТЕСТ]

### Requirement: Ограничение частоты диагностики мгновенных отказов

Мгновенный отказ по метке SHALL логироваться строкой
`FETCH_BROKEN fileID=<…> path=<…>: instant refusal (since=<…> reason=<…>)` на Warn не
чаще одного раза в `brokenRefusalLogInterval` (60 секунд) на inode, прочие — на
Debug; терминальная запись `FETCH_JOB` мгновенного отказа (`phase=failed
cause=broken`) SHALL следовать тому же правилу уровней.

#### Scenario: ограничение частоты отказов
- **WHEN** в течение `brokenRefusalLogInterval` приходит три мгновенных отказа одного inode
- **THEN** Warn-строка `instant refusal` и Warn-запись `FETCH_JOB phase=failed` появляется по одной для первого отказа, для остальных — на Debug; по истечении интервала следующий отказ снова логируется на Warn
- **Verified-by**: pkg/cfprovider/fetch_broken_test.go::TestBrokenRefusalLogRateLimited [НОВЫЙ ТЕСТ]

### Requirement: Строка Broken в status

`clouddrive status <путь>` SHALL печатать после строки `State:` строку `Broken:`
со значением `chunks missing (since <RFC3339 UTC>)` для записи с меткой и `no`
для записи без метки; при незаданном каталоге состояния — `n/a (pass --state-dir or --volume-name to look up)`, при ошибке чтения журнала меток — `n/a (broken registry unavailable)`. Значение строки SHALL вычислять функция `BrokenStatusLine`.

#### Scenario: запись помечена
- **WHEN** `BrokenStatusLine` вычисляется для пути с меткой в `broken.journal`
- **THEN** результат — `chunks missing (since <Since метки в RFC3339 UTC>)`, а действие `status <путь>` печатает его строкой с префиксом `Broken:`
- **Verified-by**: pkg/cfprovider/broken_cli_test.go::TestBrokenStatusLine [НОВЫЙ ТЕСТ]

#### Scenario: запись не помечена
- **WHEN** `BrokenStatusLine` вычисляется для пути без метки либо при пустом каталоге состояния
- **THEN** результат — `no` либо `n/a (pass --state-dir or --volume-name to look up)` соответственно
- **Verified-by**: pkg/cfprovider/broken_cli_test.go::TestBrokenStatusLine [НОВЫЙ ТЕСТ]

### Requirement: Публичный контракт реестра для подсистем движка

Пакет `pkg/cfprovider` SHALL предоставлять реестр меток `BrokenRegistry`: чтение
без провайдера — `LoadBrokenRegistry(stateDir)`, `LookupIno`, `LookupPath`, `List`;
запись — `NewBrokenRegistry(stateDir)`, `Mark`, `ClearIno`, `ClearPath`, `ClearAll`;
подхват записей другого процесса — `Sync`. Реестр, открытый только на чтение,
SHALL NOT изменять файл журнала.

#### Scenario: чтение из другого процесса
- **WHEN** реестр записи поставил метку и реестр, открытый через `LoadBrokenRegistry` на том же каталоге, выполняет `LookupIno`
- **THEN** метка возвращается с исходными полями
- **Verified-by**: pkg/cfprovider/broken_test.go::TestBrokenRegistryReadOnlyLoad [НОВЫЙ ТЕСТ]

#### Scenario: запись в реестр только для чтения
- **WHEN** у реестра, открытого через `LoadBrokenRegistry`, вызываются `Mark`, `ClearIno`, `ClearPath`, `ClearAll`
- **THEN** методы возвращают ошибку, файл журнала не изменяется
- **Verified-by**: pkg/cfprovider/broken_test.go::TestBrokenRegistryReadOnlyRejectsWrites [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/broken_test.go::TestBrokenRegistryReadOnlySyncKeepsJournalAndPicksUp [НОВЫЙ ТЕСТ]

### Requirement: Битый плейсхолдер не дегидрируется

Примитив дегидратации SHALL отказывать цель, чей путь в стиле fs имеет метку в
реестре битых плейсхолдеров, до гейтов и любых операций цели: исход
`DehydrateFailed` с кодом `placeholder_broken`, ни одной мутации, локальные
данные и метка не меняются. Блокер SHALL читать `broken.journal` только на чтение.
После снятия метки блокера SHALL NOT быть.

#### Scenario: цель с меткой
- **WHEN** дегидрация вызывается для плейсхолдера, чей путь в стиле fs имеет метку в `broken.journal`, а каталог состояния открыт только на чтение
- **THEN** исход — `DehydrateFailed` с `Code` равным `placeholder_broken`; операции цели (`OpenGate`, `Snapshot`, `SetUnpinned`, `UpdateDehydrate`, `Convert`) не вызывались; файл `broken.journal` не изменён; строка цели в отчёте прогона — `state=failed code=placeholder_broken`, код выхода 1
- **Verified-by**: pkg/cfprovider/broken_dehydrate_test.go::TestBrokenRegistryDehydrateBlocker [НОВЫЙ ТЕСТ]
- **Verified-by**: cmd/clouddrive_dehydrate_broken_test.go::TestClouddriveDehydrateBlockedByBrokenRegistry [НОВЫЙ ТЕСТ]
- **Verified-by**: cmd/clouddrive_dehydrate_broken_test.go::TestClouddriveDehydrateStateDirUnavailableFailClosed [НОВЫЙ ТЕСТ]
- **Verified-by**: cmd/clouddrive_dehydrate_broken_test.go::TestClouddriveDehydrateBlockedSyncFailureFailClosed [НОВЫЙ ТЕСТ]

#### Scenario: метка снята
- **WHEN** метка пути снята (`clouddrive broken … --clear` либо по свидетельству смены данных), после чего дегидрация вызывается для того же пути
- **THEN** блокер не срабатывает: исход определяется гейтами примитива, код `placeholder_broken` не возвращается
- **Verified-by**: pkg/cfprovider/broken_dehydrate_test.go::TestBrokenRegistryDehydrateBlocker [НОВЫЙ ТЕСТ]
- **Verified-by**: cmd/clouddrive_dehydrate_broken_test.go::TestClouddriveDehydrateBlockedByBrokenRegistry [НОВЫЙ ТЕСТ]

#### Scenario: Журнал меток стал нечитаемым по ходу прогона
- **WHEN** во время прогона дегидратации чтение прироста `broken.journal` не удаётся (Sync возвращает ошибку), после чего блокер обращается к немаркированной цели, к пути с меткой, дописанной в журнал, и снова к немаркированной
- **THEN** каждая из целей получает отказ `state=failed code=placeholder_broken` — липкая ошибка держит fail-closed на каждом вызове блокера до успешного чтения журнала; ни одна цель не мутируется, код выхода 1; после восстановления читаемости журнала — с ближайшего due-чтения (не позже интервала синхронизации реестра) — fail-closed снят, подхваченные метки блокируют свои пути
- **Verified-by**: cmd/clouddrive_dehydrate_broken_test.go::TestClouddriveDehydrateBlockedSyncFailureFailClosed [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/broken_test.go::TestBrokenRegistrySyncErrStickyBetweenDue [НОВЫЙ ТЕСТ]
