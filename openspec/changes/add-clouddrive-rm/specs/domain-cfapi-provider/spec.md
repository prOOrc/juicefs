## ADDED Requirements

### Requirement: clouddrive rm Meta-Level Exact-Case Deletion Verb

Команда `juicefs clouddrive` SHALL предоставлять subcommand `rm` с формой
аргументов `META-URL PATH [PATH...]`. Для каждого `PATH` верб SHALL удалять
одну существующую запись — файл или пустую директорию — только через мета-слой
тем же стеком, что `ls`/`hash`, без точки монтирования и без доступа к данным
объектов. Матчинг имён — регистрозависимый (байт-в-байт к сохранённому имени);
пути интерпретируются относительно корня `--subdir`.

#### Scenario: Удаление файла

- **WHEN** `rm` вызван с `PATH`, называющим существующий файл
- **THEN** запись удалена из родителя, последующий lookup того же точного пути возвращает `ENOENT`, и результат для этого `PATH` — `removed`
- **Verified-by**: cmd/clouddrive_rm_test.go::TestClouddriveRmFile [НОВЫЙ ТЕСТ]

#### Scenario: Удаление пустой директории

- **WHEN** `rm` вызван с `PATH`, называющим существующую директорию без записей
- **THEN** запись удалена из родителя, последующий lookup того же точного пути возвращает `ENOENT`, и результат для этого `PATH` — `removed`
- **Verified-by**: cmd/clouddrive_rm_test.go::TestClouddriveRmEmptyDir [НОВЫЙ ТЕСТ]

#### Scenario: Регистровый сосед не затрагивается

- **WHEN** директория содержит две записи, имена которых отличаются только регистром, и `rm` вызван с точным именем одной из них
- **THEN** удалена только запись, чьё имя равно `PATH` байт-в-байт; другая запись и её поддерево не изменены; результат для этого `PATH` — `removed`
- **Verified-by**: cmd/clouddrive_rm_test.go::TestClouddriveRmExactCaseTwin [НОВЫЙ ТЕСТ]

#### Scenario: Имя, отличающееся только регистром, не найдено

- **WHEN** `rm` вызван с `PATH`, чьё имя отличается от существующей записи только регистром
- **THEN** ничего не удалено, существующая запись и её поддерево не изменены, и результат для этого `PATH` — отказ с `ENOENT`
- **Verified-by**: cmd/clouddrive_rm_test.go::TestClouddriveRmWrongCaseENOENT [НОВЫЙ ТЕСТ]

#### Scenario: Путь не существует

- **WHEN** `rm` вызван с `PATH`, который не существует, включая путь с несуществующим родителем
- **THEN** ничего не удалено и результат для этого `PATH` — отказ с `ENOENT`
- **Verified-by**: cmd/clouddrive_rm_test.go::TestClouddriveRmMissingENOENT [НОВЫЙ ТЕСТ]

#### Scenario: Непустая директория отказывается

- **WHEN** `rm` вызван с `PATH`, называющим директорию, содержащую хотя бы одну запись
- **THEN** ни сама директория, ни её потомки не удалены, и результат для этого `PATH` — отказ с `ENOTEMPTY`
- **Verified-by**: cmd/clouddrive_rm_test.go::TestClouddriveRmNonEmptyDir [НОВЫЙ ТЕСТ]

#### Scenario: Путь вне адресуемого корня отвергается

- **WHEN** `rm` вызван с `PATH`, содержащим сегмент `..` или обозначающим сам корень (`/`, `.`, пустой аргумент)
- **THEN** lookup и удаление для этого `PATH` не предпринимаются, и результат для него — отказ как неверный путь
- **Verified-by**: cmd/clouddrive_rm_test.go::TestClouddriveRmRejectsParentTraversal, cmd/clouddrive_rm_test.go::TestClouddriveRmRejectsRoot [НОВЫЙ ТЕСТ]

#### Scenario: Относительные пути и хвостовые разделители

- **WHEN** `rm` вызван с относительным `PATH` или с `PATH`, оканчивающимся разделителем
- **THEN** удаляется запись, адресуемая `normalizeFsPath(PATH)` — та же, которую `clouddrive ls` адресует тем же аргументом
- **Verified-by**: cmd/clouddrive_rm_test.go::TestClouddriveRmPathNormalization [НОВЫЙ ТЕСТ]

### Requirement: clouddrive rm Per-Path Results and Exit Status

