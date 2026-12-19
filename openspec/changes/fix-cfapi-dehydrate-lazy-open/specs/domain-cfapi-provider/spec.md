# Spec Delta

## MODIFIED Requirements

### Requirement: Примитив дегидратации перечитывает состояние на эксклюзивном хендле

Примитив SHALL открыть цель-плейсхолдер эксклюзивным oplock-хендлом и под ним перечитать до мутации InSyncState, ModifiedDataSize, PinState и FileIdentity — решающие значения. Чтение — отдельным запросным хендлом, не хендлом гейта; на нём только `CfSetPinState`, `CfUpdatePlaceholder` и kernel `CloseHandle` (не `CfCloseHandle`). Открытие с ERROR_SHARING_VIOLATION или ERROR_CLOUD_FILE_IN_USE SHALL повторяться до 10 раз с паузой 3 с, затем отказ `busy`, иначе `open_failed`.

#### Scenario: Состояние изменилось после классификации

- **WHEN** при классификации по пути ModifiedDataSize был равен 0, а в чтении под oplock гейта он больше 0
- **THEN** примитив вернул отказ с кодом `not_synced`, мутации не вызывались

#### Scenario: Занятая цель

- **WHEN** все 10 попыток открытия цели `CfOpenFileWithOplock` (EXCLUSIVE|WRITE_ACCESS) вернули ERROR_SHARING_VIOLATION
- **THEN** примитив вернул отказ с кодом `busy`, мутации не вызывались

#### Scenario: Занятость снялась

- **WHEN** первые 9 попыток открытия вернули ERROR_SHARING_VIOLATION, десятая успешна
- **THEN** цель обработана, обновление выполнено ровно один раз

#### Scenario: Иная ошибка открытия

- **WHEN** первая попытка открытия вернула ошибку, отличную от ERROR_SHARING_VIOLATION и ERROR_CLOUD_FILE_IN_USE
- **THEN** примитив вернул отказ с кодом `open_failed`, повторных попыток и мутаций не было

#### Scenario: Состояние читается запросным хендлом

- **WHEN** гейт цели открыт и примитив читает состояние цели для гейтов
- **THEN** состояние прочитано `CfGetPlaceholderInfo` на запросном хендле (FILE_READ_ATTRIBUTES, полный совместный доступ), открытом по пути цели после открытия гейта и закрытом до первого мутирующего вызова; `CfGetPlaceholderInfo` на хендле гейта не вызывался
- **AND** для цели, не являющейся плейсхолдером, чтение возвращает ERROR_NOT_A_CLOUD_FILE, а не ошибку хендла гейта

#### Scenario: Закрытие гейта

- **WHEN** примитив завершил работу с открытым гейтом цели (любой исход)
- **THEN** хендл гейта закрыт вызовом `CloseHandle` ядра; `rg -n 'NewProc\("CfCloseHandle"\)|\bCfCloseHandle\(' pkg cmd` вывода не даёт

Verified-by: pkg/cfprovider/dehydrate_test.go::TestDehydrateGateRechecksState
Verified-by: pkg/cfprovider/dehydrate_test.go::TestDehydrateBusyBudget
Verified-by: pkg/cfapi/gate_test.go::TestIsSharingOrInUse
Verified-by: cmd/clouddrive_dehydrate_test.go::TestClouddriveDehydrateGateSnapshotUsesQueryHandle [НОВЫЙ ТЕСТ]

### Requirement: Примитив дегидратации верифицирует эффект после мутации

ok SHALL следовать только по STANDARD-запросу по пути: плейсхолдер in sync с OnDiskDataSize == 0. После `CfUpdatePlaceholder` — опрос по пути (DehydrateVerifyAttempts, DehydrateVerifyDelay). Повтор — одно обновление на новом хендле по DehydrateVerifySettle чтениям подряд «in sync, ModifiedDataSize == 0, OnDiskDataSize > 0»; при том же итоге — `no_effect`. Иначе — без повтора: `not_synced` при правке записи, `verify_failed` иначе и при невыполненном постусловии конвертации.

#### Scenario: Обновление дегидратировало

- **WHEN** после `CfUpdatePlaceholder` STANDARD-запрос по пути показал in sync и OnDiskDataSize == 0
- **THEN** примитив вернул ok

