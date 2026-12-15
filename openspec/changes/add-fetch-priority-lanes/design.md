# Design: add-fetch-priority-lanes

Решение архитектора по картам explorer (fetch.go:106/:143/:208/:605, dispatcher.go:240,
progress.go:136, hydration.go; агрегатор @f2037a43). Спека — дельта
`specs/fetch-priority-lanes/spec.md`.

## Context
Пул FETCH_DATA: workers=N, очередь Dispatcher (FetchData 4096 + overflow 256), FIFO без
приоритетов. Агрегатор add-fetch-aggregator @f2037a43 уже читает гиганты порциями, то есть
гигантская джоба прерываема между порциями. Отмена — job.Cancel (dispatcher.go:240).

## Decisions
- D1. Две полосы внутри планировщика; Dispatcher не меняется; один фидер; legacy-режим
  обходит планировщик.
- D2. Классификация — чистая функция; HighLenMax = порог порционирования.
- D3. HIGH-first; LOW-слоты = workers - reserve; резерв адаптивный (после прихода HIGH
  в окне HighGrace=60с доля workers/ReserveRatio=3 держится свободной от LOW).
- D4. Уступка между порциями с билетами (ровно одна на ждущую HIGH); без ответа ядру
  (errFetchYielded); бюджет уступок MaxPreempt=3 → защита.
- D5. Пауза — sentinel-файл `<state-dir>\hydration-paused`, поллинг 2с; HOLD (джобы
  держатся в полосе), не fail-fast.
- D6. Aging — голова LOW, ждавшая AgeAfter=60с (пауза не считается), → хвост HIGH
  с защитой, не чаще раза в AgeAfter.
- D7. Отдельный маркер `[progress] queue: high=N low=M active=K paused=B yielded=U
  high_wait_ms=W`; эмиссия при старте, по изменению, каждый тик при непустом состоянии;
  в простом состоянии без паузы — тишина.
- D8. Память: `container/list` (уступившая джоба с буфером десятки МиБ не держится
  срезом массива).

## Код (эскиз архитектора)
`pkg/cfprovider/fetch_lanes.go`: типы fetchLane (laneHigh/laneLow), errFetchYielded,
laneJob (job, lane, enqAt, preempt, protected, fromHigh, ticket, pauseYld),
fetchLanesConfig (Enabled, PauseFile, HighLenMax=порог порционирования, PausePoll=2s,
PreemptAfter=1s, MaxPreempt=3, AgeAfter=60s, HighGrace=60s, ReserveRatio=3),
fetchLanes (mu, wake chan, high/low list.List, runHigh/runLow/idle/yielding, paused,
lastHighAt/lastPromoAt, yieldTotal, highWaitMax).

API: admit(job, length, selfInitiated, hintedHigh); acquire(afterYield) (*laneJob, bool);
shouldYield(lj) bool (вызывается обработчиком LOW между порциями); yieldBack(lj);
done(lj); setPaused(now, paused); run(stopC) — поллинг sentinel 2с; stop(); snapshot().

Хуки: фидер (то же выражение приёма, что fetchWorker:143) → admit; воркер — acquire →
handleFetchData(job, yld-хук) → done/yieldBack; точка уступки в readFetchPortioned
перед каждой порцией (`if yld != nil && yld() { return 0, errFetchYielded }`);
handleFetchData возвращает errFetchYielded ДО ответа ядру; printQueueMarker на тике
progress.go (:136).

Порядок блокировок: a.mu → h.mu не задействованы (агрегатор отдельно); все ожидания
вне мьютексов; сигнал на admit/done/yieldBack/снятии паузы/тике (нет потерянных
пробуждений).

## Классификация (важно)
Инициатор: по логам весь FETCH_DATA приходит на соединение движка (self) — поэтому
рабочее правило = len: self и len ≤ HighLenMax (= порог порционирования, 8МиБ) → HIGH;
giant → LOW; foreign → HIGH всегда. Пины/батчи (self, гиганты) → LOW (фоновые);
интерактивные чтения (малые) → HIGH.

## Инварианты и проверки
- Нет потерянного пробуждения: сигнал на admit, done, yieldBack, снятии паузы и на
  каждом тике (истечение HighGrace, aging).
- Число уступок равно числу непокрытых HIGH (билеты в shouldYield).
- yielding симметрично: плюс в shouldYield (оба пути), минус в acquire(afterYield=true).
- Стоп: lanes.stop() там же, где завершается legacy-цикл воркера; фидер — в той же
  группе ожидания, что воркеры.

## Риски
- Пропускная способность не лечится: приоритизация убирает ожидание в очереди, не лимит
  600-900КБ/с/поток.
- Первая уступка может ждать конца порции 8МиБ (до ~12с вечером).
- Уступившая джоба перечитывается с начала (≤3 раз ≤24МиБ лишних); пауза перезапускает
  выполняемых гигантов.
- Память: удерживаемая гигантская джоба держит буфер, как при сегодняшнем ожидании.
- Overflow: при полосах фидер постоянно опустошает канал — overflow в production не
  срабатывает; код/тесты overflow не тронуты.
- Забытая пауза в 24/7 — бейдж в GUI обязателен (Change B).

## Non-goals
Дисковый кэш; IPC; изменение supervision-контракта; обязательные argv; инкрементальный
resume порций; отмена in-flight чтения внутри порции; пер-файловая сериализация;
тюнинг параметров флагами (кроме включения полос и PauseFile); UI (Change B).

## Открытые вопросы (к кодеру/стенду)
1. Инициатор pin-джоб — self или foreign (решить по коду initiatorOf; классификация
   len-ом работает в обоих случаях).
2. Реакция источников гидрации на cancel/таймаут фильтра (HOLD выбран — совпадает с
   сегодняшним долгим ожиданием в FIFO).
3. Порог self-джоб 8МиБ vs «пауза останавливает весь self-прогрев» — если пасс-джобы
   мелкие, пауза не остановит их: проверить размер джоб pass'а на стенде.
