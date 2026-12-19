# Spec Delta

## ADDED Requirements

### Requirement: Скан не выгружает plain-файл с именем в hub

Для локального файла без плейсхолдера и без записи в индексе скан (`RunLocalScan`,
`reconcileDir`, компенсирующий и периодический rescan) SHALL решать только по наличию
имени в листинге родительского каталога hub: имени нет — задача выгрузки нового файла;
имя есть — задача выгрузки не ставится ни при каком размере и времени модификации, записи
не изменяются, конфликтная копия не создаётся. Выгрузка такого файла — только по событию
при работающем serve.

#### Scenario: Имя отсутствует в hub
- **WHEN** листинг родительского каталога hub не содержит имени plain-файла без записи в индексе
- **THEN** поставлена одна задача выгрузки с ключом нижнего регистра полного относительного пути

#### Scenario: Имя в hub, локаль новее
- **WHEN** время модификации локальной записи позже времени записи hub более чем на допуск правила сверки свежести — при равном размере и при отличающемся размере
- **THEN** задача выгрузки не поставлена, запись backend и локальный файл не изменены, конфликтная копия не создана

#### Scenario: Имя в hub, версии равны
- **WHEN** размер локальной записи равен размеру записи hub, а время модификации расходится не более чем на допуск
- **THEN** задача выгрузки не поставлена

#### Scenario: Имя в hub, локаль старше
- **WHEN** время модификации локальной записи раньше времени записи hub более чем на допуск
- **THEN** задача выгрузки не поставлена

#### Scenario: Имя в hub, размер разошёлся в пределах допуска
- **WHEN** размер локальной записи отличается от записи hub, а время модификации расходится не более чем на допуск
- **THEN** задача выгрузки не поставлена

#### Scenario: Имя в hub занято каталогом
- **WHEN** запись hub с именем plain-файла — каталог
- **THEN** задача выгрузки не поставлена, записи не изменены

#### Scenario: Маркер оставленного файла
- **WHEN** скан оставил без задачи plain-файл, имя которого есть в hub
- **THEN** записана строка с путём и маркером `[scan_plain_kept] reason=name_in_hub`

#### Scenario: Листинг hub недоступен
- **WHEN** листинг родительского каталога hub вернул ошибку
- **THEN** задача выгрузки не поставлена, запись учтена счётчиком `unproven` строки `local scan:` требования «Строка итога локального скана»

#### Scenario: Журнал ведёт операцию пути
- **WHEN** в журнале ожидает операция по пути записи либо выгрузка пути идёт
- **THEN** сверка не ставит задачу выгрузки по этому пути, счётчик `journal-held` строки `local scan:` увеличен

#### Scenario: Файл открыт на запись
- **WHEN** поставленная сканом задача выгрузки приходит для файла, который другой процесс держит открытым на запись
- **THEN** в backend не пишется, в журнале остаётся намерение `OpUpload` (гвард полноты источника change `fix-cfapi-replay-idempotency`, маркер `ingest_source_unstable`)
- **AND** следующий скан задачу по этому пути не ставит

#### Scenario: Полный обход без дополнительных запросов
- **WHEN** `reconcileDir` получает plain-файл без записи в индексе, чьё имя есть в переданном ему листинге hub
- **THEN** задача выгрузки не поставлена без дополнительных запросов листинга к hub

#### Scenario: Режим без записи
- **WHEN** serve запущен с `--read-only`
- **THEN** скан не ставит задачу выгрузки ни для одного исхода правила

#### Scenario: Повторный проход без изменений
- **WHEN** проход скана повторён, а локальная запись и запись hub не изменились
- **THEN** новых задач выгрузки не поставлено

