# Proposal: fix-cfapi-backoff-after-interrupted-hydration

## Why

Если потребитель уходит (редактор убит, хендл закрыт), пока движок гидрирует
файл, платформа отменяет его запросы FETCH_DATA и отвергает ответы движка на
них (`0x8007018e`). Планировщик полос считает каждый такой отвергнутый ответ
признаком зависания и строит паузу файла 2 → 4 → 8 → 60 → 120 с. Повторное
открытие того же файла ждёт в полосе, пока платформа не таймаутит и его
запросы (60 с): пользователь получает «The operation was canceled» вместо
файла. Стенд 2026-12-19, сборка линии `929ac8c1`, serve `--verbose`, Defender
исключён, полосы включены; гейт W5ka (`gates-wholefile2.ps1`: правка холодного
плейсхолдера 256 МиБ, редактор убит после ответа монолита, повторная правка
сразу) — FAIL по второму критерию. Лог движка — `serve-int2e.log.err`
(строки ниже — этого файла); код — по дереву `3f9a122b`.

Факты:

- **F1 — таймлайн W5ka, fileID=117795.** Монолит `off=0 len=268435456
  flags=0x0` взят в 18:56:31.578 (:13056), отвечен в 18:57:05.898 за 34,3 с
  (:13226). В 18:57:07.151 взяты шесть явных джоб `flags=0x2` по ~44,7 МиБ
  (`session=on explicit=1`, :13236-13244). В 18:57:10.526 — четыре
  `CANCEL_FETCH_DATA … flags=0x0 class=canceled active=6`: `match=range` ×3,
  `match=stale` ×1 (:13268-13271), через 3,4 с после постановки джоб; в
  18:57:10.529 — `NOTIFY_FILE_CLOSE_COMPLETION` того же файла (:13272).
  Терминалы: 18:57:18.502 `phase=canceled cause=filter-cancel
  status=0xc000cf1b hresult=0x0` (:13303); 18:57:18.576 … 18:57:19.361 — пять
  `phase=failed status=0xc00000e5 … hresult=0x8007018e err=transfer portion
  …: CfExecute: HRESULT 0x8007018e` (:13317, :13327, :13341, :13350, :13364).
  `HYDRATE_SUMMARY … result=err` (:13306), `FETCH_WHOLE_FILE … result=err`
  (:13308), `av-stall: whole-file hydration canceled, event suppressed`
  (:13309).
- **F2 — повторное открытие через 12 с стоит ~110 с.** В 18:57:32.66 маркер
  `[progress] queue: high=0 low=4 active=0` (:13374) и держится: воркеры
  свободны, четыре джобы файла `flags=0x0` (len 44736512 ×3 + 36347904) не
  берутся. В 18:58:31.799 — ровно через 60 с после их постановки — платформа
  снимает их: `flags=0x0 class=canceled` ×2 и `flags=0x1 class=timeout` ×2,
  все `match=range` (:13404-13407); `dropped canceled job from low lane` ×4
  (:13408-13411). Перевыдача взята в 18:59:20.662 — `worker picked job after
  queue wait 48.837s` (:13437-13452), обслужена за 35-38 с (:13576-13625).
  Flush повторной правки получил «The operation was canceled» через 60,47 с.
- **F3 — механика.** `fetchOutcomeOf` (pkg/cfprovider/fetch.go:437-445)
  классифицирует любой `term.hrFail` как `fetchOutcomeRejected` — «в том числе
  отвергнутый ответ-отмена 0x8007018e» (:432-434). `noteOutcome`
  (pkg/cfprovider/fetch_lanes.go:684-738) считает попытки: 1-5 → паузы 2 / 4 /
  8 / 60 / 120 с (:706-726); `until` = 18:57:19.36 + 120 с = 18:59:19.36,
  взятие в 18:59:20.66 — тик `PausePoll` 2 с. `heldLocked` (:606-615)
  удерживает джобы файла в обеих полосах (`popReadyLocked` :493-519,
  `pickLocked` :465-486), в том числе явную CLI-гидрацию HIGH. Отменённая
  джоба даёт OK и чистит запись, но приходит первой (:13303) — до пяти
  отвержений.
