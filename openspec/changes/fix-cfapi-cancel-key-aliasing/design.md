# Design: fix-cfapi-cancel-key-aliasing

## Architectural Context

Линия движка `d063b628` (ветка `feature/fix-cfapi-followups`), порядок влития —
после `fix-cfapi-av-scan-stall` (группа 3: `CfCloseHandle`). Действующие
компоненты (строки — по дереву `d063b628`):

- `pkg/cfapi/dispatcher.go` — `fetchJobKey` (:96-104), `Dispatcher`
  (:112-131; `activeFetch map[fetchJobKey]*FetchDataJob` :125), `OnFetchData`
  (:202-227; запись `d.activeFetch[key] = job` :205, снятие при переполнении
  :215-219), `OnCancelFetchData` (:240-266; запись `CANCEL_FETCH_DATA:` :245,
  точное попадание :247-249, запас «одно активное задание» :250-261),
  `Complete` (:394-401), `ActiveFetch` (:422-426).
- `pkg/cfapi/callbacks.go` — `FetchDataJob` (:66-96), `CancelFetchDataJob`
  (:99-106: `FileOffset`, `Length`), thunk `cancelFetchDataCallback`
  (:313-327; диапазон копируется :320-321).
- `pkg/cfapi/consts.go` — `RequestKeyDefault` (:30), `CallbackCancelFlagIOTimeout`
  / `CallbackCancelFlagIOAborted` (:56-60); `pkg/cfapi/errorclass.go` —
  `ClassifyCancelFlags` (:190-195).
- `pkg/cfapi/operations.go` — `CfCloseHandle` (:286-297), `HydrateRangeByPath`
  (:497-509: открытие :499, `defer CfCloseHandle` :502-504, hydrate :505);
  `pkg/cfapi/cfapi.go` — `CfHydratePlaceholder` (:264).
- `pkg/cfprovider/fetch.go` — `serveFetchJob` (:484-871; `finish` → `Complete`
  :515-525, ответ `TransferData` :727), `readFetch` (:1111; ветка «canceled
  before start» :1114-1120), `fetchLanesOnDrop` (:226-233),
  `fetchOverflowDrain` (:327-351). Код не меняется (правится только
  комментарий заголовка пакета, :25-26).
- `pkg/cfprovider/fetch_lanes.go` — `popReadyLocked` (:493-519): отменённая
  джоба выбрасывается без ответа (:502-509). Не меняется.
- `pkg/cfprovider/hydration.go` — `osStore.Hydrate` (:365-421),
  `hydrateRanges` (:427-446, errgroup), `rangeHydrator` (:497-502),
  `defaultHydrateRange` (:504-516). Не меняется, кроме одной строки коммита 3
  (форма вызова закрытия — раздел «Дефект Integration #2: CfCloseHandle —
  VOID»).
- `pkg/cfprovider/hydrate_cli.go` — `HydrateOps` (:71-81; `Range` :80),
  `RunHydrate` (:120-282), `runHydrateFile` (:291-319; вызов `ops.Range` :303).
- `pkg/cfprovider/inconsistent_cli.go` — `InconsistentOps` (:63-86;
  `HydrateRange` :77-79), `RepairInconsistent` (:140), шаг 7 (:213-227).
- `cmd/clouddrive.go` — `cloudDriveHydrateOps` (:1085-1129; `Range`
  :1126-1129), `cloudDriveInconsistentOps` (:1548; `HydrateRange`
  :1585-1589).

Потребители результата `CfCloseHandle` (коммит 3, строки — по дереву
`9afb487c` = линия `d063b628` + коммиты 1 и 2): `pkg/cfapi/operations.go`
(`CfCloseHandle` :286-297, `SetInSyncStateByPath` :442-444,
`SetPinStateByPath` :479-481, `(*HydrateHandle).Close` :530-537),
`pkg/cfprovider/hydration.go:509-511`, `pkg/cfprovider/hydrate_cli.go:320-324`,
`pkg/cfprovider/inconsistent_cli.go:231-241`, `cmd/clouddrive.go:1408-1413`
(seam `cloudDriveCfCloseHandle`) и :1448-1460 (`Close` гейта); вызов —
`pkg/cfprovider/dehydrate.go:511`. Подробности — раздел «Дефект Integration
#2: CfCloseHandle — VOID».

## Root Cause

| Шаг | Что происходит | Код / факт |
|---|---|---|
| 1 | Ядро выставляет запросы передачи; у всех `RequestKey == 0`, `TransferKey` один на файл | F29 |
| 2 | `OnFetchData` регистрирует каждый запрос в `activeFetch[(TransferKey, 0)]`, затирая предыдущий | dispatcher.go:205 |
| 3 | Джоба диапазона 1 отвечена; `finish` → `Complete` снимает её с учёта | fetch.go:801, dispatcher.go:394-401 |
| 4 | CLI закрывает единственный хендл файла (`CfCloseHandle`) — последнее закрытие; ядро асинхронно шлёт `NOTIFY_FILE_CLOSE_COMPLETION` и `CANCEL_FETCH_DATA(IO_ABORTED)` на уже отвеченный запрос | F30, F33 |
| 5 | CLI уже открыл хендл диапазона 2; ядро выставило запросы 4 КиБ и 8 МиБ; в реестре под `(TransferKey, 0)` — последний из них | F30 |
| 6 | Поздняя отмена находит в реестре чужую джобу и ставит ей `Cancel` | dispatcher.go:247-249 |
| 7а | Джоба взята воркером → «canceled before start» → ответ `0xc000cf1b` → гидратация диапазона 2 сорвана фильтром → парный запрос 4 КиБ отвергнут `0x8007018e` → `hydrate_failed` | fetch.go:1114-1120 |
| 7б | Джоба ещё в полосе → выброшена без ответа → ядро ждёт 60 с → `CANCEL flags=0x1 class=timeout` → `hydrate_failed` за 62,6 с | fetch_lanes.go:502-509, F34 |

Уточнение по измерению G-HYD-0 (2026-12-19, сборка `int2a-bdc9a5f3` = линия
+ коммит 1, CLI с хендлом на диапазон, без `fix-cfapi-write-cold-placeholder`;
строки — по дереву `9afb487c`): шаги 4–6 читаются иначе. Поздняя отмена несёт
не диапазон отвеченного запроса и не «весь файл», а диапазон парного
explicit-запроса 4 КиБ СЛЕДУЮЩЕГО диапазона и адресно попадает в живой запрос
— `match=range` по правилу D2. Подробности и трасса — Open Questions O1.

Ответы на вопросы задачи:

- **Почему CANCEL после завершённого запроса убивает следующий.** Не могильный
  камень (его нет — F31), а слипание ключа: `(TransferKey, RequestKey)` при
  `RequestKey == 0` — один ключ на все запросы передачи, реестр хранит только
  последний. Отмена, пришедшая после ответа, применяет флаг к тому, кто в этот
  момент занимает слот, — к следующему запросу файла.
- **Законно ли ядро шлёт CANCEL при закрытии oplock-хендла.** Да. Платформа
  отменяет запрос в любой момент, в том числе после ответа поставщика
  (`CF_CALLBACK_CANCEL_FLAG_IO_ABORTED` — операция передачи прервана; закрытие
  последнего хендла передачи рвёт её внутренний запрос). Комментарий
  dispatcher.go:238-239 это уже допускал («фильтр может прислать отмену после
  завершения») — на уровне `TransferKey`; коллизия ключа внутри передачи
  осталась. Поставщик обязан позднюю отмену игнорировать.
- **Всегда ли `RequestKey == 0`.** На платформе 26300 во всех трассах — да
  (`CF_REQUEST_KEY_DEFAULT`; сомнение зафиксировано в dispatcher.go:233).
  Различать запросы по ключу нельзя; единственный адрес в колбэке отмены —
  диапазон (`Cancel.FileOffset`/`Length`, F32).
- **Почему контроль и внутрипроцессный путь работают.** Оба не закрывают
  последний хендл файла, пока идут его запросы: контроль не закрывал хендлы
  вообще (утечка, F25), `hydrateRanges` держит F хендлов до конца последнего
  поддиапазона (F33).

## Component Map

