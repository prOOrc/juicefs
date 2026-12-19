# Design: fix-cfapi-whole-file-resume

Related Requirements: domain-cfapi-provider (MODIFIED-дельта этого change:
«Требование весь файл не меняет прочие пути FETCH»; ADDED — «Продолжение
прерванного требования весь файл»). Соблюдаются без правок SoT-требования
«Отмена гидратации» (openspec/specs/domain-cfapi-provider/spec.md:227),
«Изоляция пула гидратации» (:816), «Явная гидратация веером по смежным
поддиапазонам» (:1895), «Итоговый лог-поток явной гидратации» (:2006) и
неархивированные дельты `fix-cfapi-write-cold-placeholder` (кроме одного
требования — MODIFIED), `fix-cfapi-backoff-after-interrupted-hydration`,
`add-fetch-priority-lanes`, `add-fetch-worker-release-antihang`,
`fix-cfapi-av-scan-stall`, `fix-cfapi-fetch-fail-fast`. Строки кода — по
дереву линии `2c26169c`; факты стенда — `serve-int2i.log.err` (сборка
`64b58a1c`, 2026-12-19 22:15-22:30) и `gates\int2c-int2i-wf4-221510.log`.

Обозначения: `T` = `cfapionly,nosqlite,nogspt,nogateway,nowebdav`. «Требование»
— неявный FETCH_DATA `[0, FileSize)` с флагом 0 (предикат
`wholeFileRequirement`, pkg/cfprovider/fetch_wholefile.go:88-92). «Продолжение»
— ranged-запросы платформы того же transferKey после прерванной явной
гидратации (proposal F4). «Отметка» — «требование прервано»
(`wholeFileInterrupt` `[НОВЫЙ]`), память-only.

## Architectural Context

Действующие компоненты (сверены по коду):

- `pkg/cfprovider/fetch_wholefile.go` — V2: `wholeFileTask` (:69-73, по
  значению через канал), `wholeFileRequirement` (:88-92), `wholeFileLanding`
  (:98-100: `onDisk >= size || onDisk > prevOnDisk`), `scheduleWholeFileHydration`
  (:108-139: тег `nowholefile`, `p.wholeFileCh == nil`, путь
  `onTheFlyPathOf`, дедуп по `wholeFileInflight` под `wholeFileMu`,
  неблокирующая постановка, `queue-full`), `wholeFileDone` (:143-147),
  исполнители (:152-173, 32 горутины вне пула FETCH, тот же `stop`),
  `wholeFileSettle` (:180-205: замеры каждые 250 мс на часах провайдера,
  `prevOnDisk := -1`, не дольше `wholeFileSettleMax` = 1 с),
  `wholeFileOnDisk` (:209-215: `store.StandardInfoOf`),
  `runWholeFileHydrate` (:223-249: `defer p.wholeFileDone`; Stopped — выход
  без записей; Landed — `result=skip`; иначе `p.store.Hydrate`; отказ — Warn
  `result=err`, затем `noteAVScanHydrateFailed`), тексты (:257-271).
- `pkg/cfprovider/fetch.go` — `serveFetchJob` (:528-936): `finish()` (:813),
  постановка задачи V2 (:856-866), детектор AV-stall (:873-875). Условие V2:
  `status == StatusSuccess && !term.hrFail && !broken && sess == nil &&
  !job.Cancel.Load() && job.FileID != 0 && wholeFileRequirement(job)`.
  Уступка полосы возвращает управление раньше (:712-722) и до постановки не
  доходит; RESTART-путь — ранний возврат (:667). `onTheFlyPathOf` (:1006).
- `pkg/cfprovider/provider.go` — поля V2 `wholeFileMu`, `wholeFileInflight`,
  `wholeFileCh` (:115-117), инициализация `wholeFileCh` (:449), `Stop`
  (`Stop` начинается на :875; секция `wholeFileMu` :905-921): `avScan.stopLanding`, `awaitWorkers`, слив `wholeFileCh` и
  `wholeFileInflight = nil` под `wholeFileMu` (:905-921); часы `clock`
  (:204, `Now()`/`NewTimer` — инъекция в тестах).
- `pkg/cfprovider/avstall.go` — `avScanHydrateAbortCodes` (:177-185: коды
  отмены потребителем или другим процессом), `avScanHydrateAborted`
  (:199-201), `noteAVScanHydrateFailed` (:804-871: код отмены — снять
  `land`/`seen` файла, Debug `av-stall: whole-file hydration canceled, event
  suppressed`; иначе — проверка пути снимка, событие только при живом
  наблюдении). `noteAVScan` (:454-522): монолит ставит наблюдение посадки.
- `pkg/cfprovider/hydration.go` — `osStore.Hydrate` (:419-475): сессия
  явной гидратации, веер `splitRanges`, `hydrateRanges` с коротким
  замыканием (:481-500), `HYDRATE_SUMMARY`. Ошибка первой неотменённой
  поддиапазона возвращается как есть.
- `pkg/cfprovider/fetch_lanes.go` — отметка «потребитель ушёл»
  `consumerGone` (константы :120-138: порог 45 с, срок 2 мин), нейтрализация
  Rejected в `noteOutcome`, удержание `heldLocked` джоб файла в обеих полосах
  при живой записи `backoff`. `fetchLanesOnCancel` регистрируется
  наблюдателем отмены в `startFetchPool` только при полосах (fetch.go:157).
- `pkg/cfprovider/events_apply.go` — точки сброса состояния файла:
  `e.p.fetchAgg.resetByIno(ev.GetInode())` — замена содержания записи
  (:733-735), удаление/замена файла (:1039-1041).
- Стенд: `gates-wholefile2.ps1` — W5ka (:241-274: правка 256 МиБ, ожидание
  `FETCH_JOB … off=0 len=268435456 … phase=completed`, +4 с, `taskkill /T /F`,
  +20 с, повторная правка `edit-one.ps1`; Check 2: `ms2 ≤ 160000`, `err2 == ''`,
  `allocEnd == 256MB`), W5k (:198-235), W9 (:164-169), S12a/S12b/S12p
  (:303-415). `allocEnd` — `alloc=` из `Get-CfProbe`.

Порядки блокировок: `wholeFileMu` — локальная, ни под каким другим замком не
берётся; её держат только краткие критические секции постановки и снятия.

## Root Cause

| Шаг | Что происходит | Код / факт |
|---|---|---|
| 1 | Требование `[0, 256 МиБ)` отвечено; задача V2 поставлена; `Hydrate` вызывает `CfHydratePlaceholder` веером — шесть явных джоб | proposal F1; fetch.go:863-866; hydration.go:419-500 |
| 2 | Потребитель ушёл: платформа отменяет четыре явных джобы, ответы на них отвергает; `Hydrate` возвращает код отмены; задача снимается с учёта. Движок забывает о файле всё | F2, F3; fetch_wholefile.go:237-247, :143-147 |
| 3 | Повторное открытие: платформа возобновляет тот же transferKey ranged-запросами в границах отменённых диапазонов — нового требования `[0, FileSize)` нет | F4: :7606-7614 против :7495-7502 |
| 4 | Предикат `wholeFileRequirement` для ranged-джоб ложен → задача не ставится | fetch_wholefile.go:88-92; fetch.go:863-866 |
| 5 | Данные ranged-ответов доставлены и приняты, но на диск не сажаются; через ~100 с платформа повторяет те же диапазоны; операция потребителя снимается на ~120 с | F5 |

**Вердикт по корню №2: интерпретация оркестратора подтверждается** — дефект в
единственном триггере задачи V2: она ставится только по успешному ответу на
само требование, а продолжение прервенного transferKey требованием не является.
Уточнения к интерпретации:

1. **Продолжение — возобновление прерванного transferKey, не новое открытие
   холодного файла.** Четыре ranged-запроса повторной правки дословно равны
   четырём диапазонам `CANCEL_FETCH_DATA` первого эпизода (F4) и несут тот же
   transferKey, что монолит и явные джобы. В контрасте W5k (F7) потребитель ушёл
   до ответа монолита — платформа завела новый transferKey и новое требование,
   путь V2 сработал. Форма продолжения — свойство платформы, не движка.
2. **«Платформа ждёт данные на диске» — достаточная, но не доказанная
   гипотеза.** То, что данные ranged-ответов не сажаются, подтверждено двумя
   сборками (F5: `allocEnd = 16842752` и на v3, и на v5 при разном времени
   доставки). Но чем именно платформа завершает операцию потребителя, по
   журналу не установить: (а) появлением всего файла на диске — посылка V2,
   доказанная для первого открытия (ответ монолита не сажает данные, посадка
   явной гидратацией завершает операцию); (б) получением принятых ответов по
   всем диапазонам требования, включая два, которые она не пере-запрашивала
   (`[16842752, 53129216)` и `[134217728, 178958336)` — джобы без отмены и без
   принятого финального ответа). Обе гипотезы дают одно и то же решение
   движка — довести файл до полной посадки явной гидратацией; различаются тем,
   что проверяет стенд (гейт G-R0 до реализации, риск R1).
3. **Просто «поставить задачу заново» недостаточно.** Наблюдение посадки V2
   стартует без базы (`prevOnDisk := -1`): читатель, чьи данные сели до первого
   замера, неотличим от «посадки нет» — ленивое чтение 64 КиБ файла с отметкой
   привело бы к гидратации всего файла (ложная гидратация по смыслу W9). Нужно
   отличать «читатель посадил» от «платформа не сажает» — базовым замером
   (D3).

Что не годится различителем продолжения (проверено по коду и журналу):

- **Геометрия запроса.** Флаг `0x0`, `optional=0+0` — те же, что у ленивого
  чтения; размеры 34,7-42,7 МиБ свойственны и крупным последовательным чтениям.
- **TransferKey.** Движок видит его в задании, но не хранит по файлам после
  терминала джобы; в W5k ключ меняется, в W5ka — нет: ключ не признак.
- **Отметка «потребитель ушёл» планировщика полос.** Ставится любой отмене
  молодого задания файла, включая отмену ленивого чтения, живёт 2 мин и есть
  только при полосах. Годится как зависимость (снять паузу), не как триггер.
