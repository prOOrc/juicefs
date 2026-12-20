# Design: fix-cfapi-avstall-reject-after-hold

Related Requirements: domain-cfapi-provider (MODIFIED-дельта этого change:
«Событие пары подтверждается наличием файла» — требование невархивированной
дельты `fix-cfapi-av-scan-stall`; ADDED — «Отвергнутый ответ после удержанной
отмены»). Соблюдаются без правок SoT-требования «Отмена гидратации»
(openspec/specs/domain-cfapi-provider/spec.md:227), «Диагностика таймаутов
фильтра и FETCH» (:611), «Формат и уровень маркеров» (:1003),
«fetch-job-diagnostics» (:1857) и невархивированные дельты
`fix-cfapi-av-scan-stall` (кроме одного требования — MODIFIED),
`fix-cfapi-whole-file-resume`, `fix-cfapi-backoff-after-interrupted-hydration`,
`add-fetch-worker-release-antihang`. Строки кода — по дереву линии
`c858f461`; факты стенда — сборка v8 `1.5.0+20261220.69c914ee` (20.12.2026),
design.md change `fix-cfapi-whole-file-resume`, I3.9 (K19–K24).

Обозначения: `T` = `cfapionly,nosqlite,nogspt,nogateway,nowebdav`. «Отметка» —
«отмена удержана» (`Provider.wholeFileCancelHeld` `[НОВЫЙ]`), память-only.
«Удержание» — отказ от ответа отменой для явной джобы файла с задачей «весь
файл» в работе (change `fix-cfapi-whole-file-resume`, итерация 3, D20).
«Повторный запрос» — FETCH_DATA файла, выпущенный платформой вслед ответу
удержанной джобы (K19/K20): ranged-задание `flags=0x0` либо явная джоба
4 КиБ `flags=0x2`. «Отвергнутая джоба» — терминал с ошибочным HRESULT
`CfExecute` `0x8007018e` и без CANCEL_FETCH_DATA, дошедшего до джобы.

## Context

Мотивация и факты — proposal.md («Why», F1–F4); критерии приёмки на стенде —
раздел «Stand Gates». Здесь — как именно движок отличает повторный запрос
после удержанной отмены от джобы, отменённой без колбэка, и почему это
решение не перестраивает ни детектор AV-stall, ни планировщик полос. Одна
классификация — «повторный запрос после удержанной отмены не является
событием, требующим реакции» — применяется в двух местах: детектор не
фиксирует пару, backoff не строит паузу. Код движка не меняет ответов
фильтру, данных и бюджетов заданий.

## Architectural Context

Действующие компоненты (сверены по коду):

- `pkg/cfprovider/avstall.go` — `avScanCandidate` (:124-136: fileID, off/leng,
  fileSize, explicit, inSession, fsPath, status, hrFail, hresult,
  cancelled), `avScanSeen` (:144-149), `avScanPair` (:156-160),
  `avScanClassify` (:177-188: stall = `hrFail && hresult ==
  hresultCancelResponseRejected && !cancelled` при живом монолите в окне
  `AVScanPairWindow`), `avScanWatch` (:388-403; `seen`, `land`, `pair` под
  `mu`, счётчики, `stateMu → mu`), `noteAVScan` (:476-566: `avScanProbeSize`
  до замка :483, захват :484, классификация :505, ветвь монолита :506-516,
  ветвь `avScanStall` :517-554 — снимает `seen`/`land`, без снимка пути
  учитывает событие сразу :537-549, иначе ставит `w.pair` :552, ветвь
  `default` :555-565), `accountStallLocked` (:595-607), `emitAVScanStall`
  (:613-628: Warn, маркер, файл состояния), `avScanLandTick` (:687-916:
  подтверждение пары :837-876, Debug-записи подавления `reason=path-gone` /
  `file-replaced` :891-898), `avScanMeasureOf` (:346-369 — единственный
  STANDARD-запрос файла, только в цикле наблюдения), `stopLanding`
  (:930-941).
- `pkg/cfprovider/fetch.go` — `serveFetchJob` (:528-954): хук терминала
  `p.noteFetchOutcome(job, run, term)` (:820; второй вызов — RESTART-путь
  :665), блок задачи «весь файл» (:875-884), точка детектора (:891-893:
  `av.status/hrFail/hresult` из `term`, `av.cancelled = diag.cancel.Load()`).
  `fetchTerm` строится из `transferErr` (:796-803). `readFetchPortioned`
  (:1369-1495): локальный `held` (:1375), ветвь удержания (:1385-1397) — при
  `job.Cancel` и `holdWholeFileCancel(job)` джоба продолжает доставку,
  `diag.cancel` не ставится (D21 итерации 3), одна Debug-запись
  `event=cancel-held` на обслуживание. `fetchOutcomeOf` (:469-477: любой
  `term.hrFail` — `fetchOutcomeRejected`), `noteFetchOutcome` (:483-490).
- `pkg/cfprovider/fetch_wholefile.go` — константы (:44-84;
  `wholeFileCancelHoldMax` :79 = `fetchFilterIOTimeout` − 10 с = 50 с),
  `wholeFileCancelHold` (:181-183), `holdWholeFileCancel` (:191-203: явная
  джоба моложе предела + `wholeFileInflight[fileID]` под `wholeFileMu`, без
  I/O), `fetchWholeResumeHoldText` (:209-212), `scheduleWholeFileHydration`
  (:275-284), `enqueueWholeFileTask` (:312-341: дедуп по `wholeFileInflight`
  :322-324, регистрация :332-335), `wholeFileDone` (:345-349),
  `wholeFileInterruptedLive` (:420-438 — прецедент чтения отметки со сроком и
  ленивым удалением).
- `pkg/cfprovider/fetch_lanes.go` — `fetchFilterIOTimeout` (:125 = 60 с),
  `fetchConsumerGoneMaxAge` (:132), `fetchConsumerGoneTTL` (:137 = 2 ×
  `fetchFilterIOTimeout`), `noteConsumerGone` (:152-161),
  `consumerGoneLocked` (:168-177: отметка жива и `!queuedAt.After(at)`),
  `fetchBackoffNeutralizedText` (:187-190), `fetchOutcome` (:204-210),
  `noteOutcome` (:772-848: OK — `delete`, Abandoned/Rejected — серия, ветвь
  нейтрализации :787-794). `fetchLanes.now` — свои часы (тесты подставляют).
- `pkg/cfprovider/provider.go` — поля задачи «весь файл» `wholeFileMu`,
  `wholeFileInflight`, `wholeFileCh`, `wholeFileInterrupted` (:115-121);
  `Stop`: `avScan.stopLanding`, `awaitWorkers`, затем секция `wholeFileMu`
  (:916-927: слив `wholeFileCh`, `wholeFileInflight = nil`,
  `wholeFileInterrupted = nil`); часы `p.clock` (инъекция в тестах).
- Стенд (K19–K24): форма S1 во всех 9 эпизодах W5ka; `event=cancel-held`
  1–3 на эпизод; повторные запросы следуют за завершением удержанной джобы
  (в ту же миллисекунду; не раньше 8 мс после терминальной строки — K23),
  когда ответ дан последней удержанной, ключ рвётся и повторные запросы в
  полёте отвергаются (K20); ложная `FETCH_AV_STALL … basis=…
  request-timeout` через ~0,5 с после отвержения (K24); отвергнутые
  диапазоны читаются, отображаются и правятся с диска, `FETCH_DATA` 0 (K22).

Порядки блокировок. `wholeFileMu` — локальная, ни под каким другим замком не
берётся и других замков под собой не берёт (инвариант I8 change
`fix-cfapi-whole-file-resume`). Детектор: `avScan.stateMu → avScan.mu`,
обратного нет. Планировщик: `fetchLanes.mu`. Новых замков нет; вложений не
появляется (раздел «Invariants», J5).

## Root Cause

| Шаг | Что происходит | Код / факт |
|---|---|---|
| 1 | Требование `[0, S)` отвечено; задача «весь файл» ставит явные джобы. Потребитель ушёл: платформа отменяет часть джоб. Явной джобе моложе 50 с отмена не отвечается — доставка до конца | fetch.go:1385-1390; fetch_wholefile.go:191-203 |
| 2 | После завершения удержанной джобы платформа повторно запрашивает часть её диапазона. Когда ответ дан последней удержанной, transferKey рвётся; повторные запросы в полёте отвергаются `0x8007018e` — без CANCEL_FETCH_DATA к ним | K19, K20, K23 |
| 3 | Движок видит: отвергнутая джоба файла, `hrFail`, `0x8007018e`, `cancelled=false`, монолит того же файла отвечен в окне — вторая половина пары. Файл на месте (данные посажены) — цикл подтверждает событие | avstall.go:177-181, :517-554, :845-855; K24 |
| 4 | Тот же терминал — исход Rejected; повторный запрос поставлен позже отметки «потребитель ушёл» → серия паузы файла | fetch.go:469-477; fetch_lanes.go:168-177, :787-827 |
| 5 | Отличить повторный запрос от отменённой без колбэка джобы нечем: единственная запись об удержании — Debug-строка; `held` локален, задача к этому моменту могла завершиться | fetch.go:1375; fetch_wholefile.go:345-349, :548 |