#### Scenario: Успех без эффекта

- **WHEN** оба вызова `CfUpdatePlaceholder` вернули успех, а после каждого опрос показал не менее DehydrateVerifySettle чтений подряд с in sync, ModifiedDataSize == 0 и OnDiskDataSize больше 0
- **THEN** примитив вернул отказ с кодом `no_effect`
- **AND** обновление вызвано ровно два раза, на двух разных хендлах; перед повторным обновлением гейты пройдены повторно — состояние перечитано под oplock нового хендла; удаление, переименование и конвертация не вызывались

#### Scenario: Постснимок нечитаем

- **WHEN** после `CfUpdatePlaceholder` все чтения опроса вернули ошибку либо ответ (nil, true, nil)
- **THEN** примитив вернул отказ с кодом `verify_failed`
- **AND** обновление вызвано ровно один раз; после закрытия гейта гейт цели не открывался повторно

#### Scenario: Нечитаемое состояние сменилось дегидрированным

- **WHEN** первые N чтений опроса вернули ошибку, а очередное чтение показало in sync и OnDiskDataSize == 0
- **THEN** примитив вернул ok, обновление вызвано ровно один раз

#### Scenario: Запись дегидрирована, но не in sync

- **WHEN** после `CfUpdatePlaceholder` STANDARD-запрос показал OnDiskDataSize == 0 и InSyncState, отличный от IN_SYNC
- **THEN** примитив вернул отказ с кодом `verify_failed`
- **AND** обновление вызвано ровно один раз, гейт цели не открывался повторно

#### Scenario: Запись перестала быть плейсхолдером

- **WHEN** после `CfUpdatePlaceholder` STANDARD-запрос по пути ответил «не плейсхолдер»
- **THEN** примитив вернул отказ с кодом `verify_failed`
- **AND** обновление вызвано ровно один раз, гейт цели не открывался повторно

#### Scenario: Правка после обновления

- **WHEN** после `CfUpdatePlaceholder` STANDARD-запрос показал OnDiskDataSize больше 0 и ModifiedDataSize больше 0 либо InSyncState, отличный от IN_SYNC
- **THEN** примитив вернул отказ с кодом `not_synced`
- **AND** обновление вызвано ровно один раз, гейт цели не открывался повторно

#### Scenario: Бюджет опроса

- **WHEN** опрос после обновления не показал ни дегидрированного состояния, ни устойчивого гидратированного без правок
- **THEN** выполнено ровно DehydrateVerifyAttempts чтений по пути после закрытия гейта, итог — `verify_failed`, повторного обновления нет

#### Scenario: Стартовые значения опроса

- **WHEN** примитив собран с константами по умолчанию
- **THEN** DehydrateVerifyAttempts = 20, DehydrateVerifyDelay = 1 секунда, DehydrateVerifySettle = 3

#### Scenario: Постусловие конвертации не выполнено

- **WHEN** после `CfConvertToPlaceholder` цель не является плейсхолдером in sync либо её OnDiskDataSize больше 0
- **THEN** примитив вернул отказ с кодом `verify_failed`

#### Scenario: Отказ конвертации

- **WHEN** `CfConvertToPlaceholder` вернул ошибку
- **THEN** примитив вернул отказ с кодом `convert_failed`, повторных вызовов не было