- **Код отмены один на все классы.** `0x8007018e` возникает и при уходе
  потребителя, и при таймауте фильтра (60 с): `avScanHydrateAborted` отличает
  отмену от отказа гидратации, но не «потребитель ушёл» от «платформа
  таймаутит». Поэтому отметка armed по коду отмены, а требование спроса
  вынесено в триггер (D1): без нового запроса платформы ничего не происходит.
- **`FETCH_AV_STALL`, watchdog, `FETCH_RESTART`.** За сценарий их нет (F6):
  штатные сигналы сбоя продолжение не опознают.

## Goals / Non-Goals

**Goals:**

- Повторное открытие файла после прерванной потребителем гидратации по
  требованию «весь файл» завершается успешно: Flush ≤ T_max без ошибки, файл
  гидратирован целиком (W5ka Check 2).
- Ничего не скачивать без нового запроса платформы: продолжение строится
  только по успешному ranged-ответу файла с отметкой.
- Читатель, сажающий данные сам (ленивое чтение, рабочее mmap), гидратации
  движком не вызывает — в том числе для файла с отметкой.
- Путь V2 без изменений: задачи без базового замера ведут себя дословно как
  прежде; существующие тесты зелёные без правки ожиданий.

**Non-Goals (уровень дизайна):**

- Не выполнять фоновую догидратацию после отмены; не отвечать на ranged-задания
  `RESTART_HYDRATION`; не устранять двойное чтение; не сохранять отметку между
  запусками; не менять планировщик полос и детектор AV-stall.

## Варианты триггера

| Вариант | Что делает | Плюсы | Минусы | Вердикт |
|---|---|---|---|---|
| **A — догидратация без потребителя сразу после отмены.** В ветви отказа задачи по коду отмены поставить повторную задачу (с задержкой и числом попыток) независимо от того, вернётся ли потребитель | Файл доводится до полной посадки в фоне; следующее открытие мгновенно при любой форме продолжения и любом сроке возврата; не нужен базовый замер и распознавание читателя | Полоса пропускания: файл (до гигабайт) скачивается после того, как потребитель его закрыл; explicit-джобы идут HIGH и не останавливаются паузой LOW-полосы приложения — пользователь не может прервать загрузку, которую сам отменил. Немедленный повтор после отмены может получить тот же `0x8007018e` от платформы — нужна серия 2/4/8 с, т. е. новая машина состояний. Таймаут фильтра и AV-сканирование дают тот же код отмены: без различителя «потребитель ушёл» (отметка полос — только при полосах) получается быстрый ретрай, вредный пока AV сканирует. Срок жизни платформенного состояния не важен — единственный весомый плюс | Отклонён: фоновой загрузки без спроса быть не должно; задачи линии — «по требованию платформы». Кандидат в follow-up (O2) |
| **B — по следующему FETCH_DATA файла** (после успешного ответа ranged-задания файла с отметкой) | Спрос подтверждён принятым ответом; без нового запроса ничего не скачивается; повтор после отмены происходит не раньше, чем платформа сама пере-выдаст диапазоны (в гейте — через 18 с), т. е. машина ретраев не нужна; работает и при полосах, и в legacy FIFO | Нужна отметка с базовым замером (D2, D3) и её срок (D4) — срок платформенного состояния «прерванный transferKey» по журналу не измерен; до первого ответа ranged-задания (≈20 с на стенде) посадка не начинается; если serve перезапущен между отменой и повторным открытием — отметки нет | **Принят** (D1) |
| H — гибрид: B плюс A по истечении льготного срока без повторного открытия | Покрывает обе формы | Объединяет минусы: фоновой запуск по таймеру, ограничение полосы, машина попыток | Отклонён; пересмотреть по данным O2 |
| B' — триггер в момент прихода ranged-задания, не после ответа | Посадка начинается на ≈20 с раньше; для средних файлов больше шансов уложиться в ожидание платформы ~120 с | Задание, отменённое до ответа (потребитель закрыл файл сразу), уже успело поставить задачу: при посадке, равной базовому замеру, задача гидратирует файл в фоне — вариант A просачивается через отменённые чтения | Отклонён (D1) |
| C — без отметки: любой крупный ranged-ответ без посадки считать продолжением | Не нужно состояния | Порог размера произволен (для файла ≤ 48 МиБ поддиапазоны короче порции); нужен замер «до ответа» на пути ответа — I/O по гидрируемому пути, инцидент 12.12 | Отклонён |
| D — ответить на ranged-задания продолжения `RESTART_HYDRATION` | Заставил бы платформу перевыпустить явные запросы | Запрещён владельцем (FULL-only); на этом классе платформа его отвергает (`0x8007017c`, design.md V2 P1) | Отклонён |
| E — сохранять отметку на диске и сверять при старте serve | Переживает перезапуск serve | Персистентное состояние нового вида; сверка при старте — отдельная задача (прецедент `2026-12-13-cfapi-offline-edit-startup-reconcile`) | Отклонён; остаточный класс R4 |
| F — флаг конфигурации / переключатель отката | — | Вторая ветка поведения | Отклонён; откат — revert |

## Component Map

| Файл | Тип / функция | Статус | Роль |
|---|---|---|---|
| pkg/cfprovider/fetch_wholefile.go | `wholeFileResumeTTL` | `[НОВЫЙ]` | Срок отметки — 10 минут (D4) |
| pkg/cfprovider/fetch_wholefile.go | `wholeFileInterrupt` | `[НОВЫЙ]` | Отметка «требование прервано»: размер файла, базовый замер, момент (D2) |
| pkg/cfprovider/fetch_wholefile.go | `wholeFileTask.resume`, `wholeFileTask.onDiskBase` | `[НОВЫЙ]` | Признак и база задачи продолжения; нулевые значения — задача V2 (I1) |
| pkg/cfprovider/fetch_wholefile.go | `wholeFileResumeJob`, `wholeFileResumeLanded`, `fetchWholeFileResumeText` | `[НОВЫЙ]` | Чистые функции: форма задания-кандидата, правило первого замера, текст записи |
| pkg/cfprovider/fetch_wholefile.go | `enqueueWholeFileTask` | `[НОВЫЙ]` | Общая постановка задачи (тег сборки, путь, дедуп, ёмкость), выделена из `scheduleWholeFileHydration` |
| pkg/cfprovider/fetch_wholefile.go | `scheduleWholeFileResume` | `[НОВЫЙ]` | Постановка задачи продолжения + Debug `event=trigger` |
| pkg/cfprovider/fetch_wholefile.go | `scheduleWholeFileHydration` (:108-139) | изменён (тело) | Обёртка над `enqueueWholeFileTask(job, -1)`; сигнатура, тексты и поведение прежние |
| pkg/cfprovider/fetch_wholefile.go | `armWholeFileInterrupted`, `clearWholeFileInterrupted`, `wholeFileInterruptedLive` | `[НОВЫЙ]` | Постановка отметки (с базовым замером), снятие, чтение с проверкой срока и размера |
| pkg/cfprovider/fetch_wholefile.go | `wholeFileSettle` (:180-205) | изменён | Первый замер задачи продолжения сравнивается с базовым (D3) |
| pkg/cfprovider/fetch_wholefile.go | `runWholeFileHydrate` (:223-249) | изменён | Отказ с кодом отмены — снятие с учёта и постановка отметки; успех — снятие отметки |
| pkg/cfprovider/provider.go | поле `wholeFileInterrupted map[uint64]wholeFileInterrupt` | `[НОВЫЙ]` | Карта отметок под `wholeFileMu`; создаётся лениво (прецедент `wholeFileInflight`) |
| pkg/cfprovider/provider.go | `Stop` (:911-921) | изменён | `p.wholeFileInterrupted = nil` в секции `wholeFileMu` |
| pkg/cfprovider/fetch.go | `serveFetchJob` (:856-866) | изменён | Ветка продолжения после ветки требования V2 (D1) |
| pkg/cfprovider/events_apply.go | :733-735, :1039-1041 | изменён | `clearWholeFileInterrupted(ev.GetInode())` рядом с `resetByIno` |
| pkg/cfprovider/fetch_lanes.go, avstall.go, hydration.go, fetch_run.go, fetch_diagnostics.go, fetch_aggregator.go; pkg/cfapi; cmd/ | — | без изменений | Инварианты I6, I7 |
| pkg/cfprovider/fetch_wholefile_test.go, fetch_wholefile_off_test.go | тесты 2.1-2.17 | `[НОВЫЙ]` | Якоря ADDED/MODIFIED-требований; файлы существующие (`mutate_test_job_number` 50 и 64) |
| docs/en/deployment/agio-drive-antivirus-exclusion.md | раздел Limits, один пункт | изменён | Условие распознавания и его границы |

## Decisions & Rationale

