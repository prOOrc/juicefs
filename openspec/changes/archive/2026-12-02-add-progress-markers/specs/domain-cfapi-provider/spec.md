# Spec Delta: domain-cfapi-provider

## ADDED Requirements

### Requirement: Счётчики прогресса

`clouddrive serve` SHALL вести неотрицательные счётчики с момента старта процесса: гидрация — `active` (задания FETCH в работе), `queued` (ожидающие, без active), `done` (завершённые задания), `failed` (неудачные задания), `bytes` (прочитанные байты); выгрузка — `active` (выгрузки в работе), `queued` (файлы, ожидающие выгрузки, без active), `done` (файлы, доведённые до in-sync), `failed` (неудачные выгрузки), `bytes` (выгруженные байты).

#### Scenario: Монотонность
- **WHEN** завершаются задания гидрации и выгрузки
- **THEN** `done` и `bytes` только растут, `active` и `queued` неотрицательны

### Requirement: Периодический маркер гидрации

Пока `active>0` или `queued>0`, движок SHALL выводить раз в 2 секунды строку `[progress] hydrate: active=<int> queued=<int> done=<int> failed=<int> bytes=<int>`. По завершении серии SHALL выводиться одна финальная строка с `active=0 queued=0`. В простое строка SHALL NOT выводиться.

#### Scenario: Серия pin
- **WHEN** в живой serve поступают задания FETCH (например, от `clouddrive pin --recursive`), затем очередь исчерпана
- **THEN** в выводе есть строки с шагом 2 секунды и одна финальная с `active=0 queued=0`

### Requirement: Периодический маркер выгрузки

Аналогично для выгрузки: пока `active>0` или `queued>0`, движок SHALL выводить раз в 2 секунды строку `[progress] ingest: active=<int> queued=<int> done=<int> failed=<int> bytes=<int>` плюс одну финальную строку серии с `active=0 queued=0`.

#### Scenario: Копирование папки
- **WHEN** пользователь копирует папку в маунт и файлы проходят выгрузку
- **THEN** в выводе есть строки с шагом 2 секунды, `done` растёт по мере перехода файлов в in-sync, в конце финальная строка с `active=0`

### Requirement: Финальный маркер walk с полной статистикой

Строки `walk complete:` и `walk cancelled:` SHALL содержать тот же набор ключей, что и периодическая строка `walk:` (`dirs`, `files`, `skipped`, `conflicts`, `failed`, `pending`, `elapsed`), ровно один раз за walk.

#### Scenario: Короткий walk
- **WHEN** walk длится меньше 5 секунд (периодических строк `walk:` нет)
- **THEN** строка `walk complete:` содержит итоговые `files` и `dirs`

### Requirement: Формат и уровень маркеров

Маркеры прогресса SHALL выводиться уровнем INFO без флага verbose, одной строкой, с фиксированным порядком ключей, без кавычек и путей файлов в значениях.

#### Scenario: Уровень по умолчанию
- **WHEN** serve запущен без verbose
- **THEN** строки `[progress] hydrate:` и `[progress] ingest:` присутствуют в выводе процесса
