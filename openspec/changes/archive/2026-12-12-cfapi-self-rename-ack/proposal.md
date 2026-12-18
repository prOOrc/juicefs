# Proposal: cfapi-self-rename-ack

## Зачем

Каждый серверный перенос каталога (DIR_MOVED, применитель) рождает в defer
`notifyRenamePaths` (ingest.go:1400-1405) заведомо невалидный вызов
`CfExecute(ACK_RENAME)`: гейт эха `selfRenameSuppressed` (:1439-1442) пропускает
backend-работу, но defer всё равно отправляет ACK, который фильтр отклоняет
`0x80070057` (HRESULT_FROM_WIN32(87), E_INVALIDARG — запрос устарел) → Warn на
каждый перенос + класс internal в диагностике (`ClassifyFilterError`
HRESULTError не матчится — падает в FilterErrorInternal, errorclass.go:130).
Перенос при этом проходит без задержек — фильтр на этом подтверждении не ждёт.

Аудит 06.12 остаток (6); вердикт архитектора 11.12 вечер (change №2 из
F-08-волны; рекомендация принята, критерий отката на стенде P-ACK).

## Что меняется

1. **Гвард ACK**: в ветке `selfRenameSuppressed` (:1439-1442) отложенный ACK
   не отправляется — ранний return до ACK (поведение минус невалидный вызов;
   фильтр не ждёт — факт эмпирики DIR_MOVED).
2. **Классификация HRESULT**: `ClassifyFilterError` получает кейс
   `*HRESULTError`: код `0x80070057` — новый класс «устаревший запрос фильтра»
   (лог Debug), прочие HRESULT — internal (лог Warn как сейчас).

## Non-goals

- Изменение гейта self-rename, порядка `markSelfRename` до `renameFn`
  (events_apply.go:1436), логики пользовательских rename.
- ACK пользовательских rename — без изменений (defer как раньше).
- Прочие HRESULT-ошибки (вне 0x80070057) — прежняя классификация internal.
- Ретраи/повторы ACK.

## Capabilities

### Modified capabilities

- domain-cfapi-provider — два новых требования (ADDED): «Само-переименование
  без подтверждения фильтру» (с явным приоритетом над нормой эха требования
  «Распространение удалений, переименований и создания каталогов» — прецедент
  skip-гейта dd74ad51; MODIFIED не используется — last-writer-wins с живыми
  дельтами исключён), «Классификация HRESULT ошибок фильтра».

### Skip specs

- Остальные capabilities — поведение не меняется.

## Impact

- Код: pkg/cfprovider/ingest.go (:1399-1442) + pkg/cfapi/errorclass.go
  (+errorclass_test.go) + ingest_test.go.
- Тест-контракт: TestEventsFileRenamedEchoSuppressedInIngest
  (events_apply_test.go:2408-2455) ожидает `renameAckCount()==3` со
  StatusSuccess — фикс меняет ожидание на 2 (ACK само-переименования больше
  не отправляется); зеркала rename (:1738/:1778/:1807/:1970/:2566) без правок.
- Новых провайдеров Wire, миграций, зависимостей нет.

## Критерий отката

Если стенд P-ACK (серверный перенос каталога) покажет задержку или таймаут
переноса без ACK — вернуться к лог-фиксу (гвард снимается, остаётся
классификация HRESULT с Debug-логом).