| Решение | Почему |
|---|---|
| **D1. Триггер продолжения — первый успешный ответ неявного ranged-задания файла с живой отметкой, после `finish()`; гварды — те же, что у ветки V2.** Форма задания — чистый предикат `wholeFileResumeJob`: `FileID != 0`, размер файла известен, не требование «весь файл», флаг explicit снят | Принятый ответ — единственное доступное движку подтверждение спроса: платформа взяла данные и ждёт дальше. Точка после `finish()` — та же, что у V2: задание уже снято с учёта, ответ передан, на пути ответа ничего не прибавляется, дедуп и ёмкость общие. Требование «весь файл» при живой отметке идёт по ветке V2 — задача та же, база не нужна (файл могли заменить). Explicit-джобы и задания сессий исключены: гидратация файла уже идёт другим путём |
| **D2. Отметка «требование прервано» ставится в ветви отказа задачи по коду отмены (`avScanHydrateAborted`), после снятия задачи с учёта; хранит размер файла, базовый замер `OnDiskDataSize` (один STANDARD-запрос исполнителя) и момент.** От планировщика полос не зависит | Точка, где движок достоверно знает «требование было, гидратация прервана отменой», — одна; замер после отказа, а не последний замер наблюдения: к моменту отказа часть явных джоб успела посадить данные (F3: 8-16 МиБ), старая база сделала бы продолжение неотличимым от читателя. Снятие с учёта до отметки закрывает окно «отметка есть, файл числится занятым → триггер отброшен». Независимость от полос: дефект воспроизводится и в legacy FIFO, а отметка «потребитель ушёл» есть только при полосах |
| **D3. Задача продолжения — та же задача V2 с базой: отличие первого замера от базового считается посадкой (`skip`, отметка сохраняется); совпадение — наблюдение V2 до 1 с и `Hydrate`.** Меньше базы — тоже посадка (файл дегидрирован или заменён — состояние менял кто-то другой) | Базовый замер — единственный признак, разделяющий «читатель посадил свои данные до первого замера» и «платформа данные не сажает» без I/O на пути ответа. Рабочее mmap и ленивое чтение файла с отметкой заканчиваются `skip` на первом замере. Отметка при `skip` сохраняется: читатель (в том числе антивирус, индексатор) может обратиться к файлу раньше повторного открытия потребителя, и продолжение не должно быть израсходовано чужим чтением |
| **D4. Отметку снимают: успех задачи, отказ без кода отмены, несовпадение размера файла, удаление/замена файла (события), `Stop` и срок 10 минут.** Отказ с кодом отмены ставит отметку заново с новой базой. Одно продолжение на одно прерывание при отказе без кода отмены — без повторов | Успех — файл гидратирован, продолжение не нужно. Отказ без кода отмены (backend, «битый» плейсхолдер) — не признак спроса; повтор по каждому ranged-ответу был бы циклом. Несовпадение размера и события — файл другой или изменился: продолжение по чужому `FileID` (alias) ограничено одним `skip`. Срок — предохранитель памяти, равен `fetchBackoffIdleTTL` («файл зажил заново»); срок состояния платформы не измерен — свыше него дефект возвращается (R3, O1). Перезапуск serve отметку теряет — R4 |
| **D5. Постановка продолжения — через общую `enqueueWholeFileTask`: тег `nowholefile`, раскрытие пути, дедуп по `wholeFileInflight`, `wholeFileQueueCap`, запись `result=drop` — всё действующее.** Задача — `wholeFileTask` с `resume=true`, `onDiskBase=<база>` | Одна очередь, один дедуп: задача V2 и продолжение одного файла не идут одновременно; при полной очереди продолжение отбрасывается с той же Debug-записью. Два поля вместо одного: нулевое значение задачи, собранной существующими тестами, остаётся задачей V2 (I1) |
| **D6. Диагностика — Debug-записи `FETCH_WHOLE_RESUME fileID=<..> size=<..> onDisk=<..> event=<armed\|unarmed\|trigger>` (`unarmed` — с `reason=measure-failed`).** Запись `FETCH_WHOLE_FILE` задачи продолжения — без изменений: одна на задачу, `skip`/`ok`/`err` | Гейт W5ka разбирает `FETCH_WHOLE_FILE` по `result=` и числит их: новый ключ в этой записи менять нельзя (контракт текстов `FETCH_AV_STALL` и золотой тест — тот же довод, что D13 single-read). Префикс новый, подстрок `FETCH_AV_STALL`, `[progress]`, `fetch-watchdog`, `fetch-first-byte` не содержит. Путь в запись не входит — как у `FETCH_BACKOFF`; путь файла несёт соседняя `FETCH_WHOLE_FILE`. Warn нет: продолжение — не аномалия |
| **D7. Планировщик полос не трогается; зависимость от `fix-cfapi-backoff-after-interrupted-hydration` — прямая.** Явные джобы продолжения — обычные explicit-джобы: HIGH, под теми же гвардами паузы | Пять отвержений прерванной гидратации без нейтрализации строили бы серию 2/4/8/60/120 с, а `heldLocked` удерживает джобы файла в обеих полосах, включая HIGH — задача продолжения стояла бы, пока платформа не таймаутит потребителя (v3: `queue wait 48.837s`). Отметка «потребитель ушёл» и отметка «требование прервано» — разные хранилища с разными ролями: первая не даёт паузе построиться, вторая узнаёт продолжение. Пауза, возникшая по иной причине (отмена при возрасте ≥ 45 с, флаг IO timeout), продолжением не обходится — сознательно: снять её значит обойти защиту 17.12 |
| **D8. Детектор AV-stall не меняется.** Отказ продолжения события не даёт: код отмены — без события по действующему правилу; иной код — только при живом наблюдении посадки, а прерывание его сняло (`noteAVScanHydrateFailed`, avstall.go:815-823) | Наблюдение ставится успешным монолитом; ranged-ответы продолжения монолитами не являются и наблюдения не заводят (F6: `FETCH_AV_STALL` — 0). Новых пар «монолит → поздний отказ» продолжение не образует |
| **D9. Один коммит кода с тестами; откат — revert.** | Отметка без триггера бесполезна, триггер без базы даёт ложную гидратацию, база без триггера мертва |

## Execution Flow (после изменения)

A. W5ka, fileID=121866 (мгновения первого эпизода — по журналу
`serve-int2i.log.err`; дальше — ожидание):

   1. 22:25:29-22:26:03 — как прежде: монолит, задача V2, шесть явных джоб,
      уход потребителя, четыре отмены, отметка «потребитель ушёл».
   2. 22:26:06.60 — `Hydrate` вернул `0x8007018e`: Warn `FETCH_WHOLE_FILE …
      result=err`, `av-stall: whole-file hydration canceled, event suppressed`
      — как прежде. **Новое:** `wholeFileDone(121866)`; код — в таблице отмены
      → исполнитель меряет `OnDiskDataSize` (16842752) и ставит отметку
      {size 268435456, onDisk 16842752, at 22:26:06.6}; Debug
      `FETCH_WHOLE_RESUME fileID=121866 size=268435456 onDisk=16842752
      event=armed`.
   3. 22:26:24.45 — четыре ranged-джобы `flags=0x0` того же transferKey.
      Ответы — как прежде (данные, ≈20-24 с).
   4. 22:26:44.4 — первый терминал `phase=completed status=0x0`: `finish()`;
      `wholeFileRequirement` — ложь. `wholeFileResumeJob` — истина; отметка жива (возраст
      38 с < 10 мин), размер совпадает → задача {resume, onDiskBase 16842752};
      Debug `FETCH_WHOLE_RESUME fileID=121866 size=268435456 onDisk=16842752
      event=trigger`. Остальные три ответа находят файл занятым — без записей.
   5. Исполнитель: пять замеров (250 мс…1 с) дают 16842752 = базе → `Hydrate`:
      платформа выдаёт явные джобы `flags=0x2` (HIGH), данные садятся;
      `HYDRATE_SUMMARY … result=ok`, `FETCH_WHOLE_FILE … result=ok
      waited=1000ms dur≈50000ms`; отметка снята.
   6. Платформа доводит операцию потребителя по появлению файла на диске
      (гипотеза (а) Root Cause; проверяет G-R0/G-R1): Flush без ошибки,
      ориентир 75-100 с после начала повторной правки (≈20 с до первого
      ответа + 1 с + гидратация 50-75 с под нагрузкой трёх оставшихся
      ranged-джоб); третьей серии ranged-запросов нет.

B. Читатель файла с отметкой (ленивое чтение 64 КиБ, рабочее mmap): ranged-
   ответ успешен → задача продолжения → первый замер отличается от базы
   (данные читателя сели) → `result=skip waited=250ms`, отметка сохранена.
   `Hydrate` не вызван. Следующее обращение читателя — ещё один `skip`, не
   больше одного на 250 мс наблюдения; после повторного открытия потребителем
   продолжение идёт по A.5.

C. Повторное открытие после повторного ухода потребителя во время
   продолжения: `Hydrate` вернул код отмены → отметка поставлена заново с
   новой базой; следующее открытие — снова продолжение.

D. Отказ backend в продолжении (объект исчез): явные джобы получают
   мгновенный отказ по метке «битый», `Hydrate` возвращает отказ без кода
   отмены → Warn `result=err`, `noteAVScanHydrateFailed` без события
   (наблюдения нет), отметка снята. Повторов нет.

E. Legacy FIFO (полосы выключены): отметка и триггер работают; отметки
   «потребитель ушёл» нет — пауза после прерванной гидратации строится как
   прежде (до 120 с при пяти отвержениях), и продолжение ждёт её конца.

F. `Stop` во время эпизода: исполнитель в наблюдении — выход без `Hydrate`;
   в `Hydrate` — не удерживает `Stop` дольше `stopWait` (действующее).
   Отметки очищены в `Stop`. Поздняя постановка отметки задачей, вернувшейся
   после `Stop`, создаёт карту с одной записью (лениво, как
   `wholeFileInflight`) — безвредно: исполнителей нет.

G. Файл удалён или заменён в окне: событие снимает отметку; если событие ещё
   не дошло — первый же замер продолжения отличается от базы (файл другой)
   → `skip`, либо `StandardInfoOf` отказал → `Hydrate` файла, которого нет,
   → отказ без кода отмены → отметка снята. Переименование (тот же inode)
   отметку не затрагивает: путь для задачи продолжения берётся из
   задания-триггера (`onTheFlyPathOf`), в отметке пути нет.

## Эскизы кода

