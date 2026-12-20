## ADDED Requirements

### Requirement: Требование весь файл распознаётся по размеру файла колбэка

Требованием «весь файл» SHALL считаться задание FETCH_DATA, у которого
`RequiredOffset` равен 0, `RequiredLength` равен `FileSize`, `FileSize` не меньше
`wholeFileFloor` и флаг `CallbackFetchDataFlagExplicitHydration` не установлен.
`FileSize` SHALL копироваться thunk'ом FETCH_DATA из `CF_CALLBACK_INFO.FileSize`
в `FetchDataJob.FileSize`.
Классификация SHALL NOT зависеть от инициатора (`ConnectionKey`).
Верхнего потолка размера файла SHALL NOT быть.

#### Scenario: Размер файла копируется в задание

- **WHEN** thunk FETCH_DATA получает `CF_CALLBACK_INFO` с `FileSize` 4194304
- **THEN** в переданном диспетчеру `FetchDataJob` поле `FileSize` равно 4194304
- **AND** при `FileSize` 0 в `CF_CALLBACK_INFO` поле `FileSize` задания равно 0
- **Verified-by**: pkg/cfapi/callbacks_test.go::TestFetchDataCallbackCopiesFileSize [НОВЫЙ ТЕСТ]

#### Scenario: Геометрия требования

- **WHEN** задание имеет `RequiredOffset` 0, `RequiredLength` 4194304, `FileSize` 4194304 и `Flags` 0
- **THEN** `wholeFileRequirement` для него истинно
- **AND** оно ложно при `RequiredOffset` 65536, при `RequiredLength` 4096, при `FileSize` 4194305 и при флаге `CallbackFetchDataFlagExplicitHydration`
- **AND** оно истинно при `FileSize` и `RequiredLength` 1099511627776 — верхнего потолка размера нет
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestWholeFileRequirement [НОВЫЙ ТЕСТ]

#### Scenario: Инициатор не влияет

- **WHEN** два задания с одинаковой геометрией требования отличаются только `ConnectionKey`
- **THEN** результат `wholeFileRequirement` для них одинаков
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestWholeFileRequirementInitiatorIgnored [НОВЫЙ ТЕСТ]

### Requirement: Явная гидратация по требованию весь файл ставится после ответа

После успешного ответа на требование «весь файл» (вне сессии явной гидратации,
без метки «битый», без отмены) провайдер SHALL поставить задачу явной гидратации
файла: неблокирующе и не более одной задачи на `FileID` одновременно.
Задачу SHALL исполнять горутина-исполнитель: наблюдение посадки данных (см.
«Задача весь файл ждёт посадки данных читателем»), затем `Hydrate` хранилища.
Очередь задач SHALL быть ограничена `wholeFileQueueCap`; переполнение — отказ
постановки.

#### Scenario: Правка холодного файла

- **WHEN** задание-требование файла F (`RequiredLength` равно `FileSize`) вне сессии и без метки «битый» обслужено успешно
- **THEN** ответ фильтру сформирован прежними правилами (ровно один `TransferData` либо порции), `RestartHydration` не вызывался
- **AND** после ответа в очередь `wholeFileCh` поступила ровно одна задача с `FileID` и путём файла
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileSchedulesExplicitHydration [НОВЫЙ ТЕСТ]

#### Scenario: Открытие с последовательным доступом

- **WHEN** чужой процесс открывает холодный плейсхолдер 16 МиБ с `FILE_FLAG_SEQUENTIAL_SCAN` и создаёт для него секцию
- **THEN** операция завершается без ошибки не дольше порога `max(10 с, размер файла / 1.6 МиБ/с)`, `OnDiskDataSize` равен размеру файла, в логе serve есть `FETCH_WHOLE_FILE` с `result=ok` и нет записей `FETCH_CANCEL` по файлу
- **Verified-by**: openspec/changes/fix-cfapi-write-cold-placeholder/tasks.md::4.7 (W7) [СТЕНД-ГЕЙТ]

#### Scenario: Правка крупного холодного файла

