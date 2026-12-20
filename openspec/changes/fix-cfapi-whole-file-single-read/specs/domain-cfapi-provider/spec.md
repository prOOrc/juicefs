# Spec Delta

## MODIFIED Requirements

### Requirement: Задача весь файл ждёт посадки данных читателем

Задача после ответа (откат порядка линии) и задача продолжения SHALL читать
`OnDiskDataSize` плейсхолдера с интервалом `wholeFileSettlePoll` (250 мс) до
пяти замеров — не дольше 1,25 с (`wholeFileSettleMax` — накопленное ожидание
от первого замера). Посадка (`OnDiskDataSize` не меньше `FileSize` либо рост
между соседними замерами) завершает задачу без `Hydrate`; достижение
`wholeFileSettleMax` без посадки и отказ STANDARD-запроса — с `Hydrate`.
Замеры SHALL выполняться только в горутине-исполнителе. Ранняя задача (запрос
гидратации выдан до первого `TransferData`) наблюдения посадки SHALL NOT вести:
`StandardInfoOf` задачей до вызова `Hydrate` SHALL NOT выполняться.

#### Scenario: Читатель посадил данные

- **WHEN** первый замер через `wholeFileSettlePoll` дал `OnDiskDataSize` 1048576 при `FileSize` 1048576
- **THEN** задача завершена без вызова `Hydrate`, в логе `FETCH_WHOLE_FILE` с `result=skip`
- **AND** повторных замеров не было
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileSettleReaderLanded

#### Scenario: Посадка идёт

- **WHEN** замеры через 250 мс и 500 мс дали `OnDiskDataSize` 2097152 и 4194304 при `FileSize` 16777216
- **THEN** задача завершена без вызова `Hydrate`
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileSettleReaderLanding

#### Scenario: Посадки нет

- **WHEN** все замеры наблюдения дали `OnDiskDataSize` 0 при `FileSize` 4194304
- **THEN** до пятого замера (накопленное ожидание не достигло `wholeFileSettleMax`) `Hydrate` не вызван
- **AND** на пятом замере `Hydrate` вызван ровно один раз
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileSettleNoLanding

#### Scenario: Файл был частично гидратирован

- **WHEN** все замеры наблюдения дали `OnDiskDataSize` 262144 при `FileSize` 4194304
- **THEN** задача не завершена как посаженная, на пятом замере `Hydrate` вызван
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileSettleNoLanding

#### Scenario: Отказ STANDARD-запроса

- **WHEN** замер `StandardInfoOf` вернул ошибку
- **THEN** ожидание прекращено и `Hydrate` вызван
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileSettleNoLanding

#### Scenario: Остановка во время наблюдения

- **WHEN** контекст отменён или канал остановки закрыт, пока задача наблюдает посадку
- **THEN** `Hydrate` не вызван, задача снята с учёта
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileSettleStop

#### Scenario: Файл уже гидратирован

- **WHEN** к моменту вызова `Hydrate` `OnDiskDataSize` плейсхолдера не меньше размера файла
- **THEN** `CfHydratePlaceholder` не вызывается, задача завершена с `result=ok`
- **Verified-by**: pkg/cfprovider/hydrate_explicit_test.go::TestHydrateExplicitAlreadyHydrated

#### Scenario: Ранняя задача не наблюдает посадку

- **WHEN** требование «весь файл» обслужено с выданным до первого `TransferData` запросом гидратации
- **THEN** с постановки ранней задачи до её завершения счётчик `StandardInfoOf` хранилища равен нулю, замеры `wholeFileSettle` не выполнялись
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlyIssuedBeforeFirstTransfer [НОВЫЙ ТЕСТ]

#### Scenario: Задача отката наблюдает посадку

- **WHEN** запрос гидратации не выдан за срок ожидания и после ответа поставлена задача порядка линии
- **THEN** задача выполняет те же пять замеров с интервалом `wholeFileSettlePoll` и вызывает `Hydrate` на пятом замере без посадки
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlyFallbackAfterAnswer [НОВЫЙ ТЕСТ]

### Requirement: Исполнители явной гидратации по требованию весь файл не входят в пул FETCH

Задачи по требованию «весь файл» SHALL исполнять `wholeFileWorkers` горутин,
запускаемых вместе с пулом гидратации и останавливаемых тем же каналом
остановки.
Воркер FETCH_DATA SHALL NOT вызывать `Hydrate` и `CfHydratePlaceholder`: его
роль — постановка задачи и, для требования «весь файл», ожидание уведомления
исполнителя о выдаче запроса до первого `TransferData` с данными (см.
«Рукопожатие выдачи запроса гидратации»); замеры и вызов `Hydrate` SHALL
выполняться только исполнителем.
`Stop` провайдера SHALL останавливать исполнителей; исполнитель, находящийся в
`Hydrate`, SHALL NOT удерживать `Stop` дольше `stopWait`.

#### Scenario: Запуск и остановка

- **WHEN** пул гидратации запущен
- **THEN** запущены `wholeFileWorkers` горутин-исполнителей
- **AND** после `Stop` провайдера исполнители завершены
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileWorkersLifecycle

#### Scenario: Воркер не гидратирует

- **WHEN** требование обслужено при незапущенных исполнителях
- **THEN** `Hydrate` не вызван ни в горутине ответа, ни после возврата `serveFetchJob`, замеры задачи не начаты
- **AND** замеры и вызов `Hydrate` появляются только после запуска исполнителя
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileSchedulesExplicitHydration

#### Scenario: Исполнитель выдаёт запрос до первого TransferData

- **WHEN** требование обслужено при запущенных исполнителях и хранилище сообщает о выдаче запроса
- **THEN** уведомление о выдаче записано хранилищем раньше первого `TransferData` с данными, `Hydrate` вызван один раз горутиной-исполнителем
- **AND** ответ завершён до возврата `Hydrate` исполнителю
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlyIssuedBeforeFirstTransfer [НОВЫЙ ТЕСТ]