```go
// pkg/cfprovider/fetch_wholefile.go — константы (в существующий блок const)
	// wholeFileResumeTTL — срок жизни отметки «требование прервано» (change
	// fix-cfapi-whole-file-resume, design.md D4): предохранитель памяти. Срок,
	// который платформа хранит состояние прерванного transferKey, по журналу
	// не измерен (наблюдено ≥ 2 минут: продолжение живёт ~120 с и повторяет
	// диапазоны через ~100 с); значение равно fetchBackoffIdleTTL («файл
	// зажил заново»). Свыше срока продолжение не распознаётся — docs, Limits.
	wholeFileResumeTTL = 10 * time.Minute

// wholeFileInterrupt — отметка «требование прервано» файла (design.md D2):
// задача «весь файл» завершилась ошибкой Hydrate с кодом отмены. Пока отметка
// жива, успешный ответ неявного ranged-задания файла ставит задачу
// продолжения; её первый замер сравнивается с базовым (onDisk).
type wholeFileInterrupt struct {
	size   int64     // FileSize прерванной задачи: чужой размер — не продолжение
	onDisk int64     // базовый замер OnDiskDataSize после отказа Hydrate
	at     time.Time // момент постановки (часы провайдера); срок wholeFileResumeTTL
}

// wholeFileTask — два новых поля; нулевые значения — задача V2 (существующие
// тесты собирают задачу без них).
type wholeFileTask struct {
	fileID uint64
	path   string
	size   int64
	// resume — задача продолжения прервенного требования: первый замер
	// сравнивается с onDiskBase (design.md D3).
	resume bool
	// onDiskBase — базовый замер отметки; имеет смысл только при resume.
	onDiskBase int64
}

// wholeFileResumeJob — чистый предикат задания-кандидата продолжения
// (design.md D1): задание с FileID и известным размером файла, не являющееся
// требованием «весь файл» и не явной гидратацией. Пригодность файла решает
// отметка (wholeFileInterruptedLive), спрос — успешный ответ (serveFetchJob).
func wholeFileResumeJob(job *cfapi.FetchDataJob) bool {
	return job.FileID != 0 && job.FileSize >= wholeFileFloor && !wholeFileRequirement(job) &&
		job.Flags&cfapi.CallbackFetchDataFlagExplicitHydration == 0
}

// wholeFileResumeLanded — чистое правило первого замера задачи продолжения
// (design.md D3): посадка есть, если замер отличается от базового — данные
// посадил читатель либо состояние файла менял кто-то другой (дегидратация,
// замена). Равенство — платформа данные не сажает.
func wholeFileResumeLanded(onDisk, base int64) bool {
	return onDisk != base
}

// fetchWholeFileResumeText — Debug-запись продолжения (design.md D6), одна на
// событие: armed — отметка поставлена; trigger — задача продолжения поставлена;
// unarmed — отмена опознана, но базовый замер не удался (дополняется
// reason=measure-failed). Путь файла не входит.
func fetchWholeFileResumeText(fileID uint64, size, onDisk int64, event string) string {
	return fmt.Sprintf("FETCH_WHOLE_RESUME fileID=%d size=%d onDisk=%d event=%s", fileID, size, onDisk, event)
}
```

```go
// pkg/cfprovider/fetch_wholefile.go — постановка задач

// scheduleWholeFileHydration — сигнатура, комментарий и поведение прежние;
// тело — общая постановка с задачей V2 (без базы).
func (p *Provider) scheduleWholeFileHydration(job *cfapi.FetchDataJob) bool {
	if !wholeFileHydrationEnabled() {
		logger.Debugf("%s", fetchWholeFileDropText(job.FileID, p.onTheFlyPathOf(job), job.FileSize, "disabled-by-build-tag"))
		return false
	}
	return p.enqueueWholeFileTask(job, -1)
}

// scheduleWholeFileResume — постановка задачи продолжения прерванного
// требования (change fix-cfapi-whole-file-resume, design.md D1, D5): та же
// очередь, дедуп и ёмкость, задача с базовым замером отметки m. true — задача
// поставлена, Debug event=trigger; false — отказ постановки по правилам
// enqueueWholeFileTask (его запись drop).
func (p *Provider) scheduleWholeFileResume(job *cfapi.FetchDataJob, m wholeFileInterrupt) bool {
	if !wholeFileHydrationEnabled() {
		logger.Debugf("%s", fetchWholeFileDropText(job.FileID, p.onTheFlyPathOf(job), job.FileSize, "disabled-by-build-tag"))
		return false
	}
	if !p.enqueueWholeFileTask(job, m.onDisk) {
		return false
	}
	logger.Debugf("%s", fetchWholeFileResumeText(job.FileID, job.FileSize, m.onDisk, "trigger"))
	return true
}

// enqueueWholeFileTask — общая постановка задачи «весь файл» (тело прежней
// scheduleWholeFileHydration без проверки тега сборки): неблокирующе, не более
// одной задачи на FileID одновременно. onDiskBase < 0 — задача V2; иначе —
// задача продолжения с этим базовым замером. Возврат false — задача не
// поставлена (путь не раскрыт, задача файла уже в работе, очередь полна); на
// ответ джобы не влияет никак.
func (p *Provider) enqueueWholeFileTask(job *cfapi.FetchDataJob, onDiskBase int64) bool {
	if p.wholeFileCh == nil {
		return false
	}
	path := p.onTheFlyPathOf(job)
	if path == "" {
		return false
	}
	p.wholeFileMu.Lock()
	defer p.wholeFileMu.Unlock()
	if _, busy := p.wholeFileInflight[job.FileID]; busy {
		return false
	}
	task := wholeFileTask{fileID: job.FileID, path: path, size: job.FileSize}
	if onDiskBase >= 0 {
		task.resume, task.onDiskBase = true, onDiskBase
	}
	select {
	case p.wholeFileCh <- task:
		if p.wholeFileInflight == nil {
			p.wholeFileInflight = make(map[uint64]struct{})
		}
		p.wholeFileInflight[job.FileID] = struct{}{}
		return true
	default:
		logger.Debugf("%s", fetchWholeFileDropText(job.FileID, path, job.FileSize, "queue-full"))
		return false
	}
}
```

```go
// pkg/cfprovider/fetch_wholefile.go — отметка «требование прервано»

// armWholeFileInterrupted — постановка отметки после отказа Hydrate с кодом
// отмены (design.md D2): базовый замер — один STANDARD-запрос исполнителя
// ПОСЛЕ отказа (часть явных джоб к этому моменту успела посадить данные;
// последний замер наблюдения дал бы заниженную базу). Замер не удался (файл
// исчез, не плейсхолдер) — отметки нет, Debug event=unarmed. Заодно чистит
// протухшие отметки других файлов (срок wholeFileResumeTTL). Карта создаётся
// лениво — как wholeFileInflight; после Stop поздняя задача может создать
// карту с одной записью (исполнителей нет — безвредно).
func (p *Provider) armWholeFileInterrupted(t wholeFileTask) {
	onDisk, ok := p.wholeFileOnDisk(t.path)
	if !ok {
		logger.Debugf("%s", fetchWholeFileResumeText(t.fileID, t.size, 0, "unarmed")+" reason=measure-failed")
		return
	}
	now := p.clock.Now()
	p.wholeFileMu.Lock()
	if p.wholeFileInterrupted == nil {
		p.wholeFileInterrupted = make(map[uint64]wholeFileInterrupt)
	}
	for id, m := range p.wholeFileInterrupted {
		if now.After(m.at.Add(wholeFileResumeTTL)) {
			delete(p.wholeFileInterrupted, id)
		}
	}
	p.wholeFileInterrupted[t.fileID] = wholeFileInterrupt{size: t.size, onDisk: onDisk, at: now}
	p.wholeFileMu.Unlock()
	logger.Debugf("%s", fetchWholeFileResumeText(t.fileID, t.size, onDisk, "armed"))
}

// clearWholeFileInterrupted — снятие отметки: успех задачи, отказ без кода
// отмены, удаление/замена файла (события), Stop.
func (p *Provider) clearWholeFileInterrupted(fileID uint64) {
	p.wholeFileMu.Lock()
	delete(p.wholeFileInterrupted, fileID)
	p.wholeFileMu.Unlock()
}

// wholeFileInterruptedLive — живая отметка файла с тем же размером. Срок
// истёк или размер иной — отметка снята, false. Без I/O: чтение часов и одна
// короткая критическая секция — вызывается с пути ответа.
func (p *Provider) wholeFileInterruptedLive(fileID uint64, size int64) (wholeFileInterrupt, bool) {
	if fileID == 0 {
		return wholeFileInterrupt{}, false
	}
	now := p.clock.Now()
	p.wholeFileMu.Lock()
	defer p.wholeFileMu.Unlock()
	m, ok := p.wholeFileInterrupted[fileID]
	if !ok {
		return wholeFileInterrupt{}, false
	}
	if now.After(m.at.Add(wholeFileResumeTTL)) || m.size != size {
		delete(p.wholeFileInterrupted, fileID)
		return wholeFileInterrupt{}, false
	}
	return m, true
}
```

```go
// pkg/cfprovider/fetch_wholefile.go — wholeFileSettle: первый замер
// продолжения (добавлены строки в теле цикла после успешного замера;
// prevOnDisk := int64(-1) остаётся — при resume первый успешный замер
// переприсваивает его в конце итерации, как прежде)
		if !ok {
			return wholeFileSettlePending
		}
		if t.resume && waited == 0 {
			// Продолжение прерванного требования (change
			// fix-cfapi-whole-file-resume, design.md D3): первый замер
			// сравнивается с базовым, а не с «рост не по чему»: данные читателя,
			// севшие до замера, — посадка.
			if wholeFileResumeLanded(onDisk, t.onDiskBase) {
				return wholeFileSettleLanded
			}
		} else if wholeFileLanding(t.size, onDisk, prevOnDisk) {
			return wholeFileSettleLanded
		}

// pkg/cfprovider/fetch_wholefile.go — runWholeFileHydrate: ветви исхода Hydrate
	err := p.store.Hydrate(t.path)
	dur := time.Since(hydrateStart)
	if err != nil {
		logger.Warnf("%s", fetchWholeFileText(t.fileID, t.path, t.size, "err", waited, dur, err.Error()))
		// Детектор AV-stall, основа C … (комментарий без изменений)
		p.noteAVScanHydrateFailed(t.fileID, err)
		// Продолжение прерванного требования (change
		// fix-cfapi-whole-file-resume, design.md D2): отмена потребителем
		// ставит файлу отметку. Снятие с учёта ЯВНО и до отметки: отложенный
		// wholeFileDone идемпотентен, а триггер продолжения не должен найти
		// файл занятым при уже стоящей отметке.
		if avScanHydrateAborted(err) {
			p.wholeFileDone(t.fileID)
			p.armWholeFileInterrupted(t)
		}
		return
	}
	// Файл гидратирован — продолжение не нужно.
	p.clearWholeFileInterrupted(t.fileID)
	logger.Infof("%s", fetchWholeFileText(t.fileID, t.path, t.size, "ok", waited, dur, ""))
```