Вывод: дефект классификации в двух потребителях одного факта «ответ
отвергнут». Факт «по этому файлу была удержана отмена» в состоянии движка
отсутствует — его нужно записать в момент, который заведомо предшествует
повторным запросам, и читать в обеих точках классификации.

## Goals / Non-Goals

**Goals:**

- В эпизоде W5ka (форма S1) ни один отвергнутый повторный запрос не даёт
  события AV-stall: `FETCH_AV_STALL` нет, счётчик `av-stall: events` не растёт,
  файл состояния не пишется; после серии эпизодов `status` печатает
  `AV stall:   none`.
- Тот же терминал не начинает и не удлиняет серию паузы файла.
- Каждое подавление и каждая нейтрализация видны в журнале `--verbose`
  одной Debug-строкой с фиксированным текстом — по ним гейты стенда сверяют
  число распознанных повторных запросов с числом отвергнутых терминалов.
- Существующие тесты детектора и полос зелёные без правки ожиданий
  (`TestAVScanClassify`, `TestAVScanPairFileGone`,
  `TestAVScanPairOneRequirementOneEvent`, `TestAVScanPairStopNoEmission`,
  `TestAVScanPairNoSyncIOOnAnswerPath`, `TestFetchLanesConsumerGone*`,
  `TestFetchRejectedTerminalNeutralizedAfterConsumerGone`).
- На пути ответа FETCH_DATA не появляется синхронного I/O; ответ фильтру,
  данные и бюджеты заданий не меняются.

**Non-Goals (уровень дизайна):**

- Не менять чистую классификацию `avScanClassify`, цикл наблюдения
  (`avScanLandTick`), основы «нет посадки» и «неудачная гидратация».
- Не менять `fetchOutcomeOf`, `noteOutcome`, отметку «потребитель ушёл»,
  таблицу пауз; не снимать отметкой существующую паузу.
- Не вводить различие ranged- и явных повторных запросов, условие по моменту
  постановки, ключ transferKey, чистку по событиям файла, персистентность.
- Не убирать повторные запросы и их лишний трафик —
  `fix-cfapi-whole-file-single-read`.

## Component Map

| Файл | Тип / функция | Статус | Роль |
|---|---|---|---|
| pkg/cfprovider/fetch_wholefile.go | `wholeFileCancelHeldTTL` (= `fetchConsumerGoneTTL`) | `[НОВЫЙ]` | Срок отметки — 2 минуты с последнего удержания (D2) |
| pkg/cfprovider/fetch_wholefile.go | `noteWholeFileCancelHeld`, `wholeFileCancelHeldLive` | `[НОВЫЙ]` | Постановка/продление отметки; чтение со сроком и ленивым удалением (D1, D2) |
| pkg/cfprovider/fetch_wholefile.go | `enqueueWholeFileTask` (:322-324) | изменён (одна строка) | Новая задача «весь файл» того FileID снимает отметку при успешной постановке — в ветви успешного `select`, в той же критической секции, что и регистрация `wholeFileInflight`; отказ постановки (дедуп, queue-full) отметку не трогает (D2, ревью P2) |
| pkg/cfprovider/provider.go | поле `wholeFileCancelHeld map[uint64]time.Time` | `[НОВЫЙ]` | Карта отметок под `wholeFileMu`; nil — отметок нет; создаётся лениво |
| pkg/cfprovider/provider.go | `Stop` (:925-926) | изменён (одна строка) | `p.wholeFileCancelHeld = nil` в секции `wholeFileMu` |
| pkg/cfprovider/fetch.go | `readFetchPortioned`, ветвь удержания (:1386-1390) | изменён (один вызов) | `p.noteWholeFileCancelHeld(job.FileID)` при каждом применении удержания (D1) |
| pkg/cfprovider/fetch.go | `noteFetchOutcome` (:483-490) | изменён | Нейтрализация отвергнутого исхода при живой отметке + Debug (D5) |
| pkg/cfprovider/avstall.go | `avScanPairHeldSuppressedText` | `[НОВЫЙ]` | Чистая сборка Debug-записи подавления пары (D6) |
| pkg/cfprovider/avstall.go | `noteAVScan` (:476-566) | изменён | Чтение отметки до `mu`; подавление в ветви `avScanStall` до учёта (D3) |
| pkg/cfprovider/fetch_lanes.go | `fetchBackoffHeldNeutralizedText` | `[НОВЫЙ]` | Чистая сборка Debug-записи нейтрализации (D6); логика полос без изменений |
| pkg/cfprovider/fetch_diagnostics.go, fetch_run.go, fetch_aggregator.go, hydration.go, events_apply.go; pkg/cfapi; cmd/; pkg/meta; pkg/fs | — | без изменений | Инварианты J1, J4 |
| pkg/cfprovider/avstall_land_test.go, fetch_wholefile_test.go, fetch_wholefile_off_test.go, fetch_lanes_antihang_test.go | тесты группы 2 tasks.md | `[НОВЫЙ]` | Якоря MODIFIED/ADDED-требований; файлы существующие |
| docs/en/deployment/agio-drive-antivirus-exclusion.md | раздел Limits, один пункт + одна строка в списке подавлений пары | изменён | Поведение после фикса |

## Decisions & Rationale