`rm` SHALL обрабатывать каждый аргумент `PATH` независимо и в порядке
аргументов и SHALL продолжать с оставшимися аргументами после отказа. `rm`
SHALL репортить одну строку на `PATH`: `<path>: removed` на stdout при
удалении, `<path>: <причина>` на stderr при отказе. Код возврата SHALL быть
`0` тогда и только тогда, когда удалён каждый `PATH`, иначе `1`. `rm` SHALL NOT
схлопывать повторные аргументы `PATH`.

#### Scenario: Все пути удалены

- **WHEN** `rm` вызван с двумя или более `PATH`, каждый из которых называет удаляемую запись
- **THEN** каждая запись удалена, по одной строке `removed` на `PATH` в порядке аргументов, код возврата `0`
- **Verified-by**: cmd/clouddrive_rm_test.go::TestClouddriveRmAllRemoved [НОВЫЙ ТЕСТ]

#### Scenario: Частичный успех

- **WHEN** `rm` вызван с несколькими `PATH` и хотя бы один отказал с `ENOENT` или `ENOTEMPTY`
- **THEN** каждый другой `PATH` всё равно обработан и удалён, если удаляем; каждый отказавший `PATH` перечислен на stderr с причиной; код возврата `1`
- **Verified-by**: cmd/clouddrive_rm_test.go::TestClouddriveRmPartialSuccess [НОВЫЙ ТЕСТ]

#### Scenario: Отказ раннего пути не останавливает поздние

- **WHEN** первый `PATH` отказал, а поздний `PATH` называет удаляемую запись
- **THEN** поздняя запись удалена, результаты репортятся в порядке аргументов
- **Verified-by**: cmd/clouddrive_rm_test.go::TestClouddriveRmPartialSuccess [НОВЫЙ ТЕСТ]

#### Scenario: Повторный путь

- **WHEN** тот же `PATH` передан дважды и запись существует
- **THEN** первое вхождение удалено, второе отказывает с `ENOENT`, код возврата `1`
- **Verified-by**: cmd/clouddrive_rm_test.go::TestClouddriveRmRepeatedPath [НОВЫЙ ТЕСТ]

#### Scenario: Недостающие аргументы

- **WHEN** `rm` вызван без `META-URL` или без единого `PATH`
- **THEN** репортится ошибка использования, ненулевой код возврата, подключение к метасервису не предпринимается
- **Verified-by**: cmd/clouddrive_rm_test.go::TestClouddriveRmArgumentValidation [НОВЫЙ ТЕСТ]

### Requirement: clouddrive rm Deletion Policy Surface

`rm` SHALL удалять записи только вызовом `fs.Delete` на валидный `PATH`
(делегирование одиночным `Unlink`/`Rmdir`). Рекурсивное удаление
SHALL NOT применяться; trash-обходные опции SHALL NOT передаваться; собственные
флаги SHALL NOT определяться. Trash-размещение решает мета-слой по политике
тома. `rm` — только Windows-сборка.

#### Scenario: Удаление идёт только через fs.Delete

- **WHEN** `rm` удаляет валидный `PATH`
- **THEN** `fs.Delete` вызван ровно один раз для этого пути и никакой другой мутирующий метод файловой ручки не вызван
- **Verified-by**: cmd/clouddrive_rm_test.go::TestClouddriveRmUsesFsDelete [НОВЫЙ ТЕСТ]

#### Scenario: Trash-размещение следует политике тома

- **WHEN** `rm` удаляет файл на томе, чей мета-слой имеет включённый trash
- **THEN** удалённый файл присутствует в trash тома под trash-именем записи `<inode>_<name>`
- **Verified-by**: cmd/clouddrive_rm_test.go::TestClouddriveRmTrashPlacement [НОВЫЙ ТЕСТ]

#### Scenario: Нет собственных флагов

- **WHEN** инспектируется определение команды `rm`
- **THEN** она не объявляет флагов; применяются только флаги родительской `clouddrive`
- **Verified-by**: cmd/clouddrive_rm_test.go::TestClouddriveRmFlagSurface [НОВЫЙ ТЕСТ]

#### Scenario: Зарегистрирован среди остальных вербов

- **WHEN** команда `clouddrive` собирается на Windows
- **THEN** `rm` — один из её subcommands с usage аргументов `META-URL PATH [PATH...]`
- **Verified-by**: cmd/clouddrive_rm_test.go::TestClouddriveRmRegistered [НОВЫЙ ТЕСТ]