```go
// pkg/cfprovider/fetch.go — serveFetchJob, после finish() (:855-866)
	// Требование платформы «весь файл» (change fix-cfapi-write-cold-placeholder):
	// … (действующий комментарий) …
	// Продолжение прерванного требования (change fix-cfapi-whole-file-resume):
	// после ухода потребителя платформа возобновляет прерванный transferKey
	// ranged-запросами без нового требования; успешный ответ такого задания
	// файла с живой отметкой «требование прервано» ставит задачу продолжения —
	// ту же очередь и дедуп, с базовым замером отметки. Гварды общие с веткой
	// требования; на пути ответа — только чтение карты в памяти.
	if status == cfapi.StatusSuccess && !term.hrFail && !broken && sess == nil && !job.Cancel.Load() &&
		job.FileID != 0 {
		if wholeFileRequirement(job) {
			p.scheduleWholeFileHydration(job)
		} else if wholeFileResumeJob(job) {
			if m, live := p.wholeFileInterruptedLive(job.FileID, job.FileSize); live {
				p.scheduleWholeFileResume(job, m)
			}
		}
	}
```

```go
// pkg/cfprovider/provider.go — поле рядом с полями V2 (:115-117)
	// Отметки «требование прервано» по FileID (change
	// fix-cfapi-whole-file-resume): под wholeFileMu; nil — отметок нет (до
	// первой постановки и после Stop).
	wholeFileInterrupted map[uint64]wholeFileInterrupt

// Stop, внутри секции wholeFileMu (:911-921), после p.wholeFileInflight = nil:
	p.wholeFileInterrupted = nil

// pkg/cfprovider/events_apply.go — после каждого блока resetByIno (:735, :1041),
// вне условия fetchAgg != nil:
	// Отметка «требование прервано» (change fix-cfapi-whole-file-resume):
	// содержание записи заменено / файл удалён — продолжение не имеет предмета.
	e.p.clearWholeFileInterrupted(ev.GetInode())
```

## Invariants

- **I1** — путь V2 без изменений: задача с `resume == false` наблюдается по
  действующему правилу (`prevOnDisk = -1`), ставится только по требованию;
  существующие тесты `fetch_wholefile_test.go` зелёные без правки ожиданий.
- **I2** — ответ любого FETCH_DATA без изменений: статус, данные, число
  `CfExecute`, бюджеты часов. На пути ответа нет новых действий, кроме чтения
  карты отметок под `wholeFileMu` и часов; `StandardInfoOf`, `StatOf`, `Hydrate`
  до возврата `serveFetchJob` не вызываются.
- **I3** — продолжение ставится только при одновременном выполнении: отметка
  жива (срок, размер файла), задание — `wholeFileResumeJob`, ответ успешен без
  ошибочного HRESULT, без метки «битый», без отмены, вне сессии, тег сборки
  включает гидратацию, задача файла не в работе, в очереди есть место.
- **I4** — задача продолжения вызывает `Hydrate` только если все пять замеров
  равны базовому (либо `StandardInfoOf` отказал — действующее правило V2).
- **I5** — отметку ставит только `armWholeFileInterrupted` (единственный вызов
  — ветвь отказа `runWholeFileHydrate` по `avScanHydrateAborted`); снимают
  успех задачи, отказ без кода отмены, `wholeFileInterruptedLive` (срок,
  размер), события файла, `Stop`, чистка при следующей постановке.
- **I6** — `fetch_lanes.go`, `avstall.go`, `hydration.go`, `fetch_run.go`,
  `fetch_diagnostics.go`, `fetch_aggregator.go`, `pkg/cfapi`, `cmd/`,
  `pkg/meta`, `pkg/fs` не правятся; `provider.go` — только поле и одна строка в
  `Stop`.
- **I7** — форматы и уровни `FETCH_WHOLE_FILE`, `HYDRATE_SUMMARY`,
  `FETCH_JOB`, `CANCEL_FETCH_DATA`, `FETCH_BACKOFF`, `FETCH_CANCEL*`,
  `FETCH_RESTART*` и маркера `[progress]` без изменений; новые записи — только
  Debug с префиксом `FETCH_WHOLE_RESUME` и без подстрок `FETCH_AV_STALL`,
  `[progress]`, `fetch-watchdog`, `fetch-first-byte`.
- **I8** — `wholeFileMu` — единственный новый замок; вложение замков не
  возникает; отметки не читаются и не пишутся на стеке колбэков CfAPI.
- **I9** — память: одна запись на прерванный файл, ограничена сроком
  `wholeFileResumeTTL` (чистка при постановке, снятие по `Stop`).
- **I10** — режим `nowholefile` и полная очередь: продолжение не ставится с
  той же Debug-записью `result=drop`, что и V2; `FETCH_WHOLE_RESUME …
  event=trigger` в этом случае нет.

## Integration Points

- **cldapi.dll**: новых вызовов нет. Поведение платформы (форма продолжения,
  выпуск явных колбэков при незавершённых неявных ranged-запросах того же
  transferKey, завершение операции по появлению данных на диске) — внешнее;
  проверяется гейтом G-R0 до реализации и G-R1 после.
- **`osStore.Hydrate`**: вызывается задачей продолжения, как задачей V2;
  сессия, веер, `HYDRATE_SUMMARY` — действующие. Явные джобы продолжения
  приходят в HIGH (`fetchLanesFeeder` → `admit(…, explicit=true)`).
- **Планировщик полос**: не меняется. Продолжение не читает и не пишет
  `backoff` и `consumerGone`; его явные джобы удерживаются паузой файла наравне
  с прочими.
- **Детектор AV-stall**: `noteAVScanHydrateFailed` вызывается, как прежде,
  до постановки отметки; порядок записей `result=err` → `av-stall: …` →
  `FETCH_WHOLE_RESUME … event=armed` (Check 1 гейта разбирает первые две).
- **FETCH-проба, агрегатор, уступка полосы, RESTART-путь**: не меняются;
  ранние возвраты до `finish()` продолжения не порождают.
- **`Stop`**: исполнители — как в V2; отметки очищены в секции `wholeFileMu`.
- **Лог serve** (Debug, дословно):
  - `FETCH_WHOLE_RESUME fileID=%d size=%d onDisk=%d event=%s` — `armed`, `trigger`;
  - `FETCH_WHOLE_RESUME fileID=%d size=%d onDisk=%d event=unarmed reason=measure-failed`.

  Гейты разбирают `FETCH_WHOLE_FILE` по `result=`, `FETCH_JOB … phase=`,
  `CANCEL_FETCH_DATA … class= match=`, `worker picked job after queue wait`,
  `[progress] queue:` — все без изменений.
- **Тесты**: `wholeFileJob`, `wholeFileStoreSet`, `wholeFileOnDiskSet`,
  `wholeFileDrain`, `wholeFileRunAsync`, `wholeFileWaitDone`,
  `wholeFileInflightHolds`, `requireWholeFileHydration`, `wholeFileLogCapture`,
  `wholeFileLogLevels`, `wholeFileLogRecords`, `wholeFileTickPerMeasure`
  (fetch_wholefile_test.go:51-230), `newFetchTestProvider`, `fetchJob`,
  `waitFor`, `stalledFetchBackend` (fetch_test.go), `newFakeClock`
  (ingest_test.go), `standardOfCallsSnapshot`, `fakeStore.hydrateErrs`
  (placeholders_test.go), `avScanSnapshotForTest` (avstall_test.go),
  `newTestLanes`, `acquireAsync`, `assertBlockedAcquire` (fetch_lanes_test.go).

## Структура дельты (текст MODIFIED и лимит 500 символов)

Требования «Требование весь файл …» есть только в невлитой дельте
`fix-cfapi-write-cold-placeholder` (ADDED). Настоящий change:

- **MODIFIED** «Требование весь файл не меняет прочие пути FETCH» —
  единственное требование, которому продолжение противоречит дословно
  («ranged-джобы чтения … без постановки задачи»). Тело сжато до ≤ 500
  символов (опущен поясняющий оборот про ненулевой offset — он покрыт
  сценарием «Ленивое чтение»), добавлено указание исключения. Сценарии
  «Ленивое чтение», «Чтение хвоста файла», «Последовательное чтение без
  отображения», «Рабочее отображение без ложной гидратации» — дословно.
  Сценарий «Существующие тесты без правок»: оговорка «`git diff` не содержит
  правок существующих `*_test.go`» — одноразовый критерий приёмки change V2
  (новые тесты V2 шли в новом файле); после архивации она читалась бы как
  вечный запрет расширять существующие тестовые файлы — вопреки AGENTS.md
  («extend an existing test rather than scattering new cases»). Заменена на
  «ожидания существующих тестов не меняются»; потеря требования — только этой
  одноразовой оговорки, отмечена здесь.
- **ADDED** «Продолжение прерванного требования весь файл» — без MODIFIED
  остальных требований дельты V2: «Явная гидратация по требованию весь файл
  ставится после ответа» и «Отмена и отказы задачи весь файл» продолжение
  дополняет (второй триггер), не отменяя; «Задача весь файл ждёт посадки
  данных читателем» — дополняет условием посадки для задач продолжения.

Порядок архивации: `fix-cfapi-write-cold-placeholder` архивируется раньше
настоящего change — иначе MODIFIED адресует требование, которого нет в SoT.
С `fix-cfapi-whole-file-single-read` заголовки дельт не пересекаются (тот
change модифицирует «…ставится после ответа», «…ждёт посадки данных
читателем», «Отмена и отказы задачи весь файл», «Явная гидратация веером…»);
архивируются в любом порядке, второй сверяет тела своих MODIFIED с SoT.

## Testing (юниты, без cldapi.dll)

