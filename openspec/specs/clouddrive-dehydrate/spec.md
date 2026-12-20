# clouddrive-dehydrate Specification

## Purpose

Контракт подкоманды `juicefs clouddrive dehydrate`: аргументы и границы цели, подключение к hub и чтение каталога состояния до первой мутации, классификация записей до изменения, грамматика маркеров `[progress] dehydrate-tree:`, параллельная обработка целей, коды выхода и предел отсутствия прогресса. Исполнитель пакетной дегидратации для приложения agio Drive (дочерний процесс движка).

## Requirements

### Requirement: dehydrate принимает META-URL и ровно один путь и ограничен корнем

Подкоманда `juicefs clouddrive dehydrate META-URL PATH [--recursive]` SHALL принимать ровно два позиционных аргумента; относительный PATH разрешается от `--root`. При ином числе аргументов она SHALL напечатать usage и завершиться с ненулевым кодом без обращений к файловой системе. PATH вне `--root` SHALL давать `error code=outside_root`, каталог без `--recursive` — `error code=is_directory_without_recursive`, несуществующий PATH — `error code=not_found`.

#### Scenario: нет аргументов или больше двух

- **WHEN** dehydrate запущен без аргументов или с тремя аргументами
- **THEN** напечатан usage, код выхода ненулевой

#### Scenario: путь вне корня

- **WHEN** PATH не находится внутри `--root`
- **THEN** напечатано `error code=outside_root path=<PATH>`, код выхода ненулевой, ни одна запись не изменена

#### Scenario: каталог без рекурсии

- **WHEN** PATH — каталог и флаг `--recursive` не задан
- **THEN** напечатано `error code=is_directory_without_recursive path=<PATH>`, код выхода ненулевой

#### Scenario: несуществующий путь

- **WHEN** PATH не существует
- **THEN** напечатано `error code=not_found path=<PATH>`, код выхода ненулевой

#### Scenario: файл и каталог с рекурсией

- **WHEN** PATH — файл, либо PATH — каталог и задан `--recursive`
- **THEN** обработан файл, соответственно все файлы поддерева

Verified-by: pkg/cfprovider/dehydrate_cli_test.go::TestRunDehydrateRejectsOutsideRootAndDirWithoutRecursive [НОВЫЙ ТЕСТ]
Verified-by: cmd/clouddrive_dehydrate_test.go::TestClouddriveDehydrateRegistered [НОВЫЙ ТЕСТ]

### Requirement: dehydrate подключается к hub и читает каталог состояния до первой мутации

Команда SHALL открыть индекс движка в каталоге состояния (`--state-dir`; при пустом значении — каталог по умолчанию от `--volume-name`) и подключиться к hub по META-URL до обработки первой цели. Пустой каталог состояния без `--volume-name` SHALL давать `error code=no_state_dir`, отказ открытия индекса — `error code=state_dir_unavailable`, недоступный hub — `error code=hub_unavailable`; каждый исход — с ненулевым кодом выхода и без мутаций.

#### Scenario: каталог состояния не задан

- **WHEN** `--state-dir` пуст и `--volume-name` не задан
- **THEN** напечатано `error code=no_state_dir path=<PATH>`, код выхода ненулевой, ни одна запись не изменена

#### Scenario: индекс не открывается

- **WHEN** открытие индекса в каталоге состояния завершилось ошибкой
- **THEN** напечатано `error code=state_dir_unavailable path=<PATH>`, код выхода ненулевой

#### Scenario: hub недоступен

- **WHEN** подключение к hub по META-URL завершилось ошибкой
- **THEN** напечатано `error code=hub_unavailable path=<PATH>`, код выхода ненулевой, ни одна запись не изменена

Verified-by: pkg/cfprovider/dehydrate_test.go::TestDehydrateFatalLine [НОВЫЙ ТЕСТ]

### Requirement: dehydrate классифицирует записи до изменения

До первой мутации dehydrate SHALL обойти PATH (`filepath.WalkDir`, файлы) и для каждой записи прочитать атрибуты и логический размер (GetFileAttributesEx, без открытия файла) и STANDARD-информацию. Плейсхолдер с логическим размером 0 или с `OnDiskDataSize == 0` SHALL получать `skip reason=already_dehydrated`. Ошибка чтения состояния, отличная от «не плейсхолдер», SHALL давать `file index=<i> state=failed code=unknown` и ненулевой код выхода.