#### Scenario: Ожидание в горутине воркера без I/O

- **WHEN** требование обслужено с включённым ранним порядком при незавершённом `Hydrate` исполнителя
- **THEN** счётчики `StandardInfoOf` и `StatOf` хранилища не выросли, `Hydrate` вызван не горутиной ответа: ответ возвращён, пока хранилище держит вызов `Hydrate` заблокированным
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlyNoSyncIOInWorker [НОВЫЙ ТЕСТ]

### Requirement: Отмена и отказы задачи весь файл

Отмена CANCEL_FETCH_DATA заданий явной гидратации и ошибки чтения backend
SHALL завершать задачу после ответа (откат) и задачу продолжения ошибкой
`Hydrate`: провайдер SHALL писать одну Warn-запись `FETCH_WHOLE_FILE` с
`result=err` и снимать задачу с учёта.
Следующее требование того же `FileID` SHALL ставиться заново.
Ранняя задача с ошибкой `Hydrate` SHALL писать одну Warn-запись `result=err`,
проходить тот же хвост результата, что задача линии, и сниматься с учёта:
событие детектора AV-stall (`basis=whole-file-hydration-failed`) SHALL
появляться только при живом наблюдении (наблюдение ставится после успешного
ответа), отмена гидратации — без события; по коду отмены
(`avScanHydrateAbortCodes`) SHALL ставиться отметка «требование прервано», без
кода отмены — сниматься. Если отказ ранней задачи наступил раньше конца
успешного ответа, после ответа SHALL ставиться задача отката. Ответ требования
ранней задачей SHALL NOT меняться: `TransferData`, счётчики
`progress.hydrateDone`, `progress.hydrateFailed`, `SetInSyncState` и постановка
метки «битый» — как без задачи.

#### Scenario: Отмена или отказ во время гидратации

- **WHEN** `Hydrate` файла вернул ошибку
- **THEN** в логе ровно одна Warn-запись `FETCH_WHOLE_FILE` с `result=err` и текстом ошибки
- **AND** задача снята с учёта
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileHydrateErrorReleases

#### Scenario: Повторная постановка

- **WHEN** после ошибки `Hydrate` приходит новое требование того же файла
- **THEN** задача поставлена, `Hydrate` вызван повторно
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileHydrateErrorReleases

#### Scenario: Ответ требования не задет

- **WHEN** `Hydrate` завершился ошибкой
- **THEN** `TransferData` требования и счётчики `progress.hydrateDone`, `progress.hydrateFailed` равны значениям без задачи
- **AND** `SetInSyncState` и постановка метки «битый» не вызывались
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileHydrateErrorReleases
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlyBackendFailureMidAnswer [НОВЫЙ ТЕСТ]

#### Scenario: Отказ backend в середине ответа при выданном запросе

- **WHEN** запрос гидратации выдан, первая порция доставлена, чтение второй порции вернуло ошибку, и `Hydrate` ранней задачи вернул ошибку без кода отмены
- **THEN** ответ — код отказа на остаток `[off+delivered, off+len)` по действующему правилу, доставленная порция не перекрывается; ровно одна Warn-запись `FETCH_WHOLE_FILE … result=err` с `waited=0ms`; отметки «требование прервано» нет; записей `FETCH_AV_STALL` и счётчика событий детектора нет; задача снята с учёта
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlyBackendFailureMidAnswer [НОВЫЙ ТЕСТ]

#### Scenario: Отсутствующий объект в хранилище

- **WHEN** чужой процесс правит холодный плейсхолдер 8 МиБ, у которого объекта нет в хранилище, и запрос гидратации выдан
- **THEN** ответ — код отказа на всё задание (`FETCH_JOB … phase=failed status=0xc0000034`) за время меньше 1 секунды; одна Warn-запись `FETCH_WHOLE_FILE … result=err` и одна `HYDRATE_SUMMARY … result=err` на попытку; записей явной гидратации (`flags=0x2`) и `CANCEL_FETCH_DATA` по файлу нет; плейсхолдер без изменений (`OnDiskDataSize` равен 0); записей `FETCH_AV_STALL` нет
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.15 (G14) [СТЕНД-ГЕЙТ]

#### Scenario: Отказ платформы сразу после выдачи

- **WHEN** `CfHydratePlaceholder` ранней задачи вернул ошибку без кода отмены (в том числе `0x8007017C`) до конца успешного ответа
- **THEN** записана Warn-запись `result=err`, после ответа поставлена одна задача отката, доведённая до `result=ok` либо `result=skip`; записей `FETCH_AV_STALL` нет
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlyHydrateRejectAfterIssue [НОВЫЙ ТЕСТ]

#### Scenario: Отказ после ответа

- **WHEN** ответ требования завершён успешно, наблюдение детектора AV-stall живо, и ранняя задача завершила `Hydrate` ошибкой без кода отмены
- **THEN** Warn-запись `FETCH_WHOLE_FILE … result=err` и событие `FETCH_AV_STALL` с `basis=whole-file-hydration-failed` — как у задачи после ответа; тот же отказ до конца успешного ответа события не даёт
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlyFailedAfterAnswerEvent [НОВЫЙ ТЕСТ]

#### Scenario: Отмена после выдачи

- **WHEN** запрос выдан и заданию выставлен флаг отмены до доставки первой порции
- **THEN** ответ — `StatusCloudFileRequestCanceled` на всё задание без `TransferData` с данными; `Hydrate` ранней задачи вернул код отмены: Warn-запись `result=err`, Debug-запись `av-stall: whole-file hydration canceled, event suppressed`, отметка «требование прервано» поставлена (`event=armed`), событий `FETCH_AV_STALL` нет
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlyCancelAfterIssue [НОВЫЙ ТЕСТ]

#### Scenario: Файл удалён во время ответа