- **F4 — почему пауза на Rejected нужна.** Пауза закреплена требованием
  «Backoff файла после abandon и отвергнутых ответов» (дельта
  `add-fetch-worker-release-antihang`, specs/domain-cfapi-provider/spec.md:191-208,
  change не архивирован) и амендиментом D8 17.12 (design.md того change
  :302-333): ~7 файлов перманентно висят на meta-Read, пауза 30 с давала
  ретрай каждые ~60 с — конгестия прокси-слотов. В сценарии, где платформа
  таймаутит раньше часов движка (first-byte 30 с — pkg/cfprovider/provider.go:72
  — считается от взятия джобы, таймаут фильтра 60 с — от запроса), исход
  получается Rejected, а не Abandoned: пауза держится именно на Rejected.
  «Основа A» детектора AV-stall — отвергнутые ответы без cancel-колбэка
  вовсе (`avScanClassify`, pkg/cfprovider/avstall.go:152-156).
- **F5 — чем различаются исходы.** Уход потребителя: отмена приходит при
  возрасте джобы 3,4 с, флаг `0x0` (W5ka), в контроле W5k — при возрасте
  ≈11,4 с. Таймаут фильтра: отмена приходит ровно через 60 с после
  постановки, причём в одном заходе встречаются и `flags=0x1 class=timeout`,
  и `flags=0x0 class=canceled` (F2) — одного флага мало. Признак — «отмена
  раньше таймаута фильтра»: возраст отменённой джобы (`now − QueuedAt`).
  `job.QueuedAt` ставит диспетчер (pkg/cfapi/dispatcher.go:261; поле —
  pkg/cfapi/callbacks.go:91-95). Отмена при уходе потребителя бывает двух
  форм: диапазон задания целиком (W5ka: `off=0 len=44736512` и две другие,
  `match=range`) и недоставленный остаток порционной доставки (W5k,
  18:49:19.304: `off=75497472 len=192937984 flags=0x0 class=canceled
  active=1 match=stale`, :10838 — после девяти доставленных порций монолита
  256 МиБ; терминал `phase=failed … hresult=0x8007018e` в 18:49:19.541,
  :10845). В W5ka четвёртая отмена — `off=223698944 len=44736512`,
  `match=stale` — вложена в диапазон джобы `off=223694848 len=44740608`
  (:13247; её отвергнутый терминал — :13350).
- **F6 — почему правка только в cfprovider недостаточна.** Класс флагов
  знает только диспетчер: `matchCancelFetchData` (:288-326) адресует не более
  одного задания, `hit.Cancel.Store(true)` (:344-346), класс —
  `ClassifyCancelFlags` (pkg/cfapi/errorclass.go:190-195: `0x1` → timeout,
  остальное → canceled). В задании живёт только `Cancel atomic.Bool`
  (callbacks.go:78); флаги и момент отмены вне диспетчера не видны. В W5ka
  флаг получили 3 джобы из 6, отвергнуты — 5; три из пяти отвергнутых флага не
  получали вовсе. Остаточная форма отмены адресом не считается — «пересечение
  диапазоном адресом не считается» (D2 change fix-cfapi-cancel-key-aliasing):
  для флага это правильно (остановил бы чужую джобу), для отметки файла —
  потеря события.
- **F7 — явная гидратация «весь файл» знает об отмене.**
  `avScanHydrateAbortCodes` (avstall.go:172-180), предикат
  `avScanHydrateAborted` (:194-196), `FETCH_WHOLE_FILE result=err`
  (pkg/cfprovider/fetch_wholefile.go:237-247). Порядок сводки и терминалов
  джоб не гарантирован: в W5ka сводка пришла в 18:57:18.503 — раньше пяти
  отвержений, но это не правило.

## What Changes

