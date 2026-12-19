# Spec Delta

## Purpose

Контракт подкоманды `juicefs clouddrive repair-inconsistent` — админ-команды отчёта и ремонта рассогласованного плейсхолдера («зомби»: STANDARD-запрос отвечает `OnDiskDataSize == 0`, а размер выделения показывает данные на диске — остаток прерванной гидратации). По умолчанию команда только сообщает; ремонт — с `--apply`, без отбрасывания данных: гидратация, сверка SHA-256 с backend, затем дегидратация примитивом дегидратации.

## ADDED Requirements

### Requirement: repair-inconsistent принимает META-URL и ровно один путь и ограничен корнем

Подкоманда `juicefs clouddrive repair-inconsistent META-URL PATH [--apply] [--keep-hydrated]` SHALL принимать ровно два позиционных аргумента; при ином числе — usage и ненулевой код без обращений к файловой системе. PATH вне `--root` SHALL давать `error code=outside_root`, каталог — `error code=is_directory`, несуществующий PATH — `error code=not_found`.

#### Scenario: нет аргументов или больше двух

- **WHEN** команда запущена без аргументов или с тремя аргументами
- **THEN** напечатан usage, код выхода ненулевой

Verified-by: cmd/clouddrive_repair_inconsistent_test.go::TestClouddriveRepairInconsistentUsageArgs [НОВЫЙ ТЕСТ]

#### Scenario: путь вне корня

- **WHEN** PATH не находится внутри `--root`
- **THEN** напечатано `error code=outside_root path=<PATH>`, код выхода 1

#### Scenario: каталог и несуществующий путь

- **WHEN** PATH — каталог, соответственно не существует
- **THEN** напечатано `error code=is_directory`, соответственно `error code=not_found`, код выхода 1

