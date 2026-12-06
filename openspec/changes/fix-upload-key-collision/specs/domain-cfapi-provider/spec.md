## ADDED Requirements

### Requirement: Ключ задания выгрузки

Каждое задание, которое сверка ставит в очередь выгрузки (локальная часть сверки `RunLocalScan` и `reconcileDir` полного обхода), SHALL использовать в качестве ключа задания полный относительный путь записи в нижнем регистре — тот же формат, что у заданий классификации закрытия, сверки свежести и повторов журнала. Коалесцирование SHALL объединять только задания одной и той же записи: одноимённые записи разных каталогов SHALL ставиться как отдельные задания и SHALL выгружаться оба.

#### Scenario: Одноимённые записи в локальной сверке

- **WHEN** локальная часть сверки находит `a/doc.txt` без плейсхолдера и `b/doc.txt` — плейсхолдер вне in-sync
- **THEN** в очередь выгрузки переданы два задания с ключами `/a/doc.txt` и `/b/doc.txt`

#### Scenario: Одноимённые записи в reconcileDir

- **WHEN** `reconcileDir` вызывается для двух каталогов, в каждом есть одноимённая запись, подлежащая выгрузке
- **THEN** поставлены два задания с ключами, равными нижнему регистру полных путей записей

#### Scenario: Одноимённые записи не схлопываются

- **WHEN** коалесер получает задания с ключами `/a/doc.txt` и `/b/doc.txt` до истечения задержки
- **THEN** в пул выгрузки выходят оба задания

Verified-by: pkg/cfprovider/events_walk_test.go::TestLocalScanQueuesUploadKeyedByPath [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/reconcile_test.go::TestReconcileQueuesUploadKeyedByPath [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/ingest_test.go::TestDebouncerKeepsSameNameInDifferentDirs [НОВЫЙ ТЕСТ]