- **WHEN** запрос выдан, а `Hydrate` ранней задачи вернул ошибку без кода отмены (файл удалён или заменён)
- **THEN** Warn-запись `result=err`, отметка «требование прервано» снята, событий `FETCH_AV_STALL` нет, задача снята с учёта; точки снятия отметки по событиям (`clearWholeFileInterrupted`) не изменились
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlyFileGoneDuringAnswer [НОВЫЙ ТЕСТ]
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::3.9 (grep точек вызова)
- **AND WHEN** в стенд-сценарии S12p файл удаляется во время гидратации, а в delwatch — сразу после ответа
- **THEN** оба сценария PASS, записей `FETCH_AV_STALL` нет, плейсхолдер и реестр задач без залипшего состояния
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.15 (G14) [СТЕНД-ГЕЙТ]

### Requirement: Диагностика FETCH_WHOLE_FILE

На каждую задачу по требованию «весь файл» провайдер SHALL писать ровно одну запись
`FETCH_WHOLE_FILE fileID=<..> path=<..> size=<..> result=<skip|ok|err> waited=<ms> dur=<ms>`:
`skip` — Debug, `ok` — Info, `err` — Warn с `err=<текст>`.
Ранняя задача SHALL писать `waited=0ms` и `dur=` равным длительности `Hydrate`;
после ответа с выданным запросом вторая задача и вторая запись SHALL NOT
появляться. Ранний отказ с последующим откатом SHALL давать две записи: `err`
ранней задачи и результат задачи отката.
Задача, не поставленная из-за полной очереди после ответа, SHALL давать одну
Debug-запись `result=drop reason=queue-full`; отказ ранней постановки при полной
очереди SHALL записываться только как `FETCH_WHOLE_EARLY … event=declined
reason=queue-full`.
Новых маркеров `[progress]` SHALL NOT вводиться.

#### Scenario: Читатель посадил данные

- **WHEN** задача завершена как посаженная
- **THEN** в логе одна Debug-запись `FETCH_WHOLE_FILE` с `result=skip`, временем ожидания в `waited=` и `dur=0ms`
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileSettleReaderLanded
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileTextGolden

#### Scenario: Результат гидратации

- **WHEN** задача завершила `Hydrate`
- **THEN** в логе ровно одна запись: `result=ok` с длительностью `Hydrate` в `dur=` уровнем Info либо `result=err` с `err=` уровнем Warn
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileTextGolden
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileHydrateErrorReleases

#### Scenario: Очередь полна

- **WHEN** требование отвечает при заполненном канале `wholeFileCh`
- **THEN** в логе одна Debug-запись `FETCH_WHOLE_FILE` с `result=drop reason=queue-full`
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileQueueFullDrops
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlyQueueFullFallsBack [НОВЫЙ ТЕСТ]

#### Scenario: Одна строка на задачу

- **WHEN** файл дал десять требований, пока задача файла была в работе, и задача завершилась
- **THEN** в логе ровно одна запись `FETCH_WHOLE_FILE` этого файла
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileLogBounded

#### Scenario: Ранняя задача

- **WHEN** требование обслужено с выданным запросом и ранняя задача завершила `Hydrate` успехом
- **THEN** в логе ровно одна запись `FETCH_WHOLE_FILE … result=ok waited=0ms dur=<мс>` уровня Info и одна `HYDRATE_SUMMARY` с `result=ok` и `jobs=0`; вторая задача после ответа не ставится
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlySingleLinePerFile [НОВЫЙ ТЕСТ]

#### Scenario: Ранний отказ и откат

- **WHEN** ранняя задача отказала после выдачи и задача отката завершилась
- **THEN** в логе две записи `FETCH_WHOLE_FILE`: `result=err` (Warn, `waited=0ms`) и результат задачи отката
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlyHydrateRejectAfterIssue [НОВЫЙ ТЕСТ]

### Requirement: Требование весь файл не меняет прочие пути FETCH

Задания, не являющиеся требованием «весь файл», SHALL обслуживаться без
постановки задачи явной гидратации и без ожидания уведомления о выдаче запроса:
ranged-джобы чтения (ненулевой offset или длина меньше `FileSize`), задания
активных сессий явной гидратации, pin-гидрация, агрегация, полосы, backoff и
мгновенный отказ по метке «битый» — по действующим требованиям без изменений.
Исключение — только файл с отметкой «требование прервано» («Продолжение
прерванного требования весь файл»). Ожидание уведомления SHALL выполняться
только для требования «весь файл» вне сессии, без метки «битый» и без отмены;
требование файла, у которого в работе задача иного рода (откат, продолжение)
либо задача с иным `FileSize`, SHALL обслуживаться по порядку линии без
ожидания. Ответ требования «весь файл» SHALL формироваться теми же правилами,
что и до требования.

#### Scenario: Ленивое чтение

- **WHEN** задание имеет `RequiredOffset` 0, `RequiredLength` 65536, `FileSize` 1073741824 и обслуживается успешно
- **THEN** задание отвечено данными, `Hydrate` не вызывался, в `wholeFileCh` ничего не поступало
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileRangedReadUnchanged
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeNotTriggered

#### Scenario: Чтение хвоста файла

- **WHEN** задание имеет `RequiredOffset` 65536 и `RequiredLength`, равную остатку файла до конца
- **THEN** задание отвечено данными, `Hydrate` не вызывался
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileRangedReadUnchanged

#### Scenario: Последовательное чтение без отображения

- **WHEN** чужой процесс открывает холодный плейсхолдер с `FILE_FLAG_SEQUENTIAL_SCAN` и читает 64 КиБ через ReadFile
- **THEN** чтение завершается не дольше 1 с, задание «весь файл» не возникает, `OnDiskDataSize` остаётся 0
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.12 (G11) [СТЕНД-ГЕЙТ]

#### Scenario: Рабочее отображение

