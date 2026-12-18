# Spec Delta

## Purpose

Contract of the `juicefs clouddrive broken [PATH] [--clear]` subcommand of the
AGIO Drive engine: a read-only report of placeholders marked broken (data objects
proven missing in the object storage) and the explicit clearing of those marks.

## ADDED Requirements

### Requirement: broken принимает не более одного пути и ограничен корнем

Подкоманда `clouddrive broken` SHALL принимать не более одного позиционного
аргумента PATH (относительный PATH разрешается от `--root`). При числе аргументов
более одного она SHALL напечатать usage и завершиться с ненулевым кодом, не
обращаясь к файловой системе. Если нормализованный PATH не лежит внутри каталога
`--root`, итог SHALL быть строкой `error code=outside_root path=<PATH>` и
ненулевым кодом выхода.

#### Scenario: два аргумента
- **WHEN** broken запущен с двумя путями
- **THEN** напечатан usage, код выхода ненулевой, каталог состояния не изменён
- **Verified-by**: cmd/clouddrive_broken_test.go::TestClouddriveBrokenRejectsTwoPaths [НОВЫЙ ТЕСТ]

#### Scenario: путь вне корня
- **WHEN** PATH не находится внутри `--root`
- **THEN** итоговая строка содержит `error code=outside_root`, код выхода ненулевой, каталог состояния не изменён
- **Verified-by**: cmd/clouddrive_broken_test.go::TestClouddriveBrokenOutsideRoot [НОВЫЙ ТЕСТ]

### Requirement: broken без PATH выводит отчёт всех меток

`clouddrive broken` без PATH SHALL напечатать строку `broken placeholders: <N>` и
затем по одной строке `inode <ino> since <RFC3339 UTC> reason=<reason> path=<fs путь>`
на каждую метку, в порядке лексической сортировки fs-пути; значение `path=`
занимает остаток строки, включая пробелы. Отчёт SHALL NOT изменять каталог
состояния и SHALL завершаться с кодом 0; отсутствующий журнал меток SHALL
означать нулевое число меток.

#### Scenario: метки есть
- **WHEN** в `broken.journal` две метки с разными путями
- **THEN** вывод начинается с `broken placeholders: 2` и содержит по одной строке `inode … since … reason=chunks-missing path=…` на метку в порядке сортировки путей, код выхода 0
- **Verified-by**: pkg/cfprovider/broken_cli_test.go::TestBrokenReportListsMarks [НОВЫЙ ТЕСТ]
- **Verified-by**: cmd/clouddrive_broken_test.go::TestClouddriveBrokenReport [НОВЫЙ ТЕСТ]

#### Scenario: журнал отсутствует
- **WHEN** в каталоге состояния нет `broken.journal`
- **THEN** вывод — `broken placeholders: 0`, код выхода 0, файл не создаётся
- **Verified-by**: pkg/cfprovider/broken_cli_test.go::TestBrokenReportListsMarks [НОВЫЙ ТЕСТ]

### Requirement: broken PATH выводит состояние одного пути

`clouddrive broken PATH` SHALL напечатать `path=<fs путь> broken=no` для записи без
метки и `path=<fs путь> broken=yes inode=<ino> since=<RFC3339 UTC> reason=<reason>`
для записи с меткой; сопоставление пути SHALL выполняться без учёта регистра.
Отчёт SHALL завершаться с кодом 0 и SHALL NOT изменять каталог состояния.

#### Scenario: запись помечена
- **WHEN** PATH соответствует метке с иным регистром букв
- **THEN** вывод — `path=<fs путь> broken=yes inode=<ino> since=<Since метки> reason=chunks-missing`, код выхода 0
- **Verified-by**: pkg/cfprovider/broken_cli_test.go::TestBrokenReportSinglePath [НОВЫЙ ТЕСТ]
- **Verified-by**: cmd/clouddrive_broken_test.go::TestClouddriveBrokenReport [НОВЫЙ ТЕСТ]

#### Scenario: запись не помечена
- **WHEN** PATH не имеет метки
- **THEN** вывод — `path=<fs путь> broken=no`, код выхода 0
- **Verified-by**: pkg/cfprovider/broken_cli_test.go::TestBrokenReportSinglePath [НОВЫЙ ТЕСТ]

### Requirement: broken --clear снимает метки

`clouddrive broken PATH --clear` SHALL снять метку пути и напечатать
`cleared path=<fs путь> marks=<0|1>` (число снятых меток); `clouddrive broken --clear`
без PATH SHALL снять все метки и напечатать `cleared all marks=<N>`. Снятие SHALL
выполняться добавлением надгробия в `broken.journal` и SHALL завершаться с кодом 0.
Ошибка записи в журнал SHALL давать строку `error code=state_dir` и код выхода 1.

#### Scenario: снятие метки пути
- **WHEN** выполняется `broken PATH --clear` для записи с меткой при работающем реестре serve
- **THEN** выведено `cleared path=<fs путь> marks=1`, повторный запуск выводит `marks=0`, реестр serve после `Sync` не находит метку
- **Verified-by**: pkg/cfprovider/broken_cli_test.go::TestBrokenClearPathAndAll [НОВЫЙ ТЕСТ]
- **Verified-by**: cmd/clouddrive_broken_test.go::TestClouddriveBrokenClear [НОВЫЙ ТЕСТ]

#### Scenario: снятие всех меток
- **WHEN** выполняется `broken --clear` без PATH при N метках в журнале
- **THEN** выведено `cleared all marks=<N>`, отчёт после снятия показывает `broken placeholders: 0`, код выхода 0
- **Verified-by**: pkg/cfprovider/broken_cli_test.go::TestBrokenClearPathAndAll [НОВЫЙ ТЕСТ]

### Requirement: Флаг --clear объявлен на родителе

Команда `clouddrive` SHALL предоставлять BoolFlag `--clear` среди флагов родителя
(значение читается действием подкоманды через parent-chain, как `--pin` у
`repair`) и подкоманду `broken` с `ArgsUsage` `[PATH] [--clear]` и action.

#### Scenario: Флаг и подкоманда зарегистрированы
- **WHEN** построена команда `clouddrive`
- **THEN** среди её флагов есть BoolFlag `--clear`, среди подкоманд — `broken` с `ArgsUsage` `[PATH] [--clear]` и непустым action
- **Verified-by**: cmd/clouddrive_broken_test.go::TestClouddriveBrokenFlagSurface [НОВЫЙ ТЕСТ]
- **Verified-by**: cmd/clouddrive_broken_test.go::TestClouddriveBrokenRegistered [НОВЫЙ ТЕСТ]
