# Design: fix-cfapi-backoff-after-interrupted-hydration

Related Requirements: domain-cfapi-provider (MODIFIED-дельта этого change:
«Backoff файла после abandon и отвергнутых ответов»; ADDED — «Отвергнутый
ответ после ухода потребителя»). Соблюдаются без правок SoT-требования
«Отмена гидратации» (spec.md:227), «Диагностика таймаутов фильтра и FETCH»
(:601), «Формат и уровень маркеров» (:965), «Терминальность FETCH-гидрации»
(:1357), «fetch-job-diagnostics» (:1819) и неархивированные дельты
`add-fetch-priority-lanes` (specs/fetch-priority-lanes/spec.md:22, :89) и
`add-fetch-worker-release-antihang` («Дедлайн первого байта fetch-job»).
Строки кода — по дереву `3f9a122b`; факты стенда — `serve-int2e.log.err`
(сборка линии `929ac8c1`, 2026-12-19).

## Architectural Context

Действующие компоненты:

- `pkg/cfprovider/fetch.go` — `startFetchPool` (:123-192): при включённых
  полосах `newFetchLanesIfEnabled` → `lanes.onDrop = p.fetchLanesOnDrop(d)`
  (:152) → публикация `p.fetchLanesPtr.Store(lanes)` (:155) → фидер
  `fetchLanesFeeder` (:268-280; `explicit` по флагу колбэка :277-278),
  воркеры `fetchLanesWorker` (:293-325), `run`-цикл; legacy-ветка —
  `fetchWorker` (:244-256). `logFetchQueueWait` (:214-219) — читает
  `job.QueuedAt`. `fetchOutcomeOf` (:437-445): `term.hrFail` →
  `fetchOutcomeRejected`. `noteFetchOutcome` (:451-458): `l.noteOutcome(
  job.FileID, fetchOutcomeOf(run, term))` — единственный вызов; вызовы —
  `serveFetchJob` :627 (RESTART-путь) и :782 (общий путь). Отмена джобы:
  `readFetch` «canceled before start» (:1150-1157), между порциями
  (:1222-1229), `readFetchPortioned` (:1326-1331) — везде `diag.cancel`
  и ответ `StatusCloudFileRequestCanceled`.
- `pkg/cfprovider/fetch_lanes.go` — константы backoff (:102-108):
  `fetchBackoffBase` 2 с, `fetchBackoffMax` 30 с, `fetchBackoffIdleTTL`
  10 мин, `fetchBackoffCapAttempts` 3, `fetchBackoffLongCap` 10 мин;
  `fetchBackoff` (:114-118), `fetchOutcome` (:122-128); `fetchLanes`
  (:312-336; `backoff map[uint64]fetchBackoff` :331, `now` :316);
  `newFetchLanes` (:342-362); `admit` (:397-410); `pickLocked`
  (:465-486), `popReadyLocked` (:493-519; выброс отменённой :502-510 —
  `onDrop` вызывается под `l.mu`; удержание :511), `heldLocked`
  (:606-615), `firstPickableLocked` (:549-565), `pickableHighLocked`
  (:570-583); `noteOutcome` (:684-738): OK — `delete`, Abandoned/Rejected —
  попытка серии (:693-727), TTL-чистка (:731-735), `signal`.
- `pkg/cfprovider/fetch_run.go` — часы прогресса и abandon; исход
  Abandoned — только abandon с cancel-ответом (`fetchOutcomeOf` :438-440).
- `pkg/cfapi/dispatcher.go` — `Dispatcher` (:131-154), `OnFetchData`
  (:255-277; регистрация в реестре под `d.mu` :256-258, `job.QueuedAt =
  time.Now()` :261 — вне `d.mu`), `matchCancelFetchData` (:288-326:
  RequestKey либо равный диапазон, ≤1 задание; `cancelMatchNone`,
  `cancelMatchUnaddressed`, `cancelMatchEcho`, `cancelMatchStale`,
  `cancelMatchRequestKey`, `cancelMatchRange`), `OnCancelFetchData`
  (:339-357: флаг `hit.Cancel.Store(true)` :344-346 под `d.mu`, запись
  `CANCEL_FETCH_DATA … class= active= match=` :354 вне `d.mu`),
  `Complete` (:489-496).
- `pkg/cfapi/callbacks.go` — `FetchDataJob` (:66-104; `Cancel atomic.Bool`
  :78, `QueuedAt` :91-95), `CancelFetchDataJob` (:107-114: только ключи,
  `Flags`, `FileOffset`, `Length` — FileID не несёт).
- `pkg/cfapi/consts.go:57-59` — `CallbackCancelFlagNone`, `…IOTimeout` (0x1),
  `…IOAborted` (0x2). `pkg/cfapi/errorclass.go:190-195` —
  `ClassifyCancelFlags`: IOTimeout → `FilterErrorTimeout`, остальное →
  `FilterErrorCanceled`.
- `pkg/cfprovider/provider.go` — `DefaultFetchWatchdogTimeout` 60 с (:63),
  `DefaultFetchFirstByteTimeout` 30 с (:72), `fetchLanesPtr
  atomic.Pointer[fetchLanes]` (:146); `Start`: `CfConnectSyncRoot` и
  `p.conn = conn` (:808) — раньше `startFetchPool` (:866), т.е. колбэки
  приходят уже при регистрации наблюдателя; `Stop`: `p.fetchLanesPtr.
  Store(nil)` (:946).
- `pkg/cfprovider/avstall.go` — `avScanClassify` (:152-163; «основа A»:
  `0x8007018e` без отмены :153-155), `avScanHydrateAbortCodes` (:172-180),
  `avScanHydrateAborted` (:194-196).
- `pkg/cfprovider/fetch_wholefile.go` — `runWholeFileHydrate` (:223-249):
  `p.store.Hydrate` (:235), `result=err` (:237-247), `noteAVScanHydrateFailed`
  (:245).

Порядки блокировок сегодня: `l.mu` → `d.mu` (`popReadyLocked` → `onDrop` →
`d.Complete`). Обратного — `d.mu` → `l.mu` — нет; наблюдатель отмены обязан
сохранить это правило.

## Root Cause

| Шаг | Что происходит | Код / факт |
|---|---|---|
| 1 | Потребитель (редактор) убит; платформа отменяет его запросы: `CANCEL_FETCH_DATA flags=0x0` адресует 3 джобы из 6 (одна отмена — stale) | proposal F1; dispatcher.go:288-326, :339-357 |
| 2 | Ответы движка на эти запросы платформа отвергает `0x8007018e`; одна джоба успевает ответить отменой между порциями (принято) | :13303, :13317-13364 |
| 3 | `fetchOutcomeOf` даёт Rejected для каждого `hrFail` — признак зависания по замыслу D8 | fetch.go:437-445 |
| 4 | `noteOutcome` наращивает серию: 5 попыток → 2/4/8/60/120 с; `until` = последний терминал + 120 с | fetch_lanes.go:693-727 |
| 5 | Повторное открытие: джобы файла стоят в LOW, воркеры свободны; через 60 с платформа таймаутит и их; пользователь получает ошибку | proposal F2; fetch_lanes.go:606-615 |

Вердикт: механика backoff работает как задумано; дефект — в отсутствии
различия между «ответ отвергнут, потому что потребитель ушёл» и «ответ
отвергнут из-за зависания/таймаута/AV». Первый исход не говорит о здоровье
backend и не должен строить паузу.

Что не годится различителем (проверено по коду и журналу):

- **Флаг отмены.** В одном таймаутном заходе платформы (`18:58:31.799`)
  приходят и `flags=0x1 class=timeout`, и `flags=0x0 class=canceled`
  (:13404-13407). Флаг — только второй гвард, не единственный.
- **HRESULT.** `0x8007018e` одинаков у ухода потребителя, таймаута и основы A.
- **Флаг `job.Cancel` на терминале.** Ставится ≤1 заданию на колбэк
  (dispatcher.go:344-346); в W5ka флаг получили 3 из 6, отвергнуты 5; флаги
  колбэка в задании не хранятся (callbacks.go:78).
- **`avScanHydrateAborted`.** Знает только задача «весь файл»; порядок
  сводки и терминалов не гарантирован.
- **Только адресованная отмена.** Отмена при уходе потребителя бывает двух
  форм (proposal F5): диапазон задания целиком (W5ka — `match=range` ×3) и
  недоставленный остаток порционной доставки (W5k: `off=75497472
  len=192937984 … active=1 match=stale`, :10838; в W5ka четвёртая отмена
  `off=223698944 len=44736512` — `match=stale`, :13271). Остаток вложен в
  диапазон задания, но адресом не считается. Отметка только по адресованным
  отменам теряет класс порционных неявных джоб — закрытие во время них
  оставило бы серию как сегодня.
- **Возраст джобы на момент отмены** — годится: уход потребителя даёт отмену
  при возрасте 3,4 с (W5ka) и ≈11,4 с (W5k); таймаут фильтра — ровно через
  60 с после постановки.

## Goals / Non-Goals

**Goals:**

- Отвергнутые ответы, причиной которых стал уход потребителя, не строят и не
  удлиняют паузу файла — повторное открытие обслуживается без ожидания.
- Сценарий 17.12 (abandon и отвергнутые ответы без отметки) остаётся прежним
  дословно: 2 / 4 / 8 / 60 / 120 / 240 / 480 / 600 с.
- Различитель живёт в планировщике полос, состояние — в памяти, без I/O на
  пути ответа и на стеке колбэка, кроме короткой критической секции.

**Non-Goals (уровень дизайна):**

- Не распознавать уход потребителя по закрытию файла (close completion) и по
  отказу явной гидратации — отдельные источники со своей семантикой.
- Не отпускать уже удержанные паузой джобы и не снимать существующую серию.
- Не менять `pkg/cfapi/callbacks.go`, классификатор отмены и формат записи
  `CANCEL_FETCH_DATA`.

## Component Map

