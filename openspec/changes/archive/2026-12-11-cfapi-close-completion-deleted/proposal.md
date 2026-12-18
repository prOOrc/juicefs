# Proposal: cfapi-close-completion-deleted

## Why

Живой дефект 07.12 (воспроизведён 2/2, диагностик 7.1 echo-identity): `rm` файла,
выгрузка которого ещё не финализирована, не доставляет провайдеру NOTIFY_DELETE —
приходит только CLOSE_COMPLETION с `Flags=0x1`. Классификатор `classifyNotifyClose`
(ingest.go:728-774) флаги не читает вовсе: при исчезнувшей записи `os.Stat` падает,
`boundedSyncState` отвечает «не плейсхолдер» → классификация «plain → upload» →
зомби-задание, снимаемое в `runIngest` строкой «cannot find; skipped»
(ingest.go:1315-1316). Объект остаётся в backend до стартовой сверки (reconcile).

Константа флага существует в биндинге — `CallbackCloseCompletionFlagDeleted` (0x1,
pkg/cfapi/consts.go:85-89), но не используется ни в одной ветке cfprovider.

Вывод архитектора 11.12: **дефект закрывается только с обеих сторон** — ветка по
флагу с гейтом «известная запись» не сработает, если запись к моменту колбэка нигде
не зарегистрирована (Flush прошёл, финализация сорвалась на обречённом файле).
Поэтому страхующая половина (journal OpDelete при «файл исчез» в финализации)
находится в парном change `cfapi-ingest-sync-guard` (порядок C → A → B).

## What Changes

- В `ingestRouter` (callback-путь, до `classifyNotifyClose`) — ветка для
  `CallbackCloseCompletionFlagDeleted`: снятие активной выгрузки, замена pending
  OpUpload на OpDelete, обработка «ядром удаления» `notifyDeletePath` при известной
  записи; никогда не «plain → upload». Watcher-путь в ветку не попадает
  (job собирается вручную с нулевым `Flags`).
- Гарантии журнала: после обработки в журнале нет OpUpload этого файла; есть
  OpDelete, если у провайдера была выгрузка или запись.
- Исправление устаревшего комментария ingest.go:1374-1377 (обещает
  NOTIFY_FILE_DELETED, который фильтр в этом сценарии не доставляет).

## Impact

- Код: `pkg/cfprovider/ingest.go` (выделение «ядра удаления» из `notifyDeletePath`
  чистым переносом + ветка в роутере). Ничего в `pkg/cfapi` (биндинг уже несёт
  константу и FileID в задании).
- Спека: `domain-cfapi-provider` — ADDED ×2 (поведение новое, CLOSE_COMPLETION в
  SoT не описан). `domain-cfapi-events-consumer` — не затрагивается (поведение
  консумера не меняется).
- Порядок применения: **C → A → B**; A не трогает `finalizeIngest` — полный прогон
  дефекта №1 на стенде после B.
