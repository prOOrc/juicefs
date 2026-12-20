# Design: fix-cfapi-write-cold-placeholder

## Architectural Context

Линия d063b628 (fast-forward: влиты `fix-cfapi-dehydrate-lazy-open` и
`fix-cfapi-av-scan-stall`; код детектора AV-stall в дереве, его дельта спек не
архивирована; итерация 2 детектора — в worktree `fix-cfapi-followups`).
Действующие компоненты (проверено по коду worktree):

- `pkg/cfapi/callbacks.go` — thunk FETCH_DATA `fetchDataCallback` (:287-310)
  копирует в задание `FetchDataJob` (:66-96) ключи, `FileID`, `Flags`,
  `Required/Optional`-диапазоны, `PriorityHint`, `Path`, `FileKey`,
  `FileIdentity`, `QueuedAt`. `CF_CALLBACK_INFO` (`structs.go:148-173`) несёт
  `FileSize` (:162) — в задание **не копируется**.
- `pkg/cfprovider/fetch.go` — `serveFetchJob` (:484-871): отказ по метке
  «битый» (:558), lookup сессии (:567), кандидат детектора AV-stall (:574),
  сессия-на-лету (:585-587), widening → RESTART (:588-631), обслуживание
  `fetchOrRead` (:634; гвард агрегатора `sess == nil && len < windowBytes`,
  :1047-1048), монолит `readFetch` (:1111), порции `readFetchPortioned`
  (:1283), один ответ `TransferData` (:727), `finish()` (:801), наблюдение
  детектора AV-stall `noteAVScan` (:808-810), FETCH-проба (:845-863). Пул
  `startFetchPool` (:122-188). `onTheFlyPathOf` (:938) — путь плейсхолдера без
  meta-I/O. Строка трассировки задания (:537).
- `pkg/cfprovider/avstall.go` — детектор AV-stall: `avScanClassify` (:114-125,
  гвард инициатора :120), `avScanCandidateOf` (:180-190), `avScanProbeSize`
  (:201-216), `noteAVScan` (:223-282), `avScanStallText` (:347-350).
- `pkg/cfprovider/hydration.go` — `osStore.Hydrate` (:365-421): размер (Lstat),
  STANDARD-запрос, no-op для гидратированного, сессия widening'а ДО вызовов,
  `splitRanges`, параллельные `CfHydratePlaceholder`, снятие сессии, сводка
  `HYDRATE_SUMMARY`; `defaultHydrateRange` (:504) — хендл от
  `CfOpenFileWithOplock`; реестр `hydrationRegistry` (`lookup` :276).
- `pkg/cfprovider/placeholders.go` — `placeholderStore` (:75-143): `Hydrate`
  (:102), `StandardInfoOf` (:138; реализация osStore :569), `RestartHydration`,
  `TransferData`; `osStore` (:434-441) с хуками подмены.
- `pkg/cfprovider/provider.go` — `Provider` (:86), `clock ingestClock`
  (:198; интерфейс `ingest.go:413-416`, таймер `Fired/Stop/Reset`,
  `ingest.go:392-396`), `avScan` (:280), `ownConnKey` (:413; ставится в
  `Start` :805 после `Connect` :791-796), сборка `osStore` (:438), `Start`
  (:765), `Stop` (:868) с потолком `awaitWorkers` (:958).
- `pkg/cfprovider/fetch_diagnostics.go` — `fetchInitiatorOf` (:97-105),
  `fetchJobText`, `logFetchJob`.
- `cmd/clouddrive.go` — `cloudDriveRegister`: модификатор `StreamingAllowed`
  ставится при Progressive (:602-605).
- Spike-сборка (закрыта): worktree `exp/whole-file-spike`,
  `pkg/cfprovider/wholefile_spike.go` — прототип V2 (`wholeFileRequirement`
  :117-121, постановка :140-156, задача :171-192, наблюдение :207-232) и
  вставка в `serveFetchJob` после `finish()` (fetch.go:823-826). Переключатель
  env и записи `SPIKE_WF` — только в ней, в линию не переносятся.
- Невлитые дельты линии: `add-fetch-aggregator`, `add-fetch-priority-lanes`,
  `add-explicit-hydration-high`, `add-fetch-worker-release-antihang`,
  `fix-cfapi-fetch-fail-fast`, `fix-cfapi-av-scan-stall`,
  `fix-cfapi-dehydrate-lazy-open`.

## Root Cause

### Факты → выводы

| Факт (стенд 19.12, Defender исключён) | Вывод |
|---|---|
| B: монолит 4 МиБ отвечен успешно (`status=0x0 hresult=0x0`) за < 1.5 с | Ответ движка корректен; форма ответа — не причина |
| B: `alloc=0` всё время висяка | Платформа не записала переданные данные на диск |
| B: между джобой на +1 с и джобой на +123 с нет ни одного колбэка | Платформа ждёт 2 × 60 с состояния, которого успешный ответ не создал |
| E3 (0.2) = (a): `clouddrive hydrate PATH` на +8 с висяка → exit 0 за 560 мс, `alloc` 0 → 4194304, `Flush` редактора завершился через ~0.6 с после гидратации, `Close` 7 мс, правка на месте (0x5A против 0xA1), выгрузка «uploaded … in sync» | Данные на диске — именно то, чего ждёт платформа; явная гидратация освобождает ожидающую запись |
| E5 (0.3): ReadFile целиком холодного 1 МиБ → `alloc` = размер на +297 мс; ranged-чтение 256 КиБ → `alloc` = 262144; mmap (flags 0) 4–64 МиБ → 0.5–5.9 с, `alloc` = размер | Читатели сажают данные сами; неявный ответ сам по себе сохраняется, когда потребитель — чтение через кэш |
| Размерный ряд (0.4): write-open холодных 1 МиБ / 16 МиБ / 128 МиБ → `Flush` 60.6 / 121.1 / 120.9 с, ошибка «The cloud operation was not completed before the time-out period expired», `alloc=0`, правка теряется | Stall не зависит от размера и не лечится порционной доставкой (16 и 128 МиБ идут порциями ≤ P) |
| Новый класс: открытие холодного плейсхолдера с `FILE_FLAG_SEQUENTIAL_SCAN` + `CreateFileMapping` → 120.9 с → ошибка 426 (`ERROR_CLOUD_FILE_ACCESS_DENIED`), `alloc=0`; 3/3 на 16 МиБ; тот же файл с flags 0 / `WRITE_THROUGH` / `RANDOM` → mmap OK ~2 с, `alloc` = размер | Требование без самостоятельной посадки возникает не только у писателя |
| D: явная гидратация (`CfHydratePlaceholder`, колбэки с флагом 0x2) растит `alloc` | Явный путь платформа сохраняет на диск |
| E: модификатор 0x0 (без Streaming) — требование файла целиком завершается полной гидратацией (~12 с) | Без Streaming данные требования сохраняются; дискриминатор — `StreamingAllowed` |
| S1 (0.8): `FILE_FLAG_SEQUENTIAL_SCAN` + ReadFile 64 КиБ → `off=0 len=65536 optional=65536+16711680`, затем `off=65536 len=4096 optional=69632+16707584`, 808 мс, `alloc=0` | Ranged-чтение под sequential-флагом стримится: требования «весь файл» нет, лень сохранена |
| S2 (0.8): `FILE_FLAG_SEQUENTIAL_SCAN` + ReadFile целиком 1 МиБ → `off=0 len=1048576 optional=0+0 flags=0x0`, 226 мс, `alloc=0` | Чтение файла целиком одним запросом — та же форма «весь файл», но стримится без stall; под V2 гидратируется после ответа |
| S3 (0.8): sequential-mmap 16 МиБ + `clouddrive hydrate` на +5 с — гидратация CLI (диапазоны 8 МиБ подряд, отдельный процесс): 8 МиБ сели → `CANCEL_FETCH_DATA flags=0x2`, вторая явная джоба отменена до старта, `[8 МиБ, 4 КиБ)` → `0x8007018e`; `CreateFileMapping` — ошибка 398 на 6.9 с, `hydrate` exit=1 | Отмена — свойство пути CLI (регрессия stale-cancel линии int-d063b628), а не механизма; первоначальный вывод «гидратация не освобождает отображение» снят spike (P2, P3) |
| Форма требования (0.8): write-open `off=0 len=4194304 optional=0+0 flags=0x0`; sequential-mmap `off=0 len=16777216 optional=0+0 flags=0x0`; рабочий mmap (flags 0) — та же форма, но данные сажаются | Триггеры по заданию неразличимы; различие — только в поведении платформы после ответа |
| `initiator=self` во всех строках трассы (0.8) | Подтверждено: детектор AV-stall с гвардом `initiator != "self"` (avstall.go:120) в проде инертен |
| P1 (0.9, spike v3): RESTART_HYDRATION на неявном требовании → `CfExecute: HRESULT 0x8007017C` (`ERROR_CLOUD_FILE_INVALID_REQUEST`, 380), stall остаётся | Платформа не принимает рестарт для гидратации по политике; V3 и v23 отклонены |
| P2 (0.9, spike v2): M-seq 16 МиБ, 3/3 — OK, map 4709 / 5191 / 6290 мс, `alloc` = 16 МиБ; в трассе `off=0 len=16777216 flags=0x0` → ответ → гидратация `result=ok` за 3.1–4.0 с (явный колбэк `off=0 len=16777216 flags=0x2` на том же `transferKey`) → mapping успешно, без `CANCEL` | Внутрипроцессная явная гидратация освобождает sequential-отображение |
| P3 (0.9, spike v2): M-seq 256 МиБ — OK, map 71773 мс = ответ 25.6 с + наблюдение 1 с + гидратация 46.2 с (8 диапазонов по 32 МиБ, `HYDRATE_SUMMARY result=ok`), `alloc` = 256 МиБ | Крупный файл: время равно сумме стриминга ответа и гидратации и меньше платформенного ожидания |
| P4 (0.9, spike v2): W-edit 4 МиБ — open 13 мс, write 3 мс, `Flush` 2535 мс, close 6 мс, `alloc` = 4 МиБ, правка сохранена | Запись вылечена в самом движке |
| P5 (0.9, spike v2): рабочее mmap (flags 0) 16 и 256 МиБ — OK, map 1905 / 25876 мс; задача завершена `skip` на первом замере (`waited=250ms`) в обоих случаях | Ложного пуска гидратации нет; потолок наблюдения 1 с достаточен и для 256 МиБ |
| P6 (0.9, spike v2): W-edit 256 МиБ — `Flush` 78203 мс, правка сохранена, ошибки платформы нет: ответ 28.2 с (чтение всего файла) + наблюдение 1.25 с + гидратация 48.8 с (6 диапазонов по ~44.7 МиБ, один `transferKey`); первый `alloc` — через ~35 с после старта правки | Файл читается дважды — ради ответа и ради гидратации; платформа сажает данные шагами по мере готовности диапазонов. Для больших файлов — follow-up (раздел «Follow-up») |

