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

## Решения кодера (16.12, реализация)

1. **state-dir (вопрос 1 дизайна).** У Provider поля stateDir нет; serve вычисляет
   его сам (`c.String("state-dir")`, дефолт `cfprovider.DefaultStateDir(volume)`).
   Пауза передаётся опцией `WithFetchLanes(on, pauseFile)`; serve wired
   `filepath.Join(stateDir, cfprovider.HydrationPausedFilename)`. Пустой PauseFile —
   sentinel не опрашивается (тесты/встраивание). Имя файла — экспортированная
   константа `HydrationPausedFilename` ("hydration-paused") — контракт для Change B.
2. **Тип джобы и Cancel (вопрос 2).** `job.Cancel` — `atomic.Bool`
   (pkg/cfapi/callbacks.go:78): планировщик читает `.Load()` при выборке
   (popReadyLocked — выбрасывание отменённых); handleFetchData сохраняет прежние
   проверки между порциями. Выброшенная при выборке отменённая джоба минует
   handleFetchData — хук `lanes.onDrop` (`p.fetchLanesOnDrop(d)`, wiring в
   startFetchPool) повторяет оба его отменных действия: сброс пер-файловых окон
   агрегатора (`p.fetchAgg.resetFile(j.FileKey, aggResetCancel)` — спека
   add-fetch-aggregator «Границы и сброс»; no-op для неизвестного ключа; иначе
   окна отменённого файла жили бы до TTL) и снятие с учёта диспетчера
   (`d.Complete` — иначе реестр activeFetch течёт); ответа фильтру нет (kernel
   сам отменил запрос) — по спеке. Порядок блокировок lanes.mu → agg.mu → d.mu
   нового цикла не образует (обратных путей нет).
3. **Границы уступки внутри порции (вопрос 3).** Уступка — ТОЛЬКО на границе
   порций readFetchPortioned (перед каждой). Внутренние границы фрагментов
   fetchBlock внутри порции — не точка уступки: это in-flight чтение порции
   (non-goal «не отменять in-flight-чтение внутри порции»); монолитный путь
   readFetch не тронут.
4. **Остановка пула (вопрос 4).** Провайдерный канал `p.stopChan()` + ctx: воркеры
   и фидер — тот же select, что legacy (nextIngress); любой выход воркера вызывает
   `lanes.stop()` (идемпотентно, sync.Once — design.md «там же, где завершается
   legacy-цикл воркера»); run-цикл выбирает на stop и тоже зовёт stop(). Все
   горутины (run, фидер, воркеры) — в существующем p.wg. acquire блокируется на
   {wake, stopC} — закрытие stopC разблокирует всех.
5. **Проведка уступки в handleFetchData.** Сигнатура `handleFetchData(ctx, p, job,
   yld ...func() bool) error` — вариадик, существующие вызовы (тесты, bench,
   legacy-воркер) не менялись. Хук добирается в readFetchPortioned через
   fetchOrRead/readFetch (параметр); исход — `diag.yielded` (поле fetchDiag,
   пишет только воркер) → handleFetchData возвращает `errFetchYielded` ДО ответа
   ядру, без терминальной записи и учёта done/failed. На уступке `finish()` не
   зовёт `d.Complete` (реестр активных остаётся адресуемым для отмены джобы,
   ждущей в полосе), датчик hydrateActive снимается, буфер недоставленной порции
   возвращён пулу. Re-handling уступившей джобы: widening-решение идемпотентно
   (hydration.go: повторный lookup/observe с теми же границами даёт тот же исход),
   пере-доставка уже отгруженных порций принята design.md (риск «перечитывается с
   начала»); served() сессии посчитает джобу дважды (статистика T7, принято).
6. **Поля эскиза.** `fromHigh` не потребовалось: уступка всегда возвращает в LOW,
   aged-джобы живут в HIGH-очереди — HIGH-происхождение не представимо в LOW.
   Добавлено против эскиза: `idle` (свободные воркеры — член условия уступки
   «ждущих HIGH больше, чем свободных воркеров и уступающих»), `pauseStart`
   (заморозка aging при снятии паузы), `onDrop`, `now` (фейковые часы тестов),
   `stopC/stopOnce`.
7. **Reserve до первого HIGH.** `lastHighAt` инициализируется моментом создания
   планировщика — резерв активен в первые HighGrace после старта пула (буквальное
   «с последнего поступления HIGH» до поступления не определено; выбран
   защитный вариант).
8. **Заморозка aging на паузе.** `setPaused(false)` сдвигает enqAt джоб LOW,
   поставленных ДО начала паузы (pauseStart), на длительность паузы; джобы,
   поступившие/уступившие во время паузы, ждут с нуля. Переносы при паузе не
   выполняются (спека).
9. **high_wait маркера.** W = max(накопленное с прошлого вывода — ожидание взятых
   при выборке, текущее ожидание ждущих незащищённых HIGH), сбрасывается каждым
   снапшотом. Правило эмиссии сравняет «изменение в простом» по стабильной части
   снапшота БЕЗ high_wait: сброс W в простоте — не изменение состояния (иначе
   лишняя строка после каждой финальной).
10. **Первый тик маркера.** Пустое состояние на первом тике после старта пула —
    простой: тишина (спека «в простом состоянии без паузы — не выводиться»);
    «не позже первого тика» трактовано как потолок задержки первой эмиссии при
    непустом состоянии.
11. **hintedHigh.** Реестра high-подсказок в движке нет; production-фидер передаёт
    false; classifyFetch сохраняет параметр (чистая функция) — место под будущий
    реестр без изменения сигнатур.
12. **Validate параметров.** В отличие от WithFetchWatchdogTimeout (зажим <= 0 к
    дефолту), параметры полос принимаются как есть: спека ОПРЕДЕЛЯЕТ неположительные
    значения (HighGrace<=0 — резерв всегда; AgeAfter<=0 — переносы не ограничены;
    PreemptAfter<=0 — уступка без ожидания; MaxPreempt<=0 — уступок из-за HIGH нет).
    Зажимы только там, где семантика не определена: PausePoll<=0 → дефолт (таймер),
    ReserveRatio<1 → дефолт при создании, workers<1 → 1.
13. **Флаги serve.** Один флаг `--fetch-lanes` (дефолт ON — production-обвязка
    включает полосы явно; `--fetch-lanes=false` откат в FIFO; PauseFile — из
    state-dir без отдельного флага). Тюнинг-параметры — только With*-опции
    (non-goal «тюнинг параметров флагами»).
14. **Race-прогон.** `go test -race` на пакете не выполняется воспроизводимо вне
    change: checkptr-крэш при init (pkg/win/sid.go convertSidToUid →
    x/sys/windows getSidSubAuthority) до запуска тестов. Команды DoD гоняются
    без -race (как в gates).