Новые тесты — в существующем `pkg/cfprovider/fetch_wholefile_test.go`
(`// mutate_test_job_number: 50`; нового файла нет). Инъекции: `fakeClock`
провайдера (`p.clock = fc`), `fakeStore` (`standard`, `hydrateErrs`) и новая
обёртка `resumeStore` `[НОВЫЙ]` — `*fakeStore`, чей `Hydrate` при заданном
`onDisk >= 0` меняет `OnDiskDataSize` пути (`wholeFileOnDiskSet`) и возвращает
заданную ошибку, считает вызовы; флаг `failStandard` — STANDARD-запрос после
отказа даёт ошибку. Ошибка с кодом отмены — по образцу помощника
avstall_test.go:461: `&cfapi.HRESULTError{Call: "CfHydratePlaceholder", Code:
cfapi.HRESULT(hr)}` с `hr uint32 = 0x8007018e` (константой такое значение в
`HRESULT` не записать — переполнение).

«Красный» — на дереве `2c26169c` после задач-скелета группы 1 (1.1-1.3:
типы, константы, чистые функции, методы отметки, общая постановка — без
встраивания в `runWholeFileHydrate`, `wholeFileSettle`, `serveFetchJob`,
`Stop`, события) и до задач 1.4-1.8; «зелёный» — после. fileID новых тестов —
101-110 (в файле заняты 7-12, 21, 22, 30, 33, 40, 44, 300+, 400+, 500-501,
1000+, 5000); при коллизии в пакете кодер назначает свободный.

| Тест | Сценарий спеки | Проверки | До → после |
|---|---|---|---|
| `TestWholeFileResumeSpecConstants` | «Диагностика FETCH_WHOLE_RESUME» | Литерал `wholeFileResumeTTL == 10*time.Minute`; золотые строки `FETCH_WHOLE_RESUME fileID=101 size=1048576 onDisk=65536 event=armed`, `… event=trigger`, `FETCH_WHOLE_RESUME fileID=101 size=1048576 onDisk=0 event=unarmed reason=measure-failed`; ни одна не содержит `FETCH_AV_STALL`, `[progress]`, `fetch-watchdog`, `fetch-first-byte` | только после скелета |
| `TestWholeFileResumeJob` | «Продолжение не строится» (форма задания) | Таблица предиката: истина — (`off=53129216 len=36347904 FileSize=268435456 flags=0x0`), чтение хвоста, (`off=0 len=65536 FileSize=1<<30`); ложь — требование `[0, FileSize)`, флаг `0x2`, `FileSize=0`, `FileID=0` | только после скелета |
| `TestWholeFileResumeLanded` | «Читатель уже посадил данные», «Файл дегидрирован», «Посадки нет» | Таблица: (`base`, `base`) → false; (`base+65536`, `base`) → true; (`base−1`, `base`) → true; (`size`, `base`) → true | только после скелета |
| `TestFetchWholeFileInterruptedMarkArmed` | «Отметка по прерванной гидратации» | `newFetchTestProvider`, файл 101 (1 МиБ), `p.store = &resumeStore{fakeStore: store, onDisk: 262144, err: abort 0x8007018e}`; задача V2 (`scheduleWholeFileHydration` + `wholeFileRunAsync` + `wholeFileTickPerMeasure`); после завершения: `wholeFileInterruptedLive(101, size)` → true, `onDisk == 262144` (база — замер ПОСЛЕ отказа, не последний замер наблюдения 0), `size == size`; Debug `… fileID=101 … onDisk=262144 event=armed` ×1; `wholeFileInflightHolds(101) == false`; Debug `av-stall: whole-file hydration canceled, event suppressed` ×1 (действующий) | красный (отметки нет) → зелёный |
| `TestFetchWholeFileInterruptedNotArmed` | «Отметка не ставится» | (а) отказ без кода отмены (`errFake`) → отметки нет, записей `FETCH_WHOLE_RESUME` нет; (б) код отмены, `failStandard` → отметки нет, Debug `event=unarmed reason=measure-failed` ×1; (в) `stop` закрыт во время наблюдения → `Hydrate` не вызван, отметки нет | красный по (б) (записи нет) → зелёный; (а), (в) — зелёные до и после (якоря) |
| `TestFetchWholeFileResumeTriggeredByRangedAnswer` | «Продолжение по успешному ranged-ответу», «Посадки нет», «Нет синхронного I/O на пути ответа» | Отметка через `armWholeFileInterrupted` (задача V2 прервана, база 65536); снимок `standardOfCallsSnapshot(store)`; `job := wholeFileJob(102, size, path)` с `RequiredOffset/RequiredLength` — поддиапазон; `handleFetchData` → один успешный `TransferData` с данными; счётчик STANDARD-запросов не вырос; `len(p.wholeFileCh) == 1`; задача: `resume == true`, `onDiskBase == 65536`, `size == size`; Debug `event=trigger` ×1; задача в исполнителе: пять тиков с `onDisk == 65536` → `hydrateCalls == 1`, Info `result=ok` ×1, `waited=1000ms`; после — `wholeFileInterruptedLive` → false | красный (в очереди 0 задач) → зелёный |
| `TestFetchWholeFileResumeReaderLandedSkip` | «Читатель уже посадил данные» | Отметка (база 65536); перед ranged-ответом `wholeFileOnDiskSet(store, path, 131072)` (данные читателя сели до наблюдения); задача продолжения → первый тик: `result=skip` ×1 с `waited=250ms`, `hydrateCalls == 0`, замеров ровно 1; отметка жива; второй ranged-ответ → новая задача (задач в работе нет) → снова `skip` | красный (без базы: пять замеров и `Hydrate`) → зелёный |
| `TestFetchWholeFileResumeDehydratedSkip` | «Файл дегидрирован» | Отметка (база 65536); `wholeFileOnDiskSet(…, 0)`; задача продолжения → `skip` на первом замере, `Hydrate` не вызван | красный → зелёный |
| `TestFetchWholeFileResumeNotTriggered` | «Продолжение не строится», «Размер файла изменился», «Срок отметки» | Отметка стоит; подтесты → задач в `wholeFileCh` 0: explicit-флаг `0x2`; ответ отвергнут (`transferFailStore`); `job.Cancel.Store(true)` до обслуживания; метка «битый» (образец — `TestFetchWholeFileNotScheduledOutsideScope`); `FileSize` задания ≠ размеру отметки (и отметка снята); срок истёк (`fc.advance(wholeFileResumeTTL)`); без отметки. Отдельно: требование `[0, FileSize)` при живой отметке → одна задача V2 (`resume == false`) | зелёные до и после (якоря против избыточного срабатывания) |
| `TestFetchWholeFileResumeSingleFlight` | «Дедупликация продолжения» | Задача продолжения в работе → три ranged-ответа → задач в очереди 0, `event=trigger` ×1; после завершения задачи (`skip`) → ranged-ответ ставит новую | красный → зелёный |
| `TestFetchWholeFileResumeOutcomeRearmed` | «Исход продолжения» | Продолжение: `resumeStore{onDisk: 327680, err: abort}` → отметка перевставлена: `onDisk == 327680`, Debug `event=armed` ×2 всего; второе продолжение: `errFake` → Warn `result=err`, отметки нет, `event=armed` по-прежнему 2 | красный → зелёный |
| `TestFetchWholeFileResumeMarkTTL` | «Срок отметки» | Отметка в `t0`; `fc.advance(wholeFileResumeTTL − 1нс)` → жива; `fc.advance(1нс)` → `wholeFileInterruptedLive` false, записи в `p.wholeFileInterrupted` нет; ranged-ответ → задач 0 | красный (заглушка скелета) → зелёный |
| `TestFetchWholeFileResumeForgetOnEvent` | «Удаление и замена файла» | Отметка → `p.clearWholeFileInterrupted(101)` → живой отметки нет; посторонний `FileID` не затронут | только после скелета; места вызова — grep-критерий задачи 3.3 |
| `TestFetchWholeFileStopClearsResumeMarks` | «Остановка serve» | Отметка; `Stop` по образцу `TestFetchWholeFileStopDrainsQueue` (:858-950) → `p.wholeFileInterrupted == nil` | красный → зелёный |
| `TestFetchWholeFileResumeNoAVScanEvent` | «Нет события AV-stall по продолжению» | `t.Cleanup(p.avScan.stopLanding)`; монолит через `handleFetchData` (снимок в `seen`, наблюдение в `land`); задача V2 прервана (код отмены) → `seen`/`land` файла сняты (действующее); продолжение → `Hydrate` с `errFake` → Warn `result=err`, записей `FETCH_AV_STALL` 0, `avScanSnapshotForTest().Events == 0` | красный (продолжение не строится) → зелёный; отсутствие события — якорь |
| `TestFetchWholeFileResumeKeepsLaneBackoff` | «Пауза файла не обходится» | `WithFetchLanes(true, "")`, `lanes := p.newFetchLanesIfEnabled()`, `p.fetchLanesPtr.Store(lanes)`; `lanes.noteOutcome(id, fetchOutcomeAbandoned)` ×2 → запись `attempts == 2`; ranged-ответ с отметкой → задача поставлена; `lanes.backoff[id]` (`attempts`, `until`) не изменилась; явная джоба файла (`admit(…, true)`) удержана до `until` (`assertBlockedAcquire`) | зелёный до и после (якорь: планировщик не тронут) |
| `TestFetchWholeFileResumeDisabledByBuildTag` (fetch_wholefile_off_test.go, тег `nowholefile`) | «Сборка без гидратации требования» | `scheduleWholeFileResume` → false; Debug `FETCH_WHOLE_FILE … result=drop reason=disabled-by-build-tag` ×1; `event=trigger` ×0; `wholeFileCh` пуст | только после скелета |
| Существующие: `TestWholeFileLanding`, `TestFetchWholeFileSchedulesExplicitHydration`, `TestFetchWholeFileSettle*`, `TestFetchWholeFileSingleFlight`, `TestFetchWholeFileNotScheduledOutsideScope`, `TestFetchWholeFileNoSyncIOOnAnswerPath`, `TestFetchWholeFileQueueFullDrops`, `TestFetchWholeFileWorkersLifecycle`, `TestFetchWholeFileStopDrainsQueue`, `TestFetchWholeFileHydrateErrorReleases`, `TestFetchWholeFileTextGolden`, `TestFetchWholeFileLogBounded`, `TestFetchWholeFileRangedReadUnchanged`, `fetch_wholefile_off_test.go` | «Существующие тесты без правок» | Без правок ожиданий: задачи, собранные без `resume`, — задачи V2 (I1) | зелёные до и после |