### Механизм

Класс дефекта — **требование платформы «весь файл» без самостоятельной
посадки данных**. Известны два триггера:

1. **Открытие на запись** дегидрированного плейсхолдера («гидратация перед
   записью»): платформа допускает запись только после того, как данные файла
   окажутся на диске.
2. **Открытие с `FILE_FLAG_SEQUENTIAL_SCAN`** и создание секции.

Оба выражаются неявным FETCH_DATA `[0, FileSize)` (флаг 0, `optional=0+0`). При
`CF_HYDRATION_POLICY_MODIFIER_STREAMING_ALLOWED` (cmd/clouddrive.go:602-605)
ответ на такое требование не превращается в данные на диске: платформа
отдаёт переданные данные внутреннему потребителю, но не сохраняет их в файл.
Условие операции не выполняется, платформа ждёт два периода по 60 с, не выпуская
новых колбэков, затем завершает операцию ошибкой — запись теряется,
`CreateFileMapping` падает с ошибкой 426.

Что при этом отличается у обычных читателей (E5): ReadFile и mmap с флагами 0 /
`WRITE_THROUGH` / `RANDOM` сажают данные сами — переданные данные попадают в
кэш и записываются в файл (`alloc` = размер ещё до возврата из syscall).
Sequential-чтение через ReadFile (S1/S2) идёт стримингом: stall нет, посадки
нет. Stall возникает только у двух потребителей — внутренняя гидратация перед
записью и создание секции после `FILE_FLAG_SEQUENTIAL_SCAN`. Почему платформа
не сажает данные именно у них — не установлено; для дизайна достаточно
наблюдаемого: у этих двух триггеров посадки нет вообще.

Реакция обоих триггеров на явную гидратацию из движка одинакова (P2–P4, P6):
данные на диске освобождают ожидающую операцию — и запись, и создание секции.
Явный колбэк гидратации приходит на том же `transferKey`, что и неявное
требование, и отмены не вызывает.

Отмена в S3 — свойство пути CLI, а не механизма: `clouddrive hydrate` идёт
диапазонами по 8 МиБ подряд из отдельного процесса, закрывая oplock-хендл между
диапазонами (регрессия stale-cancel линии int-d063b628 — отдельный change
`fix-cfapi-stale-cancel`). Внутрипроцессная `osStore.Hydrate` (диапазоны W,
параллельно) на 256 МиБ отработала без единого `CANCEL`.

Цена механизма для больших файлов — двойное чтение (P6): один раз ради ответа
на неявное требование (данные платформа не сажает), второй раз ради явной
гидратации. Для 256 МиБ это 78.2 с вместо ошибки и потери правки; оценка для
крупных файлов и кандидаты устранения — раздел «Follow-up».

Почему случай «AV» оканчивался иначе, чем запись: то, что ранее описано как
«чтение платформа отпускает, а запись — нет», верно только для читателей через
кэш. Sequential-потребитель (антивирус, обработчики свойств и миниатюр Explorer,
индексатор поиска, плееры и NLE открывают файлы именно так) ведёт себя как
требование записи, когда создаёт секцию: его собственная операция висит 120 с и
падает, а открытие «возвращается» лишь потому, что последующее кэшированное
чтение приложения обслуживается ranged-джобами. Само по себе открытие с
`FILE_FLAG_SEQUENTIAL_SCAN` stall не вызывает (S1/S2); чем именно создаётся
требование «весь файл» у сканера — не установлено, в дизайн не зашито.

### Гипотезы: итог

| # | Гипотеза | Статус |
|---|---|---|
| M1 | Стриминг не сохраняет ни одного неявного ответа | Опровергнута в сильной форме (E5: читатели сажают данные сами) |
| M2 | Сохранение зависит от потребителя: чтение через кэш сажает данные, внутренняя гидратация перед записью и создание секции после sequential-флага — нет | Подтверждена в наблюдаемой части (E5, размерный ряд, S1/S2, P2–P6); причина различия путей не установлена |
| M3 | Требование записи отличается от чтения флагом (`Recovery`) или `Optional`-диапазоном | Опровергнута (0.8): форма одинакова у записи, sequential-отображения и рабочего mmap — `off=0`, `len=FileSize`, `optional=0+0`, `flags=0x0` |
| M4 | Форма ответа движка не годится для требования | Опровергнута (16 и 128 МиБ доставляются порциями — тот же stall) |
| M5 | RESTART_HYDRATION переводит требование в сохраняемую гидратацию | Опровергнута (P1): рестарт неявного требования отвергнут платформой, `0x8007017C` |
| M6 | Причина отмены в S3 — конфликт двух выборок на одном `transferKey` либо посадка данных при живом создании секции | Снята: отмена вызвана путём CLI; в движке явный колбэк приходит на том же `transferKey` и отмены нет (P2, P3) |
| M7 | Внутрипроцессная явная гидратация освобождает и запись, и sequential-отображение | Подтверждена (P2–P4, P6) |
| H-seq | AV-stall = sequential-открытие; Defender — лишь самый частый инициатор | Уточнена (0.8): stall вызывает не открытие с `SEQUENTIAL_SCAN`, а создание секции; ReadFile под тем же флагом идёт стримингом |