Verified-by: cmd/clouddrive_repair_inconsistent_test.go::TestClouddriveRepairInconsistentRegistered [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/inconsistent_cli_test.go::TestRepairInconsistentRefuses [НОВЫЙ ТЕСТ]

### Requirement: repair-inconsistent классифицирует цель до изменения

Цель — рассогласованный плейсхолдер: STANDARD-запрос отвечает `OnDiskDataSize == 0`, логический размер и размер выделения не меньше InconsistentAllocFloor (65536). Такая запись SHALL обрабатываться командой; плейсхолдер вне класса SHALL получать `skipped reason=consistent`; запись, не являющаяся плейсхолдером, — `error code=not_placeholder`.

#### Scenario: Рассогласованный плейсхолдер

- **WHEN** плейсхолдер размером 1 ГиБ отвечает `OnDiskDataSize == 0` при размере выделения 1 ГиБ
- **THEN** команда относит запись к классу и печатает `report` (без `--apply`)

#### Scenario: Здоровый плейсхолдер

- **WHEN** плейсхолдер размером 1 ГиБ отвечает `OnDiskDataSize == 0` при размере выделения 0
- **THEN** напечатано `skipped reason=consistent`, код выхода 0

#### Scenario: Гидратированный и обычный файлы

- **WHEN** `OnDiskDataSize` больше 0 либо запись не является плейсхолдером
- **THEN** напечатано `skipped reason=consistent`, соответственно `error code=not_placeholder`

Verified-by: pkg/cfprovider/inconsistent_cli_test.go::TestIsInconsistentPlaceholder [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/inconsistent_cli_test.go::TestRepairInconsistentReport [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfapi/cfapi_test.go::TestFileAllocationSize [НОВЫЙ ТЕСТ]

### Requirement: repair-inconsistent без --apply не изменяет запись

Без `--apply` команда SHALL только читать состояние (атрибуты, STANDARD-запрос, размер выделения, индекс, листинг backend) и печатать `report`; ни одной мутации SHALL NOT выполняться.

#### Scenario: Отчёт без мутаций

- **WHEN** команда запущена над рассогласованным плейсхолдером без `--apply`
- **THEN** напечатано `report size=<S> on_disk=0 alloc=<A>`, в журнале вызовов операций только чтения, STANDARD-запрос и размер выделения записи не изменились

Verified-by: pkg/cfprovider/inconsistent_cli_test.go::TestRepairInconsistentReport [НОВЫЙ ТЕСТ]

### Requirement: repair-inconsistent доказывает версию backend до мутации

До первой мутации команда SHALL требовать: запись известна индексу и FileIdentity равна её inode, плейсхолдер in sync с `ModifiedDataSize == 0`, запись backend — файл того же inode и размера. Иначе — отказ без мутаций: `not_in_index`, `not_synced`, `backend_mismatch`; ошибка листинга — `hub_unavailable`.

#### Scenario: Правка или отсутствие синхронности

- **WHEN** плейсхолдер вне in-sync либо его ModifiedDataSize больше 0
- **THEN** напечатано `error code=not_synced`, мутаций не было

#### Scenario: Запись backend расходится или недоступна

- **WHEN** inode или размер записи backend отличны от inode индекса и размера цели, либо листинг вернул ошибку
- **THEN** напечатано `error code=backend_mismatch`, соответственно `error code=hub_unavailable`, мутаций не было

Verified-by: pkg/cfprovider/inconsistent_cli_test.go::TestRepairInconsistentRefuses [НОВЫЙ ТЕСТ]

### Requirement: repair-inconsistent гидратирует, сверяет и дегидрирует

С `--apply` команда SHALL: гидратировать файл явной гидратацией диапазонами HydrateChunk; проверить `OnDiskDataSize == size`; сверить SHA-256 локальных данных с SHA-256 записи backend; при совпадении — дегидратировать примитивом дегидратации (кроме `--keep-hydrated`) и проверить пост-состояние: `OnDiskDataSize == 0`, размер выделения 0. Несовпадение SHA-256 — `hash_mismatch`, файл остаётся гидратированным.

#### Scenario: Успешный ремонт

- **WHEN** все проверки пройдены, гидратация завершена и SHA-256 совпали
- **THEN** напечатано `ok size=<S> on_disk=0 alloc=0 sha256=verified`, запись открывается лениво

#### Scenario: Расхождение содержимого

- **WHEN** SHA-256 локальных данных не равен SHA-256 записи backend
- **THEN** напечатано `error code=hash_mismatch hydrated=true`, дегидратация не вызывалась, файл остаётся гидратированным

#### Scenario: Оставить гидратированным

- **WHEN** задан `--keep-hydrated` и SHA-256 совпали
- **THEN** напечатано `ok … sha256=verified`, дегидратация не вызывалась

#### Scenario: Пост-состояние не достигнуто

- **WHEN** после дегидратации размер выделения остался больше 0 либо `OnDiskDataSize` больше 0
- **THEN** напечатано `error code=verify_failed`

Verified-by: pkg/cfprovider/inconsistent_cli_test.go::TestRepairInconsistentPostStateVerifyFailed [НОВЫЙ ТЕСТ]

Verified-by: pkg/cfprovider/inconsistent_cli_test.go::TestRepairInconsistentApply [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/inconsistent_cli_test.go::TestRepairInconsistentKeepHydrated [НОВЫЙ ТЕСТ]

### Requirement: repair-inconsistent выводит одну строку-итог

stdout команды SHALL содержать ровно одну строку с префиксом `[progress] repair-inconsistent: `: `report size= on_disk= alloc=`, `skipped reason=`, `ok size= on_disk= alloc= sha256=verified`, `error code= hydrated=`; `path=` — последний ключ, значение занимает остаток строки.

#### Scenario: Грамматика строки-итога

- **WHEN** команда завершена с каждым из четырёх исходов
- **THEN** напечатана ровно одна строка соответствующего вида; `path=` — последний токен

Verified-by: pkg/cfprovider/inconsistent_cli_test.go::TestRepairInconsistentLine [НОВЫЙ ТЕСТ]
Verified-by: cmd/clouddrive_repair_inconsistent_test.go::TestClouddriveRepairInconsistentLine [НОВЫЙ ТЕСТ]

### Requirement: repair-inconsistent завершается с кодом по исходу

Код выхода 0 SHALL соответствовать `report`, `ok`, `skipped`; код 1 — любому `error`. Отказы после гидратации SHALL NOT выполнять дальнейших мутаций: `hash_mismatch` и `dehydrate_failed` оставляют файл гидратированным; при `verify_failed` строка-итог печатает фактически измеренное состояние (`hydrated=`). Записи backend SHALL NOT изменяться.

#### Scenario: Коды выхода

- **WHEN** команда завершена с исходом `report`, `ok` или `skipped`, соответственно `error`
- **THEN** код выхода 0, соответственно 1

Verified-by: cmd/clouddrive_repair_inconsistent_test.go::TestClouddriveRepairInconsistentExitCodes [НОВЫЙ ТЕСТ]

#### Scenario: Отказ дегидратации

- **WHEN** примитив дегидратации вернул отказ после успешной сверки
- **THEN** напечатано `error code=dehydrate_failed hydrated=true`, файл остаётся гидратированным