| Файл | Тип / функция | Статус | Роль |
|---|---|---|---|
| pkg/cfapi/dispatcher.go | `activeFetch map[TransferKey][]*FetchDataJob`, `activeFetchCount`, `echoes [cancelEchoRing]fetchEcho`, `echoNext`, `now`; `fetchEcho`, `cancelMatch`, `cancelMatch*`, `cancelEchoWindow`, `cancelEchoRing`, `matchCancelFetchData`, `addActiveLocked`, `removeActiveLocked` | `[НОВЫЙ]` | Реестр всех заданий передачи, адресация отмены, эхо-гвард |
| pkg/cfapi/dispatcher.go | `OnFetchData`, `OnCancelFetchData`, `Complete`, `ActiveFetch`; удалён `fetchJobKey` | изменён | Точка применения (i) |
| pkg/cfapi/operations.go | `HydrateHandle`, `OpenHydrateHandle`, `(*HydrateHandle).Range`, `(*HydrateHandle).Close` | `[НОВЫЙ]` | Один защищённый хендл на файл |
| pkg/cfapi/operations.go | `HydrateRangeByPath` | удалён | Единственные потребители переведены на `OpenHydrateHandle` |
| pkg/cfprovider/hydrate_cli.go | `HydrateOps.Open`, `HydrateFile` | `[НОВЫЙ]` | Контракт «открыть файл → диапазоны → закрыть» |
| pkg/cfprovider/hydrate_cli.go | `HydrateOps.Range` | удалён | — |
| pkg/cfprovider/hydrate_cli.go | `runHydrateFile` | изменён | Открытие до цикла диапазонов, `Close` при любом выходе |
| pkg/cfprovider/inconsistent_cli.go | `InconsistentOps.HydrateOpen` | `[НОВЫЙ]` | Тот же контракт для `repair-inconsistent --apply` |
| pkg/cfprovider/inconsistent_cli.go | `InconsistentOps.HydrateRange` | удалён | — |
| pkg/cfprovider/inconsistent_cli.go | `RepairInconsistent`, шаг 7 | изменён | Открытие до цикла, `Close` при любом выходе |
| cmd/clouddrive.go | `cloudDriveHydrateOps.Open`, `cloudDriveInconsistentOps.HydrateOpen` | изменён / `[НОВЫЙ]` | Реальные операции: `cfapi.OpenHydrateHandle` |
| pkg/cfprovider/fetch.go | комментарий заголовка пакета (:25-26: адресация отмены) | изменён (только комментарий) | Описание пакета соответствует новой адресации |
| pkg/cfprovider/fetch.go (код), fetch_lanes.go | — | без изменений | Инварианты I1, I8 |
| pkg/cfapi/operations.go | `CfCloseHandle`, `(*HydrateHandle).Close`, `SetInSyncStateByPath`, `SetPinStateByPath` | изменён (коммит 3) | `CfCloseHandle` без результата — контракт платформы VOID (D12); `_ =` перед вызовами убраны; `Close` всегда nil |
| pkg/cfprovider/hydrate_cli.go | `runHydrateFile`, комментарий `HydrateFile.Close` | изменён (коммит 3) | `defer f.Close()` — ветка «отказ закрытия» (Warn) удалена |
| pkg/cfprovider/inconsistent_cli.go | `RepairInconsistent` (шаг 7, `closeHandle`) | изменён (коммит 3) | То же для `repair-inconsistent --apply` |
| pkg/cfprovider/hydration.go | `defaultHydrateRange` | изменён (коммит 3, одна строка) | Только форма вызова закрытия (`_ =` убрано — требует новая сигнатура); поведение то же |
| cmd/clouddrive.go | `cloudDriveCfCloseHandle`, `(*cloudDriveDehydrateGate).Close` | изменён (коммит 3) | Seam `func(syscall.Handle)` — точка подсчёта вызовов в тестах; `Close` без ветки ошибки |
| cmd/clouddrive_dehydrate_test.go | `TestClouddriveDehydrateGateClosedWithCfCloseHandle` | изменён (коммит 3) | Сценарий «отказ — Warn» заменён сценарием «Закрытие без результата» |

## Decisions & Rationale

| Решение | Почему |
|---|---|
| **D1. Оба фикса: (i) диспетчер и (ii) CLI.** | (i) — причина: поздняя отмена применяется не к тому запросу; лечит класс для всех путей (чтения пользователей, `pin`/`unpin` по пути, serve). (ii) — триггер: убирает закрытие последнего хендла между диапазонами (структура времени жизни хендла та же, что у рабочего параллельного пути) и сокращает открытия/закрытия с N до 1 на файл. Только (ii) оставил бы дефект диспетчера для не-CLI путей; только (i) оставил бы по одной поздней отмене и по одному `NOTIFY_FILE_CLOSE_COMPLETION` на каждый диапазон. |
| **D2. Адрес — равенство диапазона; пересечение адресом не считается.** | Поздняя отмена может нести широкий диапазон (implicit «весь файл» `off=0 len=<size>` есть в трассе S3 — F29). Правило пересечения применило бы такую отмену ко всем активным запросам файла. Легальная отмена ссылается на конкретный запрос и несёт его `RequiredFileOffset`/`RequiredLength` — равенство. Цена: отмена с «чужим» диапазоном игнорируется — задание дочитывается, ответ отвергается фильтром (`0x8007018e`), без подвисаний. |
| **D3. Отмена без диапазона (`Length <= 0`, `RequestKey == 0`) не применяется ни к одному заданию.** | Прежний «запас» — отменить единственное активное задание передачи (dispatcher.go:250-261) — та же догадка, что и в инциденте: «задание существует» не значит «отмена адресована ему». При отсутствии адреса поставщик не угадывает. Цена — как в D2. Факт появления таких отмен в проде — предмет G-HYD-0 (`match=unaddressed` в трассе). |
| **D4. Один колбэк — не более одного флага.** | `CANCEL_FETCH_DATA` приходит на один запрос. При нескольких активных заданиях с равным диапазоном берётся первое зарегистрированное (детерминированно); прежний код в этой ситуации отменял последнее зарегистрированное — столь же произвольно, но теперь остальные задания не задеваются. |
| **D5. Эхо-гвард: окно 10 с, кольцо 256 последних снятых заданий.** | Разные диапазоны различимы сам по себе; одинаковый диапазон у завершённого и у нового задания — только историей ответов. Правило не зависит от порядка доставки колбэков: отмена с диапазоном, равным диапазону задания передачи, снятого с учёта менее 10 с назад, — эхо. Цена: легальная отмена повторного запроса того же диапазона в пределах окна игнорируется. Кольцо ограничивает память; 256 завершений за задержку поздней отмены (миллисекунды по F30) — нагрузка, при которой гвард ещё держит. |
| **D6. Без могильного камня.** | Гонка «CANCEL пришёл раньше FETCH» проигрывается в пользу лишнего чтения (задание обслуживается, ответ отвергается фильтром), а не в пользу ложной отмены следующего запроса. Могильный камень воспроизводил бы инцидент в другой форме. |
| **D7. Непустой `RequestKey` — первый шаг адресации.** | Семантика ключа живьём не подтверждена (dispatcher.go:233), но если платформа его присваивает, уникальное совпадение адресует точнее диапазона. При `RequestKey == 0` шаг не действует. |
| **D8. (ii) — только CLI-пути; `defaultHydrateRange` не меняется.** | Внутрипроцессный путь рабочий (факт стенда: 256 МиБ, `result=ok` за 46 с) и станет основным механизмом `fix-cfapi-write-cold-placeholder`. Параллельные `CfHydratePlaceholder` на общем хендле на стенде не проверялись. |
| **D9. `HydrateRangeByPath` удалён.** | После (ii) потребителей нет. Тексты ошибок сохранены в `OpenHydrateHandle`/`Range` (I7). |
| **D10. `ConnectionKey` в адресации не участвует.** | Как прежде: подключение у процесса одно (dispatcher.go:247 сопоставляет только `TransferKey`). |
| **D11. Два коммита, без флага отката (плюс коммит 3 — D12).** | Коммит 1 — (i) (только pkg/cfapi + его тесты), коммит 2 — (ii). Каждый откатывается revert'ом независимо; флаг конфигурации означал бы вторую ветку поведения в пути отмены. Уточнение по G-HYD-0: самостоятельный откат коммита 2 возвращает хендл на диапазон и дефект `hydrate_failed` (Risks R6, «Откат») — независимо откатывается только коммит 1. Коммит 3 — D12 (дефект Integration #2: `CfCloseHandle` — VOID), pkg/cfapi + pkg/cfprovider + cmd; откатывается revert'ом независимо — возвращает ложный WARN без функционального влияния. |

Отвергнутые контуры:

