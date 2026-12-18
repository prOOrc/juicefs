## ADDED Requirements

### Requirement: hydrate принимает ровно один путь и ограничен корнем

Подкоманда `clouddrive hydrate` SHALL принимать ровно один позиционный аргумент PATH
(относительный PATH разрешается от `--root`) и опциональный флаг `--recursive`. При
ином числе аргументов она SHALL напечатать usage и завершиться с ненулевым кодом, не
обращаясь к файловой системе. Если нормализованный PATH не лежит внутри каталога
`--root`, итог SHALL быть `error code=outside_root` с ненулевым кодом выхода. Если PATH —
каталог без `--recursive`, итог SHALL быть `error code=is_directory_without_recursive`
с ненулевым кодом выхода. Несуществующему PATH SHALL соответствовать
`error code=not_found`.

#### Scenario: нет аргументов
- **WHEN** hydrate запущен без PATH
- **THEN** напечатан usage, код выхода ненулевой

#### Scenario: два аргумента
- **WHEN** hydrate запущен с двумя путями
- **THEN** напечатан usage, код выхода ненулевой

#### Scenario: путь вне корня
- **WHEN** PATH не находится внутри `--root`
- **THEN** итоговая строка содержит `error code=outside_root`, код выхода ненулевой, ни один файл не изменён

#### Scenario: каталог без рекурсии
- **WHEN** PATH — каталог и флаг `--recursive` не задан
- **THEN** итоговая строка содержит `error code=is_directory_without_recursive`, код выхода ненулевой

#### Scenario: каталог с рекурсией
- **WHEN** PATH — каталог и задан `--recursive`
- **THEN** обрабатываются все файлы поддерева

- **Verified-by**: pkg/cfprovider/hydrate_cli_test.go::TestRunHydrateRejectsOutsideRootAndDirWithoutRecursive [НОВЫЙ ТЕСТ]
- **Verified-by**: cmd/clouddrive_hydrate_test.go::TestClouddriveHydrateRegistered [НОВЫЙ ТЕСТ]

### Requirement: hydrate классифицирует записи до гидрации

До первого вызова гидратации hydrate SHALL пройтись по PATH (`filepath.WalkDir`, только
файлы) и для каждой записи прочитать логический размер (`GetFileAttributesEx`, без
открытия файла) и `OnDiskDataSize` (STANDARD-запрос). Запись, не являющаяся
плейсхолдером, SHALL получать `skip reason=not_placeholder`; запись с `OnDiskDataSize`
не меньше логического размера (включая пустые файлы) SHALL получать
`skip reason=already_hydrated`; гидратация таких записей SHALL NOT выполняться. Остальные
записи SHALL составлять список гидратации в порядке обхода. Ошибка чтения
`OnDiskDataSize`, отличная от «запись не является плейсхолдером», SHALL NOT маскироваться
пропуском: запись SHALL получить `file … state=failed code=hydrate_failed`, код выхода —
ненулевой. Ошибка `Lstat` цели, отличная от «не существует», SHALL давать
`error code=walk_failed` с ненулевым кодом выхода (`fs.ErrNotExist` — по-прежнему
`error code=not_found`).

#### Scenario: уже гидратированные и обычные файлы пропускаются
- **WHEN** под PATH лежат гидратированный плейсхолдер, обычный файл и дегидратированный плейсхолдер
- **THEN** для первых двух выведены `skip`, гидратация вызвана только для третьего
- **Verified-by**: pkg/cfprovider/hydrate_cli_test.go::TestRunHydrateSkipsHydratedAndNonPlaceholders [НОВЫЙ ТЕСТ]

#### Scenario: жёсткая ошибка классификации не маскируется
- **WHEN** чтение `OnDiskDataSize` записи вернуло ошибку, не являющуюся «не плейсхолдер»
- **THEN** запись отмечена `state=failed code=hydrate_failed`, код выхода 1, прочие файлы обработаны
- **Verified-by**: pkg/cfprovider/hydrate_cli_test.go::TestRunHydrateClassifyHardErrorFailsFile [НОВЫЙ ТЕСТ]

### Requirement: hydrate гидрирует файл диапазонами по 8 МиБ

Каждый файл списка гидратации SHALL гидрироваться последовательными диапазонами длиной
не более 8 МиБ, строго по порядку смещений, одним вызовом `CfHydratePlaceholder` на
диапазон (handle от `CfOpenFileWithOplock`). Диапазоны одного файла SHALL NOT выполняться
параллельно. Файлы SHALL обрабатываться не более чем `Parallel` исполнителями (дефолт
2). Отказ диапазона SHALL давать для файла `state=failed code=hydrate_failed` и SHALL NOT
останавливать обработку других файлов. Проверка отмены контекста SHALL выполняться перед
каждым диапазоном и каждым файлом.