## Rejected Contours

| Контур | Вердикт | Почему |
|---|---|---|
| Fail-fast отказ на требование «весь файл» | Отвергнут | Пользователь получил бы ошибку чтения; легальные whole-file запросы неотличимы по одному запросу |
| Отключение Streaming (0x0), модификаторы 0x4/0x8, Partial+0 | Отвергнуты | F23: под Defender 0x0 даёт полную гидратацию при каждом открытии; Partial+0 — тот же stall. P2–P6 снимают необходимость |
| Пересоздание плейсхолдера, канал управления serve, `CfDehydratePlaceholder`, удержание oplock-гейта, pin → unpinned, автонастройка Defender | Отвергнуты | Те же premis'ы, что у `fix-cfapi-av-scan-stall` |
| `ConnectFlagRequireProcessInfo` + классификация по образу процесса | Не принимается | Образ процесса не отличает «требование» от «чтение»: запись и sequential-чтение дают одно и то же требование, а один и тот же процесс читает и по кэшу, и последовательно |
| Детектор «файл открыт на запись» | Отвергнут | Требование возникает и у читателя (создание секции) — признак писателя не покрывает класс |
| Фиксированная пауза перед гидратацией | Отвергнута | Либо замедляет писателя (2 с), либо заставляет перечитывать файл за читателя; наблюдение посадки (D6) даёт и то, и другое — подтверждено P5 |
| RESTART_HYDRATION на неявное требование «весь файл» (V3, v23) | Отвергнут платформой | P1: `CfExecute` → `0x8007017C`; рестарт применим только к провайдерам с политикой FULL и переиграл бы тот же колбэк (раздел «Отклонённый вариант V3») |
| Устранение двойного чтения в этом change (кэш долей ответа, параллельный старт гидратации до ответа) | Follow-up | Оба варианта требуют нового кода в пути ответа и стендовых проверок поведения платформы при неотвеченном требовании (раздел «Follow-up»); V2 доказан и без них |
| «V2 для записи, V3 для sequential» как раздельные политики | Невозможно | Форма требования у триггеров одинакова (M3 опровергнута) |

## Architecture Decision

**Реализуется V2 — явная гидратация по требованию «весь файл» после успешного
ответа, для всех неявных требований** (решение оркестратора по исходу spike
0.9). Ответ на задание не меняется; после ответа движок ставит задачу,
исполнитель вне пула FETCH наблюдает посадку данных и, если её нет, вызывает
существующий `osStore.Hydrate`.

Доказано spike-сборкой на базе d063b628: запись 4 МиБ (P4), sequential-отображение
16 и 256 МиБ (P2, P3), запись 256 МиБ (P6), рабочие mmap без ложного пуска
гидратации (P5). Альтернатива V3 отклонена платформой (P1). Формулировка «только
для записи» снята: M-seq вылечен. Верхнего потолка размера нет (D15). Двойное
чтение больших файлов — принятая цена, устранение — follow-up.

## Component Map

| Файл | Тип / функция | Статус | Роль |
|---|---|---|---|
| pkg/cfapi/callbacks.go | поле `FetchDataJob.FileSize`; копирование в `fetchDataCallback` | изменён | Размер файла колбэка в задании |
| pkg/cfprovider/fetch_wholefile.go | `wholeFileFloor`, `wholeFileSettlePoll`, `wholeFileSettleMax`, `wholeFileQueueCap`, `wholeFileWorkers`, `wholeFileTask`, `wholeFileSettleVerdict`, `wholeFileRequirement`, `wholeFileLanding`, `fetchWholeFileText`, `fetchWholeFileDropText`, `Provider.scheduleWholeFileHydration`, `Provider.wholeFileDone`, `Provider.startWholeFileHydrators`, `Provider.wholeFileWorker`, `Provider.wholeFileSettle`, `Provider.wholeFileOnDisk`, `Provider.runWholeFileHydrate` | `[НОВЫЙ]` | Распознавание требования, очередь, исполнители, наблюдение посадки, диагностика |
| pkg/cfprovider/fetch.go | `serveFetchJob`: один вызов `scheduleWholeFileHydration` после `finish()`; `startFetchPool`: запуск исполнителей | изменён | Точки встраивания |
| pkg/cfprovider/provider.go | поля `wholeFileMu sync.Mutex`, `wholeFileInflight map[uint64]struct{}`, `wholeFileCh chan wholeFileTask`; канал в `New` | изменён | Состояние исполнителей |
| pkg/cfprovider/avstall.go, hydration.go, placeholders.go | — | не меняются | `osStore.Hydrate` используется как есть; детектор AV-stall — только точки соприкосновения |
| pkg/cfapi/callbacks_test.go | `TestFetchDataCallbackCopiesFileSize` | `[НОВЫЙ]` | — |
| pkg/cfprovider/fetch_wholefile_test.go | тесты группы 2 | `[НОВЫЙ]` | `// mutate_test_job_number: 50` |

## Execution Flow

### Открытие на запись (холодный файл 4 МиБ)

1. Платформа присылает FETCH_DATA `[0, 4 МиБ)`, флаг 0. Thunk копирует
   `FileSize = 4 МиБ` в задание.
2. `serveFetchJob`: сессии нет (:567), метки «битый» нет, отмены нет.
   Обслуживание прежнее: `fetchOrRead` → `readFetch` → один `TransferData`
   (:727) → `finish()` (:801).
3. **Новый шаг:** `status == StatusSuccess && !term.hrFail && !broken &&
   sess == nil && !job.Cancel.Load() && job.FileID != 0 &&
   wholeFileRequirement(job)` → `scheduleWholeFileHydration`
   (неблокирующе: дедуп по `FileID`, очередь).
4. Исполнитель (горутина вне пула FETCH) наблюдает посадку: замеры
   `OnDiskDataSize` через 250, 500, 750, 1000, 1250 мс — роста нет → на
   пятом замере (накопленное ожидание достигло `wholeFileSettleMax`) вызывает
   `p.store.Hydrate(path)` → `osStore.Hydrate`:
   сессия `[0, S_p)` и `CfHydratePlaceholder` (хендл от `CfOpenFileWithOplock`),
   колбэки с флагом 0x2 обслуживает fetch-пул (HIGH-полоса, widening/порции —
   действующие правила), данные сохраняются на диск.
5. Платформа видит файл гидратированным и допускает запись (P4: `Flush`
   2535 мс). Правка доезжает до close → выгрузка (действующий путь).
6. Одна строка `FETCH_WHOLE_FILE … result=ok waited=… dur=…` (Info).

### Открытие с последовательным доступом (холодный 16 МиБ)

Тот же путь. Требование `[0, 16 МиБ)` доставляется двумя порциями ≤ P, ставится
задача, посадки нет → гидратация. Явный колбэк `off=0 len=16777216 flags=0x2`
приходит на том же `transferKey`, обслуживается fetch-пулом, данные
сохраняются, `CreateFileMapping` завершается — P2: 4.7–6.3 с, 3/3, без
`CANCEL`.

### Крупный файл (256 МиБ и больше)

Время операции = стриминг ответа + наблюдение + гидратация: M-seq 25.6 + 1 +
46.2 = 71.8 с (P3); запись 28.2 + 1.25 + 48.8 = 78.2 с (P6). Оба меньше
платформенного ожидания после ответа. Файл читается дважды.

Триггерная джоба доставляется порциями ≤ P немедленными `TransferData`
(:1283) — каждая порция сбрасывает практический таймаут фильтра. Задача
ставится после **полной** доставки (`status == StatusSuccess`). Файл крупнее
примерно 0.5 ГиБ: гидратация вероятнее всего не укладывается в платформенное
ожидание — первая попытка завершается ошибкой платформы, файл гидратируется,
повторное открытие и запись проходят (гейт W2, оценка — раздел «Follow-up»).