- **WHEN** чужой процесс отображает холодные плейсхолдеры 16 МиБ и 256 МиБ секцией с обычными флагами
- **THEN** операция завершается без ошибки не дольше базы с запасом 1 с (16 МиБ — не дольше 2,5 с, 256 МиБ — не дольше 27 с), в логе одна запись `FETCH_WHOLE_FILE` с `result=ok` и одна `HYDRATE_SUMMARY` с `jobs=0` и `result=ok` на файл, записей `FETCH_AV_STALL` нет
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.13 (G12) [СТЕНД-ГЕЙТ]

#### Scenario: Исключение — файл с отметкой

- **WHEN** у файла F стоит живая отметка «требование прервано» и неявное ranged-задание F вне сессии отвечено успешно
- **THEN** поставлена задача «весь файл» по требованию «Продолжение прерванного требования весь файл»
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeTriggeredByRangedAnswer

#### Scenario: Вне области действия ранней задачи

- **WHEN** требование приходит в активной сессии явной гидратации, с флагом explicit, с меткой «битый» или отменено до начала обслуживания
- **THEN** ранняя задача не ставится, уведомления не ждут, ответ возвращён без продвижения часов, записей `FETCH_WHOLE_EARLY` нет
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlyNotStartedOutsideScope [НОВЫЙ ТЕСТ]

#### Scenario: Файл занят задачей иного рода

- **WHEN** у файла F в работе задача продолжения либо задача отката, либо задача с иным `FileSize`, и приходит требование «весь файл» файла F
- **THEN** требование отвечено без ожидания уведомления, новая ранняя задача не ставится, в логе Debug-запись `FETCH_WHOLE_EARLY … event=declined reason=inflight` либо `reason=size-mismatch`
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlyInflightOtherTaskNoWait [НОВЫЙ ТЕСТ]

#### Scenario: Существующие тесты

- **WHEN** выполнены `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/`
- **THEN** тесты монолитного, порционного, сессионного и диагностического путей зелёные; ожидания тестов порядка линии (харнесс `newFetchTestProvider` — ранний порядок выключен нулевым ожиданием) не изменились
- **AND** правки существующих тестовых файлов ограничены строкой харнесса в `fetch_test.go`, новыми тестами и комментариями
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::3.4

### Requirement: Уход потребителя не прерывает явную гидратацию требования

Явная джоба файла с задачей «весь файл» в работе и возрастом меньше предела
удержания SHALL доставляться до конца несмотря на отмену: ответа отменой между
порциями нет, терминал — как у неотменённой джобы, Debug-запись
`event=cancel-held` одна на джобу. По достижении предела, без задачи файла, для
неявной джобы и в сборке `nowholefile` отмена SHALL отвечаться немедленно по
действующему правилу.
Правило SHALL действовать для явных джоб задачи после ответа (откат) и задачи
продолжения; на пути, где запрос гидратации выдан до первого `TransferData`,
платформа явных заданий по требованию не выпускает — удержание на этом пути не
возникает.

#### Scenario: Отмена удержана

- **WHEN** у файла F в работе задача «весь файл», явной джобе F возраста 3 секунды выставлен флаг отмены после доставки 8 МиБ из 44,7 МиБ
- **THEN** на следующей границе порций джоба продолжает чтение и доставку до полного покрытия и завершается успешно без ответа отмены; в логе одна Debug-запись `FETCH_WHOLE_RESUME fileID=<F> size=<размер> event=cancel-held off=<off> len=<len> delivered=8388608`, записи `FETCH_CANCEL` по джобе нет
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileCancelHeldForWholeFileTask

#### Scenario: Предел возраста

- **WHEN** возраст отменённой явной джобы файла F с задачей «весь файл» достиг предела удержания (50 секунд — таймаут фильтра минус запас)
- **THEN** джоба ответлена `StatusCloudFileRequestCanceled` на остаток по действующему правилу, записи `event=cancel-held` нет
- **AND WHEN** отмена пришла джобе возраста не меньше 60 секунд (таймаут фильтра)
- **THEN** удержания нет
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileCancelHeldDeadline
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestWholeFileCancelHold

#### Scenario: Отмена не удерживается

- **WHEN** флаг отмены выставлен явной джобе файла F без задачи «весь файл», либо неявной джобе файла с задачей «весь файл», либо джобе с нулевым `FileID` или нулевым моментом постановки
- **THEN** отмена отвечена `StatusCloudFileRequestCanceled` немедленно, записей `event=cancel-held` нет
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileCancelNotHeldWithoutTask

#### Scenario: Сборка без гидратации требования

- **WHEN** в сборке с тегом `nowholefile` явной джобе выставлен флаг отмены
- **THEN** отмена отвечена немедленно, записей `event=cancel-held` и `FETCH_WHOLE_RESUME` нет
- **Verified-by**: pkg/cfprovider/fetch_wholefile_off_test.go::TestFetchWholeFileCancelNotHeldByBuildTag

#### Scenario: Правка после ухода потребителя в порядке до ответа

- **WHEN** в стенд-сценарии W5k редактор убит через 12 секунд после начала правки холодного плейсхолдера 256 МиБ
- **THEN** записей `event=cancel-held`, `event=armed`, `event=trigger` и `FETCH_AV_STALL` по файлу нет; первое требование завершено `phase=completed`, в первом эпизоде одна запись `FETCH_WHOLE_FILE` с `result=ok`; Flush повторной правки — не дольше 1 секунды без ошибки, `allocEnd` равен 256 МиБ
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.9 (G8) [СТЕНД-ГЕЙТ]

#### Scenario: Регрессии удержания и продолжения

- **WHEN** выполнены гейты продолжения и F1 (`gates-wholefile2.ps1 -Only W2c,W7c,W8s1,W8s2,W9,W3r`, s11, s12, головы W5kaM/W5kaL/W5kaR) на прод-сборке с change
- **THEN** сценарии, не построенные на отмене неявного требования по уходу потребителя, дают исходы линии; `FETCH_AV_STALL` появляется только по настоящим парам S12; сценарии на отмене по уходу потребителя отмечены как невоспроизводимые в порядке «до ответа»
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.14 (G13) [СТЕНД-ГЕЙТ]