| Решение | Почему | Отклонённые альтернативы |
|---|---|---|
| **D1. Отметка «отмена удержана» — по `FileID`, в памяти, под `wholeFileMu`, рядом с `wholeFileInflight` и `wholeFileInterrupted`. Событие записи — каждое применение удержания (граница порций удержанной джобы, где `holdWholeFileCancel` истинен), а не завершение джобы.** Ставит и продлевает `noteWholeFileCancelHeld` — единственный продакшен-вызов в ветви удержания `readFetchPortioned`; без I/O и записей под замком | Момент, в который движок достоверно знает «отмена этого файла удержана», — один. Граница порций предшествует ответу удержанной джобы минимум на одну порцию, а повторные запросы платформа выпускает вслед ответу (K19, K23: не раньше 8 мс) — отметка заведомо старше любого повторного запроса, гонки «воркер B классифицировал отвержение раньше, чем воркер A записал удержание» нет. `FileID` — ключ всех потребителей (детектор, backoff, реестры задачи); transferKey для явных повторных запросов 4 КиБ по журналу не подтверждён и после разрыва ключа мёртв — ключом не годится. Признак в `fetchDiag`/кандидате нёс бы факт только самой удержанной джобы и не покрывал бы повторные запросы | (а) запись в момент терминала удержанной джобы через поле `fetchDiag` или `defer` в `readFetchPortioned` — нужен выход `held` из функции, а терминал на микросекунды позже ответа: окно гонки с другим воркером; (б) отметка в планировщике полос рядом с `consumerGone` — существовала бы только при полосах, а детектор работает и в legacy FIFO; (в) ключ transferKey — см. выше; (г) опираться на `wholeFileInflight` — снимается `wholeFileDone` до того, как повторные запросы завершатся (K19/K23) |
| **D2. Срок — `wholeFileCancelHeldTTL = fetchConsumerGoneTTL` (2 × `fetchFilterIOTimeout` = 120 с) от последнего применения удержания. Снимают отметку: постановка новой задачи «весь файл» того `FileID` (`enqueueWholeFileTask`, после проверки `wholeFileInflight`), истечение срока (лениво — при чтении, чисткой — при следующей постановке) и `Stop`.** Событиями файла отметка не снимается | Повторный запрос — часть диапазона удержанной джобы, а та доставила весь диапазон в пределах удержания (возраст < 50 с на каждой границе); на том же backend повторный запрос завершается за сопоставимое время. Наблюдено: доли секунды — секунды после ответа (K20, K24). Два таймаута фильтра покрывают это с запасом и равны сроку родственной отметки «потребитель ушёл» с тем же основанием (fetch_lanes.go:133-137). Постановка новой задачи — структурный конец эпизода: новое требование платформы начинается с ответа на новый монолит, и его пары не должны подавляться прежним удержанием. События файла не нужны: запись живёт ≤ 2 минуты, у удалённого файла заданий нет | (а) срок 10 минут (`wholeFileResumeTTL`) — слепая зона детектора и маскировка паузы в 5 раз дольше без выигрыша: новое требование и так снимает отметку; (б) без срока — неограниченная маскировка отвергнутых исходов файла; (в) снятие в ветви монолита детектора — детектор писал бы в состояние задачи «весь файл»; постановка задачи — то же событие в подсистеме-владельце отметки и под тем же замком |
| **D3. Подавление детектора — в ветви `avScanStall` функции `noteAVScan`, до снятия `seen`/`land`, до учёта и до постановки `w.pair`; Debug-запись на каждую подавленную джобу. Отметка читается один раз до захвата `avScan.mu` и только для джоб формы второй половины пары (`hrFail`, `0x8007018e`, `!cancelled`).** `avScanClassify` не меняется | Подавление решается данными в памяти — как pairGone/pairReplaced, но без STANDARD-запроса, поэтому выполняется в точке классификации, а не в цикле. Возврат до `accountStallLocked`, `emitAVScanStall` и `writeAVScanStateFile`: счётчики, Warn, маркер и файл состояния не тронуты, цикл наблюдения для подавленной пары не запускается. `seen` и `land` не снимаются: подавленная джоба — не вторая половина пары, ожидания требования (в том числе основа «нет посадки») прежние; каждая следующая отвергнутая джоба даёт свою строку — гейт сверяет число строк с числом терминалов. Чтение до замка сохраняет единственный порядок `stateMu → mu` и не вводит `mu → wholeFileMu` | (а) расширить `avScanClassify` полем кандидата — функция осталась бы чистой, но выявила бы лишь саму удержанную джобу; решение зависит от состояния файла, а не от фактов джобы; (б) подавлять в цикле наблюдения третьей причиной `avScanFile…` — пара попадала бы в `w.pair`, а без снимка пути (событие без подтверждения) улетела бы Warn-записью; (в) снимать `seen` при первом подавлении — закрыло бы основу «нет посадки» и лишило бы журнал строк по остальным повторным запросам |
| **D4. Дискриминатор — только живая отметка `FileID`. Без условия по `QueuedAt`, без различия флагов (`flags=0x0` / `flags=0x2`), без transferKey** | Сама удержанная джоба поставлена в очередь до удержания; её собственное отвержение (окно приёма платформы короче предела — риск R16 итерации 3, форма S2) — тот же артефакт разрыва ключа: условие «поставлено позже отметки» её пропускало бы. Вторая половина пары по требованию детектора не ограничена флагом explicit и сеансом (сценарий «Отвергнутая джоба явной гидратации»); обе формы повторных запросов (K19) идут одной ветвью. Нулевой `QueuedAt` (задание вне диспетчера) не требует отдельной политики | Условие `QueuedAt` после отметки — отсекает удержанную джобу; раздельные ветки для ranged и явных повторных запросов — удвоение кода без различия в исходе |
| **D5. Нейтральность backoff — ранний возврат в `noteFetchOutcome` (fetch.go): планировщик есть, исход Rejected, отметка жива → Debug-запись и выход; `noteOutcome` не вызывается.** `fetchOutcomeOf` и `noteOutcome` без изменений; в `fetch_lanes.go` — только чистая функция текста | Отметка — состояние задачи «весь файл» под `wholeFileMu`, не планировщика: решение там, где живёт состояние. Запись `backoff` не трогается вовсе — серия не начинается, не удлиняется и не снимается, то же определение нейтральности, что у правила «потребитель ушёл». `noteOutcome` не вызывается также без полос — записи `FETCH_BACKOFF … cancel held` в legacy FIFO нет. OK и Abandoned идут прежним путём: успех снимает паузу, abandon растит серию при живой отметке | (а) новая отметка в `fetchLanes` и вторая ветвь нейтрализации в `noteOutcome` — новая карта, свой срок, своя чистка, сигнал из ветви удержания через `fetchLanesPtr`; правка логики полос, которую change `fix-cfapi-whole-file-resume` держал нетронутой; (б) новый исход `fetchOutcomeNeutral` — правка перечисления и `switch` ради одной ветки; (в) ставить отметку из наблюдателя отмены — он видит отмену, но не удержание (удержание решается на границе порций) |
| **D6. Диагностика — две Debug-записи, дословно: `av-stall: request timeout pair, event suppressed fileID=<F> reason=cancel-held timeout_off=<off> timeout_len=<len> held=<возраст>` и `FETCH_BACKOFF fileID=<F>: rejected outcome neutralized (cancel held <возраст> ago)`.** Возраст — с точностью до миллисекунды | Первая продолжает семейство подавлений пары (`reason=path-gone` / `file-replaced`, avstall.go:891-898) — тот же порядок ключей, гейты уже разбирают эти строки; `held=` — данные о том, как долго после удержания приходят отвержения (Open Questions O1). Вторая — семейство `FETCH_BACKOFF … rejected outcome neutralized` (fetch_lanes.go:187-190). Обе без подстрок `FETCH_AV_STALL`, `[progress]`, `fetch-watchdog`, `fetch-first-byte` — их ищут гейты. Уровень Debug: подавление — не аномалия, в обычном serve не выводится | Warn/INFO — засоряли бы журнал и счётчики предупреждений; новый маркер `[progress]` — контракт приложения (спека «Формат и уровень маркеров») |
| **D7. Слепая зона и её границы.** Для `FileID` с живой отметкой: не более 120 с после последнего применения удержания (последняя граница порций — за одну порцию до ответа удержанной джобы) отвергнутые без своей отмены джобы файла пары не образуют, отвергнутые исходы серию не строят | К моменту удержания монолит требования отвечен, явные джобы сажают файл; после последнего удержанного ответа файл посажен (форма S1: `allocEnd` 256 МиБ), и единственные задания файла, которые видит движок, — избыточные повторные запросы платформы (K20/K22). Настоящая пара того же требования после удержанного ответа потребовала бы отвергнутой без отмены джобы посаженного файла — таких, кроме повторных запросов, не возникает. Новое требование того же файла (после дегидратации) начинается ответом монолита и постановкой задачи — отметка снята до того, как пара может образоваться. Исключение — отказ постановки задачи (очередь полна, путь не раскрыт): тогда остаток срока не длиннее 120 с | Снятие отметки новым монолитом в детекторе — то же событие, но в чужой подсистеме (D2) |
| **D8. Часть B — в этом change, отдельным ADDED-требованием без MODIFIED требования «Отвергнутый ответ после ухода потребителя».** Новое требование вводит второе исключение из паузы и оговаривает приоритет над сценарием «Отметка действует только на задания до неё» | Та же первопричина и та же отметка; код — ранний возврат в одной функции и одна чистая функция текста. MODIFIED требования из невархивированной дельты `fix-cfapi-backoff-after-interrupted-hydration` создал бы вторую цепочку архивации (worker-release → backoff → этот change) сверх уже необходимой (av-scan-stall → этот change). ADDED в своей дельте зависимости не создаёт | Follow-up — оставлял бы неверную классификацию backoff и удваивал бы работу: отметка, её срок и тесты нужны уже для детектора |
| **D9. Один коммит кода с тестами; откат — revert.** Артефакты change и правка docs — отдельные коммиты | Отметка без подавления бесполезна, подавление без отметки мёртво | Раздельные коммиты отметки и потребителей — промежуточное состояние с мёртвой отметкой |

## Execution Flow (после изменения)

- **A. Удержание (форма S1).** Требование `[0,S)` отвечено → `seen`/`land`
  поставлены → задача «весь файл» → явные джобы. Потребитель ушёл: отмена
  адресована части джоб, отметка полос «потребитель ушёл» поставлена. Граница
  порций удержанной джобы: `job.Cancel` истина, `holdWholeFileCancel` истина →
  `noteWholeFileCancelHeld(F)` (продление на каждой следующей границе),
  Debug `event=cancel-held` одна на обслуживание. Джоба доставлена до конца,
  терминал `completed`, исход OK.
- **B. Повторный запрос отвергнут.** Платформа повторно запрашивает часть
  диапазона; после ответа последней удержанной ключ рвётся; повторный запрос в
  полёте читает данные, `CfExecute` отвергнут (`term.hrFail`, `0x8007018e`,
  `diag.cancel` ложен). `noteFetchOutcome`: исход Rejected, отметка жива →
  Debug `FETCH_BACKOFF … (cancel held … ago)`, `noteOutcome` не вызывается.
  `noteAVScan`: кандидат формы второй половины, отметка жива; классификация —
  `avScanStall`; ветвь подавления → Debug `… reason=cancel-held … held=…`,
  возврат. `seen`/`land`/`pair`/счётчики/файл состояния прежние. Следующие
  отвергнутые повторные запросы — по строке на каждый.
- **C. Отвергнута сама удержанная джоба (окно приёма короче предела).** Порция
  удержанной джобы отвергнута → терминал failed с `hrFail`; отметка жива с
  первой границы удержания → обе классификации подавлены, как в B. Дальше —
  потоки B/C итерации 3 (отказ `Hydrate` по коду отмены, `event=armed`): хук
  отмены гидратации снимает `seen`/`land` действующим правилом.
- **D. Отметка истекла.** Через 120 с после последнего удержания отметка
  мертва (`wholeFileCancelHeldLive` → false, запись удалена). Поздняя
  отвергнутая джоба файла классифицируется по действующим правилам: пара →
  цикл наблюдения; исход Rejected → серия паузы.