Мутации, которые должны быть убиты (сверка ревью во временной копии дерева):

| № | Мутация | Убивает |
|---|---|---|
| m1 | Триггер ставит задачу по любому успешному ranged-ответу, без отметки | `…NotTriggered` («без отметки»), `TestFetchWholeFileRangedReadUnchanged` |
| m2 | `wholeFileResumeJob` пропускает explicit-джобы | `TestWholeFileResumeJob`, `…NotTriggered` |
| m3 | Триггер до проверки `status`/`hrFail`/`Cancel`/`broken` | `…NotTriggered` |
| m4 | `wholeFileSettle` игнорирует базу (всегда правило V2) | `…ReaderLandedSkip`, `…DehydratedSkip` |
| m5 | `wholeFileResumeLanded` — `onDisk > base` вместо `!=` | `TestWholeFileResumeLanded`, `…DehydratedSkip` |
| m6 | `wholeFileResumeLanded` — истина при равенстве | `…TriggeredByRangedAnswer` (`Hydrate` не вызван) |
| m7 | Отметка ставится и без кода отмены | `…NotArmed` (а) |
| m8 | База — последний замер наблюдения, не замер после отказа | `…MarkArmed` (`onDisk == 262144`) |
| m9 | Отметка не перевставляется по второму отказу с кодом отмены | `…OutcomeRearmed` |
| m10 | Отметка снимается по `skip` | `…ReaderLandedSkip` |
| m11 | Отметка не снимается по успеху / по отказу без кода отмены | `…TriggeredByRangedAnswer`, `…OutcomeRearmed` |
| m12 | Граница срока: `Before` вместо `After` / срок не проверяется | `…MarkTTL` |
| m13 | Несовпадение размера не снимает отметку и не блокирует | `…NotTriggered` |
| m14 | Дедуп отключён для продолжения | `…SingleFlight` |
| m15 | Замер базы на пути ответа | `…TriggeredByRangedAnswer` (счётчик STANDARD-запросов) |
| m16 | События не снимают отметку | `…ForgetOnEvent` + grep 3.3 |
| m17 | `Stop` не очищает отметки | `TestFetchWholeFileStopClearsResumeMarks` |
| m18 | Триггер срабатывает по требованию «весь файл» как по продолжению | `…NotTriggered` (задача V2 с `resume == false`) |

Сценарий 17.12 (permanently зависшие серверные чтения, пауза после abandon и
 отверженных ответов без отметки) на стенде невоспроизводим; его
неизменность закреплена якорем `TestFetchWholeFileResumeKeepsLaneBackoff` и
прежними тестами серии (`fetch_lanes_antihang_test.go` без правок).

## Совместимость с fix-cfapi-whole-file-single-read

Дизайн single-read (worktree `feature/fix-cfapi-single-read`) перепроектирует
тот же путь. Где логика продолжения переживает перепроектирование:

| Место настоящего change | Что делает single-read | Итог |
|---|---|---|
| Отметка `wholeFileInterrupted`, `arm/clear/Live`, `wholeFileResumeTTL`, `FETCH_WHOLE_RESUME` | Не затрагивает (новый файл `fetch_lane.go`, реестр накопителей — отдельное состояние под своими замками) | Переживает без правок |
| Ветвь отказа `runWholeFileHydrate` (постановка отметки) и успех (снятие) | Сохраняет сигнатуру и «путь „после ответа“ прежний», добавляет `defer t.finishLane(…)` и вызовы `finishLane` перед выходами | Переживает: обе пары вызовов (`finishLane` и `arm/clear`) стоят в одних ветвях |
| Триггер после `finish()` | Условие V2 получает `!scheduled`; накопитель открывается до чтения backend только при `wholeFileRequirement` | Переживает: для ranged-задания продолжения `lane == nil`, `scheduled == false` — ветка `else if` не достижима для требований и не блокируется `!scheduled`. При перебазировании проверить, что `!scheduled` отнесён к ветке требования, а гварды `sess == nil`, `!broken`, `!job.Cancel.Load()` общие |
| `enqueueWholeFileTask(job, onDiskBase)` | Вводит `enqueueWholeFile(job, pipeline bool) bool` | Сливаются в одну функцию с третьим аргументом (или полями задачи): `enqueueWholeFile(job, pipeline bool, onDiskBase int64)`; комбинация `pipeline && resume` исключена — продолжение всегда порядка «после ответа» |
| `wholeFileTask.resume/onDiskBase` | Добавляет `lane`, `fileKey`, `pipeline` | Поля независимы; задача по-прежнему передаётся по значению |
| `wholeFileSettle` — первый замер по базе | Не меняет; вызывает и из `runWholeFilePipeline` (после готовности первой порции) | Переживает: правило действует только при `t.resume`, у задач конвейера `resume == false` |
| `Stop` (`wholeFileInterrupted = nil`) | Добавляет `closeWholeFileLanes` после слива `wholeFileCh` | Одна секция `wholeFileMu`, строки рядом |
| `events_apply.go` — `clearWholeFileInterrupted` рядом с `resetByIno` | Добавляет `dropWholeFileLane` там же | Два вызова рядом в каждой из двух точек |

Что потребуется перепроверить при применении single-read поверх этого change:

1. **Второй исполнитель.** `runWholeFilePipeline` имеет собственные выходы `result=err` и `ok`: постановка отметки по коду отмены и снятие по успеху должны быть добавлены и туда (иначе прерывание конвейера файла > 64 МиБ снова теряет продолжение). Условия `Stop` в конвейере — без изменений.
2. **Двойное чтение продолжения.** Сегодня ranged-ответы продолжения читают backend (≈170 МиБ на стенде W5ka), затем явные джобы продолжения читают те же блоки ещё раз. Открыть ли накопитель в момент триггера (чтобы ответы ranged-заданий публикации-вали блоки, а явные джобы продолжения читали из накопителя) — решение single-read: накопитель открывается при распознавании требования до чтения, а продолжение узнаётся только после ответа. Если накопитель не открывать — продолжение остаётся с двойным чтением; зафиксировать в G-гейте single-read.
3. **`FETCH_WHOLE_LANE … end=`** для задач продолжения: вызовы `finishLane` должны стоять и в выходах продолжения; при отсутствии накопителя у задачи продолжения `finishLane` nil-safe.
4. **Гейт G9 single-read** («отмена: закрыть редактор при конвейере 256 МиБ → следующая правка успешна») и W5ka G-R1 пересекаются: после single-read W5ka проходит через конвейер → обязаны выполняться ожидания обоих changes (`FETCH_WHOLE_FILE … result=ok` продолжения и `FETCH_WHOLE_LANE … end=ok`).
5. **Тесты**: новые файлы single-read `fetch_lane_test.go` (№ 70), `fetch_wholefile_pipeline_test.go` (№ 71) не пересекаются с тестами продолжения в `fetch_wholefile_test.go` (№ 50); хелпер `resumeStore` — кандидат в общий, если тестам конвейера нужна отмена гидратации.
6. **Порядок архивации** — в разделе «Структура дельты».

## Stand Gates (Windows 26300)

Замена бинарника и рестарт движка — только по объявлению; serve `--verbose`,
Defender исключён, полосы включены (как в прогоне 19.12). Скрипт —
`gates-wholefile2.ps1`; критерии `Check` блока W5ka не меняются, добавляется
разбор журнала движка по файлу эпизода.