## ADDED Requirements

### Requirement: Запрос гидратации требования весь файл предшествует первому TransferData

Для задания-требования «весь файл» вне сессии явной гидратации, без метки
«битый», без отмены и с ненулевым `FileID` провайдер SHALL поставить раннюю
задачу файла до начала чтения backend, и запрос `CfHydratePlaceholder` на
диапазон файла SHALL быть выдан до первого `TransferData` с данными этого
задания. Чтение backend SHALL идти параллельно постановке задачи и выдаче
запроса; из пути ответа SHALL задерживаться только первый `TransferData` с
данными — монолитный ответ, первый ответ агрегатора либо первая порция.
Последующие порции SHALL передаваться без ожидания задачи. Запрос SHALL
выдаваться горутиной-исполнителем вне пула FETCH. Ответ SHALL формироваться
прежними правилами; `RestartHydration` SHALL NOT вызываться.

#### Scenario: Порционный ответ

- **WHEN** требование 24 МиБ (три порции `hydrationPortion`) обслужено при запущенных исполнителях
- **THEN** уведомление о выдаче записано раньше первого `TransferData`; порций доставлено три, данные байт-в-байт равны backend; вторая и третья порции доставлены без продвижения часов; `RestartHydration` не вызывался
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlyIssuedBeforeFirstTransfer [НОВЫЙ ТЕСТ]

#### Scenario: Монолитный ответ

- **WHEN** требование 1 МиБ (не больше `hydrationPortion`) обслужено при запущенных исполнителях
- **THEN** уведомление о выдаче записано раньше единственного `TransferData` с данными, данные байт-в-байт равны backend
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlyIssuedBeforeFirstTransfer [НОВЫЙ ТЕСТ]

#### Scenario: Ответ агрегатора

- **WHEN** агрегатор включён и требование короче `fetchBlock` отвечено из окна агрегации
- **THEN** ожидание уведомления стоит перед возвратом ответа агрегатора, до единственного `TransferData`
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::3.9 (grep точек ожидания)

#### Scenario: Отмена до выдачи

- **WHEN** заданию выставлен флаг отмены, пока путь ответа ждёт уведомления, и запрос не выдан
- **THEN** ответ — `StatusCloudFileRequestCanceled` на всё задание без `TransferData` с данными; ранняя задача отозвана и `Hydrate` не вызвана
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlyCancelBeforeIssue [НОВЫЙ ТЕСТ]

#### Scenario: Правка холодного файла

- **WHEN** чужой процесс правит холодный плейсхолдер 256 МиБ на прод-сборке
- **THEN** правка сохранена, содержимое совпадает с backend (SHA256), Flush не дольше 25 секунд, в verbose-журнале serve одно требование `flags=0x0`, ни одной записи `FETCH_JOB` с `explicit=1`, `HYDRATE_SUMMARY … jobs=0 result=ok` и 64 `GET chunks/…` по файлу
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.5 (G4) [СТЕНД-ГЕЙТ]

#### Scenario: Открытие с последовательным доступом

- **WHEN** чужой процесс открывает холодный плейсхолдер 64 МиБ с `FILE_FLAG_SEQUENTIAL_SCAN` и создаёт для него секцию
- **THEN** операция завершается без ошибки не дольше 7 секунд, `OnDiskDataSize` равен размеру файла, в логе serve `FETCH_WHOLE_FILE` с `result=ok` и нет записей `FETCH_CANCEL` по файлу
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.12 (G11) [СТЕНД-ГЕЙТ]

### Requirement: Рукопожатие выдачи запроса гидратации

Запрос SHALL считаться выданным в момент входа исполнителя в вызов
`CfHydratePlaceholder` поддиапазона, начинающегося в нуле; уведомление SHALL
ставиться последней инструкцией перед вызовом платформы и только горутиной
исполнителя. Путь ответа SHALL ждать уведомления не дольше
`DefaultWholeFileIssueWait` (2 секунды) и после уведомления ещё
`wholeFileIssueGrace` (50 мс); ожидание SHALL выполняться ожиданием канала
рукопожатия и таймера, без запросов состояния и без I/O, один раз на
выполнение задания. По истечении срока без уведомления, при завершении задачи
без выдачи либо при отмене контекста задания провайдер SHALL отозвать раннюю
задачу и продолжить ответ без ожидания. Отзыв SHALL быть атомарен с отметкой
выдачи: состояния «выдан» и «отозван» SHALL NOT наблюдаться вместе у одной
задачи. Отозванная задача SHALL NOT вызывать `CfHydratePlaceholder`: исполнитель,
находящийся в `Hydrate` в момент отзыва, получает отказ перед вызовом без записи
`HYDRATE_SUMMARY`. Поддиапазоны веера, кроме начинающегося в нуле, SHALL входить
в вызов после входа первого; при отказе первого они вызова SHALL NOT делать.

#### Scenario: Уведомление предшествует вызову платформы

- **WHEN** хранилище выполняет `HydrateIssued` и поддиапазон с нулевым смещением доходит до вызова гидратации
- **THEN** уведомление вызвано один раз и до входа в вызов; поддиапазоны с иным смещением уведомления не вызывают
- **AND WHEN** файл уже гидратирован либо размер плейсхолдера не измерен
- **THEN** уведомление не вызвано, `CfHydratePlaceholder` не вызывался, `HYDRATE_SUMMARY` с `jobs=0`
- **Verified-by**: pkg/cfprovider/hydrate_explicit_test.go::TestHydrateIssuedSignalsBeforePlaceholderCall [НОВЫЙ ТЕСТ]

#### Scenario: Состояния рукопожатия