- **E. Новое требование того же файла.** Ответ нового монолита →
  `scheduleWholeFileHydration` → `enqueueWholeFileTask`: задачи в работе нет →
  отметка снята, задача зарегистрирована. Если задача ещё в работе
  (повторный монолит при летящем удержании) — постановка отклонена дедупом,
  отметка сохранена.
- **F. Legacy FIFO.** Полос выключены: `noteFetchOutcome` выходит до чтения
  отметки, записи `FETCH_BACKOFF` нет; детектор подавляет как в B.
- **G. Сборка `nowholefile`.** Задач «весь файл» нет → `wholeFileInflight`
  пуст → удержания нет → отметки нет; детектор и полосы как на линии.
- **H. Stop / повторный Start.** `Stop`: секция `wholeFileMu` обнуляет
  `wholeFileCancelHeld`. Позднее удержание дорабатывающего воркера может
  создать карту с одной записью — безвредно, срок 2 минуты (прецедент
  `armWholeFileInterrupted`). `Start` после `Stop` начинает без отметок.

## Эскизы кода (ключевые блоки)

```go
// fetch_wholefile.go — const (рядом с wholeFileResumeRangesMax, :80-83)
	// wholeFileCancelHeldTTL — срок жизни отметки «отмена удержана» (change
	// fix-cfapi-avstall-reject-after-hold, design.md D2): два таймаута фильтра —
	// тот же срок, что у отметки «потребитель ушёл» планировщика полос
	// (fetchConsumerGoneTTL) и с тем же основанием: за два таймаута фильтра
	// возвращаются все терминалы заданий, выпущенных вслед удержанным ответам.
	wholeFileCancelHeldTTL = fetchConsumerGoneTTL
```

```go
// fetch_wholefile.go
// noteWholeFileCancelHeld — поставить или продлить отметку «отмена удержана»
// файла (design.md D1): момент — часы провайдера, срок — wholeFileCancelHeldTTL
// от последнего вызова. Вызывается с пути ответа (граница порций удержанной
// джобы): одна короткая критическая секция под wholeFileMu, без I/O и записей
// под замком. Заодно чистит протухшие отметки других файлов. Карта создаётся
// лениво — как wholeFileInflight. Нулевой FileID — ничего не делает.
func (p *Provider) noteWholeFileCancelHeld(fileID uint64) {
	if fileID == 0 {
		return
	}
	now := p.clock.Now()
	p.wholeFileMu.Lock()
	defer p.wholeFileMu.Unlock()
	if p.wholeFileCancelHeld == nil {
		p.wholeFileCancelHeld = make(map[uint64]time.Time)
	}
	for id, at := range p.wholeFileCancelHeld {
		// Срок «2 минуты и более»: отметка мертва ровно в момент at+TTL и позже —
		// сравнение !Before, как у wholeFileResumeTTL.
		if !now.Before(at.Add(wholeFileCancelHeldTTL)) {
			delete(p.wholeFileCancelHeld, id)
		}
	}
	p.wholeFileCancelHeld[fileID] = now
}

// wholeFileCancelHeldLive — жива ли отметка «отмена удержана» файла и её
// возраст на часах провайдера. Срок истёк — запись удалена, false. Без I/O —
// вызывается с пути ответа (noteAVScan, noteFetchOutcome).
func (p *Provider) wholeFileCancelHeldLive(fileID uint64) (time.Duration, bool) {
	if fileID == 0 {
		return 0, false
	}
	now := p.clock.Now()
	p.wholeFileMu.Lock()
	defer p.wholeFileMu.Unlock()
	at, ok := p.wholeFileCancelHeld[fileID]
	if !ok {
		return 0, false
	}
	if age := now.Sub(at); age < wholeFileCancelHeldTTL {
		return age, true
	}
	delete(p.wholeFileCancelHeld, fileID)
	return 0, false
}

// fetch_wholefile.go, enqueueWholeFileTask — ветвь успешного select (:330-341)
	select {
	case p.wholeFileCh <- task:
		if p.wholeFileInflight == nil {
			p.wholeFileInflight = make(map[uint64]struct{})
		}
		p.wholeFileInflight[job.FileID] = struct{}{}
		// Новое требование платформы «весь файл» (change
		// fix-cfapi-avstall-reject-after-hold, design.md D2): прежний эпизод
		// удержания закрыт — его отметка снята, в той же критической секции,
		// что и регистрация wholeFileInflight. Снятие — только при УСПЕШНОЙ
		// постановке: отказ (задача файла в работе выше, очередь полна)
		// эпизод не закрывает, отметка остаётся до срока или следующей
		// постановки. delete по nil-карте — no-op.
		delete(p.wholeFileCancelHeld, job.FileID)
		return true
	default:
		logger.Debugf("%s", fetchWholeFileDropText(job.FileID, path, job.FileSize, "queue-full"))
		return false
	}
```

```go
// fetch.go, readFetchPortioned — ветвь удержания (:1385-1390)
		if job.Cancel.Load() {
			if p.holdWholeFileCancel(job) {
				// Отметка «отмена удержана» (change fix-cfapi-avstall-reject-after-hold,
				// design.md D1): каждое применение удержания продлевает её — повторные
				// запросы платформы и их отвержение следуют за ответом удержанной джобы.
				p.noteWholeFileCancelHeld(job.FileID)
				if !held {
					held = true // локальная переменная функции: одна запись на джобу
					logger.Debugf("%s", fetchWholeResumeHoldText(job.FileID, job.FileSize, job.RequiredOffset, job.RequiredLength, delivered))
				}
			} else {
				// … действующая ветка ответа отменой — без изменений
			}
		}
```

```go
// fetch.go, noteFetchOutcome (:483-490)
func (p *Provider) noteFetchOutcome(job *cfapi.FetchDataJob, run *fetchRun, term *fetchTerm) {
	if job.FileID == 0 {
		return
	}
	l := p.fetchLanesPtr.Load()
	if l == nil {
		return // legacy FIFO: пауз и отметок нет
	}
	out := fetchOutcomeOf(run, term)
	if out == fetchOutcomeRejected {
		// Отвергнутый ответ после удержанной отмены (change
		// fix-cfapi-avstall-reject-after-hold, design.md D5): исход нейтрален —
		// запись backoff не трогается. Решение здесь, а не в noteOutcome: отметка —
		// состояние задачи «весь файл» (wholeFileMu), не планировщика.
		if since, live := p.wholeFileCancelHeldLive(job.FileID); live {
			logger.Debugf("%s", fetchBackoffHeldNeutralizedText(job.FileID, since))
			return
		}
	}
	l.noteOutcome(job.FileID, out, job.QueuedAt)
}
```

```go
// fetch_lanes.go — рядом с fetchBackoffNeutralizedText (:187-190)
// fetchBackoffHeldNeutralizedText — чистая сборка Debug-записи исхода,
// нейтрализованного отметкой «отмена удержана» (change
// fix-cfapi-avstall-reject-after-hold, design.md D6); since — возраст отметки
// на момент исхода.
func fetchBackoffHeldNeutralizedText(fileID uint64, since time.Duration) string {
	return fmt.Sprintf("FETCH_BACKOFF fileID=%d: rejected outcome neutralized (cancel held %s ago)",
		fileID, since.Truncate(time.Millisecond))
}
```

```go
// avstall.go, noteAVScan — до захвата мьютекса детектора (:483-484)
	p.avScanProbeSize(&av)
	// Отметка «отмена удержана» (change fix-cfapi-avstall-reject-after-hold,
	// design.md D3): чтение вне мьютекса детектора — вложения mu → wholeFileMu
	// нет (инвариант J5). Только для джоб формы второй половины пары.
	var heldFor time.Duration
	cancelHeld := false
	if av.hrFail && av.hresult == hresultCancelResponseRejected && !av.cancelled {
		heldFor, cancelHeld = p.wholeFileCancelHeldLive(av.fileID)
	}
	w.mu.Lock()
	// … landHalt, now, seen — без изменений
	switch avScanClassify(av, seenAt, now) {
	// …
	case avScanStall:
		if cancelHeld {
			// Повторный запрос после удержанной отмены (design.md D3): ответ
			// отвергнут платформой из-за разрыва transferKey после ответа
			// удержанной джобе, а не таймаутом запроса. Пара снята без события —
			// до учёта, до снятия seen/land и до постановки в реестр
			// подтверждения: ожидания требования прежние.
			w.mu.Unlock()
			logger.Debugf("%s", avScanPairHeldSuppressedText(av.fileID, av.off, av.leng, heldFor))
			return
		}
		// … действующее тело ветви — без изменений
```

```go
// avstall.go — рядом с avScanStallText (:1119-1128)
// avScanPairHeldSuppressedText — Debug-запись подавления пары удержанной
// отменой (design.md D6): тот же порядок ключей, что у подавлений path-gone /
// file-replaced в avScanLandTick; held= — возраст отметки на момент джобы.
// Без имени FETCH_AV_STALL и префикса маркера [progress] — их ищут гейты.
func avScanPairHeldSuppressedText(fileID uint64, off, leng int64, heldFor time.Duration) string {
	return fmt.Sprintf("av-stall: request timeout pair, event suppressed fileID=%d reason=cancel-held timeout_off=%d timeout_len=%d held=%s",
		fileID, off, leng, heldFor.Truncate(time.Millisecond))
}
```