- **Наблюдатель отмены в диспетчере** (`pkg/cfapi/dispatcher.go`).
  `Dispatcher.SetOnFetchCancel(fn)` `[НОВЫЙ]` регистрирует наблюдателя;
  `OnCancelFetchData` вызывает его вне `d.mu`, когда отмена относится к
  заданию передачи: задание адресовано (`hit != nil`) либо отмена с
  диапазоном не совпала ни с одним заданием (`match=stale`) и первое
  активное задание передачи, чей обязательный диапазон содержит диапазон
  отмены, взято как владелец (`containFetchCancel` `[НОВЫЙ]`) — так
  платформа отменяет недоставленный остаток порционной доставки (F5). Флаг
  отмены по-прежнему ставится только строгому совпадению. Политики в
  `pkg/cfapi` нет — диспетчер только сообщает. Присваивание `job.QueuedAt` в
  `OnFetchData` переносится под `d.mu`.
- **Отметка «потребитель ушёл» в планировщике полос**
  (pkg/cfprovider/fetch_lanes.go). `fetchLanes.consumerGone` `[НОВЫЙ]` —
  `map[uint64]time.Time` рядом с `backoff`, под тем же `l.mu`. Отметку ставит
  `noteConsumerGone(fileID, age, flags)` `[НОВЫЙ]`, когда чистый предикат
  `consumerGoneCancel(age, flags)` `[НОВЫЙ]` истинен: возраст задания, к
  которому отнесена отмена, меньше `fetchConsumerGoneMaxAge` (45 с) и флаг
  `IO timeout` не установлен. Наблюдатель провайдера
  `Provider.fetchLanesOnCancel(lanes)` `[НОВЫЙ]` (pkg/cfprovider/fetch.go)
  вычисляет возраст по `job.QueuedAt` и ставит отметку; регистрируется в
  `startFetchPool` только при включённых полосах.
- **Нейтрализация исхода Rejected.** `noteOutcome` получает момент постановки
  джобы (вариадический параметр; `noteFetchOutcome` передаёт `job.QueuedAt`).
  Исход Rejected нейтрален — не начинает, не удлиняет и не снимает серию
  паузы, — если у файла жива отметка (не старше `fetchConsumerGoneTTL`, 2
  минуты) и джоба поставлена в очередь не позже отметки. Abandoned и OK
  обрабатываются как прежде.
- **Наблюдаемость.** Две Debug-записи (тексты — в design.md «Integration
  Points»): одна на отмену, поставившую отметку, одна на нейтрализованный
  исход. Форматы
  `CANCEL_FETCH_DATA`, `FETCH_JOB`, `FETCH_CANCEL_REJECTED`,
  `FETCH_WHOLE_FILE`, `HYDRATE_SUMMARY` и маркер `[progress] queue:` не
  меняются.
- **Спека.** MODIFIED «Backoff файла после abandon и отвергнутых ответов»
  (тело приведено к лимиту 500 символов, прежние сценарии дословно, ссылка на
  исключение) и ADDED «Отвергнутый ответ после ухода потребителя».

## Non-goals

- НЕ считать исход Rejected без abandon «не паузой» и НЕ ограничивать рост
  серии: сценарий 17.12 обязан остаться прежним — 2 / 4 / 8 / 60 / 120 / 240 /
  480 / 600 с для abandon и для отвергнутых ответов без отметки.
- НЕ снимать отметкой существующую паузу и НЕ отпускать джобы, уже стоящие в
  полосе: нейтрализованный исход не меняет запись `backoff` вообще.
- НЕ менять классификацию исходов (`fetchOutcomeOf`), ответы фильтру,
  обработку `job.Cancel` между порциями, выбрасывание отменённых джоб при
  выборке, дедупликацию, уступку, aging, маркер очереди.
- НЕ ставить флаг отмены по вложенности диапазона и НЕ атрибутировать
  наблюдателем отмены без диапазона, эхо отвеченных заданий и отмены передач
  без активных заданий — у них нет задания-владельца (design.md D6, Open
  Questions O3).