- **WHEN** выполнены переходы: выдача, затем успех; завершение с ошибкой без выдачи; отзыв, затем попытка выдачи; таймаут при состоявшейся выдаче; повторные вызовы `finish`, `tryIssue` и `claim`
- **THEN** канал рукопожатия закрыт ровно один раз при первом переходе из ожидания; `tryIssue` после отзыва возвращает `errWholeFileWithdrawn`, `claim` после выдачи возвращает истину и отзыва не делает; `outcome` сообщает `issued` только после выдачи, `err` — только после завершения задачи, повторные вызовы состояние не меняют
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestWholeFileEarlyHandshakeTransitions [НОВЫЙ ТЕСТ]

#### Scenario: Истёк срок ожидания

- **WHEN** исполнители не запущены и путь ответа ждёт уведомление дольше `DefaultWholeFileIssueWait`
- **THEN** ответ продолжен, первая порция прочитана из backend до истечения срока (чтение шло параллельно), Info-запись `FETCH_WHOLE_EARLY fileID=<F> path=<путь> size=<размер> event=timeout waited=2000ms`, ранняя задача отозвана и снята с реестра
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlyWaitTimeoutFallsBack [НОВЫЙ ТЕСТ]

#### Scenario: Задача завершилась без выдачи

- **WHEN** хранилище завершило `HydrateIssued` успехом, не вызвав уведомление (файл уже гидратирован)
- **THEN** путь ответа продолжен сразу, без продвижения часов; Debug-запись `event=done`; после ответа поставлена задача порядка линии
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlyDoneWithoutIssue [НОВЫЙ ТЕСТ]

#### Scenario: Остановка во время ожидания

- **WHEN** контекст задания отменён, пока путь ответа ждёт уведомления
- **THEN** ожидание прервано, ранняя задача отозвана, `Stop` провайдера завершился в пределах `stopWait`, `Hydrate` после остановки не вызван
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlyStopDuringWait [НОВЫЙ ТЕСТ]

#### Scenario: Запас после уведомления

- **WHEN** уведомление получено
- **THEN** первый `TransferData` с данными передан не раньше истечения `wholeFileIssueGrace` на часах провайдера
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlyIssuedBeforeFirstTransfer [НОВЫЙ ТЕСТ]

#### Scenario: Отзыв до вызова платформы