| Контур | Вердикт | Почему |
|---|---|---|
| Могильный камень отмен по ключу/диапазону | Отвергнут | D6 |
| Пересечение диапазонов как адрес | Отвергнут | D2, трасса S3 |
| Эвристика «игнорировать отмены N мс после ответа» | Отвергнут | Временной порог без адреса: в инциденте отмена приходит в тот же мс, что и следующие запросы |
| Кэш защищённых хендлов в CLI-процессе до выхода | Отвергнут | Воспроизводит утечку F25 |
| Один общий хендл в `hydrateRanges` | Вне change | D8 |
| Ответ `STATUS_CLOUD_FILE_REQUEST_CANCELED` на выброшенные полосой джобы | Вне change | Требование `fetch-priority-lanes` не меняется; после (i) отмена попадает в полосу только по адресу (Open Questions O2) |
| Задержка закрытия хендла («до успокоения») | Отвергнут | Временная эвристика; (ii) убирает закрытие между диапазонами напрямую |
| Читать регистр возврата `CfCloseHandle` как BOOLEAN («0 — отказ») | Отвергнут | Контракт платформы — VOID: значение регистра не определено (V1); `0x1` на стенде (V3) — наблюдение, а не контракт. Ошибка та же с обратным знаком |
| Снизить Warn при закрытии до Debug вместо удаления | Отвергнут | Запись на каждом успешном закрытии — шум; сигнала сбоя у платформы нет (R8) |

## Дефект Integration #2: CfCloseHandle — VOID (коммит 3)

Обнаружен на стенде Windows 26300 (2026-12-19, Integration #2 — сборка линии с
коммитами 1 и 2). Строки — по дереву `9afb487c`. Факты дефекта несут метки
V1–V6 (V — VOID-контракт `CfCloseHandle`); в отчёте о дефекте те же факты —
F1–F5. Метки F здесь не используются, чтобы не смешивать их с фактами proposal
F29–F34.

### Факты

| № | Факт | Код / источник |
|---|---|---|
| V1 | Контракт платформы: `CfCloseHandle` объявлен без результата — `STDAPI_(VOID) CfCloseHandle(_In_ HANDLE FileHandle);`. Значение регистра возврата — не HRESULT | Windows SDK 10.0.26100.0, `Include\10.0.26100.0\um\cfapi.h:786-789` (сверено по файлу SDK) |
| V2 | Обёртка читает регистр возврата как HRESULT: любое ненулевое значение — ошибка | pkg/cfapi/cfapi.go:63 (`procCfCloseHandle`), :77-82 (`hresult(r, call)`); pkg/cfapi/operations.go:286-297 (`CfCloseHandle` возвращает `hresult(r, "CfCloseHandle")`) |
| V3 | На стенде после успешного закрытия защищённого хендла регистр возврата стабильно равен `0x00000001`: каждое успешное закрытие прочитано как отказ | Стенд, Integration #2 |
| V4 | Ложный WARN в stderr CLI на каждом успешном закрытии | `(*HydrateHandle).Close` — pkg/cfapi/operations.go:530-537 (первый потребитель результата для хендла гидратации; появился в коммите 2); `runHydrateFile` — pkg/cfprovider/hydrate_cli.go:320-324: `hydrate-tree <path>: close hydrate handle: CfCloseHandle: HRESULT 0x00000001` (сам `hydrate` exit=0, монопольное открытие сразу после — 4 мс); `Close` гейта дегидратации — cmd/clouddrive.go:1448-1460 (seam `cloudDriveCfCloseHandle` :1408-1413; вызов — pkg/cfprovider/dehydrate.go:511); `closeHandle` шага 7 `RepairInconsistent` — pkg/cfprovider/inconsistent_cli.go:231-241 (в отчёте о дефекте не перечислен — найден по коду; на стенде не наблюдался, следует из кода) |
| V5 | Гейт S7 (`gates-avstall.ps1`, change `fix-cfapi-av-scan-stall`; проверка «S7 no gate-close errors in the serve log / CLI output») — FAIL `errors=2`: оба элемента — stderr CLI (`hydrate` и `dehydrate --WithMeta`), в логе serve таких строк 0. Функциональные части PASS: открытие сразу после `hydrate` — 4 мс (≤ 2 с); после `dehydrate` `state=ok`, чтение 64 КиБ — 1037 мс (≤ 2 с) | Стенд, Integration #2 |
| V6 | Прежнюю модель закрепляет тест: подмена seam — `func(syscall.Handle) error`, утверждение «отказ `CfCloseHandle` — Warn с путём цели» | cmd/clouddrive_dehydrate_test.go:105-163 (ветка «отказ» — :139-162) |

Тесты pkg/cfprovider (`hydrate_cli_test.go`, `inconsistent_cli_test.go`,
`hydrate_handle_test.go`) проверок «Warn при ошибке Close» не содержат — только
счётчики открытий/закрытий (`closes`, `hydrateCloses`); старую модель в этом
change несли формулировки задач 3.2–3.3 (tasks.md) и эскизы ниже.

**Причина.** Обёртка приписала `CfCloseHandle` контракт HRESULT (`STDAPI`),
тогда как платформа объявляет его `VOID`. У VOID-вызова регистр возврата
контрактом не определён; на 26300 после успешного закрытия в нём стабильно
`0x1` (V3). Пока результат обёртки отбрасывался (`_ =`), дефект был латентным.
Первым потребителем результата для хендла гидратации стал `(*HydrateHandle).Close`
коммита 2 (`return CfCloseHandle(s.h)`) — с ним каждое успешное закрытие хендла
CLI-гидрации печатает Warn в stderr.

**Уточнение отчёта (по коду).** Ветка Warn гейта дегидратации
(cmd/clouddrive.go:1456-1458) пришла не в коммите 2: она существует с группы 2
change `fix-cfapi-av-scan-stall` — «отказ — Warn с путём цели» (его tasks.md:45-55,
design.md:351 по состоянию на 2026-12-19) — и с тех пор даёт тот же ложный WARN в
stderr `dehydrate`. Формулировка «до коммита 2 результат закрытия нигде не
использовался» верна для хендла гидратации, но не для гейта: элемент
`dehydrate --WithMeta` в S7 (V5) — следствие этой ветки.

### Решение — D12 (D-VOID): `CfCloseHandle` без результата

Обёртка приводится к контракту платформы; все ветки «отказ закрытия» удаляются.
Диагностика утечки дескрипторов (F25 proposal `fix-cfapi-av-scan-stall`, ~3
дескриптора на вызов) не меняется: закрытие по-прежнему обязательно — ровно
один вызов на каждое значение `CfOpenFileWithOplock` (инвариант I9).

| Файл (дерево `9afb487c`) | До | После |
|---|---|---|
| pkg/cfapi/operations.go:294-297 | `func CfCloseHandle(handle syscall.Handle) error` → `hresult(r, "CfCloseHandle")` | `func CfCloseHandle(handle syscall.Handle)`: вызов без чтения результата (образец VOID-обёртки — `CfReleaseTransferKey`, cfapi.go:251-257); комментарий :286-293 дополнить контрактом `STDAPI_(VOID)` |
| pkg/cfapi/operations.go:530-537 | `return CfCloseHandle(s.h)` | `CfCloseHandle(s.h)`; `return nil`. Сигнатура `Close() error` сохраняется — интерфейс `cfprovider.HydrateFile` и фейки тестов не меняются; повторный вызов — no-op, как прежде |
| pkg/cfapi/operations.go:442-444, :479-481 | `_ = CfCloseHandle(h)` | `CfCloseHandle(h)` (иначе не компилируется: у вызова нет результата) |
| pkg/cfprovider/hydration.go:509-511 | `_ = cfapi.CfCloseHandle(h)` | `cfapi.CfCloseHandle(h)` — единственное отличие `defaultHydrateRange` от `d063b628`; поведение то же |
| pkg/cfprovider/hydrate_cli.go:320-324 | `defer` с веткой Warn (`close hydrate handle`) | `defer f.Close()` |
| pkg/cfprovider/inconsistent_cli.go:232-240 | `closeHandle` с веткой Warn (`hydrate close`) | `hf.Close()` без разбора результата; порядок закрытия (до шагов 8–11) тот же |
| cmd/clouddrive.go:1413 | seam `func(syscall.Handle) error` | та же переменная, тип `func(syscall.Handle)` — сохраняется как точка подсчёта вызовов в тестах |
| cmd/clouddrive.go:1452-1460 | `if err := cloudDriveCfCloseHandle(g.h); err != nil { Warn }` | `cloudDriveCfCloseHandle(g.h)`; `g.h = 0` — как прежде; повторный `Close` — no-op |
| cmd/clouddrive_dehydrate_test.go:105-163 | вторая часть: подмена с ошибкой, утверждение Warn | вторая часть: второй гейт — ровно один вызов, `h == 0`, ни одной записи в логе с путём цели (эскиз ниже); импорт `fmt` удалить |

