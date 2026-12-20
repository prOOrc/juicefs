# Spec Delta

## ADDED Requirements

### Requirement: Примитив дегидратации отказывает без мутаций при недоказанной синхронности

Примитив дегидратации SHALL до любой мутации цели доказать наличие полной версии файла в backend. Для плейсхолдера доказательство — аттестация фильтра: InSyncState IN_SYNC, ModifiedDataSize == 0, FileIdentity — 8 байт LE inode записи индекса, отсутствие ожидающей операции в журнале. Для деградировавшей записи — запись индекса, атрибут RECALL_ON_DATA_ACCESS без pin-битов и строгое равенство размера и mtime записи backend. Отсутствие любого условия SHALL давать отказ без мутаций.

#### Scenario: Плейсхолдер с нелокальной правкой

- **WHEN** плейсхолдер находится в состоянии in sync и его ModifiedDataSize больше 0
- **THEN** примитив вернул отказ с кодом `not_synced`
- **AND** снятие pin, обновление и конвертация не вызывались

#### Scenario: Плейсхолдер вне in-sync

- **WHEN** InSyncState плейсхолдера отличен от IN_SYNC
- **THEN** примитив вернул отказ с кодом `not_synced`, мутации не вызывались

#### Scenario: Запись backend отличается или отсутствует

- **WHEN** цель — деградировавшая запись, а размер или mtime записи backend не равны её размеру и mtime строго, либо записи backend нет
- **THEN** примитив вернул отказ с кодом `backend_mismatch`, мутации не вызывались

#### Scenario: Листинг backend завершился ошибкой

- **WHEN** цель — деградировавшая запись, а листинг родительского каталога backend вернул ошибку
- **THEN** примитив вернул отказ с кодом `hub_unavailable`, мутации не вызывались

#### Scenario: Ожидающая операция в журнале

- **WHEN** журнал операций содержит неисполненную операцию по пути плейсхолдера
- **THEN** примитив вернул отказ с кодом `not_synced`, мутации не вызывались

#### Scenario: Идентичность не доказана

- **WHEN** длина FileIdentity плейсхолдера не равна 8 либо она не равна inode записи индекса
- **THEN** примитив вернул отказ с кодом `unknown`, мутации не вызывались

#### Scenario: Запись неизвестна индексу

- **WHEN** в индексе движка нет записи для пути цели
- **THEN** примитив вернул отказ с кодом `not_in_index`, мутации не вызывались

#### Scenario: Ошибка чтения состояния

- **WHEN** STANDARD-запрос цели вернул ошибку, отличную от «не плейсхолдер»
- **THEN** примитив вернул отказ с кодом `unknown`, мутации не вызывались

Verified-by: pkg/cfprovider/dehydrate_test.go::TestDehydrateRefusesWithoutMutation [НОВЫЙ ТЕСТ]

### Requirement: Примитив дегидратации перечитывает состояние на эксклюзивном хендле

Для плейсхолдера примитив SHALL открыть цель эксклюзивным oplock-хендлом (`CfOpenFileWithOplock`, EXCLUSIVE|WRITE_ACCESS) и перечитать на нём InSyncState, ModifiedDataSize, PinState и FileIdentity до мутации; решающими SHALL быть значения этого чтения. Открытие с ERROR_SHARING_VIOLATION или ERROR_CLOUD_FILE_IN_USE SHALL повторяться не более 10 раз с паузой 3 секунды; после исчерпания — отказ `busy` без мутаций; иная ошибка открытия — отказ `open_failed` без повтора.

#### Scenario: Состояние изменилось после классификации

- **WHEN** при классификации по пути ModifiedDataSize был равен 0, а на хендле цели он больше 0
- **THEN** примитив вернул отказ с кодом `not_synced`, мутации не вызывались

#### Scenario: Занятая цель

- **WHEN** все 10 попыток открытия хендла цели вернули ERROR_SHARING_VIOLATION
- **THEN** примитив вернул отказ с кодом `busy`, мутации не вызывались

#### Scenario: Занятость снялась

- **WHEN** первые 9 попыток открытия вернули ERROR_SHARING_VIOLATION, десятая успешна
- **THEN** цель обработана, обновление выполнено ровно один раз

#### Scenario: Иная ошибка открытия

- **WHEN** первая попытка открытия вернула ошибку, отличную от ERROR_SHARING_VIOLATION и ERROR_CLOUD_FILE_IN_USE
- **THEN** примитив вернул отказ с кодом `open_failed`, повторных попыток и мутаций не было