- НЕ ставить отметку по `NOTIFY_FILE_CLOSE_COMPLETION` и НЕ связывать её с
  отменами по времени: семантика «последнего хендла» уведомления контрактом не
  подтверждена (design.md, отвергнутые контуры).
- НЕ ставить отметку по отказу явной гидратации «весь файл»
  (`avScanHydrateAborted`): покрывает только задачу «весь файл», порядок
  сводки и терминалов не гарантирован — кандидат на отдельный change
  (design.md, Open Questions O3).
- НЕ менять формат и уровень существующих записей; НЕ добавлять поля в
  `CANCEL_FETCH_DATA` (его разбирают гейты); НЕ менять детектор AV-stall
  (pkg/cfprovider/avstall.go) и задачу «весь файл» (fetch_wholefile*.go).
- НЕ вводить флаг конфигурации, опцию провайдера или переключатель отката —
  откат revert'ом коммита.
- НЕ менять `pkg/cfapi/callbacks.go`, `errorclass.go`, `consts.go`,
  `pkg/cfprovider/provider.go`, `fetch_run.go`, `fetch_diagnostics.go`,
  `cmd/`, `pkg/meta`, `pkg/fs`, gRPC-контракты; `openspec/specs/` — только
  через `openspec archive`.

## Related Requirements

BRD для agio Drive отсутствует — зафиксировано в `specs/index.md` («Замечания»:
бизнес-контекст живёт в архитектурном плане v13, changes ссылаются на SRS-001 и
ADR напрямую). SRS-001 (шифрование) к предмету отношения не имеет.

| Requirement | Якорь | Связь |
|---|---|---|
| ADR-005 Windows-транспорт V3 — провайдер Cloud Files API на Go | specs/decisions/ADR-005-cfapi-provider-windows-transport.md | Поведение платформы (отмена запросов при закрытии хендла, таймаут фильтра 60 с) — внешнее по отношению к движку; движок учитывает его в планировщике полос |
| Отмена гидратации | openspec/specs/domain-cfapi-provider/spec.md:227 | Не меняется: CANCEL_FETCH_DATA по-прежнему останавливает задание между порциями; диспетчер дополнительно сообщает об отмене, отнесённой к заданию |
| Диагностика таймаутов фильтра и FETCH | spec.md:601 | Таймлайн FETCH дополняется двумя Debug-записями; поведение операций не меняется |
| Формат и уровень маркеров | spec.md:965 | Не меняется: новые записи — Debug, не маркеры `[progress]` |
| Терминальность FETCH-гидрации | spec.md:1357 | Не меняется |
| fetch-job-diagnostics | spec.md:1819 | Формат `FETCH_JOB` без изменений; новые записи имеют собственный префикс `FETCH_BACKOFF` |
| add-fetch-worker-release-antihang (дельта не архивирована) | openspec/changes/add-fetch-worker-release-antihang/specs/domain-cfapi-provider/spec.md:191 | «Backoff файла после abandon и отвергнутых ответов»: MODIFIED — исключение для отвергнутых ответов после ухода потребителя. **Зависимость:** базовое требование попадает в SoT только архивацией этого change — он архивируется раньше настоящего |
| add-fetch-worker-release-antihang (дельта не архивирована) | …/specs/domain-cfapi-provider/spec.md:75 | «Дедлайн первого байта fetch-job»: не меняется; abandon по-прежнему даёт исход Abandoned и продолжа́ет серию |
| add-fetch-priority-lanes (дельта не архивирована) | openspec/changes/add-fetch-priority-lanes/specs/fetch-priority-lanes/spec.md:89 | «Отменённые ядром джобы ДОЛЖНЫ выбрасываться при выборке» (и :22 «Полосы ДОЛЖНЫ включаться явно; без них диспетчеризация остаётся FIFO»): не меняются — отменённая в полосе джоба по-прежнему выбрасывается без ответа и без исхода; в legacy FIFO отметки и удержания нет |
| fix-cfapi-av-scan-stall (дельта не архивирована) | openspec/changes/fix-cfapi-av-scan-stall/specs/domain-cfapi-provider/spec.md | Детектор не меняется: основа C («гидратация требования отменена») остаётся подавленной; его предикат `avScanHydrateAborted` источником отметки не становится |
| fix-cfapi-write-cold-placeholder, fix-cfapi-hydration-restart-rejected (дельты не архивированы) | openspec/changes/fix-cfapi-write-cold-placeholder/, openspec/changes/fix-cfapi-hydration-restart-rejected/ | Гейты W5ka/W5k и G-R7/G-R10 — регрессии настоящего change (tasks.md, группа 5) |

