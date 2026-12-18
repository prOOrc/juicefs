# add-progress-markers — счётчики и маркерные строки прогресса движка

## Why

Клиент agio Drive v3 (change `add-mount-progress-ui` в agio-band/agio-drive) показывает прогресс монтирования в трее и окне, но движок не отдаёт никаких наблюдаемых сигналов: у гидрации и выгрузки счётчиков нет вовсе (только Debug/Info-логи per-file), у построения дерева есть только периодическая строка `walk:` без финальной сводки в машиночитаемой форме. Читать состояние снаружи некуда: у `clouddrive serve` нет HTTP/metrics-порта (осознанное решение D19).

## What Changes

- Накопительные счётчики с момента старта процесса: гидрация (active/queued/done/failed/bytes) и выгрузка (active/queued/done/failed/bytes).
- Периодическая маркерная строка `[progress] hydrate: …` и `[progress] ingest: …` (уровень INFO, каденс 2 с, только при активности, плюс одна финальная строка серии с active=0, queued=0).
- Финальная строка `walk complete:`/`walk cancelled:` с тем же набором ключей, что у периодической `walk:` (dirs, files, skipped, conflicts, failed, pending, elapsed).
- Контракт строк — совместный с клиентским change `add-mount-progress-ui`: одинаковые золотые строки в тестах обоих репо.

## Non-goals

- НЕ добавлять HTTP/metrics-порт в serve (D19 остаётся; мультимаунт = N процессов — порты конфликтуют).
- НЕ вводить оценку total для дерева и проценты.
- НЕ менять формат, каденс (5 с) и троттлинг периодической строки `walk:`.
- НЕ менять per-file логи (`ingest %s: uploaded %d bytes, in sync`, Debug-логи FETCH).
- НЕ добавлять новые CLI-флаги и настройки.
- НЕ менять логику ingestion/hydration — только наблюдаемость.

## Capabilities

### New Capabilities

- (нет)

### Modified Capabilities

- `domain-cfapi-provider`: ADDED-требования о счётчиках прогресса, периодических маркерных строках гидрации и выгрузки, финальной строке walk, формате и уровне маркеров.

## Impact

- Код: `pkg/cfprovider/` — fetch.go (счётчики гидрации), ingest.go (счётчики выгрузки), walk.go (финальная строка), provider.go (репортер, реестр счётчиков); тесты пакета.
- Клиент: agio-band/agio-drive change `add-mount-progress-ui` разбирает эти строки; релиз-связка образа движка и клиента синхронная (прецедент `cfapi_events_subscription`).
- Обратная совместимость: старый клиент просто пишет строки в журнал; новый клиент без нового образа работает в режиме деградации (только дерево).