### Читатель (ReadFile целиком с обычными флагами, mmap с обычными флагами)

Требование тоже возникает и задача тоже ставится. Первый замер через 250 мс:
`OnDiskDataSize` равен размеру файла (посадка закончилась) либо подрос (идёт) →
задача завершается без `Hydrate`, Debug-запись `result=skip waited=250ms`.
Второго чтения backend нет. Подтверждено P5: `skip` на первом замере и для 256
МиБ.

### Потоковое чтение файла целиком (S2)

ReadFile целиком под `FILE_FLAG_SEQUENTIAL_SCAN`: ответ стримится, чтение
завершается без задержки (226 мс на 1 МиБ); по истечении `wholeFileSettleMax`
задача гидратирует файл, чтение это не задерживает. Принятая цена (D15, R12).

### Поток требований от читателей

Каждое чтение холодного файла целиком порождает задачу минимум на 250 мс,
поэтому исполнителей 32 (D10), очередь 1024; переполнение — отказ постановки,
ответ джобы не задерживается никогда.

### Отмена

Ожидающая операция закрыта / платформа отменяет явные джобы →
`CANCEL_FETCH_DATA` → воркеры отвечают отменой (действующий путь, сброс
сессии) → `CfHydratePlaceholder` возвращает ошибку → `osStore.Hydrate`
возвращает ошибку → Warn `FETCH_WHOLE_FILE … result=err`, задача снимается с
учёта (`wholeFileDone`). Следующее требование того же файла ставится заново.

### Отказы backend

Явная джоба читает backend с ошибкой → ответ с кодом отказа →
`CfHydratePlaceholder` возвращает ошибку → та же ветка, что и отмена. Метка
«битый» ставится только действующим правилом (доказанное отсутствие объекта,
`markPlaceholderBroken`). Воркеры fetch-пула освобождаются действующими часами
(first-byte/watchdog, abandon); исполнитель не занимает слот воркера.

### Чего поток ответа не делает

На пути ответа — только чтение полей задания, lookup индекса (`idx.Path`) и
неблокирующая постановка в канал. `StandardInfoOf`, `StatOf`, `Hydrate`
вызываются только горутиной исполнителя после `finish()`.

## Key Code Blocks

### pkg/cfapi/callbacks.go — размер файла в задании

```go
	// FileSize — КОПИЯ CF_CALLBACK_INFO.FileSize (change
	// fix-cfapi-write-cold-placeholder): логический размер файла у фильтра на
	// момент колбэка. Признак требования платформы «весь файл» —
	// RequiredLength == FileSize (открытие на запись, создание секции после
	// FILE_FLAG_SEQUENTIAL_SCAN, чтение файла целиком одним запросом).
	// 0 — колбэк размера не нёс или задание создано вне колбэка (тесты):
	// требование не распознаётся.
	FileSize int64
```

```go
	job := &FetchDataJob{
		ConnectionKey:  info.ConnectionKey,
		TransferKey:    info.TransferKey,
		RequestKey:     info.RequestKey,
		FileID:         fileIDOf(info.FileIdentity, info.FileIdentityLength),
		Flags:          p.Flags,
		RequiredOffset: p.RequiredFileOffset,
		RequiredLength: p.RequiredLength,
		OptionalOffset: p.OptionalFileOffset,
		OptionalLength: p.OptionalLength,
		PriorityHint:   info.PriorityHint,
		Path:           utf16ToString(info.NormalizedPath), // только копирование памяти
		FileKey:        info.FileId,                        // ключ сессий явной гидратации
		FileIdentity:   copyFileIdentity(info.FileIdentity, info.FileIdentityLength),
		FileSize:       info.FileSize,                      // требование «весь файл»
	}
```

### pkg/cfprovider/fetch_wholefile.go `[НОВЫЙ]`

```go
const (
	// wholeFileFloor — минимальный FileSize, при котором задание «весь файл»
	// считается требованием платформы. 1 — требование не зависит от размера
	// (стенд 19.12: write-open холодных 1 МиБ / 16 МиБ / 128 МиБ — один и тот
	// же stall; spike: правка 4 МиБ и отображение 16 МиБ вылечены); верхнего
	// потолка нет (design.md D15).
	wholeFileFloor int64 = 1
	// wholeFileSettlePoll — интервал замеров OnDiskDataSize в задаче.
	wholeFileSettlePoll = 250 * time.Millisecond
	// wholeFileSettleMax — потолок ожидания посадки данных читателем: по
	// истечении без посадки задача вызывает Hydrate. Читатели сажают данные
	// сами за десятки–сотни миллисекунд после ответа (стенд 19.12, E5; spike:
	// skip на первом замере даже для рабочего mmap 256 МиБ).
	wholeFileSettleMax = time.Second
	// wholeFileQueueCap — ёмкость очереди задач; переполнение — отказ
	// постановки (ответ джобы не задерживается никогда).
	wholeFileQueueCap = 1024
	// wholeFileWorkers — число горутин-исполнителей вне пула FETCH. Каждое
	// чтение холодного файла целиком порождает задачу не короче
	// wholeFileSettlePoll, а поток таких заданий ограничен только числом
	// воркеров пула FETCH: 32 исполнителя дают не меньше 128 задач/с — выше
	// потока заданий пула при дефолтных четырёх воркерах.
	wholeFileWorkers = 32
)
```

```go
// wholeFileTask — задача явной гидратации файла по требованию «весь файл».
type wholeFileTask struct {
	fileID uint64
	path   string // локальный путь плейсхолдера (NormalizedPath или индекс)
	size   int64
}

// wholeFileSettleVerdict — исход наблюдения посадки данных.
type wholeFileSettleVerdict int

const (
	wholeFileSettleStopped wholeFileSettleVerdict = iota // остановка serve
	wholeFileSettleLanded                                 // данные сажает читатель — Hydrate не нужен
	wholeFileSettlePending                                // посадки нет — нужна Hydrate
)

// wholeFileRequirement — чистый предикат требования «весь файл»: нулевой
// offset, длина равна размеру файла колбэка, размер не ниже порога, колбэк
// не явной гидратации (флаг 0x2 — гидратация уже идёт). Инициатор не участвует:
// все колбэки приходят на подключение движка (fetchInitiatorOf даёт «self»).
func wholeFileRequirement(job *cfapi.FetchDataJob) bool {
	return job.FileSize >= wholeFileFloor && job.RequiredOffset == 0 &&
		job.RequiredLength == job.FileSize &&
		job.Flags&cfapi.CallbackFetchDataFlagExplicitHydration == 0
}

// wholeFileLanding — чистая функция решения по соседним замерам: prevOnDisk
// меньше 0 — замер первый (рост судить не по чему). landed — данные на диске
// целиком либо подрастают (читатель сажает). Частично гидратированный до
// требования файл (после ranged-чтения) подрастанием не считается.
func wholeFileLanding(size, onDisk, prevOnDisk int64) bool {
	return onDisk >= size || (prevOnDisk >= 0 && onDisk > prevOnDisk)
}
```