- **WHEN** чужой процесс правит холодный плейсхолдер 256 МиБ
- **THEN** правка сохранена: либо первая попытка завершается без ошибки в пределах порога `max(10 с, размер файла / 1.6 МиБ/с)`, либо первая попытка завершается ошибкой платформенного таймаута, файл гидратирован движком и повторная правка успешна
- **Verified-by**: openspec/changes/fix-cfapi-write-cold-placeholder/tasks.md::4.2 (W2) [СТЕНД-ГЕЙТ]

#### Scenario: Потоковое чтение файла целиком

- **WHEN** чужой процесс читает холодный плейсхолдер 1 МиБ целиком одним ReadFile с `FILE_FLAG_SEQUENTIAL_SCAN`
- **THEN** чтение завершается без ожидания гидратации не дольше 2 с, после ответа файл гидратирован движком (`FETCH_WHOLE_FILE` с `result=ok`)
- **Verified-by**: openspec/changes/fix-cfapi-write-cold-placeholder/tasks.md::4.8 (W8) [СТЕНД-ГЕЙТ]

#### Scenario: Дедупликация

- **WHEN** второе требование того же файла отвечено, пока задача файла находится в работе или в очереди
- **THEN** новая задача не ставится, `Hydrate` вызван один раз
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileSingleFlight [НОВЫЙ ТЕСТ]

#### Scenario: Вне области действия

- **WHEN** требование приходит в активной сессии явной гидратации, с флагом explicit, с меткой «битый» или отменено, либо ответ на него не успешен
- **THEN** задача не ставится
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileNotScheduledOutsideScope [НОВЫЙ ТЕСТ]

#### Scenario: Нет синхронного I/O на пути ответа

- **WHEN** требование обслуживается
- **THEN** до возврата `serveFetchJob` счётчики `StandardInfoOf`, `StatOf` и `Hydrate` хранилища не выросли
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileNoSyncIOOnAnswerPath [НОВЫЙ ТЕСТ]

#### Scenario: Очередь полна

- **WHEN** канал `wholeFileCh` содержит `wholeFileQueueCap` задач и приходит новое требование
- **THEN** задача не ставится, ответ задания возвращён без блокировки, задача файла не числится в работе
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileQueueFullDrops [НОВЫЙ ТЕСТ]

### Requirement: Задача весь файл ждёт посадки данных читателем

Задача SHALL читать `OnDiskDataSize` плейсхолдера с интервалом
`wholeFileSettlePoll` (250 мс) до пяти замеров — не дольше 1,25 с
(`wholeFileSettleMax` — накопленное ожидание от первого замера).
Посадка (`OnDiskDataSize` не меньше `FileSize` либо рост между соседними
замерами) завершает задачу без `Hydrate`; достижение `wholeFileSettleMax`
без посадки и отказ STANDARD-запроса — с `Hydrate`. Замеры SHALL выполняться
только в горутине-исполнителе.

#### Scenario: Читатель посадил данные

- **WHEN** первый замер через `wholeFileSettlePoll` дал `OnDiskDataSize` 1048576 при `FileSize` 1048576
- **THEN** задача завершена без вызова `Hydrate`, в логе `FETCH_WHOLE_FILE` с `result=skip`
- **AND** повторных замеров не было
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileSettleReaderLanded [НОВЫЙ ТЕСТ]

#### Scenario: Посадка идёт

- **WHEN** замеры через 250 мс и 500 мс дали `OnDiskDataSize` 2097152 и 4194304 при `FileSize` 16777216
- **THEN** задача завершена без вызова `Hydrate`
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileSettleReaderLanding [НОВЫЙ ТЕСТ]

#### Scenario: Посадки нет

- **WHEN** все замеры наблюдения дали `OnDiskDataSize` 0 при `FileSize` 4194304
- **THEN** до пятого замера (накопленное ожидание не достигло `wholeFileSettleMax`) `Hydrate` не вызван
- **AND** на пятом замере `Hydrate` вызван ровно один раз
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileSettleNoLanding [НОВЫЙ ТЕСТ]

#### Scenario: Файл был частично гидратирован

- **WHEN** все замеры наблюдения дали `OnDiskDataSize` 262144 при `FileSize` 4194304
- **THEN** задача не завершена как посаженная, на пятом замере `Hydrate` вызван
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileSettleNoLanding [НОВЫЙ ТЕСТ]