Не меняется: pkg/cfapi/cfapi.go (`procCfCloseHandle` :63 и `hresult` :77-82 —
`hresult` используют остальные обёртки), интерфейс `DehydrateGate.Close()`
(pkg/cfprovider/dehydrate.go:225-236) и вызов `gate.Close()` (:511), тесты
pkg/cfprovider групп 3–4 (фейки `Close() error` возвращают nil — сигнатура та
же).

### Эскизы (коммит 3)

```go
// pkg/cfapi/operations.go
// CfCloseHandle закрывает защищённый хендл, полученный из CfOpenFileWithOplock
// (cfapi.h: ProtectedHandle). Контракт платформы — без результата:
// STDAPI_(VOID) CfCloseHandle(HANDLE) (Windows SDK 10.0.26100.0, cfapi.h:786-789);
// значение регистра возврата не определено и не читается (change
// fix-cfapi-cancel-key-aliasing, design.md D12). Kernel CloseHandle к такому
// значению неприменим — ERROR_INVALID_HANDLE, и «закрытие» им ничего не
// освобождало: незакрытый ProtectedHandle живёт до выхода процесса (стенд
// 19.12.2026, факт F25 proposal fix-cfapi-av-scan-stall — утечка ~3
// дескрипторов ядра на вызов). Обязателен для ВСЕХ значений
// CfOpenFileWithOplock; хендлы windows.CreateFile закрываются
// windows.CloseHandle, как прежде.
func CfCloseHandle(handle syscall.Handle) {
	procCfCloseHandle.Call(uintptr(handle))
}

// Close — закрыть хендл одним CfCloseHandle; повторный вызов — no-op.
// Возвращает nil всегда: у CfCloseHandle нет результата (D12).
func (s *HydrateHandle) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	CfCloseHandle(s.h)
	return nil
}

// SetInSyncStateByPath, SetPinStateByPath — форма закрытия:
	defer func() {
		CfCloseHandle(h)
	}()
```

```go
// pkg/cfprovider/hydration.go — defaultHydrateRange
	defer func() {
		cfapi.CfCloseHandle(h)
	}()

// pkg/cfprovider/hydrate_cli.go — runHydrateFile
	defer f.Close() // одно CfCloseHandle при любом выходе; результат не разбирается (D12)

// pkg/cfprovider/inconsistent_cli.go — RepairInconsistent, шаг 7
	closed := false
	closeHandle := func() {
		if closed {
			return
		}
		closed = true
		hf.Close() // результат не разбирается (D12)
	}
```

```go
// cmd/clouddrive.go
// cloudDriveCfCloseHandle — закрытие защищённого хендла гейта (точка подмены в
// тестах, образец — placeholderQueryCreateFile в pkg/cfapi): тесты фиксируют
// ровно один вызов CfCloseHandle; в проде переменная не переопределяется,
// поведение совпадает с прямым cfapi.CfCloseHandle. Результата нет (D12).
var cloudDriveCfCloseHandle = cfapi.CfCloseHandle // func(syscall.Handle)

// Close — закрыть хендл гейта CfCloseHandle ровно один раз (windows.CloseHandle к
// значению CfOpenFileWithOplock не применяется); у закрытия нет результата,
// повторный вызов — no-op.
func (g *cloudDriveDehydrateGate) Close() {
	if g.h == 0 {
		return
	}
	cloudDriveCfCloseHandle(g.h)
	g.h = 0
}
```

```go
// cmd/clouddrive_dehydrate_test.go — вторая часть теста (первая — без изменений
// по существу: подмена func(syscall.Handle), ровно один вызов, значение хендла,
// g.h == 0, повторный Close без второго вызова)
// У закрытия нет результата: второй гейт закрыт одним вызовом, в логе нет ни
// одной записи с путём цели (прежняя Warn «отказ закрытия» удалена).
hook := &metricsLabelsLogCapture{}
prevHooks, prevLevel := logger.Hooks, logger.Level
logger.AddHook(hook)
logger.SetLevel(logrus.WarnLevel)
t.Cleanup(func() {
	logger.Hooks = prevHooks
	logger.SetLevel(prevLevel)
})
const gateHandle2 syscall.Handle = 0x5678
gate2 := &cloudDriveDehydrateGate{h: gateHandle2, path: `C:\root\target2.bin`}
gate2.Close()
if calls != 2 {
	t.Fatalf("вызовов CfCloseHandle = %d, ожидается 2 (по одному на гейт)", calls)
}
if closed != gateHandle2 {
	t.Fatalf("закрыт хендл %#x, ожидается %#x (значение CfOpenFileWithOplock)", closed, gateHandle2)
}
if gate2.h != 0 {
	t.Fatalf("хендл второго гейта не обнулён: %#x", gate2.h)
}
if hook.contains(`C:\root\target2.bin`) {
	t.Fatalf("Close залогировал запись о закрытии, хотя у CfCloseHandle нет результата: %v", hook.messages)
}
```

Имя теста сохраняется (`TestClouddriveDehydrateGateClosedWithCfCloseHandle`); импорт
`fmt` после правки не используется и удаляется, `logrus` остаётся (уровень
лога). `hook.contains` — `strings.Contains` по сообщению
(cmd/metrics_common_labels_test.go:70-77).

Форма вызовов без разбора результата (`defer f.Close()`, `hf.Close()`) —
прецедент pkg/cfprovider/dehydrate.go:341 (`defer f.Close()` для `*os.File`);
`.golangci.yml` включает пресет `std-error-handling` и `run.tests: false`. Если
LINT вооружится на errcheck — `defer func() { _ = f.Close() }()` и
`_ = hf.Close()`, утверждения те же.

**Откат коммита 3** — независимый revert: возвращает сигнатуру `CfCloseHandle` с
`error` и ложный WARN на каждом успешном закрытии (без функционального
влияния: гидратация exit=0, дегидратация `state=ok` — V4, V5); гейт S7 при этом
снова FAIL `errors=2`.

**Проверки (grep, помимо BUILD/VET/TEST):**

```text
grep -rn "_ = CfCloseHandle\|_ = cfapi.CfCloseHandle\|return CfCloseHandle\|:= CfCloseHandle\|:= cloudDriveCfCloseHandle\|:= cfapi.CfCloseHandle" pkg/ cmd/   # пусто
grep -rn "close hydrate handle\|: hydrate close:\|CfCloseHandle(dehydrate gate" pkg/ cmd/                                                       # пусто
```

## Execution Flow

A. CLI `clouddrive hydrate`, файл 64 МиБ, после (i) + (ii):

1. `runHydrateFile`: проверка `ctx` → `ops.Open(path)` → `OpenHydrateHandle`
   (одно `CfOpenFileWithOplock`).
2. На каждый диапазон 8 МиБ — `Range` → `CfHydratePlaceholder` на том же
   хендле; ядро выставляет FETCH_DATA (`explicit=1`), serve отвечает, как
   прежде. Маркеры `progress` — после каждого диапазона.
3. После диапазона 8 — `Close` → одно `CfCloseHandle` (вызов без результата —
   D12). Расчётное ожидание было `CANCEL_FETCH_DATA: … active=0 match=none`.
   Измерено иначе
   (G-HYD-1, 2026-12-19 11:22, 64 МиБ): записи `CANCEL_FETCH_DATA` нет
   вовсе — следующего диапазона нет, его запросы не выставлены, и ядро
   отмену на это закрытие не присылает.

B. Поздняя отмена при живых запросах той же передачи (любой путь), после (i):

1. `cancelFetchDataCallback` → `OnCancelFetchData`.
2. Активные задания передачи: [8 МиБ, 4 КиБ), [8 МиБ, 16 МиБ). Отмена
   (0, 8 МиБ): равного диапазона нет → `match=stale`, флаг не поставлен.
3. Отмена (0, 16 МиБ) — implicit «весь файл»: равного диапазона нет →
   `match=stale`.
4. Отмена (8 МиБ, 8 МиБ) при активном задании с тем же диапазоном, а
   предыдущее задание (8 МиБ, 8 МиБ) снято с учёта 1 мс назад →
   `match=echo`.