| Файл | Тип / функция | Статус | Роль |
|---|---|---|---|
| pkg/cfapi/dispatcher.go | поле `Dispatcher.onFetchCancel` | `[НОВЫЙ]` | Наблюдатель отмены, отнесённой к заданию; чтение и запись под `d.mu` (D2, D6, D9) |
| pkg/cfapi/dispatcher.go | `Dispatcher.SetOnFetchCancel(fn)` | `[НОВЫЙ]` | Регистрация/снятие наблюдателя (D2) |
| pkg/cfapi/dispatcher.go | `containFetchCancel(candidates, job)` | `[НОВЫЙ]` | Чистая функция: первое активное задание передачи, чей обязательный диапазон содержит диапазон отмены (D6) |
| pkg/cfapi/dispatcher.go | `OnCancelFetchData` (:339-357) | изменён | Атрибуция: адресованное задание либо `containFetchCancel` при `match=stale`; вызов наблюдателя вне `d.mu`, после записи `CANCEL_FETCH_DATA` (D2, D6) |
| pkg/cfapi/dispatcher.go | `OnFetchData` (:255-277) | изменён | `job.QueuedAt` присваивается под `d.mu` (D9) |
| pkg/cfprovider/fetch_lanes.go | `fetchFilterIOTimeout`, `fetchConsumerGoneMaxAge`, `fetchConsumerGoneTTL` | `[НОВЫЙ]` | Порог возраста и срок отметки (D3, D4) |
| pkg/cfprovider/fetch_lanes.go | поле `fetchLanes.consumerGone` (`map[uint64]time.Time`) | `[НОВЫЙ]` | Отметка «потребитель ушёл» по `FileID`, под `l.mu`; инициализация в `newFetchLanes` |
| pkg/cfprovider/fetch_lanes.go | `consumerGoneCancel(age, flags)` | `[НОВЫЙ]` | Чистый предикат отметки (D3) |
| pkg/cfprovider/fetch_lanes.go | `noteConsumerGone(fileID, age, flags)` | `[НОВЫЙ]` | Постановка/обновление отметки + Debug-запись (D7) |
| pkg/cfprovider/fetch_lanes.go | `consumerGoneLocked(now, fileID, queuedAt)` | `[НОВЫЙ]` | Нейтрализует ли отметка исход (D4) |
| pkg/cfprovider/fetch_lanes.go | `noteOutcome(fileID, out, queuedAt ...time.Time)` | изменён (сигнатура) | Вариадический момент постановки; ветка Rejected — нейтрализация (D5); TTL-чистка отметки |
| pkg/cfprovider/fetch_lanes.go | `fetchBackoffMarkText`, `fetchBackoffNeutralizedText` | `[НОВЫЙ]` | Чистые тексты Debug-записей (D7) |
| pkg/cfprovider/fetch_lanes.go | комментарий блока констант backoff (:92-101) | изменён (только комментарий) | Исключение после ухода потребителя |
| pkg/cfprovider/fetch.go | `Provider.fetchLanesOnCancel(lanes)` | `[НОВЫЙ]` | Наблюдатель: возраст по `job.QueuedAt`, предикат, отметка; no-op для снятого планировщика (D1, D8) |
| pkg/cfprovider/fetch.go | `startFetchPool` (:152) | изменён | `d.SetOnFetchCancel(p.fetchLanesOnCancel(lanes))` в ветке полос |
| pkg/cfprovider/fetch.go | `noteFetchOutcome` (:451-458) | изменён | Передаёт `job.QueuedAt` |
| pkg/cfprovider/fetch_run.go, fetch_diagnostics.go, avstall.go, fetch_wholefile*.go, fetch_aggregator.go, hydration.go, provider.go; pkg/cfapi/callbacks.go, errorclass.go, consts.go; cmd/ | — | без изменений | Инварианты I6, I7 |
| pkg/cfprovider/fetch_lanes_antihang_test.go | 15 тестов (13 — по дизайну; по ревью — `TestFetchLanesNeutralOutcomeKeepsExistingPause`, `TestFetchLanesConsumerGoneMarkRefresh`) | `[НОВЫЙ]` | Якоря MODIFIED/ADDED-требований |
| pkg/cfprovider/fetch_lanes_test.go | `(*fakeLaneClock).set` | `[НОВЫЙ]` (по ревью) | Запись времени фиктивных часов под `l.mu`: пре-существующие DATA RACE часов в `TestFetchLanesBackoffHoldsAndResets` и `TestFetchLanesLowSlotsAndReserve` под `-race` (пять строк присваивания переведены на хелпер) |
| pkg/cfapi/dispatcher_cancel_test.go | `TestDispatcherFetchCancelObserver` (+ конкурентный подтест), `TestContainFetchCancel` | `[НОВЫЙ]` | Контракт наблюдателя и атрибуции остатка |
| docs/en/deployment/agio-drive-antivirus-exclusion.md | раздел Limits, один пункт | изменён | Условие распознавания и его граница |

## Decisions & Rationale

| Решение | Почему |
|---|---|
| **D1. Различитель (вариант A): отмена, отнесённая к молодому заданию файла и не помеченная флагом IO timeout, ставит файлу отметку «потребитель ушёл».** Отметка — на уровне файла в планировщике полос. | Единственный наблюдаемый движком признак, разделяющий классы по журналу: уход потребителя — отмена при возрасте, много меньшем таймаута фильтра; таймаут — ровно через 60 с. Уровень файла, а не задания: в W5ka флаг получили 3 джобы из 6, отвергнуты 5 (F6) — отметка по заданию покрыла бы половину серии |
| **D2. Событие поставляет диспетчер (`pkg/cfapi`), политику знает провайдер.** `Dispatcher.SetOnFetchCancel` — наблюдатель, вызываемый вне `d.mu` с заданием-владельцем отмены. | Флаги колбэка, адресат и активные задания передачи видны только внутри `OnCancelFetchData` (dispatcher.go:349-353: «единственная точка, где видны cancel-флаги»); в задании — только `Cancel atomic.Bool`. Обёртка диспетчера в провайдере невозможна: `startFetchPool`, `finish` и тесты работают с конкретным `*cfapi.Dispatcher` (fetch.go:124, :533). Срез активных заданий под `d.mu` меняется на месте (`removeActiveLocked`), поэтому наблюдатель получает один указатель задания-владельца, выбранный под `d.mu`, а не срез. В `pkg/cfapi` — только адресация и уведомление: решение по возрасту и флагу принимает провайдер |
| **D3. Порог возраста — 45 с (3/4 наблюдённого IO-таймаута фильтра); флаг IO timeout исключает отметку при любом возрасте.** | Таймаут фильтра наблюдён на стенде только на 60 с и позже (W5ka: четыре отмены ровно через 60 с после постановки; W2c: ~65 с — design.md change fix-cfapi-hydration-restart-rejected, F5); запас 15 с покрывает джиттер доставки. Верхнюю границу задаёт время обслуживания джобы 44,7 МиБ на стенде — 35-38 с (F2): порог выше него, «закрыл, не дождавшись конца джобы» попадает в отметку. Половина таймаута (30 с) оставляла бы полосу 30-35 с неохваченной. Флаг — второй, независимый гвард на случай иного таймаута фильтра: в таймаутном заходе приходят оба значения (F5) |
| **D4. Нейтрален только исход задания, поставленного в очередь не позже отметки; отметка живёт 2 минуты.** | Платформа отменяет лишь запросы, существовавшие на момент закрытия хендла; задания нового открытия ставятся позже отметки, и их отказы подлинные (зависание, основа A детектора AV). Условие по моменту постановки не даёт отметке ослабить защиту основы A для нового открытия — «быстрый ретрай вреден, пока AV сканирует». Срок 2 минуты покрывает терминалы заданий, застрявших в `CfExecute` на момент отмены (W5ka: 8,9 с; потолок — таймаут фильтра), и ограничивает эффект для заданий до отметки. Повторная отмена молодого задания того же файла обновляет момент отметки (отсчёт — от последней отмены): второй уход потребителя покрывает и задания, поставленные между отменами; каждое продление требует новой отмены молодого задания без флага IO timeout (R9). По ревью (наблюдение A) — закреплено тестом |
| **D5. Нейтральность = запись `backoff` не трогается: серия не начинается, не удлиняется и не снимается. Abandoned и OK — как прежде.** | Существующая пауза может быть подлинной — отметка её не снимает и не отпускает удержанные джобы. OK (отменённая джоба ответила отменой, ответ принят) по-прежнему чистит запись — требование «терминал completed SHALL снимать удержание целиком»; в W5ka OK приходит первым (:13303). Abandoned — часы движка, не потребителя; амендимент 17.12 держится на нём |
| **D6. Отметку ставит отмена, отнесённая к заданию.** Задание-владелец — адресованное (`hit != nil`: RequestKey либо равный диапазон) либо, для отмены с диапазоном, не совпавшей ни с одним заданием (`match=stale`), первое активное задание передачи, чей обязательный диапазон содержит диапазон отмены (`containFetchCancel`). Не отнесённые отмены (`none`, `unaddressed`, `echo`) отмечают только факт в записи диспетчера. | Платформа отменяет порционную доставку остатком, а не исходным диапазоном (W5k: `off=75497472 len=192937984` для монолита `[0, 268435456)`; proposal F5) — без атрибуции по вложенности класс порционных неявных джоб остался бы с серией. Вложенность безопасна именно для отметки: она не останавливает чужую джобу, поэтому гвард «пересечение — не адрес» (D2 change fix-cfapi-cancel-key-aliasing) для флага сохраняется, а для отметки не нужен. Возраст считается у задания-владельца — при таймауте порционной доставки это сама зависшая джоба (≥60 с), не молодая соседняя. Отмена без диапазона и эхо отвеченного задания владельца не имеют — Open Questions O3 |
| **D7. Наблюдаемость — две Debug-записи с префиксом `FETCH_BACKOFF`: одна на отмену, поставившую отметку, одна на нейтрализованный исход.** | Гейт W5ka проверяет по журналу, что сборка несёт изменение и что все пять отвержений нейтрализованы; `age=` в записи отметки даёт статистику возрастов ухода для настройки порога (O2). Токены `FETCH_AV_STALL` и `[progress]` в текстах отсутствуют — их разбирают гейты; Warn не вводится: исход не аномалия |
| **D8. Legacy FIFO без изменений: наблюдатель регистрируется только в ветке полос; наблюдатель снятого планировщика — no-op по `p.fetchLanesPtr.Load() != lanes`.** | В legacy пауз и планировщика нет (спека «Полосы ДОЛЖНЫ включаться явно»). После `Stop` (`fetchLanesPtr.Store(nil)`, provider.go:946) поздний колбэк отмены не трогает снятый планировщик; `provider.go` не правится |
| **D9. `job.QueuedAt` присваивается под `d.mu`; наблюдатель читает его после критической секции диспетчера.** | Сегодня присваивание идёт вне `d.mu` (dispatcher.go:261) после регистрации в реестре (:257): отмена на другом потоке могла бы читать поле одновременно с записью. Под `d.mu` чтение наблюдателя получает happens-before; заодно возраст считается от того же момента, что и ожидание очереди (`logFetchQueueWait`) |
| **D10. Один коммит кода с тестами; откат — revert.** | Правка атомарна: наблюдатель без нейтрализации бесполезен, нейтрализация без наблюдателя недостижима |