```go
// scheduleWholeFileHydration — постановка задачи после успешного ответа:
// неблокирующе, не более одной задачи на FileID одновременно. Возврат false —
// задача не поставлена (путь не раскрыт, задача файла уже в работе, очередь
// полна); на ответ джобы не влияет никак. Запись FETCH_WHOLE_FILE на задачу
// одна — по решению исполнителя; здесь — только отказ постановки (Debug).
func (p *Provider) scheduleWholeFileHydration(job *cfapi.FetchDataJob) bool {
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
	select {
	case p.wholeFileCh <- wholeFileTask{fileID: job.FileID, path: path, size: job.FileSize}:
		if p.wholeFileInflight == nil {
			p.wholeFileInflight = make(map[uint64]struct{})
		}
		p.wholeFileInflight[job.FileID] = struct{}{}
		return true
	default:
		logger.Debugf("%s", fetchWholeFileDropText(job.FileID, path, job.FileSize))
		return false
	}
}

// wholeFileDone — снятие задачи с учёта (любой исход): следующее требование
// того же файла ставится заново.
func (p *Provider) wholeFileDone(fileID uint64) {
	p.wholeFileMu.Lock()
	delete(p.wholeFileInflight, fileID)
	p.wholeFileMu.Unlock()
}

// startWholeFileHydrators — горутины-исполнители вне пула FETCH (изоляция:
// воркер FETCH_DATA не вызывает CfHydratePlaceholder). Запускаются вместе с
// пулом гидратации, останавливаются тем же каналом stop, числятся в p.wg.
func (p *Provider) startWholeFileHydrators(ctx context.Context, stop chan struct{}) {
	for i := 0; i < wholeFileWorkers; i++ {
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			p.wholeFileWorker(ctx, stop)
		}()
	}
}

func (p *Provider) wholeFileWorker(ctx context.Context, stop chan struct{}) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case t := <-p.wholeFileCh:
			p.runWholeFileHydrate(ctx, stop, t)
		}
	}
}

// wholeFileSettle — наблюдение посадки данных читателем: замеры OnDiskDataSize
// через wholeFileSettlePoll, не дольше wholeFileSettleMax, на инъектируемых
// часах провайдера. Читатель сажает данные сам — Landed (Hydrate не нужен);
// посадки нет — Pending по истечении потолка либо при отказе STANDARD-запроса;
// Stopped — остановка serve.
func (p *Provider) wholeFileSettle(ctx context.Context, stop chan struct{}, t wholeFileTask) wholeFileSettleVerdict {
	timer := p.clock.NewTimer(wholeFileSettlePoll)
	defer timer.Stop()
	prevOnDisk := int64(-1)
	for waited := time.Duration(0); ; waited += wholeFileSettlePoll {
		select {
		case <-ctx.Done():
			return wholeFileSettleStopped
		case <-stop:
			return wholeFileSettleStopped
		case <-timer.Fired():
		}
		onDisk, ok := p.wholeFileOnDisk(t.path)
		if !ok {
			return wholeFileSettlePending
		}
		if wholeFileLanding(t.size, onDisk, prevOnDisk) {
			return wholeFileSettleLanded
		}
		if waited >= wholeFileSettleMax {
			return wholeFileSettlePending
		}
		prevOnDisk = onDisk
		timer.Reset(wholeFileSettlePoll)
	}
}

// wholeFileOnDisk — OnDiskDataSize плейсхолдера (STANDARD-запрос хранилища);
// false — отказ запроса или не плейсхолдер.
func (p *Provider) wholeFileOnDisk(path string) (int64, bool) {
	info, isPlaceholder, err := p.store.StandardInfoOf(path)
	if err != nil || !isPlaceholder {
		return 0, false
	}
	return info.OnDiskDataSize, true
}

// runWholeFileHydrate — задача: наблюдение посадки, затем явная гидратация
// файла вне пула FETCH существующим примитивом osStore.Hydrate (хендл
// CfOpenFileWithOplock, сессия widening'а, сводка HYDRATE_SUMMARY, no-op для
// гидратированного). Одна строка FETCH_WHOLE_FILE на задачу: result=skip
// (Debug), result=ok (Info), result=err (Warn). Отмена явных джоб и ошибка
// backend — ошибка Hydrate: задача снята с учёта.
func (p *Provider) runWholeFileHydrate(ctx context.Context, stop chan struct{}, t wholeFileTask) {
	defer p.wholeFileDone(t.fileID)
	start := time.Now()
	switch p.wholeFileSettle(ctx, stop, t) {
	case wholeFileSettleStopped:
		return
	case wholeFileSettleLanded:
		logger.Debugf("%s", fetchWholeFileText(t.fileID, t.path, t.size, "skip", time.Since(start), 0, ""))
		return
	}
	waited := time.Since(start)
	hydrateStart := time.Now()
	err := p.store.Hydrate(t.path)
	dur := time.Since(hydrateStart)
	if err != nil {
		logger.Warnf("%s", fetchWholeFileText(t.fileID, t.path, t.size, "err", waited, dur, err.Error()))
		return
	}
	logger.Infof("%s", fetchWholeFileText(t.fileID, t.path, t.size, "ok", waited, dur, ""))
}
```

```go
// fetchWholeFileText — единственная запись FETCH_WHOLE_FILE — одна строка на
// решение задачи, фиксированный порядок ключей. result: skip — данные сажает
// читатель; ok — файл гидратирован движком; err — Hydrate завершился ошибкой
// (дополняется err=). waited — время наблюдения посадки до решения, dur —
// длительность Hydrate (для skip — 0). На запись ссылаются тексты
// FETCH_AV_STALL (change fix-cfapi-av-scan-stall, итерация 2).
func fetchWholeFileText(fileID uint64, path string, size int64, result string, waited, dur time.Duration, errText string) string {
	text := fmt.Sprintf("FETCH_WHOLE_FILE fileID=%d path=%s size=%d result=%s waited=%dms dur=%dms",
		fileID, path, size, result, waited.Milliseconds(), dur.Milliseconds())
	if errText != "" {
		text += " err=" + errText
	}
	return text
}

// fetchWholeFileDropText — задача не поставлена: очередь полна.
func fetchWholeFileDropText(fileID uint64, path string, size int64) string {
	return fmt.Sprintf("FETCH_WHOLE_FILE fileID=%d path=%s size=%d result=drop reason=queue-full", fileID, path, size)
}
```

### pkg/cfprovider/provider.go — состояние

```go
	// Исполнители явной гидратации по требованию «весь файл» (change
	// fix-cfapi-write-cold-placeholder): очередь задач, реестр задач в работе
	// (дедуп по FileID), мьютекс реестра. Канал создаётся в New.
	wholeFileMu       sync.Mutex
	wholeFileInflight map[uint64]struct{}
	wholeFileCh       chan wholeFileTask
```

В `New` (provider.go, рядом с `hydration: hydration`, :438): `wholeFileCh: make(chan wholeFileTask, wholeFileQueueCap)`.

### pkg/cfprovider/fetch.go — встраивание (линия d063b628)

```go
	finish()
	// Требование платформы «весь файл» (change fix-cfapi-write-cold-placeholder):
	// ответ уже передан, задание снято с учёта; ставим задачу явной гидратации
	// файла — вне пути ответа, вне воркера (изоляция пула). Только успешный
	// ответ вне сессии, без метки «битый» и отмены: отказ backend повторять
	// нечем, сессия уже гидратирует, метка отвечает мгновенным отказом раньше;
	// отвергнутый CfExecute (term.hrFail) до фильтра не дошёл — повторное
	// чтение и гидратация были бы впустую (ревью).
	if status == cfapi.StatusSuccess && !term.hrFail && !broken && sess == nil && !job.Cancel.Load() &&
		job.FileID != 0 && wholeFileRequirement(job) {
		p.scheduleWholeFileHydration(job)
	}
```

Место — сразу после `finish()` (:801) и **до** блока детектора AV-stall
(:802-810): постановка не ждёт файлового I/O детектора (`avScanProbeSize`,
запись состояния). Оба блока самостоятельны, порядок между ними на результат
детектора не влияет. Условие совпадает с прототипом spike (fetch.go:823-826 в
`exp/whole-file-spike`) плюс `!term.hrFail` (ревью: при статусе Success, но
отказе CfExecute ответ до фильтра не дошёл — файл не стал бы читаться
платформой, повторное чтение и гидратация были бы впустую).

```go
	// в startFetchPool — после веток полос/FIFO (:182) и до горутины
	// fetchOverflowDrain (:183-187):
	// Исполнители явной гидратации по требованию «весь файл» (change
	// fix-cfapi-write-cold-placeholder) — вне пула FETCH, тот же stop.
	p.startWholeFileHydrators(ctx, stop)
```

## Отклонённый вариант V3 — RESTART_HYDRATION на требование «весь файл»