| Гейт | Условие | Ожидание |
|---|---|---|
| **G-R0 (до реализации, ручной)** | Сборка линии `64b58a1c` без change. W5ka до убийства редактора; после `FETCH_WHOLE_FILE … result=err` запустить повторную правку `edit-one.ps1` и, не дожидаясь её конца, — CLI-гидрацию того же файла (`ab-hydrate-test.ps1` / `clouddrive hydrate`) | Отвечает на вопрос, который кодом не вычислить: выдаёт ли платформа явные колбэки `flags=0x2` при незавершённых неявных ranged-запросах того же transferKey; завершается ли Flush без ошибки после посадки; `alloc == 256 MiB`. Положительный исход — гипотеза (а) Root Cause подтверждена до кодинга. Отрицательный (явные колбэки не приходят, либо `CfHydratePlaceholder` отвергнут, либо Flush не завершается) — дизайн вернуться к варианту A с различителем «потребитель ушёл» (O2), реализация не начинается |
| **G-R1 — W5ka** (`-Only W5ka`), гейт приёмки | Холодный 256 МиБ, редактор убит через 4 с после ответа монолита, повторная правка через 20 с | `Check` 1 — как прежде (`result=err`, `av-stall: whole-file hydration canceled, event suppressed`, ни `FETCH_AV_STALL`, ни watchdog). `Check` 2 — PASS: Flush ≤ 160 с без ошибки (ориентир 75-100 с), `allocEnd == 256 MiB`; было — 120426 мс, «The operation was canceled», 16842752. По журналу (окно от первого `FETCH_DATA … fileID=<id>` до Flush): `FETCH_WHOLE_RESUME fileID=<id> … event=armed` ×1 (после `av-stall: whole-file hydration canceled`); `FETCH_BACKOFF … consumer gone mark set` ×4 и `… rejected outcome neutralized` ×5 — только первого эпизода; после первого `FETCH_JOB fileID=<id> … explicit=0 … phase=completed` ranged-джоб — `FETCH_WHOLE_RESUME fileID=<id> … event=trigger` ×1; затем `FETCH_WHOLE_FILE fileID=<id> … result=ok waited=1000ms` ×1 и `HYDRATE_SUMMARY path=<файл> … result=ok` ×1 (вторая `result=ok` записи `FETCH_WHOLE_FILE` по файлу не должно быть); явные джобы `flags=0x2` приходят после `event=trigger`; для четырёх ranged-джоб — `worker picked job after queue wait 0s`; третьей серии ranged-запросов (повтор `off=53129216 len=36347904` позже `HYDRATE_SUMMARY … result=ok`) нет; ни одного `CANCEL_FETCH_DATA … class=timeout` по transferKey файла; `FETCH_RESTART` — 0 |
| **G-R2 — W5k** (`-Only W5k`) | Редактор убит на 12 с — в фазе чтения монолита | Оба `Check` — PASS, как прежде (гейт :7-8). По журналу: `FETCH_WHOLE_RESUME` по файлу — 0 записей (задачи V2 не было — отмены нет, отметке не из чего поставиться); продолжение идёт новым требованием с новым transferKey, как в F7 |
| **G-R3 — пути V2 без регрессии** | `-Only W2c,W7c,W8s1,W8s2,W9,W3r` (и W2s при окне стенда) | Критерии без изменений; `FETCH_WHOLE_RESUME` по файлам гейтов — 0 (нет прерванных гидратаций) |
| **G-R4 — S12a/S12b/S12p** | Удаление файла во время гидратации требования, контроль без удаления, проба | Критерии без изменений; `FETCH_AV_STALL` ложных нет; по удалённому файлу после события нет `FETCH_WHOLE_RESUME … event=trigger` |
| **G-R5 — pinmix (G-R7), S11** | Как в change backoff | Критерии без изменений; записей `FETCH_WHOLE_RESUME` нет |
| **G-R6 — W5ka-read (новый)** | W5ka до `event=armed`; затем чужой процесс читает 64 КиБ холодного диапазона того же файла; затем повторная правка | Чтение: `FETCH_WHOLE_RESUME … event=trigger` ≥ 1 и `FETCH_WHOLE_FILE … result=skip` (Debug), записей `result=ok\|err` нет, `alloc` вырос не более чем на прочитанное; повторная правка — как G-R1. Закрывает распознавание читателя (D3) |
| **G-R7 — W5ka-mmap (новый)** | W5ka до `event=armed`; затем `mmap-matrix.ps1 -SizesMiB … -Flags 0` того же файла | Без гидратации движком: `result=skip`, записей `result=ok\|err` нет (W9 для файла с отметкой); время ≤ база + 1 с |
| **G-R8 — W5ka-late (новый, по O1)** | W5ka, повторная правка через 3 и 15 минут после `event=armed` | При 3 мин (отметка жива) — как G-R1. При 15 мин (отметка истекла) — узнать форму продолжения платформы: ranged-запросы тем же transferKey → срок нужно продлить или снять; новое требование с новым transferKey → путь V2 и срок достаточен. Результат — в Open Questions O1 |
| **G-R9 (опционально)** | W5ka с повторным убийством редактора во время гидратации продолжения | `event=armed` ×2 (вторая — с новой базой `onDisk=`), третья правка — как G-R1 |

Красный-до зафиксирован прогоном 19.12 22:15 на `64b58a1c`
(`serve-int2i.log.err` :7604-7981; гейт :10: Flush 120426 мс, ошибка,
`allocEnd=16842752`).

## Risks

| № | Риск | Митигация |
|---|---|---|
| R1 | Платформа не завершает операцию потребителя по появлению файла на диске при незавершённых собственных ranged-запросах (гипотеза (б) Root Cause), либо не выдаёт явные колбэки, пока они не завершены, либо отвергает `CfHydratePlaceholder` | Решение движка при обеих гипотезах одно; неизвестное закрывает G-R0 до реализации; при отрицательном исходе — возврат к проектированию (вариант A с различителем «потребитель ушёл»), реализация не начинается. Учесть: к моменту старта `Hydrate` (первый ranged-ответ + 1 с) три из четырёх ranged-запросов платформы ещё в полёте (F4: ответы на 22,9-23,5 с против 19,9 с) — именно эту конфигурацию и проверяет G-R0 |
| R2 | Ложные задачи наблюдения: каждое обращение читателя к файлу с отметкой (пока отметка жива) ставит задачу, заканчивающуюся `skip`, — один STANDARD-запрос и одна Debug-запись на обращение | Цена — 250 мс исполнителя вне пула и Debug-строка; не больше одной задачи на файл одновременно; срок 10 мин ограничивает поток. Гидратации нет по построению (I4). Частоту даёт G-R6; при шторме — порог интервала (Open Questions O3) |
| R3 | Потребитель вернулся позже срока отметки (10 мин) или после перезапуска serve — продолжение platform выдаёт, движок его не узнаёт: дефект как сегодня (ошибка через ~120 с) | Срок — одна константа; фактический срок состояния платформы измеряет G-R8; документировано (docs, Limits); перезапуск — R4 |
| R4 | Персистентности нет: между отменой и повторным открытием serve перезапущен — отметки нет | Вне change (Non-goals); задокументировано в Limits; стартовая сверка — отдельная задача (прецедент `2026-12-13-cfapi-offline-edit-startup-reconcile`) |
| R5 | Пауза файла, возникшая не по уходу потребителя (отмена при возрасте ≥ 45 с, флаг IO timeout, reject'ы без отметки), удерживает и явные джобы продолжения — повторное открытие ждёт паузы | Сознательно (D7): пауза защищает от ретраев при зависании; обход — вне change. На форме W5ka паузы нет (F3) |
| R6 | Alias `FileID`: удалённый файл, событие о котором ещё не дошло, и новый файл с тем же `FileID` | Размер файла в отметке и первый замер по базе ограничивают эффект одним `skip`; событие снимает отметку; окно — до применения события |
| R7 | Базовый замер после отказа блокируется на локе фильтра (инцидент 12.12) | Замер делает исполнитель вне пула FETCH — та же модель, что у наблюдения посадки V2; потребителя и его запросов в этот момент нет. `Stop` ограничен `stopWait` |
| R8 | Ветка продолжения стоит на пути ответа: блокировка или I/O задержали бы освобождение воркера | Только чтение карты под `wholeFileMu` и часы; тест `…TriggeredByRangedAnswer` сверяет счётчик STANDARD-запросов; RACE-прогон |
| R9 | Двойное чтение в продолжении (ranged-ответы и явные джобы читают одни блоки) шире, чем в V2: до ~2× размера файла трафика за одно повторное открытие | Существующая цена V2; устраняется change `fix-cfapi-whole-file-single-read` (раздел «Совместимость», п. 2) |
| R10 | Задача продолжения при `Stop`: исполнитель в `Hydrate` — как V2; отметки очищены | Действующее требование «Исполнители … не входят в пул FETCH»; тест `…StopClearsResumeMarks` |
| R11 | Сборка `nowholefile` (тест-гейт S10): отметка ставится, задача продолжения не ставится | Та же запись `result=drop reason=disabled-by-build-tag`; тест `fetch_wholefile_off_test.go` расширяется одним случаем |

## Rollback

Код и тесты — один коммит (tasks.md, группы 1-3); артефакты и правка docs —
отдельные. Откат — `git revert` коммита кода: возвращает дефект W5ka Check 2
(повторное открытие после прерванной гидратации — ошибка через ~120 с) и
снимает отметки и записи `FETCH_WHOLE_RESUME`. Персистентного состояния
изменение не имеет — откат чист. Откат дельты — до архивации: удалить каталог
change; после архивации — отдельный change с REMOVED/MODIFIED.

## Открытые вопросы

- **O1 — срок состояния платформы.** Как долго после прерванной явной
  гидратации платформа оформляет повторное открытие ranged-запросами того же
  transferKey, а не новым требованием? Наблюдено ≥ 2 минут (продолжение живёт
  ~120 с и повторяет диапазоны через ~100 с); при 18 с (гейт) — ranged-
  запросы. Определяет `wholeFileResumeTTL` (сейчас 10 мин — предохранитель).
  Данные — G-R8. **Рекомендация:** оставить 10 мин до данных G-R8; если
  платформа хранит состояние до полной посадки файла — снять срок, оставить
  снятие по событиям и `Stop`.
- **O2 — фоновая догидратация после льготного срока (вариант A/H).** Нужно ли
  доводить файл до полной посадки, если потребитель не вернулся, чтобы
  следующее открытие было мгновенным при любой форме продолжения? Цена —
  загрузка файла, который пользователь закрыл, не останавливаемая паузой
  LOW-полосы; требует различителя «потребитель ушёл» от таймаута фильтра.
  **Рекомендация:** не вводить в этом change; вернуться, если G-R8 покажет,
  что состояние платформы живёт дольше любого разумного срока отметки.
- **O3 — поток задач `skip`.** Нужен ли минимальный интервал между задачами
  продолжения одного файла (сейчас — только дедуп по находящейся в работе
  задаче)? **Рекомендация:** вводить только по данным G-R6/G-R7, если записей
  `result=skip` на файл больше десятков.
- **O4 — исход G-R0.** Решает, начинать ли реализацию (R1). Если явные колбэки
  при незавершённых неявных ranged-запросах не приходят, продолжение должно
  ставиться только после ответа **всех** ranged-заданий серии — триггер
  переносится на момент, когда по файлу нет активных неявных заданий. **Рекомендация:**
  прогнать G-R0 до задач группы 1.
- **O5 — `openspec validate --strict`** для MODIFIED требования, которого нет в
  SoT (базовый change не архивирован): ожидаемая диагностика снимается
  архивацией `fix-cfapi-write-cold-placeholder` раньше настоящего; проверяет
  оркестратор (tasks.md, Workflow follow-up).
- **O6 — фактология, которой не хватает.** (а) Что именно завершает операцию
  потребителя в продолжении — гипотеза (а) или (б) Root Cause: по журналу
  неотличимо, G-R0 различает. (б) Как `Get-CfProbe` считает `alloc=`
  (`AllocationSize` против суммы распределённых экстентов): от трактовки
  зависит, считать ли `[44740608, 53129216)` (доставленная порция отменённой
  джобы) посаженной; на решение не влияет. (в) Число воркеров FETCH на стенде
  (в первом эпизоде шесть явных джоб шли одновременно): от него зависит
  ориентир 75-100 с G-R1. (г) Освобождает ли платформа `FileID` сразу после
  удаления — окно R6.