Отвергнутые контуры:

| Контур | Вердикт | Почему |
|---|---|---|
| **B — отметка по отказу явной гидратации «весь файл»** (`avScanHydrateAborted`, avstall.go:194-196; `FETCH_WHOLE_FILE result=err`, fetch_wholefile.go:237-247) | Отвергнут для этого change (кандидат — O3) | Покрывает только задачу «весь файл» (CLI-гидрация, pin-revalidate, чтение без требования — мимо); порядок сводки и терминалов не гарантирован — в W5ka сводка пришла на 73 мс раньше первого отвержения (:13306 → :13317), но это не правило; таблица кодов «отмена потребителем или другим процессом» шире события; требует правки `fetch_wholefile.go` и новой связи исполнитель → планировщик |
| **C1 — не считать Rejected без abandon паузой** | Отвергнут | Ломает амендимент 17.12: класс «платформа таймаутит раньше часов движка» держится именно на Rejected (first-byte 30 с от взятия джобы, таймаут фильтра 60 с от запроса); ломает основу A — быстрый ретрай вреден, пока AV сканирует |
| **C2 — ограничить рост серии Rejected** (кап 30 с для Rejected, эскалация только для Abandoned) | Отвергнут | Тот же класс 17.12: ретрай каждые ~60 с на файл, конгестия прокси-слотов — то, что снимал амендимент |
| **C3 — сбрасывать серию при поступлении новой джобы файла** | Отвергнут | Платформа мгновенно пере-выдаёт запрос и при зависании (риск :595 design.md antihang: «пауза файла откладывает re-issue»); отличить пере-выдачу после ухода потребителя от пере-выдачи при зависании это и есть задача |
| **C4 — отметка по заданию** (`job.Cancel` на терминале: «отменённая джоба ответила отказом») | Отвергнут | Флаг ставится ≤1 заданию на колбэк: в W5ka покрыл бы 3 из 6 заданий, 3 отвержения из 5 остались бы в серии (2/4/8 с); флаги колбэка в задании не хранятся — таймаутную отмену с `flags=0x0` не отличить; джоба замечает флаг между порциями — через 8 с после отмены (F1) |
| **C5 — корреляция с `NOTIFY_FILE_CLOSE_COMPLETION`** (в W5ka — через 3 мс после отмен, :13272) | Отвергнут | Семантика «последнего хендла» уведомления контрактом не подтверждена (движок сам держит хендлы файла); нужен второй наблюдатель в диспетчере для очереди выгрузки, корреляция по времени и FileID; выгода поверх A не показана |
| **C6 — чистое окно времени после отметки** (нейтральны все отказы файла в течение N секунд) | Отвергнут | Нейтрализует и подлинные отказы нового открытия (основа A) на всё окно; условие D4 точнее и делает срок некритичным |
| **C7 — полоса возраста «≈60 с = таймаут фильтра», остальное — уход потребителя** | Отвергнут | Значение таймаута фильтра — не контракт; порог «меньше таймаута с запасом» (D3) ломается мягче: одна нейтрализованная попытка вместо ложной паузы |
| **C8 — флаг конфигурации / опция провайдера / переключатель отката** | Отвергнут | Вторая ветка поведения в планировщике; откат — revert |
| **Обёртка диспетчера в провайдере вместо наблюдателя** | Отвергнут | `p.dispatch.(*cfapi.Dispatcher)` — конкретный тип в `startFetchPool`, `finish`, тестах; обёртка ломает все утверждения типа |

## Execution Flow (после изменения)

A. W5ka, fileID=117795 (мгновения — по журналу `serve-int2e.log.err`):

   1. 18:57:07.151 — шесть явных джоб `flags=0x2`: `OnFetchData` под `d.mu`
      регистрирует и ставит `QueuedAt`; фидер — `admit`; джобы взяты.
   2. 18:57:10.526 — четыре `CANCEL_FETCH_DATA flags=0x0`. Три адресованы
      (`match=range`): флаг `Cancel` поставлен. Четвёртая (`off=223698944
      len=44736512`, `match=stale`) вложена в диапазон джобы `off=223694848
      len=44740608` — владелец найден по вложенности, флаг не ставится. По
      каждой — запись `CANCEL_FETCH_DATA … match=…`; наблюдатель →
      `fetchLanesOnCancel`: возраст 3,375 с, флага IO timeout нет →
      `noteConsumerGone(117795, …)` — отметка на 18:57:10.526, Debug
      `FETCH_BACKOFF fileID=117795: consumer gone mark set (cancel age=3375ms
      flags=0x0)` ×4.
   3. 18:57:18.502 — отменённая джоба отвечает отменой между порциями, ответ
      принят: исход OK → `delete(backoff, 117795)` (записи нет). Сводка
      `HYDRATE_SUMMARY … result=err`, `FETCH_WHOLE_FILE … result=err`,
      `av-stall: whole-file hydration canceled, event suppressed` — как прежде.
   4. 18:57:18.576 … 18:57:19.361 — пять отвергнутых ответов: `fetchOutcomeOf`
      → Rejected; `noteFetchOutcome` передаёт `QueuedAt` = 18:57:07.151;
      отметка жива, задание поставлено до неё → нейтрально. Debug
      `FETCH_BACKOFF fileID=117795: rejected outcome neutralized (consumer
      gone mark set 8.05s ago)` … `(… 8.835s ago)` — по одному на исход;
      записи `backoff[117795]` нет.
   5. 18:57:31.8 — повторная правка: монолит и четыре джобы `flags=0x0` берутся
      сразу (`worker picked job after queue wait 0s`), обслуживаются за
      35-38 с; Flush без ошибки.
   6. 18:59:10.5 — срок отметки истекает; запись удалится первым следующим
      `noteOutcome` любого файла.

B. Таймаут фильтра (класс 17.12): задание простояло в полосе или читается
   без ответа; через 60 с — `CANCEL_FETCH_DATA` с `flags=0x1` или `0x0`.
   Наблюдатель: возраст задания-владельца ≈60 с ≥ 45 с → предикат ложен,
   отметки и записи нет. Ответ-отмена отвергнут → Rejected → серия как прежде.
   Abandon по часам движка → Abandoned → серия как прежде. Остаточная форма
   таймаутной отмены порционной доставки (`match=stale`) владельцем даёт ту же
   зависшую джобу — её возраст ≥ 60 с.

C. Контроль W5k (закрытие в фазе чтения монолита 256 МиБ, возраст ≈11,4 с):
   отмена `off=75497472 len=192937984 flags=0x0` не равна диапазону монолита
   (`match=stale`), но вложена в него — владелец монолит, отметка поставлена,
   флаг отмены не ставится; единственный отвергнутый терминал нейтрален —
   паузы 2 с больше нет.

D. Legacy FIFO: `newFetchLanesIfEnabled` → nil, наблюдатель не регистрируется;
   `noteFetchOutcome` — no-op (as before).

E. `Stop` во время эпизода: `fetchLanesPtr.Store(nil)`; поздняя отмена →
   наблюдатель видит другой указатель → no-op.

## Эскизы кода