Verified-by: pkg/cfprovider/scanplain_test.go::TestClassifyScanPlain [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/scanplain_test.go::TestRunLocalScanPlainHubNameKept [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/scanplain_test.go::TestRunLocalScanPlainHubNameNeverQueued [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/scanplain_test.go::TestRunLocalScanListingOncePerDirectory [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/scanplain_test.go::TestScanQueuedUploadHonorsSourceGuard [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/reconcile_test.go::TestReconcilePlainHubNameNeverQueued [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/scanplain_test.go::TestRunLocalScanPlainHubDirNameKept [НОВЫЙ ТЕСТ, итерация 2]

Verified-by: pkg/cfprovider/reconcile_test.go::TestReconcileConflictNotTouched
Verified-by: pkg/cfprovider/reconcile_test.go::TestReconcileReadOnlyNoOps
Verified-by: pkg/cfprovider/rescan_test.go::TestReconcileLoopReadOnlyQueuesNothing [НОВЫЙ ТЕСТ]

### Requirement: Стартовый скан локальных каталогов вне индекса

Сверка при старте SHALL спускаться в локальный каталог без плейсхолдера и без записи в
индексе: каталог есть в hub — пара (inode hub, путь) вносится в индекс без мутации диска;
каталога в hub нет — он создаётся в backend примитивом создания каталога по событию и
вносится в индекс; имя занято в hub файловой записью — без мутаций, с предупреждением.
Записи каталога затем классифицируются общими правилами. В части создания каталогов
требование приоритетнее правила «только известных плейсхолдеров».

#### Scenario: Файл создан при остановленном serve
- **WHEN** serve остановлен, в sync root создан каталог с файлом, затем serve запущен
- **THEN** после сверки при старте файл выгружен: `juicefs clouddrive hash <путь>` совпадает с SHA-256 локального файла, `juicefs clouddrive status <путь>` сообщает «плейсхолдер, in-sync», `juicefs clouddrive ls` родителя содержит каталог

#### Scenario: Вложенные новые каталоги и имя вне ASCII
- **WHEN** создано два уровня новых каталогов и в глубине — файл с именем вне ASCII, размер которого больше одной порции выгрузки
- **THEN** после сверки выгружен каждый файл цепочки, каждый каталог создан в backend и внесён в индекс

#### Scenario: Каталог есть в hub
- **WHEN** локальный каталог без плейсхолдера и без записи в индексе существует в hub
- **THEN** пара (inode hub, путь) внесена в индекс, конверсия каталога не выполнялась, записи каталога классифицированы

#### Scenario: Имя занято файлом в hub
- **WHEN** запись hub с именем локального каталога — файл
- **THEN** без мутаций диска и backend, одно предупреждение с путём и маркером `[scan_local_dir]`, записи каталога не классифицируются

#### Scenario: Отказ создания каталога в backend
- **WHEN** создание каталога в backend или его конверсия вернули ошибку
- **THEN** записано предупреждение с путём и маркером `[scan_local_dir]`, записи каталога в очередь выгрузки не поставлены
- **AND** при ошибке, не классифицированной как перманентная, в журнале ожидает операция `OpMkdir` по пути каталога

#### Scenario: Повторный проход
- **WHEN** проход сверки повторён после успешной обработки каталога
- **THEN** каталог уже в индексе, повторного создания в backend и конверсии нет

Verified-by: pkg/cfprovider/scanplain_test.go::TestRunLocalScanOfflineCreatedFileUploadedAfterStart [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/scanplain_test.go::TestRunLocalScanDescendsLocalOnlyDir [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/scanplain_test.go::TestScanLocalOnlyDirOutcomes [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/reconcile_test.go::TestWalkLocalOnlyDirScanned [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/reconcile_test.go::TestReconcileDirIdentityGate [НОВЫЙ ТЕСТ, итерация 2]


### Requirement: Компенсирующий локальный rescan

Потеря событий детектирования SHALL восполняться локальным сканом без новых событий
пользователя: переполнение буфера watcher'а, восстановление watcher'а после отказа и рост
счётчика отброшенных заданий диспетчера SHALL запрашивать локальный скан; периодический
страховочный скан SHALL выполняться через каждые `localRescanInterval`. Одновременно SHALL
выполняться не более одного скана; между окончанием одного скана и началом следующего SHALL
пройти не менее `localRescanMinInterval`.

#### Scenario: Периодический скан
- **WHEN** прошло `localRescanInterval` без запросов на скан
- **THEN** выполнен один локальный скан с причиной `periodic`

#### Scenario: Коалесцирование запросов
- **WHEN** за одну секунду поступило десять запросов на локальный скан
- **THEN** выполнен один локальный скан

#### Scenario: Минимальный интервал
- **WHEN** запрос на скан поступил раньше `localRescanMinInterval` после окончания предыдущего скана
- **THEN** скан начинается не ранее истечения интервала

#### Scenario: Полный обход идёт
- **WHEN** запрошен локальный скан, пока выполняется полный обход hub
- **THEN** скан пропущен без ошибки, следующим выполнением — ближайший периодический скан или следующий запрос

#### Scenario: Недоказанные записи
- **WHEN** скан завершился с ненулевым счётчиком `unproven`
- **THEN** повтор скана запрошен, и следующий скан начинается не позже `localRescanMinInterval` после окончания предыдущего
- **AND** после трёх подряд таких проходов повтор по этой причине не запрашивается до ближайшего периодического скана

#### Scenario: Параллельный вызов
- **WHEN** `RunLocalScan` вызван во время выполнения другого локального скана
- **THEN** второй вызов завершается без ошибки, не выполняет обход и не выводит строку итога

#### Scenario: Остановка во время скана
- **WHEN** канал остановки провайдера закрыт во время локального скана
- **THEN** скан прерван между каталогами и горутина цикла завершилась

#### Scenario: Режим без записи
- **WHEN** serve запущен с `--read-only`
- **THEN** локальные сканы не ставят задач ни в очередь выгрузки, ни в очередь удаления

Verified-by: pkg/cfprovider/rescan_test.go::TestReconcileLoopPeriodicRescan [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/rescan_test.go::TestReconcileLoopCoalescesRescanRequests [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/rescan_test.go::TestReconcileLoopMinInterval [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/rescan_test.go::TestReconcileLoopSkipsWhileWalkRunning [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/rescan_test.go::TestReconcileLoopRetriesUnproven [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/rescan_test.go::TestReconcileLoopStopsWithProvider [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/rescan_test.go::TestReconcileLoopReadOnlyQueuesNothing [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/rescan_test.go::TestRunLocalScanExclusive [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/rescan_test.go::TestRunLocalScanStopsBetweenDirs [НОВЫЙ ТЕСТ, итерация 2]
Verified-by: pkg/cfprovider/rescan_test.go::TestWalkPendingClearedOnFailedStart [НОВЫЙ ТЕСТ, итерация 3]
Verified-by: pkg/cfprovider/rescan_test.go::TestWalkStartsAfterScanYields [НОВЫЙ ТЕСТ, итерация 2]


### Requirement: Перезапуск watcher'а после отказа

При отказе открытия каталога sync root или при завершении цикла watcher'а по ошибке, не
связанной с остановкой serve, провайдер SHALL повторять запуск с нарастающей паузой от
`watcherRetryBase` до `watcherRetryMax` (включительно), записывая предупреждение с маркером
`[watcher_degraded]`. После успешного запуска восстановленного watcher'а SHALL записываться
строка с маркером `[watcher_recovered]` и запрашиваться локальный скан.

#### Scenario: Отказ открытия
- **WHEN** каталог sync root недоступен в момент запуска watcher'а
- **THEN** записано предупреждение с маркером `[watcher_degraded]`, повтор выполнен через `watcherRetryBase`

#### Scenario: Восстановление
- **WHEN** после отказов каталог sync root стал доступен
- **THEN** watcher доставляет события в классификатор, записана строка с маркером `[watcher_recovered]`, запрошен локальный скан с причиной `watcher-recovered`

#### Scenario: Остановка во время паузы
- **WHEN** канал остановки провайдера закрыт во время паузы между попытками
- **THEN** новых попыток нет, горутина watcher'а завершилась

#### Scenario: Пауза растёт до потолка
- **WHEN** шесть запусков подряд завершились отказом
- **THEN** паузы перед повторами равны 1, 2, 4, 8, 16 и 30 секундам

#### Scenario: Первый запуск без восстановления
- **WHEN** первый запуск watcher'а за запуск serve успешен
- **THEN** маркер `[watcher_recovered]` не записан и скан по причине восстановления не запрошен

Verified-by: pkg/cfprovider/watcher_test.go::TestWatcherRetriesOpenAndRecovers [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/watcher_test.go::TestWatcherStopDuringRetryBackoff [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/watcher_test.go::TestWatcherBackoffCapsAtMax [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/watcher_test.go::TestWatcherPauseResetsAfterStableEpisode [НОВЫЙ ТЕСТ, итерация 3]


### Requirement: Потеря событий детектирования компенсируется сканом

Переполнение буфера `ReadDirectoryChangesW` SHALL сопровождаться предупреждением с маркером
`[watcher_overflow]` и запросом локального скана; цикл watcher'а SHALL продолжаться. Рост
счётчика отброшенных заданий диспетчера SHALL сопровождаться одним предупреждением с
маркером `[notify_dropped]`, числом отброшенных заданий и запросом локального скана.

#### Scenario: Переполнение буфера watcher'а
- **WHEN** результат незавершённого запроса `ReadDirectoryChangesW` — `ERROR_NOTIFY_ENUM_DIR` или `ERROR_MORE_DATA`
- **THEN** записано предупреждение с маркером `[watcher_overflow]`, запрошен локальный скан с причиной `watcher-overflow`, события после переполнения доставляются в классификатор

#### Scenario: Отброшенные задания диспетчера
- **WHEN** `Dispatcher.Dropped()` увеличился с прошлой проверки маршрутизатора
- **THEN** записано одно предупреждение с маркером `[notify_dropped]` и приращением счётчика, запрошен локальный скан с причиной `queue-overflow`

#### Scenario: Потерь нет
- **WHEN** переполнений буфера нет и `Dispatcher.Dropped()` не растёт
- **THEN** предупреждений с маркерами `[watcher_overflow]` и `[notify_dropped]` нет и скан по этим причинам не запрошен

Verified-by: pkg/cfprovider/watcher_test.go::TestWatcherOverflowRequestsLocalRescan [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/ingest_test.go::TestIngestRouterRequestsRescanOnDispatcherDrop [НОВЫЙ ТЕСТ]

### Requirement: Строка итога локального скана

Каждый проход локального скана SHALL выводить ровно одну строку уровня INFO фиксированного
формата: `local scan: reason=<строка> dirs=<int> entries=<int> queued-upload=<int>
queued-delete=<int> adopted=<int> created-dirs=<int> plain-kept=<int> journal-held=<int>
unproven=<int> elapsed=<длительность>`. `reason` — одно из `startup`, `periodic`,
`watcher-overflow`, `watcher-recovered`, `queue-overflow`, `unproven-retry`, `manual`.

#### Scenario: Формат строки
- **WHEN** скан обработал два каталога и шесть записей: один plain-файл вне индекса с именем вне hub поставлен в выгрузку, два с именем в hub оставлены без задачи, один пропущен из-за операции журнала
- **THEN** строка содержит `dirs=2 entries=6 queued-upload=1 plain-kept=2 journal-held=1 unproven=0`, ключи следуют в указанном порядке

#### Scenario: Один проход — одна строка
- **WHEN** выполнен один проход скана
- **THEN** строка с префиксом `local scan:` выведена ровно один раз

#### Scenario: Причина прохода
- **WHEN** скан выполнен по запросу после переполнения буфера watcher'а
- **THEN** строка содержит `reason=watcher-overflow`
- **AND** скан, вызванный точкой входа `RunLocalScan` при старте serve, выводит `reason=startup`

Verified-by: pkg/cfprovider/rescan_test.go::TestLocalScanSummaryLine [НОВЫЙ ТЕСТ]

### Requirement: Терминальные состояния выгрузки нового локального файла

Задача выгрузки локального файла без плейсхолдера SHALL завершаться одним из исходов,
каждый со строкой лога, содержащей путь: выгружен — `uploaded <N> bytes, in sync`
и запись в индексе; ожидает — операция `OpUpload` в журнале; отказ — предупреждение с
путём и причиной, после которого выгрузка по пути не остаётся в ожидании. Возврат задачи
без строки лога с путём SHALL допускаться только при остановке serve.

#### Scenario: Выгружен
- **WHEN** задача выгрузки нового файла завершена успешно
- **THEN** в логе строка `ingest <путь>: uploaded <N> bytes, in sync`, пара (inode, путь) в индексе, `juicefs clouddrive status <путь>` сообщает «плейсхолдер, in-sync»

#### Scenario: Отказ записи в backend
- **WHEN** запись порции, усечение или `Flush` вернули ошибку
- **THEN** записано предупреждение с путём, в журнале ожидает операция `OpUpload` по пути

#### Scenario: Источник исчез
- **WHEN** локальный файл удалён до открытия источника
- **THEN** записано предупреждение с путём, нового содержимого в backend не записано
- **AND** после прохода replayer'а выгрузка по пути снята либо заменена удалением по требованию «Очистка записи неподтверждённой выгрузки при исчезновении источника»

#### Scenario: Источник занят, завис или открыт на запись
- **WHEN** задача завершилась исходом «источник занят», «вызов не вернулся за бюджет» или «файл открыт на запись»
- **THEN** в журнале ожидает `OpUpload` и записано предупреждение с маркером `[ingest_source_blocked]`, `[ingest_source_stuck]` или `ingest_source_unstable`

#### Scenario: Финализация не завершена
- **WHEN** после подтверждённого `Flush` удаление локального файла занято либо пересоздание плейсхолдера не завершилось
- **THEN** записано предупреждение с путём, в журнале остаётся операция `OpUpload` с квитанцией

#### Scenario: Остановка serve
- **WHEN** serve остановлен во время задачи выгрузки
- **THEN** в журнале остаётся намерение `OpUpload`, а после повторного запуска файл выгружается

Verified-by: pkg/cfprovider/ingest_test.go::TestIngestNewFileTerminalOutcomes [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/ingest_test.go::TestIngestNewFileRecreatedAsPlaceholder
Verified-by: pkg/cfprovider/ingest_test.go::TestIngestRecreateFailureKeepsBackend
Verified-by: pkg/cfprovider/ingest_test.go::TestIngestRemoveBusyRetriesAfterUpload
Verified-by: pkg/cfprovider/ingest_test.go::TestIngestStopDuringUploadKeepsIntent [НОВЫЙ ТЕСТ, итерация 2]


### Requirement: Очистка записи неподтверждённой выгрузки при исчезновении источника

Повтор `OpUpload` без квитанции при отсутствующем источнике SHALL NOT сниматься молча:
SHALL выполняться листинг родительского каталога hub. Путь, известный индексу, заменяется
удалением по ИНДЕКСНОМУ inode — запись hub с иным inode сохраняется гардом живого пути;
путь вне индекса — удаление по имени. Записи нет — снятие со строкой INFO; листинг
недоступен временно — операция остаётся; с квитанцией — без удаления, а точечная сверка
каталога восстанавливает плейсхолдер.

#### Scenario: Запись с именем операции есть в hub
- **WHEN** источник операции без квитанции отсутствует, а листинг родительского каталога hub содержит файл с этим именем
- **THEN** операция `OpUpload` заменена на удаление записи по inode индекса (вне индекса — по имени), записано предупреждение с путём и причиной `source_gone`
- **AND** на следующем проходе replayer'а запись с совпавшим inode удалена из backend

#### Scenario: Записи в backend нет
- **WHEN** источник операции без квитанции отсутствует, и листинг родительского каталога hub не содержит имени
- **THEN** операция снята, записана строка INFO с путём, удалений в backend нет

#### Scenario: Листинг недоступен временно
- **WHEN** листинг родительского каталога hub вернул транзиентную ошибку
- **THEN** операция остаётся в журнале до успешного листинга, удалений в backend нет

#### Scenario: Листинг недоступен постоянно
- **WHEN** листинг родительского каталога hub вернул перманентную ошибку
- **THEN** операция снята с предупреждением, содержащим путь, удалений в backend нет

#### Scenario: Имя занято каталогом
- **WHEN** запись hub с именем операции — каталог
- **THEN** операция снята со строкой INFO, каталог не тронут

#### Scenario: Чужая запись с именем операции
- **WHEN** источник операции без квитанции отсутствует, запись индекса по пути известна, а запись hub с этим именем несёт другой inode
- **THEN** исполнение замены гардом идентичности живого пути: чужая запись сохранена, предупреждение содержит путь и «another identity», удалений в backend нет

#### Scenario: Квитанция стоит
- **WHEN** операция с квитанцией подтверждения версии исполняется при отсутствующем источнике
- **THEN** удаления не ставится, операция снимается
- **AND** точечная сверка каталога запрошена: плейсхолдер подтверждённой версии восстанавливается без рестарта

#### Scenario: Выгрузка пути идёт
- **WHEN** источник отсутствует, но по пути идёт живая выгрузка
- **THEN** операция остаётся в журнале до завершения выгрузки, без удаления

#### Scenario: Локальная запись появилась снова
- **WHEN** файл по пути создан заново до исполнения удаления
- **THEN** удаление снимается, запись backend не трогается

Verified-by: pkg/cfprovider/journal_test.go::TestJournalReplaySourceGoneQueuesDelete [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/journal_test.go::TestJournalReplaySourceGoneCleansCreatedEntry [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/journal_test.go::TestJournalReplaySourceGoneStaleSnapshotSeesReceipt [НОВЫЙ ТЕСТ, итерация 2]
Verified-by: pkg/cfprovider/journal_test.go::TestJournalMarkFlushedAppendFailureRestoresMemory [НОВЫЙ ТЕСТ, итерация 2]


### Requirement: Восстановление плейсхолдера после отказа пересоздания

Когда после подтверждённого `Flush` локальный файл удалён, а пересоздание плейсхолдера не
завершено (отказ или зависание цепочки), провайдер SHALL запросить точечную сверку
родительского каталога по листингу hub: плейсхолдер записи создаётся из записи backend и
вносится в индекс без перезапуска serve. Отказ сверки SHALL записываться предупреждением с
маркером `[dir_reconcile]`.

#### Scenario: Плейсхолдер восстановлен без рестарта
- **WHEN** пересоздание вернуло ошибку после удаления локального файла
- **THEN** выполнена точечная сверка родительского каталога, плейсхолдер записи создан, пара (inode, путь) в индексе

#### Scenario: Зависание финализации
- **WHEN** цепочка пересоздания превысила бюджет финализации
- **THEN** операция `OpUpload` остаётся в журнале и точечная сверка каталога запрошена
- **Verified-by**: pkg/cfprovider/ingest_test.go::TestIngestFinalizeStuckRequestsDirReconcile [НОВЫЙ ТЕСТ, итерация 2]

#### Scenario: hub недоступен
- **WHEN** листинг родительского каталога hub вернул ошибку
- **THEN** записано предупреждение с маркером `[dir_reconcile]`, горутина цикла продолжает работу

#### Scenario: Имя занято пользователем
- **WHEN** пользователь пересоздал файл между удалением и пересозданием плейсхолдера
- **THEN** точечная сверка не запрашивается, выполняется переклассификация занятого имени

Verified-by: pkg/cfprovider/rescan_test.go::TestReconcileLoopDirReconcileRestoresPlaceholder [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/ingest_test.go::TestFinalizeRecreateFailureRequestsDirReconcile [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/rescan_test.go::TestDirReconcileRetriesTransientListError [НОВЫЙ ТЕСТ, итерация 2]
Verified-by: pkg/cfprovider/rescan_test.go::TestDirReconcileRetriesCeiling [НОВЫЙ ТЕСТ, итерация 2]
Verified-by: pkg/cfprovider/rescan_test.go::TestDirReconcileSkipsWhileWalkRunning [НОВЫЙ ТЕСТ, итерация 3]
Verified-by: pkg/cfprovider/rescan_test.go::TestDirReconcileRetryCounterResetsOnSuccess [НОВЫЙ ТЕСТ, итерация 3]


### Requirement: Диагностика plain-файла в статусе записи

`juicefs clouddrive status <путь>` для локального файла без плейсхолдера SHALL выводить в
`State:` слово `plain` и строку `Hub:` с решением скана по правилу требования «Скан не
выгружает plain-файл с именем в hub». Без второго аргумента META-URL строка `Hub:`
SHALL сообщать, что сравнение с hub не выполнялось. Вывод для плейсхолдеров и для `status`
без пути SHALL оставаться прежним.

#### Scenario: Имя в hub, локаль новее
- **WHEN** команда вызвана с META-URL для plain-файла, чьё имя есть в hub, а время модификации локальной записи новее записи hub
- **THEN** `State:` содержит `plain`, строка `Hub:` содержит `name in hub; local newer` и `not uploaded by the scan`

#### Scenario: Имя в hub, локаль равна или старше
- **WHEN** команда вызвана с META-URL для plain-файла, чьё имя есть в hub, а время модификации локальной записи расходится с записью hub не более чем на допуск либо раньше неё
- **THEN** строка `Hub:` содержит `name in hub; local equal` либо `name in hub; local older` и `not uploaded by the scan`

#### Scenario: Имя отсутствует в hub
- **WHEN** команда вызвана с META-URL для plain-файла, чьего имени нет в hub
- **THEN** строка `Hub:` содержит `name not in hub`

#### Scenario: META-URL не задан
- **WHEN** команда вызвана без второго аргумента
- **THEN** строка `Hub:` содержит `not checked`

#### Scenario: Листинг hub недоступен
- **WHEN** листинг родительского каталога hub вернул ошибку
- **THEN** строка `Hub:` содержит `not checked (hub listing failed`

#### Scenario: Плейсхолдер
- **WHEN** команда вызвана для файла-плейсхолдера
- **THEN** строка `Hub:` не выводится, `State:` сообщает прежние состояния плейсхолдера

Verified-by: pkg/cfprovider/scanplain_test.go::TestPlainHubStatus [НОВЫЙ ТЕСТ]

## MODIFIED Requirements

### Requirement: Сверка при старте

Сверка при старте serve SHALL состоять из локальной части и части по листингу hub.

Локальная часть SHALL ставить в очередь выгрузки локальные файлы без плейсхолдера и
плейсхолдеры вне состояния in-sync, а в очередь удаления — записи индекса, отсутствующие
на диске в перечисленных локально каталогах. Решение по локальному файлу без плейсхолдера
и без записи в индексе SHALL приниматься по требованию «Скан не выгружает plain-файл с
именем в hub»: листинг каталога hub SHALL запрашиваться только для каталога, в котором
найден такой файл, и не более одного раза на каталог за проход скана; полный листинг hub
локальная часть SHALL NOT запрашивать. Локальный каталог без плейсхолдера и без записи в
индексе SHALL обрабатываться по требованию «Стартовый скан локальных каталогов вне
индекса». Каждый проход локальной части SHALL завершаться строкой требования «Строка итога
локального скана».

Часть по листингу hub SHALL в полном обходе: walk SHALL сверять каждую свою
запись-файл (известную индексу или усыновлённую) с записью hub по размеру (строго) и
временем модификации (с допуском 2 секунды): при совпадении — без мутаций и строк
журнала; при более новом локальном файле — постановка в очередь выгрузки существующим
механизмом (при `--read-only` — только предупреждение; при out-of-sync по фильтру —
ветка остаётся за очередью выгрузки сверки); при более новой записи hub и ожидающей в журнале либо исполняемой выгрузке пути — пропуск без мутаций со счётчиком `upload-pending` (в том числе для pinned записи);
при более новой записи hub — ревалидация плейсхолдера: обновление size/mtime с дегидратацией (`CfUpdatePlaceholder`,
`UpdateFlagVerifyInSync|UpdateFlagDehydrate`) после супрессии собственного
watcher-события, а для pinned записи — с сохранением pinned и повторной гидратацией
(содержимое новой версии доступно офлайн); при разошедшемся размере и времени в
пределах допуска — пропуск с предупреждением без мутаций. Локальная запись с
невыгруженными правками при более новой записи hub SHALL сначала сохраняться
конфликтной копией по правилу требования «Конфликтные копии» capability
`domain-cfapi-events-consumer`, затем ревалидироваться; при невозможности создать копию —
пропуск с предупреждением. Каталоги SHALL быть исключены из сверки свежести. Сверка
свежести SHALL NOT писать в индекс и SHALL быть идемпотентной: рестарт без изменений
выводит ноль строк свежести. Строка `walk fresh: revalidated=<N> queued-upload=<N>
readonly=<N> pinned=<N> ambiguous=<N> out-of-sync=<N> upload-pending=<N>` SHALL выводиться при ненулевой
сумме счётчиков; `pinned` SHALL считать обновлённые pinned-записи, `upload-pending` — пропуски из-за незавершённой выгрузки пути.
Режим при запуске SHALL выбираться так: флаг `--events-subscription` выключен — полный
обход через `StartWalk`, как до этого изменения; флаг включён, курсор подписки
подтверждён, полный обход завершался в пределах периода периодического обхода
(`last_full_walk_at` в `events.cursor` свежая) и незавершённого обхода нет — только
локальная часть через `RunLocalScan` без полного листинга hub (точечные листинги — по
правилу локальной части); флаг включён и
курсора нет, курсор отклонён, канал в `degraded` на старте, отметка полного обхода
отсутствует или устарела либо прошлый полный обход не завершён — полный обход через
`RunWalk`.

При включённом флаге полный обход SHALL удалять локальные own-плейсхолдеры in-sync (в
том числе pinned), без операций журнала, отсутствующие в успешно полученном листинге
своего каталога. Каталог, листинг которого не получен, SHALL обходиться без удалений.

#### Scenario: Восстановление после сбоя

- **WHEN** serve запускается после сбоя, в sync root есть изменённый плейсхолдер вне in-sync и удалённый плейсхолдер в наполненном каталоге
- **THEN** первый выгружается, второй удаляется в backend

#### Scenario: Правка с другой машины подтягивается на рестарте

- **WHEN** файл-плейсхолдер изменён клиентом с другой машины при выключенном serve (размер или время записи hub новее локального), затем serve перезапускается
- **THEN** при выключенном флаге `--events-subscription` walk ревалидирует плейсхолдер: size/mtime обновлены, локальный контент дегидратирован
- **AND** при включённом флаге и подтверждённом курсоре запись обновляется повтором событий с сохранённого курсора, а при отклонённом курсоре, устаревшей отметке полного обхода или незавершённом обходе — полным обходом
- **AND** первое чтение файла возвращает новую версию содержимого (FETCH_DATA)

#### Scenario: Локальная правка при выключенном serve выгружается

- **WHEN** гидратированный файл-плейсхолдер изменён локально при выключенном serve (локальный mtime новее записи hub), затем serve перезапускается
- **THEN** при любом режиме локальная часть сверки ставит файл в очередь выгрузки
- **AND** после выгрузки содержимое и время доступны другим клиентам

#### Scenario: Рестарт без изменений

- **WHEN** serve перезапускается на неизменном корне
- **THEN** строка `walk fresh:` не выводится, ни один плейсхолдер не обновляется и не ставится в очередь

#### Scenario: Pinned устарел

- **WHEN** ревалидация встречает pinned-плейсхолдер in-sync с более новой записью hub
- **THEN** плейсхолдер обновлён до записи hub (size/mtime), запись остаётся pinned, содержимое новой версии гидратировано, счётчик `pinned` увеличен

#### Scenario: Двусторонняя правка

- **WHEN** размер локального файла и записи hub разошлись, а время модификации в пределах допуска
- **THEN** пропуск с предупреждением, без мутаций

#### Scenario: Старт с подтверждённым курсором без листинга hub

- **WHEN** serve запущен с `--events-subscription`, `events.cursor` с принятым курсором и отметкой полного обхода моложе 24 часов
- **THEN** `StartWalk` и `RunWalk` не вызваны, `RunLocalScan` вызван один раз
- **AND** при отсутствии в sync root plain-файлов без записи в индексе запросов листинга hub нет; иначе листинг выполнен только для каталогов с такими файлами, по одному на каталог

#### Scenario: Устаревший листинг не вызывает выгрузку

- **WHEN** при включённом флаге walk видит own-плейсхолдер in-sync без операций журнала с mtime новее записи листинга
- **THEN** задача выгрузки пути поставлена в очередь воркера, счётчик `stale_listing` увеличен
- **AND** выгрузка выполняется только после воркер-верификации по свежему листингу hub (требование «Проверка расхождения перед пропуском in-sync плейсхолдера в воркере»): при равенстве — пропуск без мутаций, при freshLocalNewer — сброс in-sync и выгрузка

#### Scenario: Призрак удаляется полным обходом

- **WHEN** при включённом флаге локальный own-плейсхолдер in-sync (pinned или нет), без операций журнала, отсутствует в листинге hub
- **THEN** плейсхолдер и запись индекса удалены

#### Scenario: Старт с подтверждённым курсором и устаревшей отметкой

- **WHEN** serve запущен с `--events-subscription`, `events.cursor` с принятым курсором и без отметки полного обхода (или отметка старше 24 часов, или прошлый обход не завершён)
- **THEN** `RunWalk` вызван один раз до перехода канала в `live`, `RunLocalScan` не вызван

#### Scenario: Правленная запись при более новой записи hub

- **WHEN** ревалидация встречает own-плейсхолдер вне in-sync с более новой записью hub
- **THEN** создана конфликтная копия локальной записи, плейсхолдер обновлён до записи hub, счётчик `revalidated` увеличен

#### Scenario: Plain-файл вне индекса с именем в hub не выгружается сканом

- **WHEN** в sync root лежит plain-файл без записи в индексе, имя которого есть в hub — при любом соотношении размера и времени модификации
- **THEN** ни локальная часть, ни полный обход не ставят задачу выгрузки, запись backend и локальный файл не изменены

#### Scenario: Файл в новом локальном каталоге выгружается при старте

- **WHEN** при выключенном serve в sync root создан новый каталог с файлами и serve запускается в любом режиме
- **THEN** каталог создан в backend и внесён в индекс, plain-файлы каталога поставлены в очередь выгрузки по требованию «Скан не выгружает plain-файл с именем в hub»

Verified-by: pkg/cfprovider/freshness_test.go::TestCompareVersion
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessEqualNoMutations
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessStatError
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessDirSkipped
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessPathMismatchSkipped
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessLocalNewerQueuesUpload
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessLocalNewerReadOnly
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessLocalNewerOutOfSyncLeftToReconcile
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessBackendNewerRevalidates
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessBackendNewerOutOfSyncConflictCopy
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessAmbiguousSkipsNoMutations
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessStateUnavailableSkips
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessAdoptDivergedSkipsNormalization
Verified-by: pkg/cfprovider/walk_test.go::TestWalkIdempotentSecondRun
Verified-by: TestEventsRunLiveSkipsHubWalk [fix-cfapi-events-reconcile-schedule]
Verified-by: TestRunLocalScanQueuesPlainAndOutOfSync [НОВЫЙ ТЕСТ]
Verified-by: TestWalkLocalNewerInSyncNoJournalSkipsUpload [НОВЫЙ ТЕСТ]
Verified-by: TestWalkRemovesGhostPlaceholders [fix-cfapi-events-v02-semantics: сценарий «Призрак удаляется полным обходом» без pinned остаётся в силе]
Verified-by: TestEventsStartupStaleMarkRunsFullWalk [fix-cfapi-events-reconcile-schedule]
Verified-by: TestEventsStartupFreshMarkArmsReconcileFromMark [fix-cfapi-events-reconcile-schedule]
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessBackendNewerPinnedRevalidates [ЗАМЕНЯЕТ TestCheckFreshnessBackendNewerPinnedSkips, fix-cfapi-events-v02-semantics]
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessBackendNewerOutOfSyncConflictCopy [ЗАМЕНЯЕТ TestCheckFreshnessBackendNewerOutOfSyncSkips, fix-cfapi-events-v02-semantics]
Verified-by: pkg/cfprovider/events_walk_test.go::TestWalkRemovesPinnedGhost [НОВЫЙ ТЕСТ, fix-cfapi-events-v02-semantics; гейт Q6]
Verified-by: pkg/cfprovider/scanplain_test.go::TestRunLocalScanPlainHubNameKept [НОВЫЙ ТЕСТ, fix-cfapi-write-meta-create: сценарий «Plain-файл вне индекса с именем в hub не выгружается сканом»]
Verified-by: pkg/cfprovider/scanplain_test.go::TestRunLocalScanPlainHubNameNeverQueued [НОВЫЙ ТЕСТ, fix-cfapi-write-meta-create: сценарий «Plain-файл вне индекса с именем в hub не выгружается сканом»]
Verified-by: pkg/cfprovider/scanplain_test.go::TestRunLocalScanOfflineCreatedFileUploadedAfterStart [НОВЫЙ ТЕСТ, fix-cfapi-write-meta-create: сценарий «Файл в новом локальном каталоге выгружается при старте»]
Verified-by: pkg/cfprovider/reconcile_test.go::TestWalkLocalOnlyDirScanned [НОВЫЙ ТЕСТ, fix-cfapi-write-meta-create: сценарий «Файл в новом локальном каталоге выгружается при старте», режим полного обхода]
Verified-by: pkg/cfprovider/reconcile_test.go::TestDeleteQueueSkipsUploadPending [НОВЫЙ ТЕСТ, итерация 2: очередь удаления не ставит удаление пути с ожидающей/идущей выгрузкой]

#### Scenario: Незавершённая выгрузка при более новой записи hub

- **WHEN** сверка свежести встречает own-плейсхолдер in-sync с более новой записью hub, а по пути ожидает в журнале или исполняется выгрузка
- **THEN** `CfUpdatePlaceholder` и дегидратация не вызываются, локальный файл не изменяется
- **AND** счётчик `upload-pending` увеличен

