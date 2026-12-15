# add-fetch-priority-lanes

## Why
Пул FETCH_DATA (pkg/cfprovider: startFetchPool fetch.go:106 → fetchWorker fetch.go:143 →
handleFetchData fetch.go:208) диспетчеризует джобы FIFO любому свободному воркеру. Батчи
фоновой гидрации по 61–78 МиБ (mount-progress-прогрев, pin'ы) занимают все воркеры на
минуты; интерактивное чтение (плеер открыл mov) стоит в очереди. Пользователь не может
ни влиять на порядок, ни остановить фон без рестарта движка. GO владельца 16.12: другая
приоритизация очереди и управление ею пользователем; режим 24/7.

## What Changes
- Планировщик с двумя полосами (HIGH/LOW) между очередью Dispatcher и воркерами:
  классификация по инициатору и длине, HIGH-first, резерв под интерактив, уступка
  LOW-джобы между порциями, aging для LOW.
- Пауза LOW-полосы без рестарта движка: sentinel-файл `<state-dir>\hydration-paused`,
  поллинг раз в 2 с.
- Маркер `[progress] queue: …` для аппа.
- Для существующих вызовов pool создаётся в legacy-режиме FIFO (существующие тесты не
  меняются); production-обвязка включает полосы явно.

## Capabilities
### New Capabilities
- `fetch-priority-lanes`: классификация, диспетчеризация, резерв, уступка, пауза, aging,
  маркер очереди.
### Modified Capabilities
- По имеющемуся контексту нет. Если в спецификациях форка есть требование о
  FIFO-диспетчеризации FETCH_DATA или закрытый список маркеров `[progress]` — добавить
  MODIFIED-дельту (проверить способность из change add-fetch-aggregator @f2037a43).

## Non-goals (запреты исполнителю)
- Не менять `Dispatcher` (канал FetchData, overflow), `OnCancelFetchData`
  (dispatcher.go:240), статусы CFAPI-ответов, формат параметров колбэков.
- Не менять размеры окон и порций агрегатора; в `readFetchPortioned` добавляется только
  точка проверки уступки.
- Не вводить IPC (named pipe, http); не менять supervision-контракт (argv при старте +
  stdout-маркеры + terminate); не добавлять обязательных argv.
- Не делать инкрементальный resume прочитанных порций и не отменять in-flight-чтение
  внутри порции.
- Не менять отсутствие per-файловой сериализации и FIFO внутри полос.
- Не редактировать существующие тесты и не включать в них полосы.
- Не ограничивать полосу пропускания и параллелизм к бэкенду; не менять логику
  mount-progress-прогрева и pin'ов.
- Не удалять sentinel-файл из движка: файлом управляет пользователь через апп.
- Без UI и изменений на стороне аппа (Change B add-hydration-queue-control).

## Impact
- `pkg/cfprovider/fetch_lanes.go` (новый), `pkg/cfprovider/fetch_lanes_test.go` (новый),
  `pkg/cfprovider/fetch.go`, `pkg/cfprovider/progress.go`. `dispatcher.go` не меняется.
- Ставится первым: Change B без него даёт нерабочую кнопку.