```go
// pkg/cfapi/dispatcher.go — Dispatcher (новое поле)
	// onFetchCancel — наблюдатель отмены, отнесённой к заданию (change
	// fix-cfapi-backoff-after-interrupted-hydration): вызывается вне d.mu с
	// заданием-владельцем отмены — адресованным (hit != nil) либо найденным по
	// вложенности диапазона отмены (containFetchCancel, отмена остатка
	// порционной доставки). Только уведомление: политики и I/O здесь нет —
	// решение, означает ли отмена «потребитель ушёл», принимает владелец
	// наблюдателя (pkg/cfprovider). nil — наблюдателя нет. Чтение и запись —
	// под d.mu: поле публикуется при старте пула, когда колбэки фильтра уже
	// приходят.
	onFetchCancel func(hit *FetchDataJob, cancel *CancelFetchDataJob)

// SetOnFetchCancel — зарегистрировать наблюдатель отмены (change
// fix-cfapi-backoff-after-interrupted-hydration); nil — снять. Наблюдатель
// вызывается на стеке колбэка вне d.mu и не должен блокироваться на I/O.
func (d *Dispatcher) SetOnFetchCancel(fn func(hit *FetchDataJob, cancel *CancelFetchDataJob)) {
	d.mu.Lock()
	d.onFetchCancel = fn
	d.mu.Unlock()
}

// containFetchCancel — первое (в порядке регистрации) активное задание
// передачи, чей обязательный диапазон содержит диапазон отмены
// [FileOffset, FileOffset+Length) (change fix-cfapi-backoff-after-
// interrupted-hydration, design.md D6): так платформа отменяет недоставленный
// остаток порционной доставки — диапазоном, не равным диапазону задания, поэтому
// адресом для флага Cancel он не является (match=stale). Для отметки файла
// вложенность достаточна: она не останавливает чужое задание. Отмена без
// диапазона (Length <= 0) владельца не имеет. Вызывается под d.mu.
func containFetchCancel(candidates []*FetchDataJob, job *CancelFetchDataJob) *FetchDataJob {
	if job.Length <= 0 || job.FileOffset < 0 {
		return nil
	}
	end := job.FileOffset + job.Length
	for _, j := range candidates {
		if j.RequiredOffset <= job.FileOffset && end <= j.RequiredOffset+j.RequiredLength {
			return j
		}
	}
	return nil
}

// OnFetchData — присваивание QueuedAt переносится под d.mu (остальное без
// изменений):
	d.mu.Lock()
	d.addActiveLocked(job) // регистрация до постановки: отмена возможна сразу
	// Точка отсчёта ожидания очереди (change cfapi-filter-timeout-diagnostics,
	// задача 1.2) — под d.mu: задание уже видно адресации отмены, и возраст
	// задания наблюдатель отмены читает под тем же замком (change
	// fix-cfapi-backoff-after-interrupted-hydration).
	job.QueuedAt = time.Now()
	d.mu.Unlock()

// OnCancelFetchData — тело критической секции и вызов наблюдателя (текст
// записи CANCEL_FETCH_DATA без изменений):
	d.mu.Lock()
	candidates := d.activeFetch[job.TransferKey]
	active := len(candidates)
	hit, match := matchCancelFetchData(candidates, d.echoes[:], job, d.now())
	if hit != nil {
		hit.Cancel.Store(true)
	}
	// Задание-владелец для наблюдателя (change fix-cfapi-backoff-after-
	// interrupted-hydration): адресованное задание либо — для отмены с
	// диапазоном, не совпавшей ни с одним заданием, — задание, чей диапазон
	// содержит диапазон отмены. Флаг отмены ставится только строгому
	// совпадению (hit); эхо, отмена без диапазона и передача без активных
	// заданий владельца не получают.
	owner := hit
	if owner == nil && match == cancelMatchStale {
		owner = containFetchCancel(candidates, job)
	}
	observe := d.onFetchCancel
	d.mu.Unlock()
	d.cancelled.Add(1)
	dispatcherLogger.Debugf("CANCEL_FETCH_DATA: …") // без изменений
	// Вне d.mu: наблюдатель берёт mu планировщика полос, а из-под него
	// вызывается d.Complete (fetchLanesOnDrop) — вложение d.mu → mu
	// планировщика запрещено.
	if owner != nil && observe != nil {
		observe(owner, job)
	}
	return nil
```

```go
// pkg/cfprovider/fetch.go — рядом с fetchLanesOnDrop

// fetchLanesOnCancel — наблюдатель отмены для планировщика полос (change
// fix-cfapi-backoff-after-interrupted-hydration, design.md D1-D3, D6): отмена,
// отнесённая диспетчером к заданию файла моложе fetchConsumerGoneMaxAge (задание
// адресовано либо диапазон отмены вложен в его диапазон) и не помеченная флагом
// IO timeout, ставит файлу отметку «потребитель ушёл» —
// отвергнутые ответы заданий, поставленных в очередь до отметки, серию паузы
// не строят. Вызывается на стеке колбэка CANCEL_FETCH_DATA вне mu диспетчера:
// только арифметика времени и короткая критическая секция планировщика.
// Планировщик снят (Stop: p.fetchLanesPtr больше не указывает на него) —
// no-op: наблюдатель переживает остановку пула, снятый планировщик — нет.
func (p *Provider) fetchLanesOnCancel(lanes *fetchLanes) func(*cfapi.FetchDataJob, *cfapi.CancelFetchDataJob) {
	return func(hit *cfapi.FetchDataJob, cancel *cfapi.CancelFetchDataJob) {
		if p.fetchLanesPtr.Load() != lanes {
			return
		}
		if hit.FileID == 0 || hit.QueuedAt.IsZero() {
			return // без FileID или момента постановки признака нет
		}
		age := time.Since(hit.QueuedAt)
		if !consumerGoneCancel(age, cancel.Flags) {
			return
		}
		lanes.noteConsumerGone(hit.FileID, age, cancel.Flags)
	}
}

// startFetchPool — после lanes.onDrop = p.fetchLanesOnDrop(d) (fetch.go:152):
		// Наблюдатель отмены (change fix-cfapi-backoff-after-
		// interrupted-hydration): только при полосах — в legacy FIFO пауз и
		// отметок нет. Диспетчер живёт с момента подключения — поле
		// читается и пишется под его mu.
		d.SetOnFetchCancel(p.fetchLanesOnCancel(lanes))

// noteFetchOutcome — единственная строка, которая меняется:
		l.noteOutcome(job.FileID, fetchOutcomeOf(run, term), job.QueuedAt)
```

```go
// pkg/cfprovider/fetch_lanes.go — после блока констант backoff

// Отметка «потребитель ушёл» (change fix-cfapi-backoff-after-interrupted-
// hydration): уход потребителя (хендл закрыт) платформа оформляет отменой
// его запросов и отвержением ответов на них (0x8007018e). Для планировщика
// полос такой отвергнутый ответ — не признак зависания: серия паузы файла
// после него не строится.
const (
	// fetchFilterIOTimeout — наблюдённый на стенде IO-таймаут фильтра: отмена
	// запроса приходит ровно через 60 с после FETCH_DATA (serve-int2e.log.err
	// 19.12: постановка 18:57:31.8 → CANCEL_FETCH_DATA 18:58:31.799894), с
	// флагом IO timeout или без него. Опорное значение для порога ниже.
	fetchFilterIOTimeout = 60 * time.Second
	// fetchConsumerGoneMaxAge — порог возраста задания-владельца отмены: 3/4
	// таймаута фильтра. Отмена молодого задания — потребитель закрыл хендл (W5ka:
	// 3,4 с; W5k: ≈11,4 с); отмена по таймауту приходит не раньше таймаута
	// фильтра (запас 15 с). Джоба 44,7 МиБ на стенде обслуживается 35-38 с —
	// порог выше: «закрыл, не дождавшись конца джобы» попадает в отметку.
	fetchConsumerGoneMaxAge = fetchFilterIOTimeout * 3 / 4
	// fetchConsumerGoneTTL — срок жизни отметки: терминалы заданий, застрявших
	// в CfExecute на момент отмены, возвращаются через секунды (W5ka: 8,9 с);
	// двух таймаутов фильтра достаточно. Дольше отметка мешала бы учёту
	// подлинных отказов заданий, поставленных до неё.
	fetchConsumerGoneTTL = 2 * fetchFilterIOTimeout
)

// consumerGoneCancel — чистый предикат отметки «потребитель ушёл»: отмена
// относится к заданию моложе fetchConsumerGoneMaxAge и не несёт флага IO
// timeout (CallbackCancelFlagIOTimeout — фильтр прервал запрос по своему
// таймауту; тот же класс, что ClassifyCancelFlags даёт «timeout»).
// Отрицательный возраст отметки не даёт.
func consumerGoneCancel(age time.Duration, flags uint32) bool {
	return age >= 0 && age < fetchConsumerGoneMaxAge && flags&cfapi.CallbackCancelFlagIOTimeout == 0
}

// noteConsumerGone — поставить или обновить отметку «потребитель ушёл» файла:
// момент — по часам планировщика. Debug-запись — по одной на вызов, вне mu.
// Вызывается наблюдателем отмены на стеке колбэка.
func (l *fetchLanes) noteConsumerGone(fileID uint64, age time.Duration, flags uint32) {
	if fileID == 0 {
		return
	}
	now := l.now()
	l.mu.Lock()
	l.consumerGone[fileID] = now
	l.mu.Unlock()
	logger.Debugf("%s", fetchBackoffMarkText(fileID, age, flags))
}

// consumerGoneLocked — нейтрален ли исход Rejected джобы файла (вызывается под
// l.mu): у файла жива отметка (не старше fetchConsumerGoneTTL) и джоба
// поставлена в очередь не позже отметки. Нулевой queuedAt (задание вне
// диспетчера) — не нейтрален: отметка действует только на задания с известным
// моментом постановки.
func (l *fetchLanes) consumerGoneLocked(now time.Time, fileID uint64, queuedAt time.Time) bool {
	if queuedAt.IsZero() {
		return false
	}
	at, ok := l.consumerGone[fileID]
	if !ok || now.After(at.Add(fetchConsumerGoneTTL)) {
		return false
	}
	return !queuedAt.After(at)
}

// fetchBackoffMarkText — чистая сборка Debug-записи отметки.
func fetchBackoffMarkText(fileID uint64, age time.Duration, flags uint32) string {
	return fmt.Sprintf("FETCH_BACKOFF fileID=%d: consumer gone mark set (cancel age=%dms flags=%#x)",
		fileID, age.Milliseconds(), flags)
}

// fetchBackoffNeutralizedText — чистая сборка Debug-записи нейтрализованного
// исхода; since — возраст отметки на момент исхода.
func fetchBackoffNeutralizedText(fileID uint64, since time.Duration) string {
	return fmt.Sprintf("FETCH_BACKOFF fileID=%d: rejected outcome neutralized (consumer gone mark set %s ago)",
		fileID, since.Truncate(time.Millisecond))
}

// noteOutcome — исход терминала джобы (design.md D8, амендмент D8 17.12,
// итерация 2 ревью; change fix-cfapi-backoff-after-interrupted-hydration):
// OK снимает паузу файла; Abandoned — удвоение от базы до потолка 30 с в
// первых трёх исходах серии, далее кап удваивается за каждый исход до
// 10 минут и держится стабильно; Rejected — то же, КРОМЕ исхода после ухода
// потребителя (нейтрален). queuedAt — вариадический момент постановки джобы
// в очередь (существующие вызовы тестов без аргумента сохраняются — прецедент
// classifyFetch/admit; нулевой момент — «не нейтрален»).
func (l *fetchLanes) noteOutcome(fileID uint64, out fetchOutcome, queuedAt ...time.Time) {
	if fileID == 0 {
		return
	}
	var queued time.Time
	if len(queuedAt) > 0 {
		queued = queuedAt[0]
	}
	now := l.now()
	var neutralFor time.Duration
	neutral := false
	l.mu.Lock()
	switch out {
	case fetchOutcomeOK:
		delete(l.backoff, fileID)
	case fetchOutcomeAbandoned, fetchOutcomeRejected:
		if out == fetchOutcomeRejected && l.consumerGoneLocked(now, fileID, queued) {
			// Нейтральный исход (design.md D4/D5): ответ отвергнут, потому что
			// потребитель ушел. Запись backoff не трогается — серия не
			// начинается, не удлиняется и не снимается.
			neutral, neutralFor = true, now.Sub(l.consumerGone[fileID])
			break
		}
		b, ok := l.backoff[fileID]
		// Серия продолжается, пока исходы приходят не позже IdleTTL от КОНЦА
		// паузы (ревью MAJOR-1 амендимента: серия 8-го исхода с паузой 10 мин
		// = прежний TTL не сбрасывается собственным потолком — кап держится
		// стабильно); после until + IdleTTL тишины запись вычищается — файл
		// «зажил заново» (например, сервер починили).
		if ok && now.After(b.until.Add(fetchBackoffIdleTTL)) {
			ok = false
		}
		if !ok {
			b = fetchBackoff{} // новая серия с базы
		}
		b.attempts++
		var d time.Duration
		if b.attempts <= fetchBackoffCapAttempts {
			d = fetchBackoffBase << (b.attempts - 1) // 2/4/8 с
			if d > fetchBackoffMax {
				d = fetchBackoffMax
			}
		} else {
			d = fetchBackoffMax << (b.attempts - fetchBackoffCapAttempts) // 60/120/240/480 с…
			if d > fetchBackoffLongCap || d <= 0 {
				d = fetchBackoffLongCap // потолок эскалации (и переполнение сдвига)
			}
		}
		b.until = now.Add(d)
		b.lastFailure = now
		l.backoff[fileID] = b
	}
	// TTL: тишина дольше IdleTTL от КОНЦА паузы вычищает запись backoff (как
	// прежде; запись с живым until раньше срока не удаляется); отметка
	// «потребитель ушел» вычищается по своему сроку.
	for id, e := range l.backoff {
		if now.After(e.until.Add(fetchBackoffIdleTTL)) {
			delete(l.backoff, id)
		}
	}
	for id, at := range l.consumerGone {
		if now.After(at.Add(fetchConsumerGoneTTL)) {
			delete(l.consumerGone, id)
		}
	}
	l.mu.Unlock()
	if neutral {
		logger.Debugf("%s", fetchBackoffNeutralizedText(fileID, neutralFor))
	}
	l.signal()
}
```

