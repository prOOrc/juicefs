## ADDED Requirements

### Requirement: Backend Path Case Preservation

Провайдер SHALL передавать backend и сохранять в индексе по inode относительный путь без преобразования регистра: для записи, известной индексу, — путь этой записи из индекса; для новой записи — путь с регистром локального входа. Канонизация пути по индексу SHALL применяться только в роли существующей записи (источник переименования, цель удаления, перезапись, проба, листинг каталога) и SHALL NOT применяться в роли нового имени.

#### Scenario: Upload of new file uses claimed path

- **WHEN** поступает событие закрытия файла, отсутствующего в индексе, с путём `00PRODUCTION/01AUDIO/New.MP4`
- **THEN** `Create` backend вызывается с путём `00PRODUCTION/01AUDIO/New.MP4` и путь записи по inode в индексе после завершения — `00PRODUCTION/01AUDIO/New.MP4`

#### Scenario: Upload of known file uses index path

- **WHEN** закрывается файл, путь которого по inode в индексе — `00PRODUCTION/01AUDIO/Take.MP4`, а регистр локального пути отличается
- **THEN** `Create` вызывается с путём `00PRODUCTION/01AUDIO/Take.MP4` и в backend не появляется запись, отличающаяся от неё только регистром

#### Scenario: Rename including case-only

- **WHEN** запись переименовывается с пути, оканчивающегося на `take.mp4`, на путь, оканчивающийся на `Take.MP4`
- **THEN** `Rename` вызывается со старым путём из индекса и новым путём в регистре нового локального имени, и путь записи по inode после исполнения оканчивается на `Take.MP4`

#### Scenario: Journal op resolves path by inode

- **WHEN** исполняется операция журнала удаления или переименования, чей inode известен индексу, а регистр пути в записи отличается от индексного
- **THEN** путь, передаваемый backend, равен пути этого inode из индекса

#### Scenario: Delete uses index path and identity guard

- **WHEN** удаляется файл или каталог с путём в смешанном регистре (событие файловой системы, закрытие с удалением, сверка при старте)
- **THEN** `Delete` и гарт идентичности выполняются с путём записи по inode из индекса

#### Scenario: Placeholder open uses backend path byte for byte

- **WHEN** открывается плейсхолдер в каталоге `00PRODUCTION/01AUDIO`, известный индексу
- **THEN** `Open` получает путь, байт-в-байт равный пути записи в backend, и проба перед чтением находит запись по тому же пути

#### Scenario: Population preserves index path case

- **WHEN** выполняется наполнение каталога, записи которого уже есть в индексе с путями в регистре backend, или листинг каталога завершился ошибкой
- **THEN** пути существующих записей по inode остаются байт-в-байт равными; пути новых записей строятся из пути каталога и имени листинга без изменения регистра

### Requirement: Mount Root Matching Case-Insensitivity

Сопоставление корня монтирования в `fsPathOf` SHALL выполняться без учёта регистра; остальная часть пути SHALL сохранять регистр входа; относительный вход SHALL возвращаться без изменений. Ключи заданий выгрузки, супрессий, stuck-реестра и журнала SHALL формироваться в нижнем регистре независимо от регистра пути backend.

#### Scenario: Absolute path tail keeps case

- **WHEN** в `fsPathOf` передаётся абсолютный локальный путь, чей корень совпадает с корнем монтирования только без учёта регистра, а хвост содержит буквы в обоих регистрах
- **THEN** возвращается хвост с разделителем `/` и регистром, идентичным входу

#### Scenario: Relative input unchanged

- **WHEN** в `fsPathOf` передаётся относительный путь
- **THEN** он возвращается без изменений регистра

#### Scenario: Task keys case independent

- **WHEN** поступают два сигнала для путей, отличающихся только регистром
- **THEN** ключи заданий, супрессий и журнала для них совпадают (нижний регистр)

### Requirement: Deletion ENOENT Observability