#### Scenario: Отказ STANDARD-запроса

- **WHEN** замер `StandardInfoOf` вернул ошибку
- **THEN** ожидание прекращено и `Hydrate` вызван
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileSettleNoLanding [НОВЫЙ ТЕСТ]

#### Scenario: Остановка во время наблюдения

- **WHEN** контекст отменён или канал остановки закрыт, пока задача наблюдает посадку
- **THEN** `Hydrate` не вызван, задача снята с учёта
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileSettleStop [НОВЫЙ ТЕСТ]

#### Scenario: Файл уже гидратирован

- **WHEN** к моменту вызова `Hydrate` `OnDiskDataSize` плейсхолдера не меньше размера файла
- **THEN** `CfHydratePlaceholder` не вызывается, задача завершена с `result=ok`
- **Verified-by**: pkg/cfprovider/hydrate_explicit_test.go::TestHydrateExplicitAlreadyHydrated

### Requirement: Исполнители явной гидратации по требованию весь файл не входят в пул FETCH

Задачи по требованию «весь файл» SHALL исполнять `wholeFileWorkers` горутин,
запускаемых вместе с пулом гидратации и останавливаемых тем же каналом
остановки.
Воркер FETCH_DATA SHALL NOT вызывать `Hydrate` и `CfHydratePlaceholder`: его
роль — только постановка задачи; замеры задачи SHALL выполняться только
исполнителем.
`Stop` провайдера SHALL останавливать исполнителей; исполнитель, находящийся в
`Hydrate`, SHALL NOT удерживать `Stop` дольше `stopWait`.

#### Scenario: Запуск и остановка

- **WHEN** пул гидратации запущен
- **THEN** запущены `wholeFileWorkers` горутин-исполнителей
- **AND** после `Stop` провайдера исполнители завершены
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileWorkersLifecycle [НОВЫЙ ТЕСТ]

#### Scenario: Воркер не гидратирует

- **WHEN** требование обслужено при незапущенных исполнителях
- **THEN** `Hydrate` не вызван ни в горутине ответа, ни после возврата `serveFetchJob`, замеры задачи не начаты
- **AND** замеры и вызов `Hydrate` появляются только после запуска исполнителя
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileSchedulesExplicitHydration [НОВЫЙ ТЕСТ]

### Requirement: Отмена и отказы задачи весь файл

Отмена CANCEL_FETCH_DATA заданий явной гидратации и ошибки чтения backend SHALL
завершать задачу ошибкой `Hydrate`: провайдер SHALL писать одну Warn-запись
`FETCH_WHOLE_FILE` с `result=err` и снимать задачу с учёта.
Следующее требование того же `FileID` SHALL ставиться заново.
Задача SHALL NOT менять ответ требования, состояние плейсхолдера и записи
backend; метка «битый» SHALL ставиться только действующим правилом по
доказанному отсутствию объекта.

#### Scenario: Отмена или отказ во время гидратации

- **WHEN** `Hydrate` файла вернул ошибку
- **THEN** в логе ровно одна Warn-запись `FETCH_WHOLE_FILE` с `result=err` и текстом ошибки
- **AND** задача снята с учёта
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileHydrateErrorReleases [НОВЫЙ ТЕСТ]

#### Scenario: Повторная постановка

- **WHEN** после ошибки `Hydrate` приходит новое требование того же файла
- **THEN** задача поставлена, `Hydrate` вызван повторно
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileHydrateErrorReleases [НОВЫЙ ТЕСТ]

#### Scenario: Ответ требования не задет

- **WHEN** `Hydrate` завершился ошибкой
- **THEN** `TransferData` требования и счётчики `progress.hydrateDone`, `progress.hydrateFailed` равны значениям без задачи
- **AND** `SetInSyncState` и постановка метки «битый» не вызывались
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileHydrateErrorReleases [НОВЫЙ ТЕСТ]

### Requirement: Диагностика FETCH_WHOLE_FILE