Идея: на неявное требование отвечать не данными, а
`CF_OPERATION_TYPE_RESTART_HYDRATION`, зарегистрировав сессию `[0, FileSize)`,
чтобы платформа пере-запросила файл явными колбэками и backend читался один
раз. Вариант V3 + V2 (v23) — тот же рестарт с отступлением к явной гидратации.

Доказательство отклонения (spike v3, P1): `CfExecute` вернул `HRESULT
0x8007017C` (`ERROR_CLOUD_FILE_INVALID_REQUEST`, 380), stall остаётся.
Документация SDK (`CF_OPERATION_PARAMETERS`, `RestartHydration`): «This API is
only applicable for sync providers that support FULL hydration policy.
Otherwise … STATUS_CLOUD_FILE_NOT_SUPPORTED» — регистрация движка Progressive
+ `StreamingAllowed` (cmd/clouddrive.go:602-605); и «Pending user IO requests …
will be reprocessed as if they just arrived … new callbacks that look exactly
the same» — даже принятый рестарт дал бы тот же колбэк той же формы.

Следствия:

- смена политики ради рестарта — вне change (модификатор 0x0 даёт полную
  гидратацию при каждом открытии, Non-goal);
- V3 и v23 сняты с рассмотрения полностью;
- действующий widening-рестарт явных сессий (fetch.go:588-631) не затронут:
  ограничение относится к гидратации по политике, а рестарт в сессии
  `CfHydratePlaceholder` платформа принимает (стенд-гейты T8.3).

## Spike whole-file (exp/whole-file-spike) — закрыт

Сборка на базе d063b628 в отдельном worktree; переключатель env и записи
`SPIKE_WF` — только в ней. Ручная сессия `serve --verbose`, Defender исключён;
логи `Temp\jfs-build\serve-spike-v2.log.err` и `serve-spike-v3.log.err`.

| Вариант | Сценарий | Результат |
|---|---|---|
| v3 | неявное требование «весь файл» | RESTART отвергнут: `0x8007017C`; stall остаётся |
| v2 | M-seq 16 МиБ, 3 прогона | OK, map 4709 / 5191 / 6290 мс, `alloc` = 16 МиБ, без `CANCEL` |
| v2 | M-seq 256 МиБ | OK, map 71773 мс (ответ 25.6 с + 1 с + гидратация 46.2 с) |
| v2 | W-edit 4 МиБ | `Flush` 2535 мс, правка сохранена |
| v2 | W-edit 256 МиБ | `Flush` 78203 мс, правка сохранена (ответ 28.2 с + 1.25 с + гидратация 48.8 с) |
| v2 | рабочее mmap (flags 0), 16 и 256 МиБ | OK, 1905 / 25876 мс; задача `skip` на первом замере (250 мс) |
| база (line/int) | M-seq 16 МиБ; W-edit | 120 с → ошибка 426; 60–121 с → ошибка, потеря правки |

v23 не реализовался: v3 был отклонён до его прогона, необходимость отпала.

Итог: V2 — единственный механизм; лечит оба триггера; на рабочих mmap не
пускается (посадка видна уже на первом замере).

Отличия прод-реализации от прототипа спайка (в линию переносится только
поведение): без переключателя env; ограниченная очередь и `wholeFileWorkers`
исполнителей на `p.wg` вместо горутины на задачу; инъектируемые часы
`p.clock` вместо `time.NewTimer`; имя записи `FETCH_WHOLE_FILE` с `result=`
вместо `SPIKE_WF … action=` и ровно одна строка на задачу; предикат — через
именованный `wholeFileFloor`.

## Follow-up: двойное чтение требования «весь файл»

Факт (P6): для записи 256 МиБ ответ на неявное требование потребовал чтения
всего файла (28.2 с), затем явная гидратация прочитала файл повторно (48.8 с).
Платформа сажает данные крупными шагами по мере готовности диапазонов (первый
`alloc` — через ~35 с). Итог 78.2 с — в пределах платформенного ожидания,
правка сохранена. Для M-seq 256 МиБ — 71.8 с (P3).

Оценка для больших файлов: 1 ГиБ — ответ около 113 с + гидратация около 195 с
= около 310 с. Платформенное ожидание после ответа — порядка 120 с (в замере P6
платформа ждала 78 с без ошибки), поэтому первая попытка правки, вероятно,
завершится ошибкой таймаута; файл будет гидратирован, повторная правка
успешна (путь «Крупный файл», гейт W2). До 256 МиБ правка проходит с первого
раза.

Почему не в этом change:

- **Кэш долей ответа** ((а) в запросе оркестратора). Чтобы переиспользовать
  прочитанные доли для явных колбэков гидратации, их нужно держать в памяти в
  объёме размера файла либо подводить в путь ответа FETCH новый источник
  данных, кроме backend. Чтение локального плейсхолдера при pending-FETCH
  блокируется на локе фильтра (инцидент 12.12). Для больших файлов память
  неприемлема, для маленьких выигрыш — секунды.
- **Параллельный старт гидратации до ответа** ((б)). Во всех трассах явный
  колбэк 0x2 приходит на том же `transferKey` только после ответа на неявное
  требование. Поведение платформы, когда гидратация идёт при неотвеченном
  требовании, не измерено: может довести операцию, может отменить. Это новый
  стенд-эксперимент.
- Оба варианта требуют нового кода в пути ответа FETCH и стендовых проверок;
  V2 доказан и без них, стенд закрыт.

Кандидаты follow-up (порог размера — файлы крупнее P = 8 МиБ, где ответ сам по
себе дольше 1 с):

| # | Кандидат | Что проверять |
|---|---|---|
| F1 | Ставить задачу при распознавании требования, до ответа; ответ данными как прежде; гидратация параллельно чтению ответа | Выпускает ли платформа явные колбэки 0x2 на том же `transferKey` при неотвеченном неявном; нет ли отмены (S3-подобной); выигрыш времени (сумма чтений → максимум) |
| F2 | Кэш долей ответа для файлов не больше блока W (32 МиБ): явные колбэки того же файла в коротком окне отвечаются из кэша | Память ≤ W на задачу; корректность данных при изменении файла в окне; выигрыш — одно чтение ≤ 32 МиБ |
| F3 | Если F1 покажет, что платформа доводит операцию по факту гидратации, — неявное требование не читать вовсе: удерживать до завершения гидратации и отвечать тем, что позволит платформа | Исход ожидающей операции; таймауты фильтра; отмены |

Отдельный OpenSpec change — по решению оркестратора (O10).

## Invariants

- **I1 — ответ без изменений.** Для всякой FETCH_DATA-джобы статус, данные,
  число `CfExecute`, бюджеты часов, порядок ответов — те же, что до change;
  RESTART_HYDRATION на требование «весь файл» не выпускается (и отвергается
  платформой — P1).
- **I2 — нет синхронного I/O на пути ответа.** До `finish()` — ни одного
  `StandardInfoOf`, `StatOf`, `Hydrate`, `CfHydratePlaceholder`; постановка
  задачи неблокирующая.
- **I3 — изоляция пула.** Воркеры FETCH_DATA не вызывают `CfHydratePlaceholder`,
  `CfSetPinState`, write-API `pkg/fs`; `Hydrate` и замеры вызывает только
  горутина исполнителя.
- **I4 — одна задача на файл.** По `FileID` не более одной задачи в работе;
  очередь ограничена `wholeFileQueueCap`; переполнение — отказ без задержки
  ответа.
- **I5 — ленивое чтение не затронуто.** Ranged-джобы, сессии, pin-гидрация,
  агрегатор, полосы, backoff и мгновенный отказ по метке работают по
  действующим требованиям; задача ставится только требованием «весь файл», и
  для читателя через кэш она завершается без чтения backend.
- **I6 — диагностика ограничена.** Ровно одна строка `FETCH_WHOLE_FILE` на
  задачу (плюс одна `result=drop` при отказе постановки); путь читателя (частый)
  пишется только на Debug; новых маркеров `[progress]` нет.
- **I7 — нет персистентного состояния.** Журналы, каталог состояния, метки
  «битый», записи backend механизмом не меняются.

## Decisions & Rationale