#### Scenario: уже дегидратированные записи пропускаются

- **WHEN** под PATH лежат дегидратированный плейсхолдер и плейсхолдер нулевого размера
- **THEN** для обоих выведен `skip` с `reason=already_dehydrated`, мутации не вызывались

#### Scenario: обычные файлы пропускаются

- **WHEN** под PATH лежит обычный файл без атрибута RECALL_ON_DATA_ACCESS, неизвестный индексу
- **THEN** выведен `skip` с `reason=not_placeholder`, записи не изменены

#### Scenario: запись с ожидающей выгрузкой пропускается

- **WHEN** под PATH лежит обычный файл, для которого журнал операций содержит ожидающую выгрузку
- **THEN** выведен `skip` с `reason=not_uploaded`, запись не изменена

#### Scenario: символьная ссылка не является целью

- **WHEN** при обходе встречена запись с атрибутом REPARSE_POINT без атрибута RECALL_ON_DATA_ACCESS
- **THEN** выведен `skip` с `reason=not_placeholder`, STANDARD-запрос и мутации не выполнялись

#### Scenario: жёсткая ошибка классификации не маскируется

- **WHEN** чтение STANDARD-информации записи вернуло ошибку, не являющуюся «не плейсхолдер»
- **THEN** запись отмечена `file index=<i> state=failed code=unknown`, код выхода 1, прочие записи обработаны