```go
// provider.go — поле (рядом с wholeFileInterrupted, :118-121)
	// Отметки «отмена удержана» по FileID (change
	// fix-cfapi-avstall-reject-after-hold): под wholeFileMu; nil — отметок нет
	// (до первого удержания и после Stop); создаётся лениво.
	wholeFileCancelHeld map[uint64]time.Time

// provider.go, Stop — секция wholeFileMu (:925-926)
	p.wholeFileInflight = nil
	p.wholeFileInterrupted = nil
	p.wholeFileCancelHeld = nil
```

## Invariants

- **J1** — ответ любого FETCH_DATA без изменений: статус, данные, число
  `CfExecute`, бюджеты часов. Подавление и нейтрализация выполняются после
  ответа; на пути ответа добавлены только чтение карты под `wholeFileMu` и
  Debug-записи; `StandardInfoOf`, `StatOf`, `Hydrate` до возврата
  `serveFetchJob` не вызываются.
- **J2** — `avScanClassify` без изменений (сигнатура и тело); таблица
  `TestAVScanClassify` без правок.
- **J3** — подавленная пара не касается `accountStallLocked`,
  `emitAVScanStall`, `writeAVScanStateFile` и `w.pair`; `seen` и `land` того
  `FileID` не снимаются; `ensureAVScanLandLoopLocked` из ветви подавления не
  вызывается.
- **J4** — `fetchOutcomeOf` и `noteOutcome` без изменений; нейтрализованный
  исход не начинает, не удлиняет и не снимает серию; исходы OK и Abandoned при
  живой отметке обрабатываются как прежде.
- **J5** — вложения замков нет: `wholeFileMu` берётся без других замков и без
  I/O; чтение отметки в `noteAVScan` — до `avScan.mu`, в `noteFetchOutcome` —
  до `fetchLanes.mu`; порядок `stateMu → mu` детектора прежний; на стеке
  колбэков CfAPI отметка не читается и не пишется.
- **J6** — отметку ставит и продлевает только `noteWholeFileCancelHeld`
  (единственный продакшен-вызов — ветвь удержания `readFetchPortioned`);
  снимают `enqueueWholeFileTask` (новая задача того `FileID`),
  `wholeFileCancelHeldLive` и `noteWholeFileCancelHeld` (срок), `Stop`.
- **J7** — память: одна запись `FileID → момент` на удержанный файл, срок
  2 минуты; после `Stop` карта nil.
- **J8** — форматы и уровни `FETCH_AV_STALL`, маркера `[progress] av-stall:`,
  `FETCH_JOB`, `FETCH_WHOLE_RESUME`, `FETCH_BACKOFF … consumer gone mark set …`
  без изменений; новые записи — только Debug и без подстрок `FETCH_AV_STALL`,
  `[progress]`, `fetch-watchdog`, `fetch-first-byte`.
- **J9** — сборка `nowholefile`: удержаний нет → отметки нет → поведение
  детектора и полос как на линии. legacy FIFO: нейтрализация паузы не
  действует, записи `FETCH_BACKOFF … cancel held` нет.
- **J10** — `avScanMeasureOf` остаётся единственным вызовом STANDARD-запроса
  в avstall.go и выполняется только циклом наблюдения.

## Integration Points

- **cldapi.dll**: новых вызовов нет. Поведение платформы (повторные запросы
  вслед удержанным ответам, разрыв transferKey после ответа последней
  удержанной) — внешнее; движок только учитывает его отметкой в памяти.
- **Путь ответа FETCH_DATA**: в `readFetchPortioned` — один вызов
  `noteWholeFileCancelHeld` на границу порций удержанной джобы (мьютекс +
  карта); в `noteFetchOutcome` и `noteAVScan` — по одному чтению отметки на
  отвергнутый терминал. Синхронного I/O нет (инвариант J1; тесты
  `TestAVScanPairRejectedAfterHeldCancel` (а), (ж),
  `TestFetchWholeFileCancelHeldRejectIsNotEvent`).
- **Планировщик полос**: не меняется логика; `noteOutcome` для
  нейтрализованного исхода не вызывается — TTL-чистка `backoff`/`consumerGone`
  и `signal` пропускаются вместе с ним (состояние полос этим исходом не
  меняется). При живых обеих отметках (`consumerGone` и «отмена удержана»)
  выводится одна строка — `cancel held` (более частная причина): число строк
  `FETCH_BACKOFF … rejected outcome neutralized` на терминал прежнее — одна.
- **Детектор AV-stall**: `noteAVScan` читает отметку только для джоб формы
  второй половины пары; ветви монолита и `default` без изменений; хук
  `noteAVScanHydrateFailed` без изменений.
- **Задача «весь файл»**: `enqueueWholeFileTask` снимает отметку того же
  `FileID` при постановке новой задачи — в той же критической секции, что и
  регистрация `wholeFileInflight`. Удержание, предел 50 с, записи
  `FETCH_WHOLE_RESUME` и `FETCH_WHOLE_FILE` без изменений.
- **`Stop`**: отметки очищены в секции `wholeFileMu` — как
  `wholeFileInterrupted`.
- **Лог serve** (Debug, дословно):
  - `av-stall: request timeout pair, event suppressed fileID=%d reason=cancel-held timeout_off=%d timeout_len=%d held=%s`
    (пример: `… fileID=7 reason=cancel-held timeout_off=65536 timeout_len=4096 held=1.5s`);
  - `FETCH_BACKOFF fileID=%d: rejected outcome neutralized (cancel held %s ago)`
    (пример: `FETCH_BACKOFF fileID=117795: rejected outcome neutralized (cancel held 1.5s ago)`).

  Якоря гейтов: `reason=cancel-held` (детектор) и `rejected outcome
  neutralized (cancel held` (полосы). Гейты разбирают `FETCH_JOB … phase=
  … hresult=`, `FETCH_WHOLE_RESUME … event=cancel-held`, `FETCH_AV_STALL`,
  `[progress] av-stall:` — без изменений.
- **Тесты**: `newFetchTestProvider`, `fetchJob`, `waitFor` (fetch_test.go),
  `newFakeClock` (ingest_test.go:648), `wholeFileJob`, `wholeFileStoreSet`,
  `wholeFileLogCapture`, `wholeFileLogRecords`, `wholeFileLogLevels`,
  `cancelHoldJob` (fetch_wholefile_test.go), `landMono`, `landReject`,
  `landRejectOff`, `landRejectExplicitSession`, `landHold`, `landPairHold`,
  `landTickDone` (avstall_land_test.go), `avRejectStore`, `avScanSnapshotForTest`
  (avstall_test.go), `standardOfCallsSnapshot` (fetch_onthefly_test.go),
  `attachLogCapture`, `warnLines`, `backoffOf`, `consumerGoneOf`
  (fetch_lanes_antihang_test.go).

## Структура дельты (текст MODIFIED и лимит 500 символов)

Требования детектора есть только в невархивированной дельте
`fix-cfapi-av-scan-stall`. Настоящий change:

- **MODIFIED** «Событие пары подтверждается наличием файла» (458 → 475
  символов): в предложении об удалении, перемещении и замене файла добавлена
  удержанная отмена — новое правило принадлежит тому же семейству «снять
  пару без события, Debug-запись». Сценарии «Файл удалён до отвергнутой
  джобы», «Проверка не дала ответа», «Окно пары истекло в ожидании», «Снимок
  монолита без пути», «Остановка serve во время подтверждения», «Проверка вне
  пути ответа», «Хук неудачной гидратации после классификации пары»,
  «Повторная пара до подтверждения» — дословно; «Файл на месте» — добавлена
  оговорка о живой отметке в WHEN (контроль остаётся контролем); добавлены
  пять сценариев подавления. Тело ≤ 500 символов.
- **ADDED** «Отвергнутый ответ после удержанной отмены» (418 символов):
  отметка, срок и снятие; нейтральность исхода для паузы и её приоритет над
  сценарием «Отметка действует только на задания до неё» требования «Отвергнутый
  ответ после ухода потребителя»; сборка `nowholefile`, legacy FIFO,
  диагностика.
- Требование «Детектор AV-stall распознаёт паттерн по данным фильтра» (тело
  двух абзацев вплотную к лимиту 500 символов) не модифицируется: указание
  исключения в его теле превысило бы
  лимит без переписывания действующего текста; его сценарии остаются верны —
  подавленная джоба до постановки пары не доходит, а сценарий «Пара джоб
  одного файла» отсылает к правилу подтверждения, где исключение названо.

