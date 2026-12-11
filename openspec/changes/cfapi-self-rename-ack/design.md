# Design: cfapi-self-rename-ack

## Решение

### 1. Гвард ACK в ветке self-rename

`notifyRenamePaths` (ingest.go:1396-1490): статус ACK живёт в defer (:1400-1405).
Ветка `selfRenameSuppressed` (:1439-1442) сейчас делает ранний return со
status=Success (дефолт), и defer отправляет ACK. Фикс: при срабатывании гейта
локальный флаг «без ACK» — defer не вызывает `AnswerRename`. Основание: ACK на
self-rename сегодня падает E_INVALIDARG (0x80070057), перенос проходит без
задержек — фильтр не ждёт; пропуск эквивалентен текущему поведению минус
заведомо невалидный вызов. ACK пользовательских rename и всех остальных веток
(:1443-1490) — без изменений.

### 2. Классификация HRESULT

`ClassifyFilterError` (errorclass.go:106-131): `HRESULTError` не матчится errno-
веткой (не syscall.Errno) и IsNotAPlaceholder распознаёт только код 0x80070178 —
всё прочее падает в FilterErrorInternal (:130). Новый кейс после
IsNotAPlaceholder: `errors.As(err, &cfapi.HRESULTError)` → код 0x80070057
(HRESULT_FROM_WIN32(87), E_INVALIDARG — шаблон identity.go:36-39) → новый класс
«stale-request» (Debug-лог у потребителя), прочие коды → Internal (как сейчас).
Потребители класса — diagnostics-логи (fetch.go:287/325, ingest.go:827/1685) —
поведение не меняют.

## Альтернативы

- Лог-фикс (понизить Warn до Debug): остаётся заведомо невалидный вызов
  CfExecute — отклонено архитектором, оставлено критерием отката.
- Повтор ACK с ретраем: фильтр запрос уже не знает — бессмысленно.
- Классифицировать ВСЕ HRESULT E_INVALIDARG как stale: код не уникален для
  этой ситуации — привязка к конкретному 0x80070057 + контекст вызова.

## Риски

1. Если фильтр всё же ждёт подтверждения self-rename где-то вне наблюдавшегося
   пути (каталог vs файл) — перенос зависнет. Критерий отката: стенд P-ACK на
   DIR_MOVED (файловый и каталоговый rename применителя).
2. Тест-контракт TestEventsFileRenamedEchoSuppressedInImest ожидает 3 ACK —
   правится на 2 (сознательное изменение контракта, зеркала rename не трогаются).
3. Новый класс в enum — String() и порядок значений; consumers по строке класса
   не ветвятся (проверено grep'ом волны dd74ad51).

## Windows-специфика

Всё в //go:build windows файлах; прогон plain go test на Windows.