#### Scenario: файл 20 МиБ
- **WHEN** гидрируется файл размером 20 МиБ
- **THEN** выполнены диапазоны [0, 8 МиБ), [8 МиБ, 16 МиБ), [16 МиБ, 20 МиБ) в этом порядке, одновременно в работе не более одного диапазона файла
- **Verified-by**: pkg/cfprovider/hydrate_cli_test.go::TestRunHydrateRangesAreSequential8MiB [НОВЫЙ ТЕСТ]

#### Scenario: отказ диапазона
- **WHEN** второй диапазон файла вернул ошибку
- **THEN** файл отмечен `state=failed code=hydrate_failed`, следующие диапазоны файла не выполнялись, прочие файлы обработаны
- **Verified-by**: pkg/cfprovider/hydrate_cli_test.go::TestRunHydrateExitCodeFollowsFailures [НОВЫЙ ТЕСТ]

#### Scenario: отменённый контекст
- **WHEN** контекст команды отменён между диапазонами
- **THEN** новые диапазоны и файлы не начинаются, строка-итог не печатается, код выхода ненулевой
- **Verified-by**: pkg/cfprovider/hydrate_cli_test.go::TestRunHydrateContextCancelled [НОВЫЙ ТЕСТ]

### Requirement: hydrate выводит маркеры прогресса

hydrate SHALL печатать в stdout строки с префиксом `[progress] hydrate-tree: ` в
грамматике `<verb> key=value … path=<остаток строки>`:

- `begin files=<N> bytes=<B> path=<PATH>` — после классификации (N — число файлов
  списка гидратации, B — сумма их логических размеров);
- `skip index=<i> reason=<already_hydrated|not_placeholder> path=<FILE>` — на каждую
  пропущенную запись;
- `file index=<i> state=ok size=<S> path=<FILE>` — на каждый гидрированный файл;
- `file index=<i> state=failed code=hydrate_failed size=<S> path=<FILE>` — на каждый
  файл с отказом;
- `progress index=<i> done=<конец диапазона> size=<S> path=<FILE>` — после каждого
  завершённого диапазона;
- `done files=<N> ok=<A> skipped=<K> failed=<F> bytes=<B> path=<PATH>` — итог;
  `files`/`bytes` считаются по списку гидратации: запись с отказом классификации не
  входит в `files`, но входит в `failed`, поэтому `files` может не равняться
  `ok + failed`;
- `error code=<код> path=<PATH>` — отказ команды целиком.

Значение `path=` SHALL занимать остаток строки, включая пробелы. Префикс SHALL
отличаться от `[progress] hydrate:` и `[progress] repair:`.

#### Scenario: грамматика маркеров
- **WHEN** hydrate обрабатывает каталог из двух файлов, один уже гидратирован
- **THEN** stdout содержит `begin files=1 bytes=…`, `skip index=1 reason=already_hydrated path=…`, `progress …`, `file index=0 state=ok size=… path=…`, `done files=1 ok=1 skipped=1 failed=0 bytes=… path=…`
- **Verified-by**: pkg/cfprovider/hydrate_cli_test.go::TestRunHydrateMarkerGrammar [НОВЫЙ ТЕСТ]

### Requirement: hydrate завершается с кодом по числу неудач

hydrate SHALL завершаться с кодом 0, если каждый файл списка гидратирован (или список
пуст), и с кодом 1 — при любом отказе: хотя бы один `state=failed`, ошибка обхода
(`error code=walk_failed`) или отказ целиком.

#### Scenario: все файлы гидрированы
- **WHEN** все файлы списка гидратации обработаны без ошибок
- **THEN** код выхода 0 и итоговая строка `done … failed=0`

#### Scenario: есть неудача
- **WHEN** хотя бы один файл отмечен `state=failed`
- **THEN** код выхода 1

- **Verified-by**: pkg/cfprovider/hydrate_cli_test.go::TestRunHydrateExitCodeFollowsFailures [НОВЫЙ ТЕСТ]

### Requirement: hydrate ограничен по отсутствию прогресса

Если ни один диапазон не завершился в течение `HydrateStallTimeout` (2 минуты), hydrate
SHALL напечатать `error code=stall path=<PATH>` и завершиться с кодом 1; застрявший
системный вызов SHALL прерываться выходом процесса.

#### Scenario: диапазон завис
- **WHEN** вызов гидратации диапазона не возвращается дольше 2 минут
- **THEN** напечатана `error code=stall`, код выхода 1
- **Verified-by**: pkg/cfprovider/hydrate_cli_test.go::TestRunHydrateStall [НОВЫЙ ТЕСТ]