Verified-by: pkg/cfprovider/dehydrate_test.go::TestDehydrateVerifiesEffect
Verified-by: pkg/cfprovider/dehydrate_test.go::TestDehydratePostVerifyBudget [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/dehydrate_test.go::TestDehydrateDegradedConvert

### Requirement: Примитив дегидратации снимает pin после гейтов

Примитив SHALL вызывать `CfSetPinState(UNPINNED)` на хендле гейта только для записи с PinState PINNED, доказанной чтением состояния запросным хендлом ПОД oplock гейта (не хендлом гейта), после прохождения всех гейтов; после дегидратации pin SHALL NOT восстанавливаться. Отказ снятия pin SHALL давать отказ `unpin_failed` без вызова обновления.

#### Scenario: Pinned синхронизированный плейсхолдер

- **WHEN** цель — pinned плейсхолдер, прошедший все гейты
- **THEN** вызовы выполнены в порядке: чтение состояния запросным хендлом под oplock гейта, `CfSetPinState(UNPINNED)`, `CfUpdatePlaceholder`; повторной установки pin не было

#### Scenario: Pinned плейсхолдер с правкой

- **WHEN** цель — pinned плейсхолдер с ModifiedDataSize больше 0
- **THEN** примитив вернул отказ с кодом `not_synced`, снятие pin и обновление не вызывались

#### Scenario: Отказ снятия pin

- **WHEN** `CfSetPinState(UNPINNED)` вернул ошибку
- **THEN** примитив вернул отказ с кодом `unpin_failed`, обновление не вызывалось

Verified-by: pkg/cfprovider/dehydrate_test.go::TestDehydrateUnpinAfterGates

## ADDED Requirements

### Requirement: Примитив дегидратации ограничивает ожидание одной цели

Паузы внутри обработки цели-плейсхолдера (открытие гейта, опрос состояния) SHALL прерываться по истечении DehydrateTargetTimeout (50 секунд) от её начала: в фазе открытия гейта — отказ `busy`, в фазе опроса — отказ `verify_failed`. DehydrateTargetTimeout SHALL быть меньше DehydrateStallTimeout (60 секунд) и больше (DehydrateGateAttempts − 1) × DehydrateGateDelay + (DehydrateVerifyAttempts − 1) × DehydrateVerifyDelay. Отмена контекста прогона SHALL давать отказ `unknown`.

#### Scenario: Занятость на повторном открытии

- **WHEN** первое обновление выполнено, опрос показал устойчиво гидратированную без правок запись, а повторные открытия гейта возвращают занятость дольше бюджета цели
- **THEN** примитив вернул отказ с кодом `busy`
- **AND** обновление вызвано ровно один раз

#### Scenario: Бюджет цели истёк в опросе после повтора

- **WHEN** повторное обновление выполнено, а опрос после него не дал устойчивого результата до истечения бюджета цели
- **THEN** примитив вернул отказ с кодом `verify_failed`, обновление вызвано ровно два раза, дальнейших обновлений нет

#### Scenario: Отмена прогона в опросе

- **WHEN** контекст прогона отменён во время паузы опроса после обновления
- **THEN** примитив вернул отказ с кодом `unknown`, повторного обновления нет

#### Scenario: Бюджеты согласованы

- **WHEN** сравниваются константы `DehydrateTargetTimeout`, `DehydrateStallTimeout`, `DehydrateGateAttempts`, `DehydrateGateDelay`, `DehydrateVerifyAttempts`, `DehydrateVerifyDelay`
- **THEN** DehydrateTargetTimeout меньше DehydrateStallTimeout и больше (DehydrateGateAttempts − 1) × DehydrateGateDelay + (DehydrateVerifyAttempts − 1) × DehydrateVerifyDelay

Verified-by: pkg/cfprovider/dehydrate_test.go::TestDehydrateTargetDeadline [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/dehydrate_test.go::TestDehydratePostVerifyBudget [НОВЫЙ ТЕСТ]

### Requirement: Повтор обновления не выпускается без бюджета

К моменту повтора обновления (после устойчиво читаемого состояния «гидратирована, in sync, без правки») примитив SHALL повторно проверить контекст прогона и бюджет цели: отменённый прогон SHALL давать отказ `unknown`, истёкший бюджет цели — отказ `no_effect`; в обоих случаях обновление SHALL быть вызвано ровно один раз, повторного открытия гейта и обновления не выполняется.

#### Scenario: Бюджет цели истёк к моменту повтора

- **WHEN** опрос дал устойчиво читаемое «гидратирована, in sync, без правки», но бюджет цели истёк к моменту повтора
- **THEN** примитив вернул отказ с кодом `no_effect`, обновление вызвано ровно один раз

#### Scenario: Отмена прогона к моменту повтора

- **WHEN** контекст прогона отменён после опроса, показавшего состояние для повтора
- **THEN** примитив вернул отказ с кодом `unknown`, повторного обновления нет

Verified-by: pkg/cfprovider/dehydrate_test.go::TestDehydrateTargetDeadline [НОВЫЙ ТЕСТ]