5. Легальная отмена читающего процесса (8 МиБ, 4 КиБ) → `match=range`,
   `job.Cancel` у [8 МиБ, 4 КиБ); `readFetch` / `readFetchPortioned`
   отвечают отменой, как прежде (fetch.go:1114-1120, :1290-1295).

   Что показало измерение G-HYD-0 (O1): в реальной трассе поздней отмены
   встретилась только форма п. 5 — отмена (старт следующего диапазона,
   4 КиБ) при активных заданиях [старт, +4 КиБ) и [старт, +8 МиБ) →
   `match=range`. Формы п. 1–3 (диапазон отвеченного запроса, implicit «весь
   файл») в измеренной трассе не встретились; правила для них остаются
   правилами.

C. Внутрипроцессная `osStore.Hydrate` — без изменений: `splitRanges` →
параллельные `defaultHydrateRange` (хендл на поддиапазон), сессии widening,
порционная доставка. Отмены, если приходят, адресуются по B.

## Invariants

- **I1** — ответ фильтру на FETCH_DATA без изменений: код
  `pkg/cfprovider/fetch.go` не правится (правится только комментарий
  заголовка пакета, :25-26); форматы `FETCH_JOB`, `FETCH_CANCEL`,
  `FETCH_CANCEL_REJECTED` и существующие тесты fetch-диагностики — без правки
  ожиданий.
- **I2** — один колбэк CANCEL_FETCH_DATA ставит флаг не более чем одному
  заданию.
- **I3** — отмена не применяется к заданию, зарегистрированному после её
  прихода (могильного камня нет).
- **I4** — `Complete` идемпотентен; запись эха пишется один раз на задание,
  только при фактическом снятии с учёта.
- **I5** — thunk без I/O: `OnFetchData`, `OnCancelFetchData` выполняют только
  работу с памятью и `time.Now()` (как `job.QueuedAt` в dispatcher.go:209).
- **I6** — CLI: на файл ровно один `OpenHydrateHandle` и не более одного
  `Close` на любом выходе; диапазоны строго последовательно и в прежнем
  порядке (требование «hydrate гидрирует файл диапазонами по 8 МиБ»).
- **I7** — тексты ошибок открытия и гидратации диапазона прежние
  (`CfOpenFileWithOplock(%s): %w`, `CfHydratePlaceholder(%s, [%d,%d)): %w`) —
  строки-итоги и журналы команд не меняются.
- **I8** — `osStore.Hydrate`, `hydrateRanges`, `defaultHydrateRange` не
  меняются (уточнение коммита 3: в `defaultHydrateRange` меняется одна строка —
  форма вызова закрытия, `_ =` убрано, поскольку у `CfCloseHandle` больше нет
  результата; поведение то же).
- **I9** — на каждое значение `CfOpenFileWithOplock` приходится ровно один
  вызов `CfCloseHandle` (повторный `Close` — no-op); результат закрытия не
  трактуется: `cfapi.CfCloseHandle` не возвращает значения, веток «отказ
  закрытия» нет.

## pkg/cfapi/dispatcher — реестр и адресация (эскиз)

```go
// fetchEcho — запись кольца эха: задание передачи, снятое с учёта в момент at.
type fetchEcho struct {
	transfer TransferKey
	off, len int64
	at       time.Time
}

// cancelMatch — класс исхода адресации CANCEL_FETCH_DATA (поле match= записи).
type cancelMatch string

const (
	cancelMatchNone        cancelMatch = "none"        // активных заданий передачи нет
	cancelMatchUnaddressed cancelMatch = "unaddressed" // нет ни диапазона, ни RequestKey
	cancelMatchEcho        cancelMatch = "echo"        // диапазон равен диапазону задания, снятого с учёта в пределах окна
	cancelMatchStale       cancelMatch = "stale"       // среди активных заданий нет равного диапазона
	cancelMatchRequestKey  cancelMatch = "request-key" // RequestKey совпал ровно с одним заданием
	cancelMatchRange       cancelMatch = "range"       // равный обязательный диапазон

	cancelEchoWindow = 10 * time.Second // срок, в котором отмена снятого задания — эхо ответа
	cancelEchoRing   = 256              // число последних снятых заданий в кольце эха
)

// Dispatcher (фрагмент): реестр хранит ВСЕ активные задания передачи.
type Dispatcher struct {
	// … очереди …
	mu               sync.Mutex
	activeFetch      map[TransferKey][]*FetchDataJob // в порядке регистрации
	activeFetchCount int
	activePopulation map[TransferKey]*FetchPlaceholdersJob
	echoes           [cancelEchoRing]fetchEcho
	echoNext         int
	now              func() time.Time // default time.Now; тесты подменяют
	// … счётчики …
}

func (d *Dispatcher) addActiveLocked(job *FetchDataJob) {
	d.activeFetch[job.TransferKey] = append(d.activeFetch[job.TransferKey], job)
	d.activeFetchCount++
}

// removeActiveLocked снимает с учёта именно это задание (идентичность указателя);
// false — задания в реестре уже нет.
func (d *Dispatcher) removeActiveLocked(job *FetchDataJob) bool {
	jobs := d.activeFetch[job.TransferKey]
	for i, j := range jobs {
		if j != job {
			continue
		}
		jobs = append(jobs[:i], jobs[i+1:]...)
		if len(jobs) == 0 {
			delete(d.activeFetch, job.TransferKey)
		} else {
			d.activeFetch[job.TransferKey] = jobs
		}
		d.activeFetchCount--
		return true
	}
	return false
}

// matchCancelFetchData — чистая функция адресации: не более одного активного
// задания передачи. candidates — активные задания передачи в порядке
// регистрации, echoes — кольцо эха.
func matchCancelFetchData(candidates []*FetchDataJob, echoes []fetchEcho, job *CancelFetchDataJob, now time.Time) (*FetchDataJob, cancelMatch) {
	if len(candidates) == 0 {
		return nil, cancelMatchNone
	}
	if job.RequestKey != RequestKeyDefault {
		var byKey []*FetchDataJob
		for _, j := range candidates {
			if j.RequestKey == job.RequestKey {
				byKey = append(byKey, j)
			}
		}
		if len(byKey) == 1 {
			return byKey[0], cancelMatchRequestKey
		}
		if len(byKey) > 1 {
			candidates = byKey
		}
	}
	if job.Length <= 0 {
		return nil, cancelMatchUnaddressed
	}
	var hit *FetchDataJob
	for _, j := range candidates {
		if j.RequiredOffset == job.FileOffset && j.RequiredLength == job.Length {
			hit = j // первое зарегистрированное (D4)
			break
		}
	}
	if hit == nil {
		return nil, cancelMatchStale
	}
	for i := range echoes {
		e := &echoes[i]
		if e.transfer == job.TransferKey && e.off == job.FileOffset && e.len == job.Length && now.Sub(e.at) < cancelEchoWindow {
			return nil, cancelMatchEcho
		}
	}
	return hit, cancelMatchRange
}

func (d *Dispatcher) OnCancelFetchData(job *CancelFetchDataJob) error {
	d.mu.Lock()
	active := len(d.activeFetch[job.TransferKey])
	hit, match := matchCancelFetchData(d.activeFetch[job.TransferKey], d.echoes[:], job, d.now())
	if hit != nil {
		hit.Cancel.Store(true)
	}
	d.mu.Unlock()
	d.cancelled.Add(1)
	// Вне mu: форматирование записи не держит реестр (как прежде — до Lock).
	dispatcherLogger.Debugf("CANCEL_FETCH_DATA: transferKey=%d requestKey=%d off=%d len=%d flags=%#x class=%s active=%d match=%s",
		job.TransferKey, job.RequestKey, job.FileOffset, job.Length, job.Flags, ClassifyCancelFlags(job.Flags), active, match)
	return nil
}

func (d *Dispatcher) Complete(job *FetchDataJob) {
	d.mu.Lock()
	if d.removeActiveLocked(job) {
		d.echoes[d.echoNext] = fetchEcho{transfer: job.TransferKey, off: job.RequiredOffset, len: job.RequiredLength, at: d.now()}
		d.echoNext = (d.echoNext + 1) % len(d.echoes)
	}
	d.mu.Unlock()
}

func (d *Dispatcher) ActiveFetch() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.activeFetchCount
}
```

`OnFetchData`: `d.activeFetch[key] = job` → `d.addActiveLocked(job)`; в ветке
переполнения — `d.removeActiveLocked(job)` вместо условного `delete`.
`NewDispatcher`: `activeFetch: make(map[TransferKey][]*FetchDataJob)`,
`now: time.Now`.