## Capabilities

### New Capabilities

Нет.

### Modified Capabilities

- `domain-cfapi-provider`: `## MODIFIED Requirements` — «Backoff файла после
  abandon и отвергнутых ответов» (тело ≤ 500 символов с указанием исключения;
  сценарии «пауза растёт», «пауза эскалирует и держится на потолке», «успех
  снимает паузу», «отказ чтения не начинает паузу», «TTL от конца паузы» —
  дословно; добавлены «отвергнутый ответ без отметки начинает паузу»,
  «RESTART-ответ снимает удержание», «серия продолжается исходами рядом с
  паузой»); `## ADDED Requirements` — «Отвергнутый ответ после ухода
  потребителя» (отметка, её срок, нейтральность исхода, контроли).

## Impact

- Код: `pkg/cfapi/dispatcher.go` (поле `onFetchCancel` `[НОВЫЙ]`,
  `SetOnFetchCancel` и `containFetchCancel` `[НОВЫЙ]`, атрибуция и вызов
  наблюдателя в `OnCancelFetchData` :339-357, присваивание `QueuedAt` под
  `d.mu` в `OnFetchData` :255-277); `pkg/cfprovider/fetch_lanes.go` (константы
  `fetchFilterIOTimeout`, `fetchConsumerGoneMaxAge`, `fetchConsumerGoneTTL`
  `[НОВЫЙ]`; поле `consumerGone` `[НОВЫЙ]`; `consumerGoneCancel`,
  `noteConsumerGone`, `consumerGoneLocked`, `fetchBackoffMarkText`,
  `fetchBackoffNeutralizedText` `[НОВЫЙ]`; параметр `queuedAt` у
  `noteOutcome`; комментарии блока констант backoff); `pkg/cfprovider/fetch.go`
  (`fetchLanesOnCancel` `[НОВЫЙ]`, регистрация в `startFetchPool` :147-157,
  `noteFetchOutcome` :451-458 передаёт `job.QueuedAt`).
- Тесты: `pkg/cfprovider/fetch_lanes_antihang_test.go` — 15 новых тестов (13 — по дизайну, 2 — по ревью)
  рядом с тестами backoff (предикат, тексты записей, наблюдатель, регистрация
  при старте пула, нейтрализация и её контроли); `pkg/cfapi/dispatcher_cancel_test.go`
  — `TestDispatcherFetchCancelObserver` (с конкурентным подтестом) и
  `TestContainFetchCancel` `[НОВЫЙ ТЕСТ]`; `pkg/cfprovider/fetch_lanes_test.go` — по ревью помощник
  `(*fakeLaneClock).set` (запись времени фиктивных часов под `l.mu`; заменены четыре строки
  присваивания в существующих тестах). Ожидания существующих тестов не меняются.
- Документация: один пункт в `docs/en/deployment/agio-drive-antivirus-exclusion.md`
  (раздел Limits) — условие распознавания и его граница.
- Стенд (Windows 26300): W5ka — гейт приёмки; регрессии — W5k, pinmix (G-R7),
  S11, полный S12. Серверный сценарий 17.12 (permanently зависшие meta-Read)
  на стенде невоспроизводим — покрытие юнит-тестом-контролем.
- Персистентного состояния изменение не имеет; каталог состояния, journal'ы,
  argv, маркеры `[progress]`, `pkg/meta`, `pkg/fs`, gRPC-контракты — без
  изменений. В legacy FIFO (полосы выключены) поведение прежнее: наблюдатель
  не регистрируется.