На каждую задачу по требованию «весь файл» провайдер SHALL писать ровно одну запись
`FETCH_WHOLE_FILE fileID=<..> path=<..> size=<..> result=<skip|ok|err> waited=<ms> dur=<ms>`:
`skip` — Debug, `ok` — Info, `err` — Warn с `err=<текст>`.
Задача, не поставленная из-за полной очереди, SHALL давать одну Debug-запись
`result=drop reason=queue-full`.
Новых маркеров `[progress]` SHALL NOT вводиться.

#### Scenario: Читатель посадил данные

- **WHEN** задача завершена как посаженная
- **THEN** в логе одна Debug-запись `FETCH_WHOLE_FILE` с `result=skip`, временем ожидания в `waited=` и `dur=0ms`
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileSettleReaderLanded [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileTextGolden [НОВЫЙ ТЕСТ]

#### Scenario: Результат гидратации

- **WHEN** задача завершила `Hydrate`
- **THEN** в логе ровно одна запись: `result=ok` с длительностью `Hydrate` в `dur=` уровнем Info либо `result=err` с `err=` уровнем Warn
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileTextGolden [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileHydrateErrorReleases [НОВЫЙ ТЕСТ]

#### Scenario: Очередь полна

- **WHEN** требование отвечает при заполненном канале `wholeFileCh`
- **THEN** в логе одна Debug-запись `FETCH_WHOLE_FILE` с `result=drop reason=queue-full`
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileQueueFullDrops [НОВЫЙ ТЕСТ]

#### Scenario: Одна строка на задачу

- **WHEN** файл дал десять требований, пока задача файла была в работе, и задача завершилась
- **THEN** в логе ровно одна запись `FETCH_WHOLE_FILE` этого файла
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileLogBounded [НОВЫЙ ТЕСТ]

### Requirement: Требование весь файл не меняет прочие пути FETCH

Задания, не являющиеся требованием «весь файл», SHALL обслуживаться без
постановки задачи явной гидратации: ranged-джобы чтения (ненулевой offset или
длина меньше `FileSize`), задания активных сессий явной гидратации,
pin-гидрация, агрегация, полосы, backoff и мгновенный отказ по метке «битый» —
по действующим требованиям без изменений.
Ответ требования «весь файл» SHALL формироваться теми же правилами, что и до
требования.

#### Scenario: Ленивое чтение

- **WHEN** задание имеет `RequiredOffset` 0, `RequiredLength` 65536, `FileSize` 1073741824 и обслуживается успешно
- **THEN** задание отвечено данными, `Hydrate` не вызывался, в `wholeFileCh` ничего не поступало
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileRangedReadUnchanged [НОВЫЙ ТЕСТ]

#### Scenario: Чтение хвоста файла

- **WHEN** задание имеет `RequiredOffset` 65536 и `RequiredLength`, равную остатку файла до конца
- **THEN** задание отвечено данными, `Hydrate` не вызывался
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileRangedReadUnchanged [НОВЫЙ ТЕСТ]

#### Scenario: Последовательное чтение без отображения

- **WHEN** чужой процесс открывает холодный плейсхолдер с `FILE_FLAG_SEQUENTIAL_SCAN` и читает 64 КиБ через ReadFile
- **THEN** чтение завершается не дольше 1 с, задание «весь файл» не возникает, `OnDiskDataSize` остаётся 0
- **Verified-by**: openspec/changes/fix-cfapi-write-cold-placeholder/tasks.md::4.8 (W8) [СТЕНД-ГЕЙТ]

#### Scenario: Рабочее отображение без ложной гидратации

- **WHEN** чужой процесс отображает холодные плейсхолдеры 16 МиБ и 256 МиБ секцией с обычными флагами
- **THEN** операция завершается без ошибки не дольше базы с запасом 1 с, в логе нет записей `FETCH_WHOLE_FILE` с `result=ok` или `result=err`
- **Verified-by**: openspec/changes/fix-cfapi-write-cold-placeholder/tasks.md::4.9 (W9) [СТЕНД-ГЕЙТ]

#### Scenario: Существующие тесты без правок

- **WHEN** выполнены `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/`
- **THEN** тесты монолитного, порционного, сессионного и диагностического путей зелёные
- **AND** `git diff` не содержит правок существующих `*_test.go`