```go
// pkg/cfprovider/fetch_lanes.go — fetchLanes: новое поле рядом с backoff;
// newFetchLanes — инициализация рядом с backoff
	consumerGone map[uint64]time.Time // отметки «потребитель ушёл» по FileID (design.md D2)
	…
		backoff:      make(map[uint64]fetchBackoff),
		consumerGone: make(map[uint64]time.Time),
```

## Invariants

- **I1** — сценарий 17.12 без изменений: исход Abandoned и исход Rejected без
  живой отметки строят серию 2 / 4 / 8 / 60 / 120 / 240 / 480 / 600 с
  дословно; формула `noteOutcome` не меняется.
- **I2** — `completed`, чтение-отказ (EIO, EOF, NotFound) и RESTART-ответ
  снимают удержание целиком; OK не снимает отметку.
- **I3** — нейтральный исход не меняет `backoff[fileID]`: не создаёт запись,
  не увеличивает `attempts`, не двигает `until`, не удаляет запись.
- **I4** — отметку ставит только `noteConsumerGone`; единственный вызов —
  наблюдатель `fetchLanesOnCancel` при истинном `consumerGoneCancel`.
- **I5** — отметка нейтрализует только исход Rejected задания с известным
  `QueuedAt` не позже момента отметки, пока отметка не старше
  `fetchConsumerGoneTTL`.
- **I6** — код `fetch_run.go`, `fetch_diagnostics.go`, `avstall.go`,
  `fetch_wholefile*.go`, `fetch_aggregator.go`, `hydration.go`,
  `provider.go`, `pkg/cfapi/callbacks.go`, `errorclass.go`, `consts.go`,
  `cmd/` не правится.
- **I7** — форматы и уровни записей `CANCEL_FETCH_DATA`, `FETCH_JOB`,
  `FETCH_CANCEL`, `FETCH_CANCEL_REJECTED`, `FETCH_WHOLE_FILE`,
  `HYDRATE_SUMMARY` и маркера `[progress] queue:` без изменений; новые
  записи — только Debug с префиксом `FETCH_BACKOFF` и без подстрок
  `FETCH_AV_STALL`, `[progress]`, `fetch-watchdog`, `fetch-first-byte`.
- **I8** — адресация отмены для флага не меняется: один колбэк — не более
  одного флага и только строгому совпадению (RequestKey либо равный
  диапазон); вложенность диапазона флаг не ставит. Наблюдателя не вызывают
  отмена без диапазона, эхо отвеченного задания и передача без активных
  заданий; `hit.Cancel` поставлен до вызова наблюдателя.
- **I9** — порядок блокировок: наблюдатель вызывается вне `d.mu` и берёт
  только `l.mu`; вложение `d.mu` → `l.mu` не возникает (существует `l.mu` →
  `d.mu` через `fetchLanesOnDrop`).
- **I10** — на пути ответа нет новых действий, кроме передачи `job.QueuedAt`
  в `noteFetchOutcome`; на стеке колбэка — арифметика времени, одна короткая
  критическая секция `l.mu` и одна Debug-запись вне её.
- **I11** — legacy FIFO: планировщик и наблюдатель не создаются; после
  `Stop` наблюдатель — no-op.

## Integration Points

- **cldapi.dll**: новых вызовов нет; поведение `CfExecute`/`CANCEL_FETCH_DATA`
  — внешнее по отношению к change.
- **`pkg/cfapi.Dispatcher`**: `SetOnFetchCancel` — единственный новый
  экспорт; вызывается из `startFetchPool` (fetch.go:152) до запуска фидера и
  воркеров; повторный `Start` заменяет наблюдателя нового планировщика.
- **`fetchLanes`**: `consumerGone` под `l.mu`; читатели —
  `consumerGoneLocked` (из `noteOutcome`), писатели — `noteConsumerGone`
  (наблюдатель) и TTL-чистка (`noteOutcome`).
- **`noteFetchOutcome`** (fetch.go:451-458): передаёт `job.QueuedAt`;
  `fetchOutcomeOf` не меняется.
- **Лог serve** (Debug, дословно):
  - `FETCH_BACKOFF fileID=%d: consumer gone mark set (cancel age=%dms flags=%#x)` — по одной на каждую отмену, поставившую отметку;
  - `FETCH_BACKOFF fileID=%d: rejected outcome neutralized (consumer gone mark set %s ago)` — одна на нейтрализованный исход.

  Гейты разбирают `CANCEL_FETCH_DATA … class= match=`, `FETCH_JOB … phase=`,
  `worker picked job after queue wait`, `[progress] queue:` — все без
  изменений.
- **Детектор AV-stall**: `noteAVScan` и `noteAVScanHydrateFailed` не меняются;
  `av.cancelled` (`diag.cancel`) ставится по-прежнему только между порциями.
- **Тесты**: `newTestLanes` (fetch_lanes_test.go:61-77), `acquireAsync`/
  `acquireSync`/`assertBlockedAcquire` (:86-119), `fetchJob`
  (fetch_test.go:124-133), `cfapiRequestKeyOf`
  (fetch_lanes_antihang_test.go:116-118), `newFetchTestProvider`
  (fetch_test.go:137-152), `avRejectStore` (avstall_test.go:396-412),
  `stalledFetchBackend` (fetch_test.go:1211-1222), `logCapture`
  (provider_test.go:38-70), `waitFor` (fetch_test.go:155-164); в `pkg/cfapi`
  — `registerFetchJobs`, `cancelLogCapture` (dispatcher_cancel_test.go).

## Структура дельты (текст MODIFIED и лимит 500 символов)

Тело «Backoff файла после abandon и отвергнутых ответов» в дельте
`add-fetch-worker-release-antihang` — ~1100 символов; валидатор `--strict`
предупреждает при росте тела сверх 500 символов (прецедент — design.md
архивного change `2026-12-13-cfapi-offline-edit-startup-reconcile`,
«Структура дельты»). Поэтому тело MODIFIED сжато до ≤ 500 символов, все
прежние сценарии сохранены дословно, новое поведение вынесено в ADDED
«Отвергнутый ответ после ухода потребителя». Куда переехало каждое положение
прежнего тела:

| Положение прежнего тела | Где живёт теперь |
|---|---|
| Триггер: abandon либо ошибочный HRESULT `CfExecute` → удержание без занятия воркера | тело MODIFIED (дословно по смыслу) |
| «в том числе отвергнутый ответ-отмена `0x8007018e`» | сценарий «отвергнутый ответ без отметки начинает паузу» (добавлен) |
| 2 с, удвоение, потолок 30 с в первых трёх исходах | сценарий «пауза растёт» (дословно) |
| Эскалация 60/120/240/480 с, потолок 10 минут стабильно | сценарий «пауза эскалирует и держится на потолке» (дословно) |
| Серия продолжается, пока исходы приходят не позже IdleTTL от конца паузы | сценарий «серия продолжается исходами рядом с паузой» (добавлен) |
| `completed`, чтение-отказ, RESTART-ответ снимают удержание целиком | тело MODIFIED; сценарии «успех снимает паузу», «отказ чтения не начинает паузу» (дословно), «RESTART-ответ снимает удержание» (добавлен) |
| Удаление записи и новая серия с базы после `until + IdleTTL` | сценарий «TTL от конца паузы» (дословно) |
| Разблокировка не позднее `PausePoll`; в legacy FIFO не действует | тело MODIFIED |
| Обоснование амендимента 17.12 (перманентные висяки не ретраить каждые 30 с) | сценарий «пауза эскалирует и держится на потолке» («сброса на 2 с у потолка нет»); design.md antihang D8 |