Порядок архивации: `fix-cfapi-av-scan-stall` архивируется раньше настоящего
change — иначе MODIFIED адресует требование, которого нет в SoT (до тех пор
`openspec validate` выдаёт INFO о заголовке вне SoT). С
`fix-cfapi-whole-file-resume` и
`fix-cfapi-backoff-after-interrupted-hydration` заголовки дельт не
пересекаются — любой порядок; циклов нет.

## Testing (юниты, без cldapi.dll)

Новые тесты — в существующих `pkg/cfprovider/avstall_land_test.go`
(`// mutate_test_job_number: 62`), `fetch_wholefile_test.go` (50),
`fetch_wholefile_off_test.go` (64), `fetch_lanes_antihang_test.go`; нового
файла нет. Инъекции: `fakeClock` провайдера (`p.clock = fc`),
`wholeFileStoreSet`, `avRejectStore` (отвечает ошибкой `CfExecute` для
заданного смещения — терминал `hrFail`), `cancelHoldJob` (явная джоба 24 МиБ,
отмена выставляется после первой порции). fileID: детектор — 7, полосы —
113–114, задача — 115–116; при коллизии в пакете кодер назначит свободный.

«Красный» — на дереве с группой 1 tasks.md (скелет: константа, поле, методы
отметки, чистые тексты — поведение не меняют) и группой 2 (тесты), но без
группы 3 (встраивание); «зелёный» — после группы 3.

| Тест | Сценарий спеки | Проверки | До → после |
|---|---|---|---|
| `TestAVScanPairHeldSuppressedText` (avstall_land_test.go) | «Диагностика» | `avScanPairHeldSuppressedText(7, 65536, 4096, 1500*time.Millisecond)` = `av-stall: request timeout pair, event suppressed fileID=7 reason=cancel-held timeout_off=65536 timeout_len=4096 held=1.5s`; подстрок `FETCH_AV_STALL`, `[progress]`, `fetch-watchdog`, `fetch-first-byte` нет | только после скелета 1.2 |
| `TestAVScanPairRejectedAfterHeldCancel` (avstall_land_test.go) | «Повторный запрос после удержанной отмены», «Отвергнутая удержанная джоба», «Отметка истекла до отвергнутой джобы», «Отмена удержана, но джоба получила CANCEL_FETCH_DATA», «Подавление по отметке вне пути ответа» | (а) `p.clock = fc`, `wholeFileStoreSet(store, path, 0)`, `wholeFileLogCapture`, `t.Cleanup(p.avScan.stopLanding)`, `p.noteAVScan(landMono(7, 1<<20, path))`; `p.noteWholeFileCancelHeld(7)`; снимок `standardOfCallsSnapshot`; `p.noteAVScan(landReject(7))` → `avScanSnapshotForTest()` 0/0, Warn `FETCH_AV_STALL` 0, маркер `[progress] av-stall:` 0, Debug `… fileID=7 reason=cancel-held timeout_off=65536 timeout_len=4096 held=0s` ×1 уровня Debug, `landHold` → seen и land истинны, `landPairHold` false, STANDARD-запросов столько же; `landTickDone` → 0/0. (б) `landRejectExplicitSession(7)` — то же. (в) ещё две `landRejectOff` → строк 3, счётчики 0/0. (г) удержанная джоба: кандидат `explicit`, `hrFail`, `cancelled=false` — подавлена. (д) отметка истекла: `wholeFileStoreSet(store, path, 1<<20)` (файл посажен — основа «нет посадки» не участвует); монолит; отметка; `fc.advance(wholeFileCancelHeldTTL)` (один тик: посадка завершена, `seen` жив); `p.noteAVScan(landReject(7))` → `landPairHold` true; `landTickDone` → events 1, files 1, Warn ×1 с `basis=whole-file-fetch-answered-then-request-timeout`, строк `cancel-held` 0. (е) `cancelled=true` при живой отметке → событий нет, пары нет, строки нет (якорь). (ж) `p.WithAVScanStateFile(<tmp>/av-stall.txt)` + подавление → файла нет (`os.Stat` → not exist). (з) снимок монолита без пути: `landMono(7, 1<<20, "")`, отметка, `landReject(7)` → 0/0, Warn `FETCH_AV_STALL` 0, строка подавления ×1 | (а)–(г), (з) красный (пара ставится; в (з) событие сразу) → зелёный; (д), (е), (ж) — зелёные до и после (якоря; (д) убивает m4) |
| `TestWholeFileCancelHeldMark` (fetch_wholefile_test.go) | «Отметка ставится удержанием», «Срок отметки», «Новая задача снимает отметку» | Литералы: `wholeFileCancelHeldTTL == 2*time.Minute` и `== fetchConsumerGoneTTL`. `p.noteWholeFileCancelHeld(116)` → `wholeFileCancelHeldLive(116)` возраст ≈ 0, true; `fc.advance(10s)` и повторный вызов → возраст снова ≈ 0 (момент перенесён); `fc.advance(TTL − 1нс)` → true; `fc.advance(1нс)` → false, записи в карте нет; `noteWholeFileCancelHeld(0)` → `Live(0)` false; отметка другого FileID не затронута; `requireWholeFileHydration`: `scheduleWholeFileHydration(wholeFileJob(116, …))` → true → `Live(116)` false; задача в работе: повторная отметка + `scheduleWholeFileHydration` → false, `Live(116)` true (якорь) | красный по «новая задача снимает» → зелёный; остальное — зелёные после скелета 1.1 |
| `TestFetchWholeFileStopClearsCancelHeldMarks` (fetch_wholefile_test.go) | «Остановка serve» | По образцу `TestFetchWholeFileStopClearsResumeMarks` (:2662-2688): отметка → `Stop` → `p.wholeFileCancelHeld == nil` | красный → зелёный |
| `TestFetchWholeFileCancelHeldRejectIsNotEvent` (fetch_wholefile_test.go) | «Отметка ставится удержанием», «Повторный запрос после удержанной отмены», «Повторный запрос не строит паузу», «Срок отметки», «Подавление по отметке вне пути ответа» | Сквозной путь. `requireWholeFileHydration`; `p.clock = fc`; `p.WithFetchLanes(true, "")`, `lanes := p.newFetchLanesIfEnabled()`, `p.fetchLanesPtr.Store(lanes)`; `wholeFileStoreSet(store, path, size)` (24 МиБ — файл посажен, форма S1); `p.store = &avRejectStore{fakeStore: store, rejects: map[int64]uint32{65536: hresultCancelResponseRejected}}`; `scheduleWholeFileHydration(wholeFileJob(115, size, path))` → true; `p.noteAVScan(landMono(115, size, path))`; `cancelHoldJob(… 115 …, time.Now().Add(-3s), true)`; `handleFetchData` → `wholeFileCancelHeldLive(115)` true. Повторный запрос: `fetchJob(115, 65536, 4096)`, `FileSize = size`, `Path = path`, `QueuedAt = time.Now()`; `handleFetchData` → Warn `FETCH_JOB … phase=completed … hresult=0x8007018e` ×1 (отвергнут), `avScanSnapshotForTest()` 0/0, Warn `FETCH_AV_STALL` 0, Debug `… fileID=115 reason=cancel-held timeout_off=65536 timeout_len=4096 held=0s` ×1, `backoffOf(lanes, 115)` записи нет, Debug `FETCH_BACKOFF fileID=115: rejected outcome neutralized (cancel held 0s ago)` ×1, `landHold(115)` seen и land истинны, счётчики `StatOf` (`store.statOfCalls`) и `Hydrate` (`store.hydrateCalls()`) за `handleFetchData` повторного запроса не выросли (как в `TestFetchWholeFileResumeTriggeredByRangedAnswer`); в конце — дождаться финальных записей FETCH-пробы обеих джоб (`waitFor` по `fetch-phase=probe-ok|probe-fail|probe-skip`, как `TestFetchRejectedTerminalNeutralizedAfterConsumerGone` :1161-1167). Контроль «отметка истекла»: перед повторным запросом `fc.advance(wholeFileCancelHeldTTL)` → `landPairHold` true, `landTickDone` → events 1, Warn ×1, запись паузы `attempts == 1`, строк `cancel-held` и `cancel held` 0 | красный (отметки нет: событие тиком и запись паузы) → зелёный; контроль — зелёный до и после |
| `TestFetchWholeFileCancelHeldMarkNotSetByBuildTag` (fetch_wholefile_off_test.go, тег `nowholefile`) | «Сборка без гидратации требования» | По образцу `TestFetchWholeFileCancelNotHeldByBuildTag`: отменённая явная джоба без задачи → ответ `StatusCloudFileRequestCanceled`, `wholeFileCancelHeldLive` false, `event=cancel-held` и `reason=cancel-held` ×0 | зелёный до и после (якорь) |
| `TestFetchRejectedTerminalNeutralizedAfterHeldCancel` (fetch_lanes_antihang_test.go) | «Повторный запрос не строит паузу», «Отметка действует сверх отметки «потребитель ушёл»», «Нейтральный исход не меняет существующую серию», «Срок отметки», «Legacy FIFO» | По образцу `TestFetchRejectedTerminalNeutralizedAfterConsumerGone` (:1102). `p.clock = fc`; полосы включены и опубликованы; `avRejectStore` на смещении 65536. (а) `p.noteWholeFileCancelHeld(113)`; задание с `QueuedAt = now − 1с` (позже любой отметки «потребитель ушёл») → отвергнутый терминал: `backoffOf` записи нет, Debug `FETCH_BACKOFF fileID=113: rejected outcome neutralized (cancel held 0s ago)` ×1, `consumer gone mark set` ×0. (б) сама удержанная джоба: `QueuedAt = now − 4с`, затем отметка → нейтрален, записи нет. (в) существующая серия: `lanes.noteOutcome(113, fetchOutcomeAbandoned)` ×2 → attempts 2, `until` U; отвергнутый терминал при живой отметке → attempts 2, `until` U (без изменений); `completed`-терминал (смещение вне `rejects`) при живой отметке → запись удалена (действующее «успех снимает паузу»). (г) срок истёк: `fc.advance(wholeFileCancelHeldTTL)` → отвергнутый терминал → attempts 1, пауза 2 с, строки `cancel held` 0. (д) legacy FIFO (`fetchLanesPtr` nil): отвергнутый терминал при живой отметке → записей `FETCH_BACKOFF` 0. (е, ревью P3-2) задание с нулевым `QueuedAt` при живой отметке → нейтрален, Debug `cancel held` ×1. (ж, ревью P3-5) реальная отметка «потребитель ушёл» наблюдателем + живая отметка удержания → отвергнутый терминал: ровно одна Debug `cancel held`, `neutralized (consumer gone` 0, `consumer gone mark set` ×1 (только наблюдатель), серия не начата. (з, ревью P3-3) Abandoned-исход при живой отметке (прямой вызов `noteFetchOutcome` с abandon-run и cancel-терминалом) → серия растёт attempts 2, записей нейтрализации 0 | (а), (б) красный (запись паузы появляется) → зелёный; (в), (г), (д) — зелёные до и после (якоря; (г) убивает m4); (е) убивает m17, (ж) убивает m19, (з) убивает m18 |
| `TestFetchWholeFileQueueFullKeepsCancelHeldMark` (fetch_wholefile_test.go) [ревью P2] | «Новая задача снимает отметку» (WHEN «поставлена») | `wholeFileQueueCap` задач разных файлов в очереди (воркеров нет); отметка 117; `scheduleWholeFileHydration(117)` → false, `result=drop reason=queue-full` ×1, `Live(117)` true; `wholeFileDrain` (слот свободен) → постановка true, `Live(117)` false | красный при m16 (delete до `select`) → зелёный |
| `TestFetchBackoffRecordTexts` (fetch_lanes_antihang_test.go, дополнен) | «Диагностика» | Третья золотая строка: `fetchBackoffHeldNeutralizedText(117795, 1500*time.Millisecond)` = `FETCH_BACKOFF fileID=117795: rejected outcome neutralized (cancel held 1.5s ago)`; две прежние проверки без изменений | только после скелета 1.3 |