| # | Решение | Обоснование | Альтернатива, отклонённая |
|---|---|---|---|
| D1 | Явная гидратация файла после ответа, а не изменение ответа | Ответ корректен (B, размерный ряд); данные на диск кладёт явная гидратация (D, E3 = a, P2–P4, P6) | RESTART (M5 — опровергнута, `0x8007017C`); fail-fast (ошибка у пользователя) |
| D2 | Переиспользование `osStore.Hydrate` | Стенд-доказанный примитив (E3, P2–P6, pin/revalidate, `ReadHydrated`): хендл от `CfOpenFileWithOplock`, сессия widening'а, no-op для гидратированного, сводка | Новый код гидратации в fetch-пути |
| D3 | Исполнители вне пула FETCH | «Изоляция пула гидратации»; воркер, блокированный в `CfHydratePlaceholder`, ждал бы собственных ответов | Вызов из воркера — самоблокировка |
| D4 | Триггер — только геометрия задания (`RequiredLength == FileSize`) | Иных сигналов нет: в окне ожидания платформа молчит (B), уведомления об открытии не несут сведений о доступе, инициатор всегда «self» (provider.go:805); требования записи и sequential-чтения неразличимы (0.8) | Процесс-классификация |
| D5 | `wholeFileFloor = 1`, без верхнего потолка размера | Stall одинаков на 1, 16 и 128 МиБ; spike вылечил 4 и 16 МиБ. Потолок отключил бы единственное лечение для больших файлов, где первая попытка и так не укладывается в ожидание, а повторная проходит по факту гидратации | Порог 64 КиБ / 1 МиБ; потолок размера |
| D6 | Вместо фиксированной паузы — наблюдение посадки: до пяти замеров с шагом 250 мс — не дольше 1,25 с, завершение при посадке или росте | Читатели сажают данные сами (E5); P5: рабочий mmap 256 МиБ виден на первом замере; частично гидратированный файл не считается посаженным (нет роста) | Пауза 2 с (замедляет писателя); пауза 500 мс без наблюдения (перечитывает файл за медленного читателя) |
| D7 | Задача ставится только после успешного ответа без отказа CfExecute (`term.hrFail`) | Неудачный ответ (отказ backend, отмена) повторять нечем; отказ уже виден пользователю; отвергнутый CfExecute до фильтра не дошёл — платформа файл не читает, повторное чтение и гидратация были бы впустую (ревью) | Ставить при любом исходе |
| D8 | Без cooldown-карты: дедуп только по задачам в работе | Триггер приходит один раз на попытку операции (B); шторма нет; `Hydrate` гидратированного файла — дешёвый no-op | Cooldown после отказа — повторная попытка в окне ожидания осталась бы без гидратации |
| D9 | Класс — «требование платформы „весь файл“», не «cold-write» и не «AV-stall» | Триггеры и у писателя, и у sequential-читателя; после change отвергнутой джобы нет — пара AV-stall не образуется (Integration Points) | Считать запись событием AV-stall — ложный remedy |
| D10 | 32 исполнителя, очередь 1024 | Каждое чтение холодного файла целиком даёт задачу не короче 250 мс; поток заданий ограничен только числом воркеров пула FETCH; при малом числе исполнителей читатели оттеснили бы задачу писателя | 2 исполнителя (7 задач/с — очередь переполняется при старте приложений) |
| D11 | Путь читателя — Debug | Чтение файла целиком — обычная операция; Info-запись на каждое захлебнула бы журнал | Info на каждую задачу |
| D12 | V2 — единственный механизм для всех неявных требований «весь файл» | Решение оркестратора по исходу spike: оба триггера вылечены (P2–P4, P6); V3 отвергнут платформой (P1) | «V2 только для записи» — снято, M-seq вылечен |
| D13 | W7 — формулировка A с порогом от размера: `T_max(S) = max(10 с, S / R_min)`, `R_min = 1.6 МиБ/с` | Время операции пропорционально размеру (P2, P3, P6). `R_min` — около 45 % измеренной итоговой скорости (256 МиБ: 3.3–3.6 МиБ/с), запас 2.2×. Опорные точки: 16 МиБ — 10 с (измерено 4.7–6.3 с), 64 МиБ — 40 с, 256 МиБ — 160 с (измерено 71.8 и 78.2 с; решение оркестратора — не больше 180 с) | Константа 10 с на все размеры (масштабируется с размером); константа 180 с (лояльна для малых) |
| D14 | Потолок наблюдения посадки — 1,25 с: пять замеров с шагом 250 мс (`wholeFileSettleMax` 1 с — накопленное ожидание от первого замера) | P5: посадка рабочего mmap видна на первом замере (250 мс) даже у 256 МиБ; числа стенда: W-edit 4 МиБ — hydration start ≈ 1,26 с после ответа, 256 МиБ — наблюдение 1,25 с; для записи и sequential-отображения посадки нет вообще | Увеличить потолок (замедляет запись) |
| D15 | Без верхнего потолка размера: потоковое чтение файла целиком (S2) гидратируется | Форма требования та же, что у записи, — неразличима. Такое чтение одним запросом — обычно небольшие файлы; место освобождается дегидратором приложения. Потолок отключил бы лечение для больших файлов | Потолок размера (например, 4 ГиБ) |
| D16 | Одна строка `FETCH_WHOLE_FILE` на решение: `result=skip|ok|err` | Решение оркестратора: на имя записи уже ссылаются тексты `FETCH_AV_STALL` итерации 2; одна строка проще разбирать и считать | Отдельная строка постановки (две на задачу) |

## Integration Points

- **Контракт приложения.** Без изменений: argv, маркеры `[progress]`, коды
  выхода. Новая запись `FETCH_WHOLE_FILE` — только лог serve.
- **`osStore.Hydrate`.** Вызывается из serve ещё одним потоком (кроме
  pin/revalidate/`ReadHydrated`): сессия widening'а в общем реестре, сводка
  `HYDRATE_SUMMARY` — по одной на поток. Тот же примитив, что у CLI «Скачать
  сейчас» (`clouddrive hydrate`); регрессия stale-cancel пути CLI — отдельный
  change `fix-cfapi-stale-cancel`, здесь только ссылка. Внутрипроцессная
  гидратация от неё не зависит: диапазоны W параллельно, отмены нет (P2, P3,
  P6).
- **Fetch-пул.** Явные джобы (флаг 0x2) идут HIGH-полосой, widening/порции —
  действующие правила; backoff файла — по действующим исходам. Явный колбэк
  приходит на том же `transferKey`, что и неявное требование.
- **Детектор AV-stall (`fix-cfapi-av-scan-stall`, итерация 2 — в worktree
  `fix-cfapi-followups`).**
  1. Точки не пересекаются: кандидат строится до обслуживания (:574),
     наблюдение — после `finish()` (:808-810); новая постановка — между ними.
     Оба блока самостоятельны.
  2. Как V2 гасит событие — структурно, без связи детектора с реестром задач.
     Событие — это пара: «монолит отвечен успехом → поздняя джоба того же файла
     отвергнута `0x8007018e` без CANCEL_FETCH_DATA». После ответа V2 сажает
     данные, ожидающая операция платформы завершается, отвергнутой джобы не
     возникает — второй половины пары нет (P2–P4, P6: без `CANCEL` и без
     отказов). Явные джобы гидратации из первой половины исключены двумя
     признаками — флаг explicit и сеанс.
  3. Пара ещё возможна, только когда гидратация не успела или не удалась
     (`FETCH_WHOLE_FILE … result=err`, файл крупнее платформенного ожидания).
     Это честное событие «требование не удовлетворено»; тексты записи —
     задача 9.2 того change (выполнена): `remedy="the engine must hydrate
     whole-file requirements itself (FETCH_WHOLE_FILE in the serve log); if
     the pair persists, add a Defender exclusion for <корень>"`.
- **Выгрузка.** После гидратации правка доезжает до close → `runIngest`
  (действующий путь); регистр needsResize и коммит FETCH-гидрации не участвуют
  (S_p == S_b у холодного плейсхолдера).