Verified-by: pkg/cfprovider/dehydrate_test.go::TestDehydrateGateRechecksState [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/dehydrate_test.go::TestDehydrateBusyBudget [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfapi/gate_test.go::TestIsSharingOrInUse [НОВЫЙ ТЕСТ]

### Requirement: Примитив дегидратации дегидратирует плейсхолдер обновлением

Для плейсхолдера, прошедшего гейты, примитив SHALL вызвать `CfUpdatePlaceholder` с флагами CF_UPDATE_FLAG_DEHYDRATE|CF_UPDATE_FLAG_MARK_IN_SYNC на хендле цели, без метаданных и диапазонов дегидратации. Примитив SHALL NOT вызывать `CfDehydratePlaceholder`, `CfRevertPlaceholder` и `CfConvertToPlaceholder` над плейсхолдером. Отказ обновления SHALL давать отказ `update_failed` без повторного вызова.

#### Scenario: Синхронизированный плейсхолдер

- **WHEN** плейсхолдер прошёл все гейты
- **THEN** `CfUpdatePlaceholder` вызван ровно один раз с флагами DEHYDRATE|MARK_IN_SYNC на хендле цели
- **AND** конвертация, revert и `CfDehydratePlaceholder` не вызывались

#### Scenario: Отказ обновления

- **WHEN** `CfUpdatePlaceholder` вернул ошибку
- **THEN** примитив вернул отказ с кодом `update_failed`, повторных вызовов обновления не было

Verified-by: pkg/cfprovider/dehydrate_test.go::TestDehydratePlaceholderUpdate [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/dehydrate_test.go::TestDehydrateVerifiesEffect [НОВЫЙ ТЕСТ]

### Requirement: Примитив дегидратации снимает pin после гейтов

Примитив SHALL вызывать `CfSetPinState(UNPINNED)` на хендле цели только для записи с PinState PINNED и только после прохождения всех гейтов на этом хендле; после дегидратации pin SHALL NOT восстанавливаться. Отказ снятия pin SHALL давать отказ `unpin_failed` без вызова обновления.

#### Scenario: Pinned синхронизированный плейсхолдер

- **WHEN** цель — pinned плейсхолдер, прошедший все гейты
- **THEN** вызовы выполнены в порядке: чтение состояния на хендле, `CfSetPinState(UNPINNED)`, `CfUpdatePlaceholder`; повторной установки pin не было

#### Scenario: Pinned плейсхолдер с правкой

- **WHEN** цель — pinned плейсхолдер с ModifiedDataSize больше 0
- **THEN** примитив вернул отказ с кодом `not_synced`, снятие pin и обновление не вызывались

#### Scenario: Отказ снятия pin

- **WHEN** `CfSetPinState(UNPINNED)` вернул ошибку
- **THEN** примитив вернул отказ с кодом `unpin_failed`, обновление не вызывалось

Verified-by: pkg/cfprovider/dehydrate_test.go::TestDehydrateUnpinAfterGates [НОВЫЙ ТЕСТ]

### Requirement: Примитив дегидратации восстанавливает деградировавшую запись конвертацией

Запись, не являющуюся плейсхолдером (ERROR_NOT_A_CLOUD_FILE), с атрибутом RECALL_ON_DATA_ACCESS без pin-битов, известную индексу и строго равную записи backend, примитив SHALL преобразовать `CfConvertToPlaceholder` с FileIdentity — 8 байт LE inode из индекса и флагами CF_CONVERT_FLAG_DEHYDRATE|CF_CONVERT_FLAG_MARK_IN_SYNC. Перед преобразованием атрибуты, размер и mtime записи SHALL совпадать с классификацией.

#### Scenario: Деградировавшая запись синхронизирована

- **WHEN** цель — деградировавшая запись, равная записи backend строго
- **THEN** `CfConvertToPlaceholder` вызван ровно один раз с FileIdentity из 8 байт LE, равной inode индекса, и флагами DEHYDRATE|MARK_IN_SYNC
- **AND** эксклюзивный хендл цели не открывался

#### Scenario: Запись изменилась после классификации

- **WHEN** размер, mtime или атрибуты цели отличаются от классификации
- **THEN** примитив вернул отказ с кодом `unknown`, конвертация не вызывалась

#### Scenario: Обычный файл

- **WHEN** цель — обычный файл без атрибута RECALL_ON_DATA_ACCESS
- **THEN** примитив вернул исход «пропуск» с причиной `not_placeholder`, операции мутации не вызывались

Verified-by: pkg/cfprovider/dehydrate_test.go::TestDehydrateDegradedConvert [НОВЫЙ ТЕСТ]

### Requirement: Примитив дегидратации верифицирует эффект после мутации

Примитив SHALL рапортовать ok только когда повторный STANDARD-запрос по пути показывает плейсхолдер in sync с OnDiskDataSize == 0. Если обновление вернуло успех, а OnDiskDataSize остался больше 0, примитив SHALL повторить обновление один раз на новом хендле и при повторном отсутствии эффекта дать отказ `no_effect`. Невыполненное постусловие конвертации SHALL давать отказ `verify_failed`.

#### Scenario: Обновление дегидратировало

- **WHEN** после `CfUpdatePlaceholder` STANDARD-запрос по пути показал in sync и OnDiskDataSize == 0
- **THEN** примитив вернул ok

#### Scenario: Успех без эффекта

- **WHEN** оба вызова `CfUpdatePlaceholder` вернули успех, а OnDiskDataSize остался больше 0
- **THEN** примитив вернул отказ с кодом `no_effect`
- **AND** обновление вызвано ровно два раза, на двух разных хендлах; удаление, переименование и конвертация не вызывались

#### Scenario: Постусловие конвертации не выполнено

- **WHEN** после `CfConvertToPlaceholder` цель не является плейсхолдером in sync либо её OnDiskDataSize больше 0
- **THEN** примитив вернул отказ с кодом `verify_failed`

#### Scenario: Отказ конвертации

- **WHEN** `CfConvertToPlaceholder` вернул ошибку
- **THEN** примитив вернул отказ с кодом `convert_failed`, повторных вызовов не было

Verified-by: pkg/cfprovider/dehydrate_test.go::TestDehydrateVerifiesEffect [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/dehydrate_test.go::TestDehydrateDegradedConvert [НОВЫЙ ТЕСТ]

### Requirement: Примитив дегидратации не удаляет и не переименовывает записи

Примитив SHALL NOT удалять, переименовывать или создавать записи файловой системы. Над целью SHALL вызываться только чтение состояния, `CfSetPinState`, `CfUpdatePlaceholder` и `CfConvertToPlaceholder`. Записи, кроме цели, примитив SHALL NOT изменять.

#### Scenario: Журнал вызовов цели

- **WHEN** примитив обработал цель с любым исходом
- **THEN** журнал вызовов операций содержит только чтение атрибутов, STANDARD-запрос, поиск в индексе, листинг backend, открытие и закрытие хендла, снятие pin, обновление и конвертацию

#### Scenario: Соседние записи

- **WHEN** примитив обработал одну цель в каталоге
- **THEN** операции мутации вызывались только с путём цели

Verified-by: pkg/cfprovider/dehydrate_test.go::TestDehydrateNoDeleteRenameCalls [НОВЫЙ ТЕСТ]

### Requirement: Состояние движка читается из CLI-процесса только через чтение

Вне serve примитив SHALL получать inode и путь записи из индекса (`placeholders.journal`) и факт ожидающей операции из журнала операций (`ops.journal`) операциями чтения; команда dehydrate SHALL NOT записывать в каталог состояния. Листинг родительского каталога backend SHALL запрашиваться не более одного раза за прогон на каталог и только для деградировавших записей.

#### Scenario: Журнал операций отсутствует или оборван

- **WHEN** файла `ops.journal` нет, либо его последняя строка не является полной JSON-записью
- **THEN** набор ожидающих операций пуст, соответственно содержит только операции из целых строк; файл не создан и не изменён

#### Scenario: Каталог состояния не изменён

- **WHEN** команда dehydrate завершила обработку целей
- **THEN** содержимое `placeholders.journal` и `ops.journal` в каталоге состояния побайтно равно исходному

#### Scenario: Один листинг на каталог

- **WHEN** за прогон обрабатываются несколько деградировавших записей одного каталога
- **THEN** листинг этого каталога backend запрошен один раз

#### Scenario: Плейсхолдеры не требуют листинга

- **WHEN** за прогон обрабатываются только плейсхолдеры
- **THEN** листинг backend не запрашивался ни разу

Verified-by: pkg/cfprovider/dehydrate_test.go::TestLoadPendingOpPaths [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/index_test.go::TestOpenIndexReadOnly [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/dehydrate_cli_test.go::TestRunDehydrateBackendListedOncePerDir [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/dehydrate_cli_test.go::TestRunDehydrateStateDirUntouched [НОВЫЙ ТЕСТ]