## pkg/cfapi/operations.go — HydrateHandle (эскиз)

```go
// HydrateHandle — защищённый хендл файла, открытый на время явной гидратации
// всех его диапазонов (change fix-cfapi-cancel-key-aliasing, design.md D1/D8).
type HydrateHandle struct {
	h      syscall.Handle
	path   string
	closed bool
}

func OpenHydrateHandle(path string) (*HydrateHandle, error) {
	var h syscall.Handle
	if err := CfOpenFileWithOplock(path, OpenFileFlagNone, &h); err != nil {
		return nil, fmt.Errorf("CfOpenFileWithOplock(%s): %w", path, err)
	}
	return &HydrateHandle{h: h, path: path}, nil
}

// Range — CfHydratePlaceholder диапазона [off, off+length) на открытом хендле;
// блокирует до завершения гидратации диапазона.
func (s *HydrateHandle) Range(off, length int64) error {
	if s.closed {
		return fmt.Errorf("CfHydratePlaceholder(%s, [%d,%d)): handle closed", s.path, off, off+length)
	}
	if err := CfHydratePlaceholder(s.h, off, length, HydrateFlagNone, 0); err != nil {
		return fmt.Errorf("CfHydratePlaceholder(%s, [%d,%d)): %w", s.path, off, off+length, err)
	}
	return nil
}

// Close — закрыть хендл одним CfCloseHandle; повторный вызов — no-op.
// Возвращает nil всегда: у CfCloseHandle нет результата (D12, коммит 3).
func (s *HydrateHandle) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	CfCloseHandle(s.h)
	return nil
}
```

`CfCloseHandle` (того же файла, :286-297 по `9afb487c`) — вызов без результата;
эскиз — раздел «Дефект Integration #2: CfCloseHandle — VOID».

## pkg/cfprovider — контракты и точки вызова (эскиз)

```go
// hydrate_cli.go
type HydrateOps interface {
	Lstat(path string) (attrs uint32, size int64, isDir bool, err error)
	OnDisk(path string) (onDisk int64, err error)
	// Open — открыть файл для гидратации всех его диапазонов одним
	// защищённым хендлом (CfOpenFileWithOplock).
	Open(path string) (HydrateFile, error)
}

// HydrateFile — открытый для гидратации файл: диапазоны строго последовательно.
type HydrateFile interface {
	// Range — CfHydratePlaceholder диапазона [off, off+length); блокирует до
	// завершения диапазона.
	Range(off, length int64) error
	// Close — закрыть хендл ровно одним CfCloseHandle; вызывается один раз
	// при любом выходе. Возвращаемая ошибка всегда nil: результат закрытия
	// не трактуется (D12) — вызывающий его не разбирает.
	Close() error
}

func runHydrateFile(ctx context.Context, ops HydrateOps, o *hydrateOut, e hydrateEntry, okCount, failCount *atomic.Int64, lastProgressNs *atomic.Int64) {
	if ctx.Err() != nil {
		return // проверка отмены перед файлом: открытий нет
	}
	f, err := ops.Open(e.path)
	if err != nil {
		failCount.Add(1)
		o.printf("[progress] hydrate-tree: file index=%d state=failed code=hydrate_failed size=%d path=%s\n", e.index, e.size, e.path)
		return
	}
	defer f.Close() // одно CfCloseHandle при любом выходе; результат не разбирается (D12)
	failed, aborted := false, false
	for off := int64(0); off < e.size; off += HydrateChunk {
		if ctx.Err() != nil {
			aborted = true // проверка отмены перед каждым диапазоном
			break
		}
		length := HydrateChunk
		if off+length > e.size {
			length = e.size - off
		}
		if rerr := f.Range(off, length); rerr != nil {
			failed = true
			failCount.Add(1)
			o.printf("[progress] hydrate-tree: file index=%d state=failed code=hydrate_failed size=%d path=%s\n", e.index, e.size, e.path)
			break
		}
		lastProgressNs.Store(time.Now().UnixNano()) // диапазон завершился
		o.printf("[progress] hydrate-tree: progress index=%d done=%d size=%d path=%s\n", e.index, off+length, e.size, e.path)
	}
	if aborted {
		return
	}
	if !failed {
		okCount.Add(1)
		o.printf("[progress] hydrate-tree: file index=%d state=ok size=%d path=%s\n", e.index, e.size, e.path)
	}
}
```

```go
// inconsistent_cli.go — InconsistentOps
// HydrateOpen — открыть файл для гидратации всех диапазонов одним защищённым
// хендлом (как HydrateOps.Open).
HydrateOpen(path string) (HydrateFile, error)

// RepairInconsistent, шаг 7 (вместо цикла ops.HydrateRange). Close — ровно
// один на любом выходе, ДО шагов 8–11: NONE-oplock-хендл гидратации в том же
// процессе сломал бы эксклюзивное CfOpenFileWithOplock гейта дегидратации
// (шаг 10; 0x80070020 — add-cfapi-dehydrate-primitive design.md D2).
hf, err := ops.HydrateOpen(req.Path)
if err != nil {
	logger.Warnf("repair-inconsistent %s: hydrate open: %v", req.Path, err)
	return InconsistentResult{Verb: "error", Code: inconsistentCodeHydrateFailed, Size: size, OnDisk: onDisk, Alloc: alloc, HashVerified: hydrationMeasured(ops, req.Path, size)}
}
closed := false
closeHandle := func() {
	if closed {
		return
	}
	closed = true
	hf.Close() // результат не разбирается (D12): у закрытия нет результата
}
defer closeHandle() // страховка: любой выход после открытия закрывает хендл
for off := int64(0); off < size; off += HydrateChunk {
	length := HydrateChunk
	if rest := size - off; rest < length {
		length = rest
	}
	if err := hf.Range(off, length); err != nil {
		logger.Warnf("repair-inconsistent %s: hydrate [%d,%d): %v", req.Path, off, off+length, err)
		closeHandle()
		return InconsistentResult{Verb: "error", Code: inconsistentCodeHydrateFailed, Size: size, OnDisk: onDisk, Alloc: alloc, HashVerified: hydrationMeasured(ops, req.Path, size)}
	}
}
closeHandle() // после последнего диапазона — до шагов 8–11 (дегидратация)
```

`cmd/clouddrive.go`: `func (o cloudDriveHydrateOps) Open(path string)
(cfprovider.HydrateFile, error)` и `func (o cloudDriveInconsistentOps)
HydrateOpen(path string) (cfprovider.HydrateFile, error)` — вызывают
`cfapi.OpenHydrateHandle`; при ошибке возвращают именно nil-интерфейс
(`h, err := …; if err != nil { return nil, err }; return h, nil` — typed-nil
`(*HydrateHandle)` в интерфейсе был бы != nil).
`*cfapi.HydrateHandle` реализует `cfprovider.HydrateFile`.

Фейки (существующие файлы тестов): `fakeHydrateOps.Range` переносится на
объект `*fakeHydrateOpenFile{ops *fakeHydrateOps, path string}`; журнал
`ranges` («path [off,+len)») без изменений; счётчики `opens`, `closes` и
ошибка открытия `openErr` — отдельными полями, в журнал `record` не пишутся
(существующие проверки порядка вызовов остаются зелёными). То же в
`fakeInconsistentOps`: `HydrateOpen` возвращает файловый объект с прежним
телом `HydrateRange`; записи `hydrate:<path>:[off,end)` без изменений.

## Integration Points

- **cldapi.dll**: `CfOpenFileWithOplock`, `CfHydratePlaceholder`,
  `CfCloseHandle` — существующие биндинги (pkg/cfapi/cfapi.go:52,
  operations.go:273, :294); новые импорты не нужны. С коммитом 3 обёртка
  `CfCloseHandle` — без результата (контракт `STDAPI_(VOID)`, cfapi.h:786-789;
  D12).
- **Закрытие защищённых хендлов** (коммит 3): seam `cloudDriveCfCloseHandle`
  (cmd/clouddrive.go:1413 по `9afb487c`) — `func(syscall.Handle)`, единственный
  потребитель — `TestClouddriveDehydrateGateClosedWithCfCloseHandle`;
  `cfprovider.HydrateFile.Close() error` — сигнатура без изменений, в проде
  всегда nil.
- **Колбэки**: `CF_CALLBACK_PARAMETERS.Cancel` (`FileOffset`, `Length`) —
  чтение уже marshalled значений; layout проверен
  `TestDispatcherMarshalThunks` (dispatcher_test.go:430-445).