**Мутации** (нумерация локальная для этого change; каждая откатывается после
проверки):

- m1 — ветвь подавления в `noteAVScan` удалена: красный
  `TestAVScanPairRejectedAfterHeldCancel` (а)–(г), (з),
  `TestFetchWholeFileCancelHeldRejectIsNotEvent`;
- m2 — вызов `noteWholeFileCancelHeld` в ветви удержания убран: красный
  `TestFetchWholeFileCancelHeldRejectIsNotEvent` (отметки нет);
- m3 — граница срока: `age < TTL` → `age <= TTL`: красный
  `TestWholeFileCancelHeldMark` (момент `at+TTL`);
- m4 — срок не проверяется (отметка вечна): красный `TestWholeFileCancelHeldMark`,
  `TestAVScanPairRejectedAfterHeldCancel` (д),
  `TestFetchRejectedTerminalNeutralizedAfterHeldCancel` (г);
- m5 — `delete` в `enqueueWholeFileTask` убран: красный
  `TestWholeFileCancelHeldMark` («новая задача снимает»);
- m6 — подавление после снятия `seen`/`land`: красный
  `TestAVScanPairRejectedAfterHeldCancel` (а) (`landHold`);
- m7 — подавление после постановки `w.pair`: красный
  `TestAVScanPairRejectedAfterHeldCancel` (а) (`landPairHold`, тик даёт
  событие);
- m8 — Debug-строка подавления уровня Warn или с подстрокой
  `FETCH_AV_STALL`: красный `TestAVScanPairHeldSuppressedText`,
  `TestAVScanPairRejectedAfterHeldCancel` (а) (`countWarn`);
- m9 — ключ `held=` опущен или порядок ключей иной: красный
  `TestAVScanPairHeldSuppressedText`;
- m10 — ранний возврат в `noteFetchOutcome` убран: красный
  `TestFetchRejectedTerminalNeutralizedAfterHeldCancel` (а), (б);
- m11 — нейтрализация выполняется и без полос (чтение отметки до проверки
  `fetchLanesPtr`): красный `TestFetchRejectedTerminalNeutralizedAfterHeldCancel` (д);
- m12 — условие `out == fetchOutcomeRejected` снято (нейтрализуется любой
  исход): красный `TestFetchRejectedTerminalNeutralizedAfterHeldCancel` (в)
  (`completed` не снимает паузу);
- m13 — `p.wholeFileCancelHeld = nil` в `Stop` убрано: красный
  `TestFetchWholeFileStopClearsCancelHeldMarks`;
- m14 — добавлен лишний дискриминатор `job.QueuedAt` после отметки: красный
  `TestFetchRejectedTerminalNeutralizedAfterHeldCancel` (б);
- m15 — подавление перенесено ниже ветви «снимок без пути» (событие сразу):
  красный `TestAVScanPairRejectedAfterHeldCancel` (з);
- m16 — снятие отметки в `enqueueWholeFileTask` до `select` (и при отказе
  queue-full тоже, ревью P2): красный
  `TestFetchWholeFileQueueFullKeepsCancelHeldMark`;
- m17 — нейтрализация только при ненулевом `QueuedAt` (ревью P3-2): красный
  `TestFetchRejectedTerminalNeutralizedAfterHeldCancel` («задание без момента
  постановки — нейтрален»);
- m18 — нейтрализуется и Abandoned (`out != fetchOutcomeOK`, ревью P3-3):
  красный тот же тест («исход Abandoned при живой отметке — серия растёт»);
- m19 — обход раннего возврата в `noteFetchOutcome` (нейтрализация и
  `noteOutcome`, ревью P3-5): красный тот же тест («обе отметки живы — одна
  строка cancel held»; соседние подтесты тоже — по второй записи/серии).

## Stand Gates (Windows 26300)

Сборка — линия с итерацией 3 и этим change; ручной serve `--verbose`,
**свежий запуск serve** (счётчик `av-stall.txt` с момента запуска — R8).
Красный-до — сеанс v8 (K19–K24). Обозначения по FileID файла эпизода:
N_rej — число терминалов `FETCH_JOB fileID=<id> … phase=<completed|failed>
… hresult=0x8007018e` без `cause=filter-cancel` (отвергнутые без своей
отмены); N_sup — число строк `av-stall: request timeout pair, event
suppressed fileID=<id> reason=cancel-held`; N_bf — число строк
`FETCH_BACKOFF fileID=<id>: rejected outcome neutralized`.

| Гейт | Условие | Ожидание |
|---|---|---|
| **G1 — W5ka** (`gates-wholefile2.ps1 -Only W5ka`) | Холодный 256 МиБ, редактор убит через 4 с после ответа монолита, повторная правка через 20 с | Check 2 PASS (Flush ≤ 160 с без ошибки, `allocEnd == 256 МиБ`) — как на v8. `FETCH_WHOLE_RESUME … event=cancel-held` ≥ 1; `FETCH_AV_STALL` по файлу — 0; `[progress] av-stall:` — 0; N_sup = N_rej; каждая строка подавления содержит `reason=cancel-held` и `held=<возраст>` — значения записать (O1); N_bf = числу отвергнутых терминалов файла (ни один не оставлен без записи нейтрализации); среди N_bf есть строки `cancel held` — по числу повторных запросов, поставленных после `consumer gone mark set` |
| **G2 — серия и status** | W5ka ×3–4 эпизода на одном serve, затем `clouddrive status` | `AV stall:   none`; файл `av-stall.txt` с `events=0` либо отсутствует |
| **G3 — s12p6** | `-Only S12p` (сценарий «файл удалён после ответа монолита») | PASS 3/0, в том числе clause `status → none` |
| **G4 — головы W5kaM/W5kaL/W5kaR** | Правка, mmap, поздняя правка, повторные правки | Clause `avStall=0` PASS во всех головах |
| **G5 — tail check** | `tailcheck.ps1` после эпизода: чтение 64 КиБ, mmap, правка внутри отвергнутой части | Как на v8: чтение и mmap без ошибки, `FETCH_DATA` по файлу 0, Flush правки без ошибки |
| **G6 — регрессии** | s12 (9 проверок), s11, av | Как на v8; `FETCH_AV_STALL` — только по настоящим парам S12, строк `reason=cancel-held` в них 0 (удержаний там нет) |

