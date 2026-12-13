## ADDED Requirements

### Requirement: Self-Mutation Identity Registry

Поставщик SHALL вести в памяти реестр собственных мутаций с ключом `lower(fsPath)` и сроком жизни записи, равным окну самособытий. Запись SHALL содержать идентичности удалённого и размещённого собственной мутацией объекта (0 — неизвестна), признак завершения мутации, признак живого размещённого объекта и счётчик ожидаемых эхо `REMOVED` от watcher'а. Запись SHALL объявляться до системного вызова мутации и завершаться после него.

#### Scenario: Record expires with window

- **WHEN** после завершения собственной мутации прошло больше окна самособытий
- **THEN** записи нет и сигнал по пути обрабатывается

#### Scenario: Watcher REMOVED echo is consumed once

- **WHEN** собственная мутация удалила объект по пути P и приходят два сигнала watcher REMOVED по этому пути, файла по пути нет
- **THEN** первый сигнал подавляется, второй обрабатывается

### Requirement: Self-Mutation Signal Arbitration

При живой записи реестра решение о сигнале удаления принимает реестр, окно самособытий по пути — фолбэк: сигнал подавляется как эхо, если мутация объявлена и не завершена, его идентичность совпадает с идентичностью удалённого объекта записи, счётчик ожидаемых эхо `REMOVED` больше нуля или размещённый записью объект существует по пути; иначе — обрабатывается как пользовательский. Сигнал close с чужой известной идентичностью SHALL обрабатываться как пользовательский.

#### Scenario: Own removal echo is suppressed by identity

- **WHEN** собственная мутация удалила объект с идентичностью I по пути P и приходит сигнал удаления с FileID, равным I
- **THEN** сигнал подавляется без обращения к backend

#### Scenario: Real deletion of placed object inside window is processed

- **WHEN** собственная мутация разместила объект по пути P, окно самособытий ещё активно, и этот файл удалён пользователем
- **THEN** сигнал удаления по пути P обрабатывается как пользовательский

#### Scenario: Delete signal with foreign identity is not suppressed

- **WHEN** запись реестра жива по пути P и приходит сигнал удаления с FileID, не равным идентичностям записи
- **THEN** сигнал обрабатывается, даже если окно самособытий активно

#### Scenario: Zombie delete signal while placed object is alive is suppressed

- **WHEN** собственная мутация разместила объект по пути P, объект существует и приходит сигнал удаления
- **THEN** сигнал подавляется

#### Scenario: No record falls back to path window

- **WHEN** записи реестра по пути нет и окно самособытий активно
- **THEN** сигнал подавляется окном

#### Scenario: Unknown identity falls back to path window

- **WHEN** запись реестра жива, идентичности записи и сигнала неизвестны и окно самособытий активно
- **THEN** сигнал подавляется окном

#### Scenario: Mutation in flight suppresses delete signals

- **WHEN** мутация объявлена, не завершена, и приходит сигнал удаления по пути
- **THEN** сигнал подавляется

#### Scenario: Close signal with foreign identity bypasses window

- **WHEN** запись реестра завершена, окно самособытий активно, и приходит сигнал close с идентичностью, отличной от идентичностей записи
- **THEN** сигнал обрабатывается так же, как вне окна

### Requirement: Self-Mutation Arbitration Identity Source

Идентичность сигнала close SHALL извлекаться из `FileID` задания или из уже выполняемого `STANDARD`-запроса классификатора. Поставщик SHALL NOT выполнять второй запрос к фильтру и SHALL NOT обращаться к backend ради решения реестра.

#### Scenario: Identity uses the single STANDARD request

- **WHEN** классификатор обрабатывает сигнал close по пути с живой записью
- **THEN** к фильтру выполняется ровно один STANDARD-запрос, к backend обращений нет