- **WHEN** исполнитель взял раннюю задачу после отзыва либо находился в `Hydrate` до вызова платформы, когда путь ответа отозвал задачу
- **THEN** `CfHydratePlaceholder` не вызывался, `HYDRATE_SUMMARY` не записана, запись рукопожатия снята с реестра, Debug-запись `FETCH_WHOLE_EARLY … event=withdrawn`; после успешного ответа поставлена задача отката
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlyFallbackAfterAnswer [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/hydrate_explicit_test.go::TestHydrateIssuedWithdrawnSkipsPlatformCall [НОВЫЙ ТЕСТ]

#### Scenario: Порядок поддиапазонов веера

- **WHEN** `HydrateIssued` выполнен для файла с веером из нескольких поддиапазонов и хранилище задерживает поддиапазон с нулевым смещением
- **THEN** до входа первого поддиапазона в вызов ни один другой поддиапазон в вызов не входит; после входа — входят все
- **AND WHEN** первый поддиапазон отказал до входа в вызов
- **THEN** остальные поддиапазоны вызова не делают, `HydrateIssued` вернул ошибку первого
- **Verified-by**: pkg/cfprovider/hydrate_explicit_test.go::TestHydrateIssuedSiblingRangesWaitForFirst [НОВЫЙ ТЕСТ]

### Requirement: Откат к задаче после ответа

Когда запрос не выдан к моменту первого `TransferData` (истёк срок ожидания,
очередь задач полна, путь не раскрыт, файл занят задачей иного рода, сборка
`nowholefile`, задание отменено до выдачи) либо ранняя гидратация завершилась
ошибкой до конца успешного ответа, провайдер SHALL после успешного ответа
поставить задачу порядка линии: наблюдение посадки, затем `Hydrate`; правила
постановки, дедупликации, полной очереди и записи `result=drop` — как до
изменения. Отозванная ранняя задача SHALL NOT вызывать `Hydrate`.

#### Scenario: Откат после истечения срока

- **WHEN** срок ожидания истёк и требование отвечено успешно
- **THEN** после ответа в `wholeFileCh` одна задача порядка линии; исполнитель, взявший отозванную раннюю задачу позже, `Hydrate` не вызывает; запись отозванной ранней задачи снята с реестра отзывом; позднее завершение отозванной задачи не снимает запись задачи отката; задача отката доходит до `Hydrate` по правилам наблюдения
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlyFallbackAfterAnswer [НОВЫЙ ТЕСТ]

#### Scenario: Очередь полна

- **WHEN** канал `wholeFileCh` содержит `wholeFileQueueCap` задач и приходит требование
- **THEN** ранняя задача не ставится, ответ возвращён без ожидания и без блокировки, Debug-запись `FETCH_WHOLE_EARLY … event=declined reason=queue-full`, задача файла не числится в работе; после ответа порядок линии даёт Debug-запись `FETCH_WHOLE_FILE … result=drop reason=queue-full`
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlyQueueFullFallsBack [НОВЫЙ ТЕСТ]

#### Scenario: Сборка без гидратации требования

- **WHEN** требование «весь файл» обслуживается в сборке с тегом `nowholefile`
- **THEN** ранняя задача не ставится и уведомления не ждут независимо от значения срока ожидания, записей `FETCH_WHOLE_EARLY` нет, после ответа — Debug-запись `FETCH_WHOLE_FILE … result=drop reason=disabled-by-build-tag`
- **Verified-by**: pkg/cfprovider/fetch_wholefile_off_test.go::TestFetchWholeFileEarlyDisabledByBuildTag [НОВЫЙ ТЕСТ]

#### Scenario: Постановка после ответа — только откат

- **WHEN** срок ожидания равен нулю (сборка харнесса тестов порядка линии) и требование отвечено успешно
- **THEN** после успешного ответа ставится ровно одна задача порядка линии, `Hydrate` до ответа не вызван — как до изменения
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileSchedulesExplicitHydration

### Requirement: Одно чтение backend на требование весь файл

При выданном до первого `TransferData` запросе гидратации данные ответа
SHALL читаться из backend один раз на байт: за правку холодного файла число
`GET chunks/…` по файлу в verbose-журнале SHALL равняться числу блоков
`fetchBlock` (для 1 ГиБ — не больше числа блоков плюс 2), явных заданий
гидратации по требованию SHALL не быть, `HYDRATE_SUMMARY` задачи SHALL нести
`jobs=0`.

#### Scenario: Правка 64 МиБ

- **WHEN** чужой процесс правит холодный плейсхолдер 64 МиБ
- **THEN** 16 `GET chunks/…` по файлу, Flush не дольше 6 секунд, содержимое совпадает с backend
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.3 (G2) [СТЕНД-ГЕЙТ]

#### Scenario: Правка 256 МиБ

- **WHEN** чужой процесс правит холодный плейсхолдер 256 МиБ
- **THEN** 64 `GET chunks/…` по файлу, Flush не дольше 25 секунд, `HYDRATE_SUMMARY … jobs=0 result=ok`
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.5 (G4) [СТЕНД-ГЕЙТ]

#### Scenario: Правка 512 МиБ

- **WHEN** чужой процесс правит холодный плейсхолдер 512 МиБ
- **THEN** 128 `GET chunks/…` по файлу, Flush не дольше 55 секунд, первая попытка без ошибки
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.6 (G5) [СТЕНД-ГЕЙТ]

#### Scenario: Правка 1 ГиБ

- **WHEN** чужой процесс правит холодный плейсхолдер 1 ГиБ
- **THEN** не больше 258 `GET chunks/…` по файлу (256 блоков), Flush не дольше 100 секунд, первая попытка без ошибки
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.7 (G6) [СТЕНД-ГЕЙТ]

#### Scenario: Отображение 1 ГиБ

- **WHEN** чужой процесс открывает холодный плейсхолдер 1 ГиБ с `FILE_FLAG_SEQUENTIAL_SCAN` и создаёт для него секцию
- **THEN** операция завершается без ошибки не дольше 135 секунд, `OnDiskDataSize` после равен 1 ГиБ, не больше 258 `GET chunks/…` по файлу
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.8 (G7) [СТЕНД-ГЕЙТ]

#### Scenario: Серия правок

- **WHEN** чужой процесс выполняет 100 правок холодных плейсхолдеров 1 МиБ подряд
- **THEN** все правки без ошибки, 100 файлов гидратированы, по одной записи `FETCH_WHOLE_FILE … result=ok` на файл, максимальный Flush не дольше 1,2 секунды
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.11 (G10) [СТЕНД-ГЕЙТ]

#### Scenario: Рукопожатие без откатов

- **WHEN** выполнены все шаги гейтов в verbose-режиме
- **THEN** для каждого требования `event=issued` с `waited` не больше 1000 мс, записей `event=timeout` и `event=declined` нет, каждая `HYDRATE_SUMMARY` по требованию несёт `jobs=0`
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.16 (G15) [СТЕНД-ГЕЙТ]

### Requirement: Посадка данных ответа требованием весь файл

Данные ответа требования SHALL оказываться на диске во время ответа:
`OnDiskDataSize` SHALL достичь `FileSize` к моменту возврата `Hydrate`, файл —
совпадать с backend. На файл SHALL быть ровно одна запись `FETCH_WHOLE_FILE …
result=ok` и одна `HYDRATE_SUMMARY … result=ok` с `jobs=0`; память serve сверх
линии SHALL NOT удерживаться.

#### Scenario: Содержимое совпадает

- **WHEN** чужой процесс правит холодные плейсхолдеры 48, 96, 128, 160 МиБ и 64 МиБ
- **THEN** Flush не дольше 5,5 / 10,5 / 14,5 / 17 / 6 секунд соответственно, содержимое каждого файла совпадает с backend (SHA256)
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.4 (G3) [СТЕНД-ГЕЙТ]
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.3 (G2) [СТЕНД-ГЕЙТ]

#### Scenario: Чтение файла целиком

- **WHEN** чужой процесс читает холодный плейсхолдер 1 МиБ целиком одним ReadFile с `FILE_FLAG_SEQUENTIAL_SCAN`
- **THEN** чтение завершается не дольше 2 секунд без ошибки, после ответа файл гидратирован (`FETCH_WHOLE_FILE` с `result=ok`)
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.12 (G11) [СТЕНД-ГЕЙТ]

#### Scenario: Одна строка на файл

- **WHEN** требование отвечено успешно, а ранняя задача завершилась до конца ответа либо после него
- **THEN** задача после ответа не ставится, в логе одна запись `FETCH_WHOLE_FILE` и один вызов `Hydrate`
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlySingleLinePerFile [НОВЫЙ ТЕСТ]

#### Scenario: Память

- **WHEN** на прод-сборке выполнена правка холодного 256 МиБ с замером памяти serve
- **THEN** плато private bytes после правки не выше базы линии (прирост не больше 463 МиБ — пик линии A3), после следующей сборки мусора — не выше базы плюс 10 %
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.17 (G16) [СТЕНД-ГЕЙТ]

### Requirement: Уход потребителя не останавливает гидратацию требования весь файл

После выдачи запроса гидратация, начатая требованием «весь файл», SHALL
доводиться до конца независимо от закрытия потребителем файла: провайдер SHALL
NOT отзывать раннюю задачу и SHALL NOT прерывать ответ из-за ухода
потребителя, задача SHALL оставаться в работе до возврата `Hydrate`. Файл SHALL
быть гидратирован полностью; повторное открытие или правка файла SHALL
обходиться без чтения backend. (Решение владельца от 20.12: принять.)

#### Scenario: Задача живёт до конца гидратации

- **WHEN** требование отвечено успешно, а `Hydrate` ранней задачи ещё не вернулся
- **THEN** задача числится в работе, записей `FETCH_WHOLE_FILE`, `event=timeout` и `event=withdrawn` нет; после возврата `Hydrate` успехом — одна запись `result=ok` с `waited=0ms`, задача снята с учёта
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlyTaskOutlivesAnswer [НОВЫЙ ТЕСТ]

#### Scenario: Уход потребителя на 256 МиБ

- **WHEN** в стенд-сценарии W5k редактор убит через 12 секунд после начала правки холодного плейсхолдера 256 МиБ (`alloc` 128 МиБ)
- **THEN** `CANCEL_FETCH_DATA` по файлу нет, требование доведено до `phase=completed` не дольше чем за 25 секунд, `alloc` достигает 256 МиБ, одна запись `FETCH_WHOLE_FILE … result=ok`, 64 `GET chunks/…` по файлу, повторная правка сразу — Flush не дольше 1 секунды
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.9 (G8) [СТЕНД-ГЕЙТ]

#### Scenario: Уход потребителя на 1 ГиБ

- **WHEN** в стенд-сценарии W5k редактор убит через 12 секунд после начала правки холодного плейсхолдера 1 ГиБ
- **THEN** требование доведено до `phase=completed` не дольше чем за 100 секунд от старта, `alloc` достигает 1 ГиБ, одна запись `FETCH_WHOLE_FILE … result=ok`, повторная правка сразу — Flush не дольше 1 секунды
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.10 (G9) [СТЕНД-ГЕЙТ]

### Requirement: Повторное требование файла с задачей в работе

Повторное требование того же `FileID` и `FileSize` при живой ранней задаче
SHALL разделять её рукопожатие: новая задача SHALL NOT ставиться, `Hydrate`
SHALL быть вызван один раз, запись `FETCH_WHOLE_FILE` — одна; ответ повторного
требования SHALL ждать выдачи того же запроса.

#### Scenario: Дедупликация

- **WHEN** файл дал десять требований, пока ранняя задача файла в работе
- **THEN** поставлена одна задача, `Hydrate` вызван один раз, девять Debug-записей `FETCH_WHOLE_EARLY … event=dedup`, одна запись `FETCH_WHOLE_FILE`
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlyDedup [НОВЫЙ ТЕСТ]

#### Scenario: Одновременные требования

- **WHEN** шесть требований одного файла обслуживаются одновременно
- **THEN** все ответы байт-в-байт равны backend, задача одна, `Hydrate` один, после задач реестр пуст; `-race` без DATA_RACE
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestFetchWholeFileEarlyConcurrentRequirements [НОВЫЙ ТЕСТ]

### Requirement: Диагностика FETCH_WHOLE_EARLY

Провайдер SHALL писать по одной записи
`FETCH_WHOLE_EARLY fileID=<..> path=<..> size=<..> event=<issued|timeout|done|stopped|dedup|declined|withdrawn> waited=<ms>`
на событие рукопожатия: `timeout` — уровнем Info, прочие — Debug; для
`declined` запись SHALL нести `reason=<queue-full|inflight|size-mismatch>`; для
`declined` и `dedup` ключ `waited` SHALL отсутствовать; `withdrawn` исполнителя
(задача отозвана до вызова платформы) — без ключа, `withdrawn` ожидающего
требования (канал закрыт отзывом другого ждущего) — с `waited=<ms>`. Отказ
ранней постановки по тегу сборки `nowholefile`, при выключенном сроке ожидания
и при нераскрытом пути SHALL NOT записываться.

#### Scenario: Тексты записей

- **WHEN** выполнены выдача, истечение срока, завершение без выдачи, остановка во время ожидания, дедупликация, отказ постановки, отзыв исполнителем и отзыв, увиденный ожидающим требованием
- **THEN** записи дословно: `FETCH_WHOLE_EARLY fileID=7 path=<путь> size=1048576 event=issued waited=3ms`, `… event=timeout waited=2000ms` (Info), `… event=done waited=12ms`, `… event=stopped waited=5ms`, `… event=dedup`, `… event=declined reason=queue-full`, `… event=withdrawn`, `… event=withdrawn waited=7ms`; все, кроме `timeout`, уровня Debug
- **Verified-by**: pkg/cfprovider/fetch_wholefile_early_test.go::TestWholeFileEarlyText [НОВЫЙ ТЕСТ]

## REMOVED Requirements

### Requirement: Явная гидратация по требованию весь файл ставится после ответа

**Reason**: двойное чтение объекта — следствие порядка «ответ, затем запрос
гидратации»: пока запрос не выдан, платформа данные ответа не держит и после
ответа читает файл явными заданиями. Стенд-эксперимент X-A (design.md
«Стенд-эксперименты», 20.12) показал, что при запросе, выданном до первого
`TransferData`, платформа сажает данные самого ответа, явных заданий нет, GET
равно числу блоков. Порядок заменён требованиями «Запрос гидратации требования
весь файл предшествует первому TransferData» и «Откат к задаче после ответа».

**Migration**: сценарии «Правка холодного файла», «Открытие с
последовательным доступом», «Правка крупного холодного файла», «Потоковое
чтение файла целиком» переходят в новые требования со стенд-гейтами tasks.md
группы 4; «Дедупликация» — в «Повторное требование файла с задачей в работе»;
«Вне области действия» и «Очередь полна» — в «Откат к задаче после ответа»;
«Нет синхронного I/O на пути ответа» — в «Рукопожатие выдачи запроса
гидратации». Постановка после ответа остаётся в коде как откат и проверяется
тестами порядка линии (`TestFetchWholeFileSchedulesExplicitHydration`,
`TestFetchWholeFileSingleFlight`, `TestFetchWholeFileNotScheduledOutsideScope`,
`TestFetchWholeFileQueueFullDrops`, `TestFetchWholeFileNoSyncIOOnAnswerPath`).