Порядок архивации: `add-fetch-worker-release-antihang` (и `add-fetch-priority-lanes`)
архивируются раньше настоящего change — иначе MODIFIED адресует требование,
которого нет в SoT.

## Testing (юниты, без cldapi.dll)

Новые тесты — в существующем `pkg/cfprovider/fetch_lanes_antihang_test.go`
(рядом с тестами backoff; файл заголовка `mutate_test_job_number` не несёт —
нового файла нет) и в `pkg/cfapi/dispatcher_cancel_test.go`
(`// mutate_test_job_number: 60` — как файл). «Красный» — на дереве
`3f9a122b` после задач-скелетов группы 1 (константы, предикат, отметка,
наблюдатель, сигнатура `noteOutcome` и передача `QueuedAt` — задачи 1.1-1.5,
1.6а, 1.7) и до задачи 1.6б (ветка нейтрализации);
«зелёный» — после.

| Тест | Сценарий спеки | Проверки | До → после |
|---|---|---|---|
| `TestConsumerGoneCancel` | «Отметка по отмене молодого задания», «Отметка не ставится по таймауту фильтра» | Таблица предиката: (3,4 с; `0x0`), (10 с; `0x2`), (`fetchConsumerGoneMaxAge`−1 нс; `0x0`) → true; (`fetchConsumerGoneMaxAge`; `0x0`), (60 с; `0x0`), (60 с; `0x1`), (3 с; `0x1`), (3 с; `0x1\|0x2`), (−1 с; `0x0`) → false; литералы констант: `fetchConsumerGoneMaxAge == 45 с`, `fetchConsumerGoneTTL == 2 мин` | только после скелета (новая функция) |
| `TestFetchBackoffRecordTexts` | тексты записей | Золотые строки: `FETCH_BACKOFF fileID=117795: consumer gone mark set (cancel age=3375ms flags=0x0)`; `FETCH_BACKOFF fileID=117795: rejected outcome neutralized (consumer gone mark set 8.05s ago)` | только после скелета |
| `TestFetchLanesConsumerGoneObserver` | «Отметка по отмене молодого задания», «Отметка не ставится…» | `newFetchTestProvider`, `WithFetchLanes(true, "")`, `lanes := p.newFetchLanesIfEnabled()`, `p.fetchLanesPtr.Store(lanes)`, `hook := p.fetchLanesOnCancel(lanes)`; `logCapture` на Debug. (а) `hit.QueuedAt = time.Now().Add(-3,4 с)`, флаги `0x0` → `lanes.consumerGone[fileID]` под `l.mu` есть, `hook.count("FETCH_BACKOFF fileID=…: consumer gone mark set")==1`; (б) флаги `0x2` → отметка есть; (в) `QueuedAt` −60 с, флаги `0x0` и `0x1` → отметки нет, записей 0; (г) `QueuedAt` −3 с, флаги `0x1` → отметки нет; (д) `FileID == 0` и нулевой `QueuedAt` → отметки нет; (е) `p.fetchLanesPtr.Store(nil)` → молодая отмена отметки не ставит | только после скелета |
| `TestFetchLanesTimeoutCancelDoesNotMark` | «Отметка не ставится по таймауту фильтра» (сценарий 17.12) | Наблюдатель: отмена 60 с, флаги `0x0` и `0x1` → `consumerGone` пуст. Затем через `noteOutcome(fileID, fetchOutcomeRejected, queuedAt)` пять исходов: `attempts == 5`, паузы 2 / 4 / 8 / 60 / 120 с (`until − lastFailure`) | зелёный до и после (якорь неизменности) |
| `TestFetchLanesConsumerGoneNeutralizesRejectedSeries` | «Серия отвергнутых ответов после ухода потребителя» | `newTestLanes(t, 2, nil)`; часы +61 с и `tick` (резерв истёк — как `TestFetchLanesBackoffHoldsAndResets`); `base := clock.now` (аналог 18:57:07.15 — постановка шести джоб). Часы → `base`+3400 мс (18:57:10.526): `noteConsumerGone(91, 3400\*time.Millisecond, 0)`; часы → `base`+11350 мс (18:57:18.502): `noteOutcome(91, fetchOutcomeOK, base)`; затем пять `noteOutcome(91, fetchOutcomeRejected, base)`, часы доводятся до `base`+12210 мс (18:57:19.361). Проверки: `backoff[91]` нет; `hook.count("FETCH_BACKOFF fileID=91: rejected outcome neutralized")==5`; `hook.count("consumer gone mark set")==1`. Повторное открытие (часы `base`+24650 мс, 18:57:31.8): `job := fetchJob(91, 187346944, 36<<20)`, `job.RequestKey = cfapiRequestKeyOf(91)`, `admit(job, 36<<20, true, false)` → LOW → `acquireSync` берёт её сразу; `done` | красный (запись `backoff[91]` с `attempts == 5`; `acquireSync` не берёт джобу за 3 с) → зелёный |
| `TestFetchLanesRejectedSeriesWithoutMarkControl` | «Контроль без отметки» (сценарий «отвергнутый ответ без отметки начинает паузу») | Та же серия без `noteConsumerGone`: после пяти Rejected `attempts == 5`, `until − lastFailure == 120 с`; LOW-джоба файла: `acquireAsync` блокирована при `until − 1 с` (+`tick`), взята при `until + 2 с` (+`tick`) | зелёный до и после (таймлайн стенда F2) |
| `TestFetchLanesConsumerGoneOnlyBeforeMark` | «Отметка действует только на задания до неё» | Отметка в `m`. Rejected с `queuedAt = m` → нейтрален (записи нет); Rejected с `queuedAt = m + 1 нс` → `attempts == 1`, пауза 2 с; то же с нулевым `queuedAt` → `attempts == 2` | красный (граница и нулевой `QueuedAt` не различаются до задачи 1.6б — первый исход уже строит запись) → зелёный |
| `TestFetchLanesAbandonedSeriesUnchangedByMark` | «Отметка не меняет серию abandon» | Отметка; пять `noteOutcome(91, fetchOutcomeAbandoned, queuedAt до отметки)` → `attempts == 5`, паузы 2 / 4 / 8 / 60 / 120 с | зелёный до и после |
| `TestFetchLanesOKClearsPauseUnderMark` | «Успех снимает паузу и сохраняет отметку» | Два Abandoned → `attempts == 2`; отметка; `noteOutcome(…, fetchOutcomeOK, queuedAt до отметки)` → `backoff[91]` нет, `consumerGone[91]` есть; Rejected до отметки → записи нет | зелёный до и после (OK) и красный → зелёный (Rejected после OK) |
| `TestFetchLanesHighLaneNotHeldAfterMark` | «Серия отвергнутых ответов…» (HIGH) | Как в `…NeutralizesRejectedSeries` до проверок; затем явная джоба `fetchJob(91, 0, 4<<20)`, `admit(job, 4<<20, true, false, true)` → HIGH → `acquireSync` сразу | красный → зелёный |
| `TestFetchLanesConsumerGoneMarkTTL` | «Срок отметки» | Отметка в `m`; Rejected (`queuedAt = m − 1 с`) при `m + TTL − 1 с` → записи нет; при `m + TTL + 1 с` → `attempts == 1`, пауза 2 с, `consumerGone[91]` удалена | красный → зелёный |
| `TestFetchRejectedTerminalNeutralizedAfterConsumerGone` | «Серия отвергнутых ответов…» (сквозной путь) | `newFetchTestProvider`; файл 1 МиБ; `p.store = &avRejectStore{fakeStore: store, rejects: map[int64]uint32{65536: hresultCancelResponseRejected}}`; `WithFetchLanes(true, "")`, `lanes := p.newFetchLanesIfEnabled()`, `p.fetchLanesPtr.Store(lanes)`; `job := fetchJob(96, 65536, 4096)`, `job.QueuedAt = time.Now().Add(-3 * time.Second)`; отметка наблюдателем `p.fetchLanesOnCancel(lanes)(job, &cfapi.CancelFetchDataJob{Flags: 0})`; `handleFetchData(context.Background(), p, job)` → Warn `FETCH_JOB … phase=completed … hresult=0x8007018e` (монолит, статус успеха, `CfExecute` отверг); `lanes.backoff[96]` нет; Debug `FETCH_BACKOFF fileID=96: rejected outcome neutralized` ×1. Контроль (fileID 97, тот же `avRejectStore`, без отметки): запись есть, `attempts == 1` | красный (отметка стоит, запись всё равно появилась — ветка нейтрализации ещё не встроена) → зелёный |
| `TestFetchLanesConsumerGoneRegisteredAtStart` | «Отметка по отмене молодого задания», «Остаток порционной доставки», «Legacy FIFO» | Как `TestFetchLanesLegacyMode` (fetch_lanes_test.go:943-981), но `WithFetchLanes(true, …)` и `p.fbackend = &stalledFetchBackend{…}`: `Start`; `d.OnFetchData(job)` (64 КиБ); ждём `active == 1`; `d.OnCancelFetchData(…, Flags: 0)` → `consumerGone[fileID]` есть, `job.Cancel.Load()`; второй файл — отмена остатком (`FileOffset: 8<<10, Length: 56<<10` внутри задания `[0, 64<<10)`): отметка есть, флаг `Cancel` не поставлен; третий — `Flags: CallbackCancelFlagIOTimeout` → отметки нет; `close(release)`, `Stop`. Вторая половина — legacy (без `WithFetchLanes`): `Start`, `fetchLanesPtr.Load() == nil`, та же отмена без паники, `Stop` | красный (отметки нет — наблюдатель не зарегистрирован) → зелёный |
| `TestContainFetchCancel` (pkg/cfapi) | «Остаток порционной доставки», «Отмена без задания отметки не даёт» | Таблица чистой функции: диапазон отмены строго внутри задания → это задание; равен диапазону → это задание; охватывает два задания → nil; `Length <= 0` → nil; отрицательный `FileOffset` → nil; пустой список → nil; из двух содержащих — первое по порядку регистрации | красный (не компилируется до `containFetchCancel`) → зелёный |
| `TestFetchLanesNeutralOutcomeKeepsExistingPause` (по ревью) | «Серия отвергнутых ответов после ухода потребителя» — «не удлиняет и не снимает» | Два Abandoned (attempts=2, пауза 4 с) → отметка → Rejected с `queuedAt` до отметки: запись на месте, `attempts == 2`, `until` прежний; LOW-джобы файла: `acquireAsync` блокирован до `until`, взята после | мутации «нейтральный исход удаляет запись» / «наращивает attempts» — красные |
| `TestFetchLanesConsumerGoneMarkRefresh` (по ревью) | «Отметка по отмене молодого задания» (обновление) | Дважды `noteConsumerGone` — момент отметки равен второму | красный при «первый момент сохраняется» → зелёный |
| `TestDispatcherFetchCancelObserver` (pkg/cfapi) | «Отметка по отмене молодого задания», «Остаток порционной доставки», «Отмена без задания отметки не даёт» | `d.OnFetchData` двух заданий; наблюдатель вызван с (`owner`, `cancel`) для `match=range` и `match=request-key` — `owner` тот же объект, `Cancel.Load()` уже true; для `match=stale` с диапазоном, вложенным в активное задание, — с этим заданием, флаг не поставлен; не вызван для `none`, `unaddressed`, `echo`, `stale` вне диапазонов заданий; `SetOnFetchCancel(nil)` — не вызван; без наблюдателя — без паники. Подтест «гонка постановки и отмены» (под `-race`): горутины в цикле делают `OnFetchData`/`OnCancelFetchData` при живом наблюдателе, читающем `owner.QueuedAt` | красный (не компилируется до `SetOnFetchCancel`) → зелёный |