Verified-by: pkg/cfprovider/dehydrate_cli_test.go::TestRunDehydrateSkipsDehydratedAndPlain [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/dehydrate_cli_test.go::TestRunDehydrateClassifyHardErrorFailsFile [НОВЫЙ ТЕСТ]

### Requirement: dehydrate выводит маркеры прогресса

dehydrate SHALL печатать в stdout строки с префиксом `[progress] dehydrate-tree: ` в грамматике `<verb> key=value … path=<остаток строки>` с глаголами: `begin files= bytes=`, `skip index= reason=`, `progress index= done= size=`, `file index= state= size=` (при `state=failed` — `code=`), `done`, `error code=`. Значение `path=` SHALL занимать остаток строки, включая пробелы. Префикс SHALL отличаться от `[progress] hydrate-tree:`.

#### Scenario: грамматика маркеров

- **WHEN** dehydrate обрабатывает каталог из трёх файлов: один гидратированный плейсхолдер, один дегидратированный, один обычный файл
- **THEN** stdout содержит `begin files=1 bytes=<S>`, `skip index=<i> reason=already_dehydrated`, `skip index=<j> reason=not_placeholder`, `progress index=0 done=<S> size=<S>`, `file index=0 state=ok size=<S>`, `done files=1 ok=1 skipped=2 failed=0 bytes=<S>`
- **AND** в каждой строке значение `path=` — последнее и занимает остаток строки

#### Scenario: отказ цели

- **WHEN** цель обработана с отказом
- **THEN** напечатана `file index=<i> state=failed code=<CODE> size=<S> path=<FILE>`, где CODE — причина отказа

Verified-by: pkg/cfprovider/dehydrate_cli_test.go::TestRunDehydrateMarkerGrammar [НОВЫЙ ТЕСТ]

### Requirement: строка done подводит итог прогона

Строка `done files=<N> ok=<A> skipped=<K> failed=<F> bytes=<B>` SHALL подводить итог прогона: `files` — число целей списка дегидратации, `ok` — цели с исходом ok, `skipped` — записи, пропущенные при классификации, плюс цели с поздним skip после `begin`, `failed` — цели с отказом плюс записи с ошибкой классификации, `bytes` — сумма логических размеров целей. В строке `progress` `done` SHALL равняться сумме логических размеров обработанных целей, включая текущую.

#### Scenario: одна цель отказала

- **WHEN** из двух целей одна обработана с исходом ok, другая с отказом
- **THEN** итоговая строка содержит `done files=2 ok=1 skipped=0 failed=1`

#### Scenario: ошибка классификации не входит в files

- **WHEN** две записи отмечены `state=failed code=unknown` при классификации (жёсткая ошибка STANDARD-запроса и пустой ответ) и одна цель обработана с исходом ok
- **THEN** итоговая строка содержит `done files=1 ok=1 skipped=0 failed=2`

#### Scenario: цель пропущена при обработке (поздний skip)

- **WHEN** цель из списка дегидратирована после классификации параллельным процессом и примитив вернул исход «пропуск»
- **THEN** после `begin` напечатана `skip index=<i> reason=already_dehydrated path=<FILE>` без строк `progress` и `file` этой цели
- **AND** итоговая строка учитывает цель в `files` и в `skipped`: `done files=2 ok=1 skipped=1 failed=0`, код выхода 0

#### Scenario: учёт целей в итоговой строке

- **WHEN** в прогоне встречаются классификационные skip, ошибки классификации и поздние skip (в любом сочетании)
- **THEN** `files = ok + (failed − ошибки классификации) + поздние skip` и `skipped = классификационные skip + поздние skip`
- **AND** равенство `files = ok + skipped + failed` не гарантируется (пример: `done files=1 ok=1 skipped=0 failed=1`); состав проверяется по отдельности тестами сценариев «одна цель отказала», «ошибка классификации не входит в files» и «цель пропущена при обработке»

Verified-by: pkg/cfprovider/dehydrate_cli_test.go::TestRunDehydrateExitCodeFollowsFailures [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/dehydrate_cli_test.go::TestRunDehydrateClassifyHardErrorFailsFile [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/dehydrate_cli_test.go::TestRunDehydrateLateSkipPrintedAsSkip [НОВЫЙ ТЕСТ]

### Requirement: dehydrate обрабатывает цели параллельно и независимо

Цели SHALL обрабатываться не более чем `Parallel` исполнителями (дефолт 2), по одной цели на исполнителя. Отказ одной цели SHALL останавливать обработку только этой цели; остальные цели SHALL быть обработаны. Перед каждой целью SHALL проверяться отмена контекста; при отменённом контексте обработка SHALL остановиться без строк `done` и `error` и с ненулевым кодом выхода.

#### Scenario: отказ одной цели не останавливает остальные

- **WHEN** первая цель обработана с отказом
- **THEN** вторая цель обработана, обе строки `file` напечатаны

#### Scenario: отменённый контекст

- **WHEN** контекст команды отменён до начала обработки цели
- **THEN** новые цели не начинаются, строки `done` и `error` не печатаются, код выхода ненулевой

Verified-by: pkg/cfprovider/dehydrate_cli_test.go::TestRunDehydrateExitCodeFollowsFailures [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/dehydrate_cli_test.go::TestRunDehydrateContextCancelled [НОВЫЙ ТЕСТ]

### Requirement: dehydrate завершается с кодом по числу неудач

dehydrate SHALL завершаться с кодом 0, если каждая цель обработана с исходом ok или пропущена (включая пустой список целей), и с кодом 1 — при любом отказе: хотя бы один `state=failed`, ошибка обхода (`error code=walk_failed`), отказ целиком (`error code=<причина>`), предел отсутствия прогресса.

#### Scenario: все цели обработаны

- **WHEN** все цели обработаны с исходом ok или пропущены
- **THEN** код выхода 0 и итоговая строка `done … failed=0`

#### Scenario: есть неудача

- **WHEN** хотя бы одна цель отмечена `state=failed`
- **THEN** код выхода 1

Verified-by: pkg/cfprovider/dehydrate_cli_test.go::TestRunDehydrateExitCodeFollowsFailures [НОВЫЙ ТЕСТ]

### Requirement: dehydrate ограничен по отсутствию прогресса

Если ни одна цель не завершилась в течение `DehydrateStallTimeout` (60 секунд), dehydrate SHALL напечатать `error code=stall path=<PATH>` и вернуть код 1. Застрявший системный вызов SHALL прерываться выходом процесса.

#### Scenario: цель зависла

- **WHEN** вызов обработки цели не возвращается дольше срока отсутствия прогресса
- **THEN** напечатано `error code=stall path=<PATH>`, код выхода 1

Verified-by: pkg/cfprovider/dehydrate_cli_test.go::TestRunDehydrateStall [НОВЫЙ ТЕСТ]