- **Лог serve**: `CANCEL_FETCH_DATA: transferKey=%d requestKey=%d off=%d
  len=%d flags=%#x class=%s active=%d match=%s` (Debug) — grep-точка гейтов.
- **`fetchLanesOnDrop`** (fetch.go:226-233), `fetchOverflowDrain`
  (fetch.go:327-351), `finish` (fetch.go:515-525) → `Dispatcher.Complete` —
  сигнатура не меняется.
- **Маркеры приложения**: `[progress] hydrate-tree:` и `[progress]
  repair-inconsistent:` — грамматика без изменений.
- **Тесты**: перехват лога — `logrus.Hook` на `dispatcherLogger`
  (`utils.GetLogger("cfapi")`, dispatcher.go:33; уровень Debug на время
  теста, восстановление в `t.Cleanup`) по образцу
  `pkg/cfprovider/avstall_test.go:229-234`.

## Stand Gates (Windows 26300)

Замена бинарника и рестарт движка — только по объявлению. Все гейты — на
сборке, где и serve, и CLI одной линии.

| Гейт | Условие | Ожидание |
|---|---|---|
| G-HYD-0 | Сборка с задачей 1.1 (диагностика) и (i), CLI с хендлом на диапазон (до (ii)); `clouddrive hydrate` 16 МиБ | Измерено 2026-12-19 (O1): `state=ok`, `alloc` = размер; на каждом стыке диапазонов, кроме последнего, одна `CANCEL_FETCH_DATA: requestKey=0 off=<старт следующего диапазона> len=4096 flags=0x2 class=canceled active=2 match=range` — отмена адресована в парный explicit-запрос 4 КиБ следующего диапазона; `match=stale` / `match=echo` / `match=unaddressed` не наблюдаются. PASS по существу: диагностика несёт диапазон и класс, файл гидрирован. Ожидавшееся `match=stale` и «ни одной `match=range`» сняты. Для файла больше двух диапазонов исход — гонка (R6): контроль 64 МиБ — `hydrate_failed` на 5-м диапазоне |
| G-HYD-1 | (i) + (ii); `clouddrive hydrate` 64 МиБ | **Измерено 2026-12-19 11:22, сборка коммита 2 — PASS:** `state=ok`, `alloc` = 64 МиБ, 10.0 с; за всю гидратацию файла — ни одной записи `CANCEL_FETCH_DATA` (18 строк трассы serve `--verbose`, все — FETCH_DATA и `FETCH_JOB phase=completed`): нет ни `canceled before start`, ни `FETCH_JOB … phase=canceled`. Ожидание `active=0 match=none` на единственном закрытии снято: пока хендл файла не закрывается между диапазонами, ядро отмен не присылает вовсе — в том числе на закрытии после последнего диапазона |
| G-HYD-2 | (i) + (ii); `clouddrive hydrate` 1 ГиБ | то же; `alloc` = размер. **Измерено 2026-12-19 14:34, сборка линии 98a2cbce — PASS:** `state=ok`, `alloc` = 1 ГиБ, 137,0 с; 128 диапазонов — 120 джоб `len=8388608` (`pieces=2`) и 8 пар `4096` + `8384512`, джоба 1,0–1,5 с; за всю гидратацию — ни одной `CANCEL_FETCH_DATA` |
| G-HYD-3 | (i) + (ii); повтор G3a4/a5 — 192 МиБ | `state=ok`, `alloc` = размер, время сопоставимо с контролем (11 с). **Измерено 2026-12-19, сборки коммита 2 (этап B) и линии 98a2cbce (этап C) — PASS по состоянию, критерий времени снят:** `state=ok`, `alloc` = 192 МиБ; свежие файлы — 58,4 с (этап B, 9afb487c), 25,4 с, 30,6 с, 29,1 с (этап C, 14:37–14:43): 3,3–7,6 МиБ/с, скорость задаёт сеть в момент замера. Контроль «11 с» воспроизвести нельзя: дающий его CLI (хендл на диапазон, сборка bdc9a5f3 до (ii)) на том же serve 19.12 в 3 из 3 попыток ответил `hydrate_failed` через 3,2–12,0 с — на каждом стыке диапазонов ядро присылало `CANCEL_FETCH_DATA: … flags=0x2 active=2 match=range` на первый 4 КиБ-запрос следующего диапазона (9, 11 и 3 отмены; одна — `match=stale`), то есть исход F30 на сборке без (ii) детерминирован, а не гонка. Число диапазонов в полёте на файл — 1 (коммит 2, D8); параллельные диапазоны на файл — материал тракта мультиплексирования гидратации, не этого change |
| G-HYD-4 | Внутрипроцессный путь: `osStore.Hydrate` 256 МиБ; pin-revalidate 1 ГиБ | `HYDRATE_SUMMARY … result=ok`, как на стенде до change |
| G-HYD-5 | Легальная отмена: чужой процесс читает холодный крупный файл буферами (1 МиБ) и завершается (kill) ВНУТРИ блокирующего `ReadFile` — пока запрос файла не выполнен. Закрытие хендла между запросами отмены не даёт: 2026-12-19 — закрытие через 2 с, невыполненных запросов нет, `CANCEL` lines=0, события нет (5a/5d PASS, 5b/5c не выполнены) | `CANCEL_FETCH_DATA: … match=range`, помеченная джоба отвечает отменой (`FETCH_JOB … phase=canceled cause=filter-cancel`) либо выбрасывается из полосы без ответа; повторное чтение файла работает; `match=unaddressed` в трассе нет. **Измерено 2026-12-19, сборка коммита 2 — PASS:** читатель убит внутри блокирующего `ReadFile` (файл 16 МиБ) — `CANCEL_FETCH_DATA: requestKey=0 off=16781312 len=16773120 flags=0x0 class=canceled active=1 match=range`; помеченная джоба выброшена из полосы без ответа — записи `FETCH_JOB … phase=canceled` нет; повторное чтение файла целиком OK; `match=unaddressed` нет. Уточнение: `FETCH_JOB … phase=canceled` появляется только если воркер взял джобу до отмены; при выбросе из полосы ответа и записи нет — обе формы верны |
| G-HYD-6 | `clouddrive hydrate --recursive` каталога из ≥ 10 файлов > 8 МиБ | `ok=` = числу файлов; число дескрипторов процесса CLI не растёт с числом диапазонов (не более `Parallel` защищённых хендлов одновременно). **Измерено 2026-12-19 14:25, сборка линии 98a2cbce — PASS 4/4:** прогон A — 6 файлов по 20 МиБ (18 диапазонов), 16 с; прогон B — 12 файлов (36 диапазонов), 32 с; дескрипторы CLI 203–207 в обоих прогонах (2x диапазонов — рост 0); `CANCEL_FETCH_DATA` 0, `FETCH_JOB … phase=canceled` 0, все файлы `hydrated(alloc=size)` |
| S7 (повтор, `gates-avstall.ps1` change `fix-cfapi-av-scan-stall`) | Сборка линии с коммитами 1 и 2 (Integration #2, 2026-12-19): гейт дегидратации — после `state=ok` цели другой процесс открывает её сразу; проверка «S7 no gate-close errors in the serve log / CLI output» | **Измерено 2026-12-19 — FAIL `errors=2`:** оба элемента — stderr CLI (`hydrate`: `hydrate-tree <path>: close hydrate handle: CfCloseHandle: HRESULT 0x00000001`; `dehydrate --WithMeta`: Warn закрытия гейта); в логе serve таких строк 0. Функциональные части PASS: открытие сразу после `hydrate` — 4 мс (≤ 2 с), `hydrate` exit=0; после `dehydrate` `state=ok`, чтение 64 КиБ — 1037 мс (≤ 2 с). Причина — V2/V3, решение D12. **Ожидание на сборке коммита 3:** PASS, `errors=0` — ни в логе serve, ни в stderr CLI (`hydrate`, `dehydrate --WithMeta`) нет записей о закрытии; функциональные части — как в Integration #2. Тот же ложный WARN в `repair-inconsistent --apply` (pkg/cfprovider/inconsistent_cli.go:237-239) следует из кода и снимается тем же коммитом; отдельным гейтом не проверялся. **Повторено 2026-12-19 23:03 (Integration #2, часть 3; app-режим, сборка линии 2c26169c с коммитом 3) — PASS 8/0, `errors=0`:** ни в stderr CLI (`hydrate`, `dehydrate --WithMeta`), ни в логе движка нет записей о закрытии; функциональные части — открытие сразу после `hydrate` 3 мс, после `dehydrate` `state=ok`, чтение 64 КиБ 705 мс |

## Risks

- **R1** — отмена приходит без диапазона (`Length <= 0`): по D3 игнорируется;
  легальная отмена не остановит чтение — задание дочитается, ответ отвергнётся
  фильтром. Обнаруживается по `match=unaddressed` (G-HYD-0, G-HYD-5). При
  появлении — эскалация (Open Questions O1).
- **R2** — повторный запрос того же диапазона в пределах 10 с после ответа:
  его легальная отмена игнорируется (D5). Цена — одно лишнее чтение.
- **R3** — несколько активных заданий с равными диапазонами: флаг получает
  первое зарегистрированное (D4); при отмене «чужого» из них одно чтение
  завершится отменой. Прежний код в этой ситуации отменял последнее
  зарегистрированное — класс тот же, масштаб меньше.
- **R4** — (ii): защищённый хендл держится всю гидратацию файла (до минут на
  1 ГиБ). Внутри доказанного интервала: контроль держал хендлы до выхода
  процесса, `hydrateRanges` — до конца последнего поддиапазона.
- **R5** — гонка «CANCEL раньше FETCH»: отмена теряется, ответ отвергается
  фильтром (D6). Подвисаний нет: фильтр уже не ждёт ответа.
- **R6** — поздняя отмена на закрытие защищённого хендла остаётся — по одной
  на каждое закрытие между диапазонами (CLI с хендлом на диапазон). Измерено
  (G-HYD-0, O1): она несёт диапазон парного explicit-запроса 4 КиБ
  следующего диапазона и адресно ставит флаг живому запросу (`active=2
  match=range`); различителя с легальной отменой нет, правило D2 применяет
  её верно. Судьба помеченной джобы — гонка: выброшена из полосы до взятия
  воркером — диапазон завершается успешно; взята воркером — `canceled before
  start`, ответ `0xc000cf1b`, `CfHydratePlaceholder` завершён ошибкой,
  `hydrate_failed` (контроль 64 МиБ — на 5-м диапазоне). Следствие: (i) без
  (ii) CLI-гидратация остаётся сломанной. После (ii) закрытие одно — после
  последнего диапазона, когда запросы следующего не выставлены. Измерено
  (G-HYD-1, 2026-12-19 11:22, 64 МиБ, сборка коммита 2): за всю гидратацию
  файла — ни одной записи `CANCEL_FETCH_DATA`; сценарий поздней отмены
  устранён.
- **R7** — коммит 3 меняет сигнатуру `cfapi.CfCloseHandle` и seam
  `cloudDriveCfCloseHandle` на `func(syscall.Handle)`. На закрытие через seam в
  тестах это не влияет: seam сохранён, единственный его потребитель —
  `TestClouddriveDehydrateGateClosedWithCfCloseHandle` (подмена считает вызовы
  и значение хендла); в проде переменная не переопределяется и равна
  `cfapi.CfCloseHandle` — закрывается тем же вызовом cldapi.dll. Фейки
  `HydrateFile.Close() error` в pkg/cfprovider не меняются — счётчики
  открытий/закрытий тестов групп 3–4 остаются зелёными без правки.
- **R8** — у закрытия нет сигнала сбоя: по контракту VOID платформа результат
  не сообщает. Если `CfCloseHandle` когда-либо не закроет хендл, это видно
  только ростом числа дескрипторов процесса (диагностика F25: ~3 дескриптора
  на вызов при закрытии kernel `CloseHandle`); гейт G-HYD-6 (число дескрипторов
  CLI не растёт с числом диапазонов) остаётся единственным контролем утечки.

Откат коммита 3 — независимый revert: возвращает сигнатуру `CfCloseHandle` с
`error` и ложный WARN на каждом успешном закрытии (без функционального
влияния); гейт S7 при этом снова FAIL `errors=2`.

Откат: revert коммита 2 возвращает хендл на диапазон; при применённом (i)
гидратация остаётся сломанной — `match=range` на каждом стыке, `hydrate_failed`
по гонке (R6: 16 МиБ — PASS, 64 МиБ — FAIL), поэтому самостоятельно не
применяется. Откат (ii) — только вместе с (i): revert коммитов 1 и 2
возвращает поведение `d063b628`. Revert одного коммита 1 при применённом (ii)
не измерялся.

## Open Questions

- **O1** — закрыт измерением G-HYD-0 (2026-12-19, сборка `int2a-bdc9a5f3`,
  Defender исключён). Какой диапазон несёт поздняя отмена последнего
  закрытия — ни один из трёх ожидавшихся. Отмена несёт диапазон парного
  explicit-запроса 4 КиБ СЛЕДУЮЩЕГО диапазона:
  `CANCEL_FETCH_DATA: requestKey=0 off=<старт следующего диапазона> len=4096
  flags=0x2 class=canceled active=2 match=range` (запись —
  pkg/cfapi/dispatcher.go:354 по дереву `9afb487c`).

  Трасса (16 МиБ, 10:59:23.986): `FETCH_JOB fileID=104452 off=0 len=8388608
  … phase=completed bytes=8388608 … respLen=8388608 hresult=0x0` → через ~1 мс
  `CANCEL_FETCH_DATA: requestKey=0 off=8388608 len=4096 flags=0x2
  class=canceled active=2 match=range` → `FETCH_DATA: requestKey=0
  fileID=104452 off=8388608 len=8388608 optional=0+0 flags=0x2`. Оба запроса
  диапазона N+1 (8 МиБ и 4 КиБ) к моменту отмены уже зарегистрированы
  (`active=2`); отмена адресно попадает в запрос 4 КиБ. Тот же вид отмены —
  на каждом стыке контроля 64 МиБ (`off=33554432 len=4096` на стыке
  диапазонов 4→5, `flags=0x2 class=canceled`).

  Почему `range`, а не `stale` / `echo`: кольцо эха держит диапазон
  отвеченного запроса [0, 8 МиБ), он не равен диапазону отмены; среди
  активных заданий есть ровно равный [8 МиБ, 4 КиБ) — правило D2 применяет
  отмену верно (сценарий спеки «Точный диапазон среди пересекающихся
  заданий»). `match=unaddressed` не встретился: различителя с легальной
  отменой нет, лечение — (ii).

  Следствия: (1) прежние R6 («активных заданий нет — `match=none`») и
  ожидание G-HYD-0 (`match=stale`) сняты; (2) коммит 1 один CLI с хендлом на
  диапазон не лечит — контроль 64 МиБ FAIL `hydrate_failed` на 5-м диапазоне
  по гонке, 16 МиБ PASS — удачное разрешение гонки на единственном стыке
  (помеченная джоба выброшена из полосы: `dropped canceled job from high
  lane`); (3) лечение — коммит 2 (один хендл на файл: закрытия между
  диапазонами нет → отмены нет; контроль F33 — ноль CANCEL); (4) поведение
  платформы на единственном закрытии после последнего диапазона (сборка с
  (ii)) измерено G-HYD-1 (2026-12-19 11:22, 64 МиБ): ни одной записи
  `CANCEL_FETCH_DATA` за всю гидратацию — на закрытии после последнего
  диапазона ядро отмен не присылает. Спецификация не меняется: правила
  D2–D5 описывают измеренные трассы; сценарий «Поздняя отмена отвеченного
  запроса» остаётся правилом для формы, которая в этих трассах не
  встретилась.
- **O2** — отвечать ли `STATUS_CLOUD_FILE_REQUEST_CANCELED` на джобы,
  выброшенные полосой (`popReadyLocked`, fetch_lanes.go:502-509): сегодня
  любая отменённая в полосе джоба держит ядро до его таймаута (60 с по F34).
  Требует правки дельты `fetch-priority-lanes`; отдельный change.
- **O3** — переводить ли `hydrateRanges` на один хендл на файл (параллельные
  `CfHydratePlaceholder` на общем хендле не проверялись) — отдельный change
  после `fix-cfapi-write-cold-placeholder`.
- **O4** — порядок доставки колбэков платформой (один поток на подключение
  или нет) документацией не подтверждён; дизайн от порядка не зависит (D5,
  D6), проверка не требуется.
- **O5** — ветка Warn гейта дегидратации (ложная с самого появления — V2/V3)
  существует с группы 2 change `fix-cfapi-av-scan-stall`. Почему проверка S7
  «no gate-close errors in the serve log / CLI output» не падала на сборках до
  Integration #2 — не подтверждено: захватывался ли stderr CLI в тех прогонах,
  неизвестно. На решение D12 не влияет; уточнить по журналам стенда.