Не засчитывается: `FETCH_AV_STALL` с `basis=…request-timeout` по файлу
эпизода W5ka; N_sup < N_rej при живом монолите того файла; `AV stall:
events=N` в `status` после серии эпизодов; любой `FETCH_AV_STALL` в G6,
которого не было на v8.

**Результаты (20.12, v9 `1.5.0+20261220.c81c7150` — линия c81c7150; два ручных serve `--verbose`: 07:16–07:55, тег int2m, `run-v9.sh`, и 08:10–08:29, тег int2n, `run-v9b.sh`; журналы `serve-int2m-v9-session.log.err`, `serve-int2n-v9b-session.log.err`; разбор `int2m-f1check.out`, `int2n-f1check.out`; гейты `gates/int2c-int2m-*.log`, `gates/int2c-int2n-*.log`; подробности — `integration-2-results.md`).**

| Гейт | Итог | Факты |
|---|---|---|
| G1 — W5ka ×2 | PASS 3/0 ×2 | FileID 136194, 136196: форма S1, `cancel-held` 1 и 3, явные джобы completed, `result=ok`, `armed` 0; повторная правка Flush 12 418 и 16 454 мс, `allocEnd` 256 МиБ |
| G2 — серия + status | PASS | 5 файлов с удержанием на одном serve (W5ka ×2, W5kaR ×2, W5kaM); `status` после эпизодов — `AV stall:   none`; разбор со status — 5/5; `[progress] av-stall:` за сеанс 0. Сеанс v9b: ещё 3 файла с удержанием (FileID 138242, 138244, 138246), `status` в конце — none |
| G3 — s12p6 | PASS 3/0 | clause `status → none` PASS после пяти эпизодов с удержанием (на v8 — FAIL по K24); подавление пары ровно одно `reason=path-gone` |
| G4 — головы | PASS | W5kaR ×2 (FileID 136198, 136201), W5kaM (136204) — PASS 4/0 каждый, `cancel-held` 2/3/3, `avStall=0`; v9b: W5kaL ×2 (138242, 138244) — PASS 2/0, W5kaS (138246) — PASS 1/0, `avStall=0`; во всех — форма S1 |
| G5 — tail check | PASS 3/0 ×3 | W5kaR ×2, W5kaM (отвергнутая явная повторная джоба 4 КиБ): чтение 64 КиБ внутри отвергнутой части 353 / 303 / 292 мс, md5 = эталон; mmap всего файла 356 / 352 / 359 мс; правка внутри — Flush 2 / 2 / 1 мс, alloc 256 МиБ; `FETCH_DATA` 0. В v9b (W5kaL ×2, W5kaS) отвергнутых повторных запросов не было — N/A |
| G6 — регрессии | PASS | s12 PASS 8/0 (в S12a landing watch завершился до удаления — INFO гейта), av PASS 8/0 (S5 status: none), S11 PASS 3/0, pinmix PASS 12/0; `FETCH_AV_STALL` за весь журнал сеанса — 0 (на v8 — 3 ложные); строк `reason=cancel-held` в окнах S12 — 0 |

Разбор журнала (`f1check.ps1`), сеанс 07:16–07:55: файлов с удержанием 5, строк `cancel-held` 12, отвергнутых терминалов по этим файлам 9 = подавлений `reason=cancel-held` 9 = `FETCH_BACKOFF … rejected outcome neutralized (cancel held …)` 9 (неподавленных 0, подавлений без отвергнутой джобы 0, расхождений 0). Сеанс v9b: файлов с удержанием 3, отвергнутых повторных запросов после удержанной отмены 0 (проверка нейтрализации N/A); 121 отвергнутый терминал остальных файлов — отменённые при закрытии чтения 4 КиБ по обходу каталога тестов оркестратором во время гейта W5kaS (08:14:38–08:15:55, без гидратации, `FETCH_AV_STALL` 0, на исход гейта не повлияло; обход дерева стенда во время живых гейтов больше не выполняется). `f1check.ps1` с 08:35 печатает N/A вместо FAIL, когда после удержанной отмены не было ни одного отвергнутого повторного запроса.

## Risks / Trade-offs

| № | Риск / компромисс | Митигация |
|---|---|---|
| R1 | Остаточный класс: повторный запрос с терминалом позже 120 с после последнего удержания (backend замедлился более чем вдвое посреди эпизода) даёт событие и серию паузы как до change | По построению повторный запрос не крупнее удержанного диапазона, а тот доставлен в пределах удержания 50 с; наблюдение — значения `held=` на стенде (O1); срок — одна константа |
| R2 | Слепая зона детектора: до 120 с после последнего удержания настоящая пара того же `FileID` не фиксируется | Данные файла к этому моменту посажены; новое требование снимает отметку постановкой задачи до того, как пара может образоваться (D7); остаток — отказ постановки задачи, не длиннее 120 с |
| R3 | Нейтрализация backoff маскирует отвергнутые исходы файла до 120 с после последнего удержания при включённых полосах | То же окно и основание, что у отметки «потребитель ушёл»; исходы OK и Abandoned не затронуты (J4) |
| R4 | Гонка подавления с другим воркером (повторный запрос классифицирован раньше записи удержания) | Исключена выбором события записи: удержание применяется минимум за одну порцию до ответа, повторные запросы идут вслед ответу (D1) |
| R5 | Повторный монолит во время летящего удержания (задача в работе) отметку не снимает | Осознанно: эпизод закрывает только постановка новой задачи; окно между повторным монолитом и его парой — тот же эпизод удержания |
| R6 | Позднее удержание воркера после `Stop` создаёт карту с одной записью | Безвредно (прецедент `armWholeFileInterrupted`), срок 2 минуты |
| R7 | Debug-строка на каждый отвергнутый повторный запрос (1–3 на эпизод) | Уровень Debug — в обычном serve не выводится; с `--verbose` объём незначителен |
| R8 | Счётчик ложных событий прошлого serve остаётся в `av-stall.txt` до перезапуска | Гейты — на свежем serve (раздел «Stand Gates»); сброс без перезапуска вне этого change (O3) |
| R9 | Текстуальное напряжение со сценарием «Отметка действует только на задания до неё» невархивированной дельты `fix-cfapi-backoff-after-interrupted-hydration`: задание позже отметки «потребитель ушёл» при живой отметке удержания нейтрально | Приоритет оговорён в теле и сценарии «Отметка действует сверх отметки «потребитель ушёл»» нового ADDED; уточнение WHEN той дельты — за её владельцем (O2) |
| R10 | В ветви удержания добавлен вызов на каждую границу порций | Одна короткая критическая секция без I/O; число вызовов на джобу — не больше числа порций; существующий тест `TestFetchWholeFileCancelHeldForWholeFileTask` — без правок |

## Rollback

Откат — `git revert` коммита кода и тестов: персистентного состояния нет,
откат чист. Возвращает поведение линии `c858f461` (ложные `FETCH_AV_STALL`
на отвергнутых повторных запросах — K24 — и учёт их в серии паузы). Критерии
отката: (1) в G6 появился `FETCH_AV_STALL`, которого не было на v8; (2)
подавлена настоящая пара требования, начавшегося после удержания (следы:
`FETCH_WHOLE_FILE … result=drop` перед ней — отказ постановки задачи); (3)
регресс W5ka/s12/s11/av по вине change.

## Open Questions

- **O1 — значения `held=` на стенде.** Если в эпизодах встретится возраст
  больше 60 с (повторный запрос завершается позже минуты после последнего
  удержания), срок `wholeFileCancelHeldTTL` пересмотреть в сторону большего;
  данных пока нет (наблюдены доли секунды — K20, K24). Данные — гейт G1. **Данные получены (20.12, v9):** 9 замеров `held=` — 1.02, 3.571, 5.474, 6.399, 6.556, 6.672, 9.75, 9.833, 10.108 с (максимум 10.108 с); возрастов больше 60 с не встретилось. Срок 2 мин (`fetchConsumerGoneTTL`) остаётся без изменений. **O1 закрыт.**
- **O2 — уточнение дельты backoff.** Сценарию «Отметка действует только на
  задания до неё» change `fix-cfapi-backoff-after-interrupted-hydration` при
  следующей правке достаточно добавить в WHEN «и у файла нет живой отметки
  „отмена удержана“». Правка чужого change в этом change не выполняется;
  противоречия в поведении нет — приоритет задан новым ADDED-требованием.
- **O3 — сброс счётчика без перезапуска serve.** Нужен ли команде `status`
  способ обнулить `av-stall.txt` без рестарта, решать владельцу; вне этого
  change.