Существующие тесты — без правок ожиданий, зелёные до и после (отметок нет;
нулевой `QueuedAt` у `fetchJob` не нейтрален); по ревью в
`TestFetchLanesBackoffHoldsAndResets` заменены две строки присваивания часов
хелпером `(*fakeLaneClock).set` (задача 2.16): `TestFetchLanesBackoffHoldsAndResets`,
`TestFetchLanesBackoffNoHoldOnReadError`, `TestFetchLanesBackoffEscalatesAfterRepeatedAbandons`,
`TestFetchLanesBackoffLongCapBeatsIdleTTL` (fetch_lanes_antihang_test.go),
`TestFetchOutcomeOf`, `TestFetchSuccessTerminalNoBackoffAfterSlowFinalTransfer`
(fetch_run_test.go), `TestFetchBrokenTerminalReleasesLaneBackoff`
(fetch_broken_test.go), `TestFetchLanesLegacyMode`, `TestFetchLanesStartStop100`
(fetch_lanes_test.go), `fetch_lanes_explicit_test.go`, все `TestDispatcherCancel*`.

Серверный сценарий 17.12 (permanently зависшие meta-Read) на стенде
невоспроизводим; его неизменность закреплена юнит-контролями
`TestFetchLanesTimeoutCancelDoesNotMark`,
`TestFetchLanesRejectedSeriesWithoutMarkControl`,
`TestFetchLanesAbandonedSeriesUnchangedByMark` и прежними тестами серии.

## Правки по ревью (fix → review; вердикт APPROVED)

Ревью первого прохода: 42 мутации во временной копии дерева — 36 придушено;
выжившие относились к свойству «не удлиняет и не снимает» (MINOR-1) и к
защитным гвардам, эквивалентным другим условиям. Внесено:

- **MINOR-1.** Тест `TestFetchLanesNeutralOutcomeKeepsExistingPause` —
  нейтральный исход не удаляет и не удлиняет существующую запись `backoff`
  (свойства I3, до этого закреплённые только для «не начинается»).
- **MINOR-2 / MINOR-4.** Гонка фиктивных часов: `(*fakeLaneClock).set(l, now)`
  пишет `now` под `l.mu`; переведены четыре строки (две — новый тест
  `TestFetchLanesRejectedSeriesWithoutMarkControl`, две — существующий
  `TestFetchLanesBackoffHoldsAndResets`, гонка пре-существующая: видна под
  `-race` на чистой базе e4c13966). Без этого строка DoD «RACE — зелёные»
  недостижима.
- **MINOR-3.** Паттерны DET/RACE и команда задачи 2.13 дополнены
  `DispatcherFetchCancelObserver` (подтест «гонка постановки и отмены» под
  `-race`), RACE — `RejectedSeriesWithoutMark`.
- **NIT-1..NIT-4.** Пункт runbook свёрнут по ширине абзаца (критерий 4.1 —
  `grep -o … | wc -l` → 2); кейс отрицательного смещения `containFetchCancel`
  сделан осмысленным (кандидат с отрицательным `RequiredOffset`); в тесте 2.11
  проверяются фаза и код терминала (`phase=completed … hresult=0x8007018e`);
  длина `consumerGone` читается хелпером под `l.mu`.
- **Наблюдение A** (повторные отмены обновляют момент отметки) — описано в D4,
  закреплено тестом `TestFetchLanesConsumerGoneMarkRefresh`. **Наблюдение B** (наблюдатель на стеке колбэка
  берёт `l.mu`; под замком только запись в map) — приемлемо по R6/I10,
  подтверждение — гейты G-B1/G-B2.
- База сверок 3.1/3.2 — `e4c13966` (линия после merge итерации 5 av-scan-stall);
  fileID 98 (тест 2.3) и 99 (задачи 2.15, 2.17) внесены в список занятых.
- **Второй проход (APPROVED).** 48 мутаций — 44 придушены: m25 / m27 / m27b
  (серия снимается, удлиняется, сдвигается `until`) — тестом
  `TestFetchLanesNeutralOutcomeKeepsExistingPause`; m51 (момент отметки не
  обновляется) — тестом обновления; m19 (guard отрицательного смещения) —
  осмысленным кейсом. Хелпер часов: без замка — DATA RACE под `-race`, без
  записи — красные четыре теста. Синхронизация артефактов без расхождений.
  Внесено по второму проходу: Impact proposal.md, отдельный сценарий спеки
  «Нейтральный исход не меняет существующую серию», DoD (шесть файлов),
  красный-до 2.15/2.17 в задаче 2.14.
- **Follow-up второго прохода (только тесты).** В новом тесте часы сдвигаются
  на 1 с перед отметкой — проверка `lastFailure` осмысленна (мутация «сдвигает
  только `lastFailure`» убивается: «нейтральный исход сдвинул момент
  последнего исхода»). Пре-существующая гонка часов в
  `TestFetchLanesLowSlotsAndReserve` устранена хелпером `set` (одна строка);
  RACE ×20 по пяти тестам часов — 0 DATA RACE. Вне change остаются два отчёта
  в `TestFetchProbeSkippedWhileFileHydrating` и
  `TestStateQueryLateResultLogged` (другой класс; одинаковы на базе).

## Stand Gates (Windows 26300)

Замена бинарника и рестарт движка — только по объявлению; serve `--verbose`,
Defender исключён, полосы включены (как в прогоне 19.12). Скрипт —
`gates-wholefile2.ps1`; критерии `Check` блока W5ka не меняются, добавляется
разбор журнала движка по файлу эпизода.

| Гейт | Условие | Ожидание |
|---|---|---|
| G-B1 | **W5ka** (`-Only W5ka`): холодный 256 МиБ, редактор убит через ≈5 с после ответа монолита, повторная правка сразу | `Check` 1 — как прежде: `result=err` для эпизода, `av-stall: whole-file hydration canceled, event suppressed`, ни `FETCH_AV_STALL`, ни `fetch-first-byte`/`fetch-watchdog`. `Check` 2 — PASS: Flush ≤ T_max 160 с без ошибки (ориентир ≈70-110 с: монолит ≈34 с + явные джобы 35-38 с), `allocEnd == 256 MiB`; было — «The operation was canceled» через 60,47 с. По журналу (окно от первого `FETCH_DATA … fileID=<id>` до Flush): `FETCH_BACKOFF fileID=<id>: consumer gone mark set (cancel age=<…>ms flags=0x0)` ≥ 1 (в форме W5ka — 4: по одной на каждую из четырёх отмен `:13268-13271`, включая `match=stale` — остаток, вложенный в активную джобу); `FETCH_BACKOFF fileID=<id>: rejected outcome neutralized (…)` — по числу терминалов `phase=failed … hresult=0x8007018e` файла (5); для всех четырёх джоб повторной правки (`flags=0x0`, len 44736512 ×3 + 36347904) — `worker picked job after queue wait 0s` (допустимо ≤ 1 с); после момента постановки этих джоб нет ни одного `CANCEL_FETCH_DATA: transferKey=<xfer файла> … class=timeout`; нет `dropped canceled job from low lane` файла; серия `[progress] queue: high=0 low=4 active=0` длиннее 10 с не возникает |
| G-B2 | **W5k** (`-Only W5k`): редактор убит на 12 с — в фазе чтения монолита | Оба `Check` — PASS, как прежде (терминал `phase=failed … hresult=0x8007018e` монолита, `FETCH_AV_STALL` нет). Дополнительно: за записью `CANCEL_FETCH_DATA … match=stale` (остаток порционной доставки — диапазон `[off, 256 МиБ)`) следует `FETCH_BACKOFF … consumer gone mark set (cancel age=≈11…ms flags=0x0)` — 1; одна запись `rejected outcome neutralized` для монолита |
| G-B3 | pinmix — G-R7 (запиненный дегидрированный 64 МиБ → `clouddrive hydrate`) | Критерии G-R7 без изменений; записей `FETCH_BACKOFF` по файлу нет (отмен нет) |
| G-B4 | S11 и полный S12 (S12a/S12b/S12p) | Критерии без изменений; `FETCH_AV_STALL` ложных нет |
| G-B5 (опционально, если окно стенда позволяет) | W5ka с поздним закрытием: `Start-Sleep -Seconds 4` после ответа монолита заменяется на 20 с (возраст джоб на момент отмены ≈20 с) | Те же критерии, что G-B1; в записи отметки `age=≈20000ms`. Закрывает полосу возраста между 3,4 с и порогом 45 с |