- **Стенд.** Defender исключён (условие change `fix-cfapi-av-scan-stall`).

## Stand Gates

Стенд: Windows 26300, движок линии с change, Defender исключён. Пороги —
tasks.md, группа 4. Порог времени для операций, зависящих от размера:

```text
T_max(S) = max(10 с, S / R_min),  R_min = 1.6 МиБ/с
16 МиБ → 10 с;  64 МиБ → 40 с;  128 МиБ → 80 с;  256 МиБ → 160 с
```

| # | Проверка | Порог | Spike |
|---|---|---|---|
| W1 | Правка холодного файла 4 МиБ (Open RW → запись → Flush → Close) | `Flush` ≤ 10 с без ошибки; байт изменён; `alloc` вырос; после Close выгрузка доведена (`hash` backend изменился) | 2535 мс |
| W2 | Правка холодного файла 1 МиБ, 64 МиБ и 256 МиБ | `Flush` ≤ `T_max(S)` без ошибки платформы; если платформенное ожидание истекло — ошибка только таймаута, файл гидратирован (`FETCH_WHOLE_FILE … result=ok`, `HYDRATE_SUMMARY … result=ok`), повторная правка успешна | 256 МиБ — 78203 мс, без ошибки |
| W3 | Ленивое чтение и mmap без регрессии | чтение 64 КиБ холодного 1 ГиБ — ranged-джобы, свободное место тома уменьшилось менее чем на четверть; ReadFile целиком с обычными флагами и mmap с flags 0 — время не хуже базы E5, `FETCH_WHOLE_FILE … result=skip`, ни одной записи `result=ok|err` | mmap 16 и 256 МиБ — `skip` на 250 мс |
| W4 | AV-картина не хуже | при активном Defender открытие не дольше базы (~121 с); ложных `FETCH_AV_STALL` по правке нет | — |
| W5 | Отмена и ошибка backend без зависания | закрытие редактора во время гидратации и отказ чтения backend — Warn `FETCH_WHOLE_FILE … result=err`, воркеры и слоты освобождены, следующая правка работает | — |
| W6 | Нет шторма и занятости | 100 правок холодных файлов — ровно одна строка `FETCH_WHOLE_FILE` на задачу, ни одной `result=drop`; 300 чтений холодных файлов целиком подряд — очередь не переполняется, число горутин и `HandleCount` serve возвращаются к базе | — |
| W7 | Открытие с `FILE_FLAG_SEQUENTIAL_SCAN` + `CreateFileMapping` холодных 16 МиБ (3 прогона), 64 МиБ и 256 МиБ | ≤ `T_max(S)` без ошибки 426, `alloc` = размер, `FETCH_WHOLE_FILE … result=ok`, ни одного `FETCH_CANCEL` по файлу | 16 МиБ — 4709 / 5191 / 6290 мс; 256 МиБ — 71773 мс |
| W8 | Sequential-чтение без отображения (S1, S2) | S1 — ranged-чтение 64 КиБ: ≤ 1 с, `alloc` остаётся 0, ни одной записи `FETCH_WHOLE_FILE`. S2 — ReadFile целиком 1 МиБ: время не хуже базы (226 мс), чтение ответа не ждало; затем файл гидратирован движком (`result=ok`), `alloc` = 1 МиБ | — |
| W9 | Рабочее отображение без ложной гидратации | mmap с flags 0 холодных 16 МиБ и 256 МиБ — время ≤ база + 1 с, `result=skip waited=250ms`, ни одной записи `result=ok|err` | подтверждён |

## Risks

| # | Риск | Митигация |
|---|---|---|
| R1 | Регрессия stale-cancel (путь CLI) затрагивает и serve-путь гидратации файлов из нескольких диапазонов: закрытие хендла диапазона при живом ожидающем отображении | В замерах P2, P3, P6 отмены нет; симптом — `FETCH_CANCEL` и `result=err` на M-seq, ловится W7; исправление — `fix-cfapi-stale-cancel` |
| R2 | Двойное чтение backend для требования без посадки (запись, sequential-отображение, чтение целиком потоком): ответ + гидратация | Принятая цена доказанного фикса; устранение — follow-up (раздел «Follow-up», O10) |
| R3 | Файл крупнее ~0.5 ГиБ: гидратация не укладывается в платформенное ожидание — первая попытка правки или отображения завершается ошибкой | Файл гидратируется, повторная попытка успешна (путь «Крупный файл», W2); оценка времени — раздел «Follow-up» |
| R4 | Долгая гидратация занимает исполнителя (256 МиБ — 49 с): шторм требований от больших файлов задерживает задачу писателя | 32 исполнителя, очередь 1024 (D10); переполнение — отказ без задержки ответа; W6 |
| R5 | Посадка читателя не началась за `wholeFileSettleMax` (нагруженная система) → файл перечитан за читателя | Один раз на файл; P5: даже 256 МиБ видны на первом замере; числа проверяются W3, W6, W9 (O8) |
| R6 | Одновременный рост `OnDiskDataSize` от постороннего читателя принят за посадку и задача писателя завершена | Редко (нужен конкурентный кэшированный читатель того же файла в течение секунды); следующий триггер того же файла поставит задачу заново |
| R7 | `CfHydratePlaceholder` исполнителя зависает (фильтр) | Исполнитель не занимает слот воркера; `Stop` ограничен `stopWait`; зависший вызов прерывается выходом процесса (тот же приём, что `repair`/`hydrate` CLI) |
| R8 | `FETCH_AV_STALL` на паре, вызванной не антивирусом | Тексты записи и снятие гварда — итерация 2 `fix-cfapi-av-scan-stall` (задачи 9.1–9.2 выполнены) |
| R9 | Гидратация больших файлов без проверки свободного места заполняет том | Симптом — `result=err` и `HYDRATE_SUMMARY result=err`; частично гидратированный файл — штатное состояние плейсхолдера; место освобождается дегидратором приложения; восстановление — действующие команды |
| R10 | Файл, прочитанный целиком потоком (S2), гидратируется движком — расход диска и второго чтения | Принято (D15): форма требования неразличима; такие чтения одним запросом — обычно небольшие файлы |

## Rollback

Механизм не имеет персистентного состояния: откат — revert коммита и пересборка.
Файлы, гидратированные за время работы change, остаются гидратированными (это
штатное состояние плейсхолдера, дегидратируется действующими командами).

## Open Questions

- **O1 — политика регистрации.** Закрыт: смена политики не нужна (P2–P6);
  рестарт требует политики FULL (P1).
- **O2 — порог `wholeFileFloor`.** Закрыт: 1, без верхнего потолка (D5, D15).
- **O3 — порядок влития.** Закрыт: линия d063b628 уже содержит
  `fix-cfapi-av-scan-stall`; точки встраивания указаны по текущему дереву.
  Задачи 9.2 и 9.8 итерации 2 того change — после влития этого.
- **O4 — spike.** Закрыт: исходы — раздел «Spike whole-file».
- **O5 — sequential-отображение.** Закрыт: вылечено (P2, P3), формулировка A.
- **O6 — follow-up в `fix-cfapi-av-scan-stall`.** Закрыт: записан и выполняется
  (группа 9 tasks.md того change, worktree `fix-cfapi-followups`).
- **O7 — W8.** Закрыт: S1/S2 не висят; W8 — гейт отсутствия регрессии.
- **O8 — числа наблюдения** (`wholeFileSettlePoll` 250 мс, `wholeFileSettleMax`
  1 с) сняты на незагруженном стенде; подтвердить под нагрузкой в W3/W6/W9.
- **O9 — `fix-cfapi-stale-cancel`.** Затрагивает ли регрессия serve-путь
  гидратации файлов из нескольких диапазонов (R1) — у отдельного архитектора;
  этот change только ссылается.
- **O10 — двойное чтение больших файлов.** Follow-up (раздел «Follow-up»):
  нужен стенд для F1–F3; имя и объём change — решение оркестратора.