Verified-by: pkg/cfprovider/ingest_test.go::TestSelfMutationGate_RecordExpiresWithWindow [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/ingest_test.go::TestSelfMutationGate_RemovedEchoConsumedOnce [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/ingest_test.go::TestSelfMutationGate_EchoSuppressedByIdentity [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/ingest_test.go::TestSelfMutationGate_RealDeletionOfPlacedProcessed [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/ingest_test.go::TestSelfMutationGate_ForeignDeleteNotSuppressed [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/ingest_test.go::TestSelfMutationGate_ZombieDeleteSuppressedWhileAlive [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/ingest_test.go::TestSelfMutationGate_NoRecordFallsBackToWindow [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/ingest_test.go::TestSelfMutationGate_UnknownIdentityFallsBackToWindow [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/ingest_test.go::TestSelfMutationGate_InFlightSuppressesDeletes [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/ingest_test.go::TestSelfMutationGate_CloseForeignIdentityBypassesWindow [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/ingest_test.go::TestSelfMutationGate_SingleStandardRequest [НОВЫЙ ТЕСТ]

## MODIFIED Requirements

### Requirement: Распространение удалений, переименований и создания каталогов

Удаление, переименование и создание каталога в sync root SHALL передаваться в backend только для записей, известных провайдеру как плейсхолдеры. Удаление sync root SHALL NOT передаваться в backend.

Уведомление об удалении, путь которого находится в окне супрессии собственного события (мутация применителя событий), SHALL завершаться успешным ответом без обращения к backend и без изменения индекса. Уведомление о переименовании SHALL считаться эхом переноса, выполненного применителем событий, только если его пара путей (старый, новый) совпадает с парой, записанной применителем в пределах окна супрессии; такое эхо SHALL завершаться успешным ответом без обращения к backend и без изменения индекса. Уведомление о переименовании с иной парой путей SHALL обрабатываться как операция пользователя независимо от окна супрессии. Окно супрессии пути — фолбэк: оно SHALL NOT подавлять сигнал, который реестр собственных мутаций (требование «Self-Mutation Signal Arbitration») обработал как пользовательский.

#### Scenario: Удаление плейсхолдера

- **WHEN** пользователь удаляет файл-плейсхолдер
- **THEN** `juicefs clouddrive ls <каталог>` больше не содержит запись

#### Scenario: Удаление локального файла до выгрузки

- **WHEN** удаляется новый локальный файл до завершения выгрузки
- **THEN** `ls` не содержит запись, задание выгрузки отменено

#### Scenario: Переименование

- **WHEN** переименовывается плейсхолдер
- **THEN** `ls` показывает запись под новым именем без старого

#### Scenario: Новый каталог

- **WHEN** в sync root создаётся каталог
- **THEN** `ls` родительского каталога содержит его

#### Scenario: Удаление sync root

- **WHEN** пользователь удаляет каталог sync root
- **THEN** `ls /` не пуст, при повторном запуске serve каталог пересоздаётся и регистрация действует

#### Scenario: Эхо удаления применителя

- **WHEN** применитель событий удалил плейсхолдер, и фильтр доставил уведомление об удалении того же пути с FileID, равным идентичности удалённого объекта, или с неизвестной идентичностью
- **THEN** уведомление завершено успешным ответом, обращений удаления к backend нет, индекс не изменён

#### Scenario: Эхо переноса применителя

- **WHEN** применитель событий перенёс запись из O в N, и фильтр доставил уведомление о переименовании с парой путей (O, N)
- **THEN** уведомление завершено успешным ответом, обращений переименования к backend нет, индекс не изменён

#### Scenario: Переименование пользователя в окне

- **WHEN** применитель событий перенёс запись из O в N, затем в пределах окна супрессии пользователь переименовал N в M
- **THEN** переименование N в M передано в backend: `ls` показывает M без N

Verified-by: pkg/cfprovider/ingest_test.go (существующие тесты распространения удаления и переименования)
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsFileDeletedEchoSuppressedInIngest [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsDirDeletedEchoSuppressedInIngest [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsFileRenamedEchoSuppressedInIngest [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsUserRenameAfterApplierRenamePropagated [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/ingest_test.go::TestUserDeleteOfPlacedObjectWithinWindowPropagates [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/ingest_test.go::TestSelfMutationGate_RemovedEchoConsumedOnce [НОВЫЙ ТЕСТ]