Красный-до зафиксирован прогоном 19.12 на `929ac8c1` (`serve-int2e.log.err`:
:13404-13411 таймаут-отмены и выброс, :13437 `queue wait 48.837s`; Flush —
ошибка через 60,47 с).

### Результаты (19.12, сессия int2i, сборка v5 линии `1.5.0+20261219.64b58a1c`)

| Гейт | Исход | Факты |
|---|---|---|
| G-B1 — W5ka | Check 1 PASS; **Check 2 FAIL** | FileID 121866: `consumer gone mark set (cancel age=3383ms flags=0x0)` ×4; `rejected outcome neutralized` ×5 — по числу терминалов `phase=failed … hresult=0x8007018e`; 4 джобы повторной правки — `queue wait 0s`; `CANCEL_FETCH_DATA … class=timeout` после их постановки — 0; `dropped canceled job` — 0; серий `low=4 active=0` нет. Повторная правка: Flush 120 426 мс → «The operation was canceled», allocEnd = 16 МиБ + 64 КиБ |
| G-B2 — W5k | PASS | FileID 121864: `CANCEL_FETCH_DATA … match=stale off=150994944 len=117440512` → `mark set (cancel age=11418ms flags=0x0)` — 1; `rejected outcome neutralized` — 1 (монолит); повторная правка Flush 140 302 мс, allocEnd = 256 МиБ |
| G-B3 — pinmix | PASS 12/12 | 9 джоб `session=off explicit=1 phase=completed`, 7,2 с; `FETCH_BACKOFF` по файлу — 0 |
| G-B4 — S11, S12 | критерии изменения — без регрессии; не закрыто | s11: s11 PASS 2/3 — шаги и гидратация без событий; третий Check («status: AV stall none») красный из-за персистентного ложного события основы A из s12p (S12p-2); s12: s12 PASS 8/9 — S12a 4/5 (порог задержки Debug-записи: дефект разрешения времени в скрипте, `delaySec=-0.1` при записи в ту же секунду, что удаление; исправлен), S12b 3/3, S12p 1/1. Ложное событие основы A в s12p (S12p-2, вне этого change) не закрыто |
| G-B5 | не выполнялся | Check 2 остаётся красным по второй причине (ниже); переносится в приёмку change `fix-cfapi-whole-file-resume` |
| Серверный сценарий 17.12 | не воспроизводим на стенде | Постоянно зависшие meta-Read (таймаут фильтра раньше часов движка) на стенде не воспроизводятся; неизменность серии без отметки закреплена юнит-тестами 2.3, 2.5, 2.7 и прежними тестами серии |

**Находка W5ka-2 (корень №2, вне этого change).** Фикс снимает паузу: после
прерывания явной гидратации платформа не выдаёт новое требование «весь файл» —
повторное открытие на запись приходит четырьмя обычными ranged-запросами
(`explicit=0`), движок доставляет их данные (дважды, фильтр принимает,
`status=0x0`), но явная гидратация не планируется (триггер V2 — только
требование «весь файл»), на диск данные не сажаются; через 100 с платформа
повторяет те же диапазоны, через 120 с отменяет операцию. Без фикса паузы
явные джобы продолжения стояли бы в серии — изменение остаётся необходимым.
Сводка фактов: `Temp\jfs-build\wf5ka-2-facts.md`; заведён change
`fix-cfapi-whole-file-resume`.

## Risks

| № | Риск | Митигация |
|---|---|---|
| R1 | Остаточный класс: потребитель закрыл файл при возрасте джобы ≥ 45 с — отметки нет, серия строится как прежде (до 120 с и выше при числе отвержений ≥ 5) | Документировано (docs, Limits); запись отметки несёт `age=` — статистика уходов по журналу; порог — одна константа (O2); вариант G-B5 проверяет среднюю полосу |
| R2 | Таймаут фильтра в иной конфигурации короче 45 с → ложная отметка → одна нейтрализованная попытка вместо паузы | Флаг IO timeout исключает отметку при любом возрасте; нейтрализация ограничена заданиями до отметки — пере-выданные после строят серию; O1 — уточнить таймаут по журналу |
| R3 | Отвергнутый терминал пришёл раньше отметки (порядок «CfExecute вернулся» ↔ «колбэк отмены» не гарантирован) → исход учтён, пауза 2 с | На стенде отмены опережают отвержения на 8 с (F1); цена — одна попытка серии |
| R4 | Задание, поставленное до отметки, отвергнуто по подлинной причине (другой потребитель, основа A) → нейтрализовано | Ограничено числом заданий до отметки и сроком 2 минуты; abandon таких заданий серию продолжает |
| R5 | Отмена эпизода не отнесена ни к одному заданию: передача без активных заданий (`none`), отмена без диапазона (`unaddressed`), эхо отвеченного задания — отметки нет | Наблюдённые формы ухода потребителя покрыты — полный диапазон (`range`) и остаток порционной доставки (`stale` + вложенность; W5k :10838, W5ka :13271); дополнение источником `avScanHydrateAborted` — O3 |
| R6 | Наблюдатель на стеке колбэка: блокировки и порядок `d.mu`/`l.mu` | Вызов вне `d.mu`; одна короткая секция `l.mu`; запись — вне секции; порядок `l.mu` → `d.mu` сохранён (I9); конкурентный подтест под `-race` |
| R7 | Рост тела MODIFIED свыше лимита валидатора; адресация требования, которого нет в SoT до архивации базового change | Тело ≤ 500 символов, сценарии дословно; порядок архивации зафиксирован (proposal, «Структура дельты», tasks.md) |
| R8 | `p.fetchLanesPtr.Load() != lanes` — наблюдатель после `Stop` ссылается на снятый планировщик | No-op по проверке; `TestFetchLanesStartStop100` остаётся зелёным; `provider.go` не правится |
| R9 | Ложная атрибуция по вложенности: таймаутная отмена без флага IO timeout остатком порционной доставки пришла, когда та же передача уже имеет молодое пере-выданное задание, содержащее этот диапазон | Владельцем становится молодое задание — его возраст меньше порога, отметка ставится; эффект ограничен заданиями, поставленными до отметки, и сроком 2 минуты (одна нейтрализованная попытка вместо паузы); на стенде не наблюдалось — сбор статистики по G-B1/G-B2 (O1) |

## Rollback

Код и тесты — один коммит (tasks.md, группы 1-3); артефакты и правка docs —
отдельные. Откат — `git revert` коммита кода: возвращает серию 2/4/8/60/120 с
после ухода потребителя (дефект W5ka) и снимяет наблюдатель диспетчера.
Персистентного состояния изменение не имеет — откат чист. Откат дельты — до
архивации: удалить каталог change; после архивации — отдельный change с
REMOVED/MODIFIED.

## Open Questions

- **O1** — одинаков ли IO-таймаут фильтра (60 с) для всех классов запросов
  FETCH_DATA (явные, неявные, парные 4 КиБ, «весь файл»). Наблюдён на одном
  классе. Если для какого-то класса он короче 45 с — R2; проверка —
  собрать по журналу стенда пары «постановка → `CANCEL_FETCH_DATA class=timeout`»
  и возрасты в `FETCH_BACKOFF … mark set (cancel age=…)`; при необходимости
  опустить `fetchConsumerGoneMaxAge`.
  Наблюдение 19.12 (int2i): `cancel age=` — 3383 мс (W5ka, четыре отмены в одну
  миллисекунду, `flags=0x0`) и 11418 мс (W5k, одна отмена `match=stale`);
  таймаут-отмен (`class=timeout`) в сеансе — 0.
- **O2** — остаточный класс R1 на реальном трафике: каково распределение
  возрастов джоб на момент ухода потребителя. Решение (поднимать порог или
  вводить второй источник отметки) — по данным `age=`; константа, спека и
  структура задач от этого не зависят.
  Возрасты 19.12 (int2i): 3383 мс и 11418 мс — обе далеко ниже порога 45 с;
  данных об уходах в полосе 20–45 с и старше пока нет (G-B5 не выполнялся).
- **O3** — нужен ли второй источник отметки — отказ явной гидратации «весь
  файл» по `avScanHydrateAborted` (контур B), — если на стенде встретятся
  эпизоды, где отмена не отнесена ни к одному заданию (R5), и атрибуция
  отмен без диапазона и эхо по активным заданиям передачи. Кандидат на
  отдельный change: правка `fetch_wholefile.go` и связь исполнитель →
  планировщик.
- **O4** — может ли корреляция «отмена → `NOTIFY_FILE_CLOSE_COMPLETION` того
  же файла в пределах миллисекунд» (в W5ka — 3 мс, :13268-13272) со временем
  заменить возрастной порог и закрыть остаточный класс R1. Требует
  подтверждения семантики уведомления (последний хендл файла) и второго
  наблюдателя в диспетчере.
- **O5** — поведение `openspec validate --strict` для MODIFIED требования,
  которого нет в SoT (базовый change не архивирован): ожидаемая диагностика
  снимается архивацией `add-fetch-worker-release-antihang` раньше
  настоящего; проверяет оркестратор (tasks.md, Workflow follow-up).