При ENOENT от backend при удалении записи, известной индексу, удаление SHALL завершаться успешно с признаком `backend=absent` и WARN; при существующей записи признак и WARN SHALL отсутствовать. Если листинг родителя содержит ровно одну запись, отличающуюся от пути только регистром, с совпавшей идентичностью, удаление SHALL выполняться по этому пути с признаком `backend=deleted-case`; при неоднозначности удаление SHALL NOT выполняться с признаком `backend=ambiguous`.

#### Scenario: ENOENT on known entry is marked

- **WHEN** `Delete` для записи, известной индексу, возвращает ENOENT
- **THEN** операция завершается успешно, запись удаляется из индекса, в записи исхода есть признак `backend=absent` и WARN

#### Scenario: Existing entry deleted without marker

- **WHEN** `Delete` удаляет существующую запись backend
- **THEN** признак `backend=absent` и WARN отсутствуют

#### Scenario: Single case variant resolved with warning

- **WHEN** при ENOENT листинг родителя содержит ровно одну запись, отличающуюся от пути только регистром, с совпавшим inode
- **THEN** удаление выполняется по пути этой записи с признаком `backend=deleted-case` и WARN

#### Scenario: Ambiguous case variants refuse deletion

- **WHEN** при ENOENT кандидатов больше одного или их идентичность не совпадает
- **THEN** ничего не удаляется, признак `backend=ambiguous`, WARN

### Requirement: Index Case Repair At Startup

При первом старте на индексе без маркера приведения система SHALL до журнала, сверки при старте и старта наблюдателей переписать пути записей по inode по листингу backend от корня, спускаясь только в известные индексу каталоги. Маркер SHALL сохраняться в state-dir после завершения; при ошибке или недоступном backend маркер SHALL NOT сохраняться, пишется ERROR, приведение повторяется. Ключи byPath SHALL оставаться без изменений.

#### Scenario: Index without marker repaired

- **WHEN** индекс создан версией без приведения и не содержит маркера
- **THEN** до старта журнала, сверки и наблюдателей пути записей по inode становятся байт-в-байт равны путям backend, маркер сохранён

#### Scenario: Marker skips relisting

- **WHEN** state-dir содержит маркер приведения
- **THEN** листинг backend для приведения не выполняется

#### Scenario: Failed repair retries

- **WHEN** приведение завершилось ошибкой или backend недоступен
- **THEN** маркер не сохранён, пишется ERROR, приведение повторяется при следующем старте

Verified-by: pkg/cfprovider/ingest_test.go::TestBackendPathCaseStrictDouble [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/placeholders_test.go::TestFSPathOf [ЗАМЕНЯЕТ прежний lower-контракт]
Verified-by: pkg/cfprovider/backendpath_test.go::TestBackendPathCaseUploadKnownFile [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/backendpath_test.go::TestIndexRepairRewritesLegacyLower [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/backendpath_test.go::TestBackendPathCaseFetchPlaceholdersDir [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/backendpath_test.go::TestBackendPathCaseFetchProbe [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/backendpath_test.go::TestBackendPathCaseUploadNewFile [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/backendpath_test.go::TestBackendPathCaseMkdirAndCaseOnlyRename [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/backendpath_test.go::TestBackendPathCaseDeleteKnownCanonicalizes [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/backendpath_test.go::TestBackendPathCaseDeleteDirCanonicalizes [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/backendpath_test.go::TestBackendPathCaseJournalByIno [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/backendpath_test.go::TestBackendPathCaseDeleteAbsentMarker [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/backendpath_test.go::TestBackendPathCaseDeleteCaseRepair [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/backendpath_test.go::TestBackendPathCaseDeleteAmbiguous [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/backendpath_test.go::TestIndexRepairMarkerSkipsSecondRun [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/backendpath_test.go::TestIndexRepairFailureNoMarker [НОВЫЙ ТЕСТ]
