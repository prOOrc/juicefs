## ADDED Requirements

### Requirement: repair принимает ровно один путь
Подкоманда `clouddrive repair` SHALL принимать ровно один позиционный аргумент PATH.
При другом числе аргументов она SHALL напечатать usage и завершиться с ненулевым
кодом, не обращаясь к файловой системе.
#### Scenario: нет аргументов
- **WHEN** repair запущен без PATH
- **THEN** напечатан usage, код выхода ненулевой
#### Scenario: два аргумента
- **WHEN** repair запущен с двумя путями
- **THEN** напечатан usage, код выхода ненулевой

### Requirement: repair отказывает вне sync root
repair SHALL завершаться с `error code=outside_root` и ненулевым кодом выхода, если
нормализованный PATH не лежит строго внутри каталога `--root`.
#### Scenario: путь вне корня
- **WHEN** PATH не находится внутри `--root`
- **THEN** итоговая строка содержит `error code=outside_root`, цель не изменена

### Requirement: repair классифицирует цель до изменения
Перед любым изменением repair SHALL определить состояние цели по атрибутам записи
каталога (GetFileAttributesEx, без открытия файла) в эффективном представлении
фильтра: биты REPARSE_POINT и OFFLINE в нём не видны (живой факт 16.12: все три API —
GetFileAttributesEx, FindFirstFile, os.Lstat — дают каталог минус эти биты), поэтому
признак плейсхолдера — pin-атрибуты PINNED|UNPINNED: движковые плейсхолдеры несут их
в любом состоянии гидратации, деградация их стирает. Если pin-атрибуты установлены,
итог — `skipped reason=placeholder` с кодом выхода 0. Если RECALL_ON_DATA_ACCESS не
установлен, итог — `error code=not_degraded`. RECALL без pin-атрибутов SHALL
трактоваться как деградировавший (путь ремонта). Для каталога — `error
code=is_directory`. Для несуществующей цели — `error code=not_found`.
#### Scenario: уже плейсхолдер
- **WHEN** у цели установлен UNPINNED или PINNED
- **THEN** итог `skipped reason=placeholder`, код выхода 0, цель не изменена
#### Scenario: обычный файл
- **WHEN** у цели нет ни pin-атрибутов, ни RECALL_ON_DATA_ACCESS
- **THEN** итог `error code=not_degraded`, код выхода ненулевой

### Requirement: identity берётся из индекса движка
Для деградировавшего файла repair SHALL брать inode из индекса движка в `--state-dir`
тем же lookup, что использует `status PATH` (IndexPathJournal + NewIndex +
Index.LookupPath). Индекс хранит только пары inode→путь — ожидаемый размер цели в
индексе недоступен; production-реализация Lookup SHALL сообщать «размер не задан».
Identity SHALL строиться как 8 байт LE inode (тот же формат, что makeCreateInfo).
При отсутствии записи итог — `error code=not_in_index`. Интерфейс RepairOps допускает
ожидаемый размер: когда он задан, repair SHALL при несовпадении с фактическим
размером цели давать `error code=size_mismatch size_index=<n> size_file=<n>`, а
постусловие SHALL включать равенство размера; когда размер не задан, эти проверки
SHALL пропускаться (размерные проверки покрыты тестами на фейках; в production они
не срабатывают).
#### Scenario: нет записи в индексе
- **WHEN** для PATH нет записи в индексе
- **THEN** итог `error code=not_in_index`, преобразование не вызывалось
#### Scenario: размер не совпадает при заданном ожидаемом размере
- **WHEN** ожидаемый размер задан и размер цели отличается от него
- **THEN** итог `error code=size_mismatch` с обоими размерами, преобразование не вызывалось

### Requirement: путь изменения ограничен по времени
repair SHALL выполнять открытие и преобразование цели под watchdog 30 секунд. По
истечении срока процесс SHALL напечатать `error code=open_timeout` и завершиться с
ненулевым кодом немедленно (выход из процесса прерывает застрявший в фильтре
системный вызов); цель SHALL считаться не изменённой. Watchdog SHALL покрывать и
само преобразование (CfConvertToPlaceholder открывает хендл GENERIC_READ|GENERIC_WRITE,
который на деградировавшем файле может висеть — живой спайк 16.12).
#### Scenario: открытие зависло
- **WHEN** открытие/преобразование не завершились за 30 секунд
- **THEN** напечатан `error code=open_timeout`, процесс завершён с ненулевым кодом

### Requirement: преобразование отбрасывает локальные данные
repair SHALL преобразовывать цель в плейсхолдер через ConvertToPlaceholderByPath с
identity из индекса и обезвоживающим набором флагов (задача-скачок 0.3 фиксирует
рабочий набор из CF_CONVERT_FLAGS, базовый кандидат Dehydrate|MarkInSync).
Существующие данные цели SHALL НЕ помечаться валидными. Логический размер файла
SHALL не изменяться преобразованием.
#### Scenario: успешное преобразование
- **WHEN** преобразование завершено без ошибки
- **THEN** у цели установлен REPARSE_POINT, логический размер сохранён,
  OnDiskDataSize равен 0

### Requirement: результат ok выдаётся только после проверки постусловия
После преобразования repair SHALL запросить состояние плейсхолдера и стандартную
информацию (PlaceholderStateByPath / PlaceholderStandardInfoByPath). Итог `ok`
печатается только если состояние валидно, OnDiskDataSize равен 0 и — когда ожидаемый
размер задан — логический размер равен size_index; иначе итог —
`error code=verify_failed`. Ошибка
преобразования даёт `error code=convert_failed`.
#### Scenario: постусловие не выполнено
- **WHEN** после преобразования OnDiskDataSize больше 0
- **THEN** итог `error code=verify_failed`, код выхода ненулевой

### Requirement: флаг --pin закрепляет только отремонтированный файл
С флагом `--pin` после успешного преобразования repair SHALL установить PINNED через
SetPinStateByPath. При ошибке итог — `error code=pin_failed`, преобразование
не откатывается. Для итога `skipped` pin не устанавливается.
#### Scenario: pin после ремонта
- **WHEN** repair запущен с `--pin` и преобразование успешно
- **THEN** у цели PinState PINNED, итог `ok`

### Requirement: итоговая строка
repair SHALL печатать в stdout ровно одну итоговую строку с префиксом
`[progress] repair: ` и завершать работу:
- `ok size=<n> on_disk=<n> path=<...>` — код выхода 0;
- `skipped reason=placeholder path=<...>` — код выхода 0;
- `error code=<code> path=<...>` — код выхода не 0 (для size_mismatch перед path
  дополнительно `size_index=<n> size_file=<n>`).
Значение `path` всегда последнее и занимает остаток строки, включая пробелы.
Текст диагностики SHALL выводиться в stderr, не в stdout.
#### Scenario: путь с пробелами
- **WHEN** PATH содержит пробелы
- **THEN** значение после `path=` равно PATH посимвольно

### Requirement: ремонт не выходит за пределы цели
repair SHALL НЕ изменять регистрацию sync root, НЕ обходить каталоги рекурсивно
и НЕ изменять ни один файл, кроме цели.
#### Scenario: соседние файлы
- **WHEN** repair успешно отремонтировал цель
- **THEN** остальные файлы каталога не изменены
