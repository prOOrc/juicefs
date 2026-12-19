# Proposal: fix-cfapi-av-scan-stall

## Why

Стенд 19.12.2026 04:30–05:20 (A/B/A, все проверки живьём) установил причину
дефекта «файлы sync root открываются ~121 с» и «дегидрация через
`CfUpdatePlaceholder(DEHYDRATE)` неэффективна»:

- **F22 — причина: Defender real-time protection на sync root.** С активной
  защитой ЛЮБОЙ плейсхолдер (в том числе холодный серверный) открывается
  120.5–121.3 с при каждом открытии; дегидратированный update-ом из внешнего
  процесса — тоже ~121 с. С путём sync root в `ExclusionPath` открытие 11–12 мс,
  self-recall 0/3 (три способа закрытия гейта и выхода). Механизм по трассе:
  AV-скан при открытии → cldflt требует ВЕСЬ файл (`RequiredLength == FileSize`,
  инициатор — opener, через ~1,5 с) → движок отдаёт < 1,5 с (`status=0x0
  hresult=0x0`) → при `STREAMING_ALLOWED` данные не сохраняются (alloc остаётся
  0) → «гидратация не завершена» → 2 × 60 с таймауты → ranged-запрос
  `off=65536 len=4096` с `0x8007018e` → открытие возвращается. Без Defender ядро
  сразу шлёт ranged-запросы.
- **F23 — модификаторы регистрации не лечат.** `Progressive+0xA` под Defender —
  тот же stall; `Progressive+0x0` (без Streaming) — открыт за 12,2 с, но файл
  полностью гидратирован (для больших файлов неприемлемо). Нежелательная
  комбинация — именно AV × STREAMING.
- **F24 — `CfDehydratePlaceholder` отвергнут окончательно** (легаси-прототип;
  без 0x4 блокируется и падает, с 0xE блокируется > 9 мин, NOTIFY_DEHYDRATE до
  движка не доходит).
- **F25 — `CfOpenFileWithOplock` возвращает ProtectedHandle**, не Win32-хендл:
  `GetHandleInformation` и `CloseHandle` дают ERROR_INVALID_HANDLE сразу после
  открытия. Закрывать — `CfCloseHandle`. Сегодня все защищённые хендлы движка
  «закрываются» kernel `CloseHandle` (no-op с ошибкой) и живут до выхода процесса.
- **F26 — без Defender update-дегидратация работает:** файл остаётся
  дегидрированным (alloc=0), открывается лениво любым чужим процессом,
  self-recall нет.
- **F27 — «зомби» остаются отдельным классом:** 7 записей — остатки прерванных
  гидраций (STANDARD успешен, `OnDiskDataSize=0`, размер выделения равен размеру
  файла либо 64 КиБ/16 МиБ; у здорового дегидратированного плейсхолдера такого
  размера выделение 0).
- **F28 (итерация 2, стенд 19.12.2026 08:10–09:03, Defender исключён) — stall
  не зависит от антивируса.** Открытие холодного файла на запись и создание
  секции после `FILE_FLAG_SEQUENTIAL_SCAN` висят 60–121 с и падают с `alloc=0`;
  ReadFile под тем же флагом идёт стримингом (808 мс и 226 мс). Причина —
  требование платформы «весь файл», не удовлетворённое на диске; антивирус —
  самый частый инициатор того же требования. `initiator=self` во всех строках
  трассы: все колбэки приходят на подключение движка, и детектор с гвардом
  `initiator != "self"` в проде инертен.
- **F29 (итерация 3, Integration #2 этап A, 2026-12-19 10:48–11:01, Defender
  исключён, движок без гидратации требования) — гейт S10 провален 0/5: парного
  сигнала нет.** После успешного монолитного ответа (16 МиБ за 1.68 с)
  платформа не присылает ни второй джобы, ни CANCEL, ни отказа `0x8007018e`:
  потребитель 120.4 с ждёт и получает ошибку 426 при `alloc=0`; на открытии
  холодного файла на запись — 120 с тишины и повтор того же запроса. Детектор
  итерации 2 (пара) в этих условиях слеп. Посадка данных — единственный
  наблюдаемый движком признак того, что требование «весь файл» удовлетворено:
  на движке с гидратацией требования (change `fix-cfapi-write-cold-placeholder`,
  влит в линию) данные сажает сам движок, парная основа не возникает вовсе, и
  отказ самой гидратации (`FETCH_WHOLE_FILE … result=err`) остался бы без
  записи `FETCH_AV_STALL`.
- **F30 (итерация 4, стенд 2026-12-19 16:29–16:31, manual serve, сборка линии
  1.5.0+20261219.6ac4a1ff, Defender исключён, лог verbose) — ложное событие
  основы B на исчезнувшем файле.** Гейт W5k (правка холодного 256 МиБ,
  редактора убивают на 12 с → повторная правка): гидратация требования
  отработала (`HYDRATE_SUMMARY … result=ok` и `FETCH_WHOLE_FILE … result=ok` в
  16:30:30), гейт удалил файл вместе с каталогом в 16:30:33; в 16:31:01 —
  `FETCH_AV_STALL … basis=whole-file-fetch-answered-no-landing elapsed=86s
  on_disk=262840320` и маркер. Событие ровно через 30 с после последней
  explicit-джобы: 28 с отказов замера (`StandardInfoOf` — файла по пути нет)
  классификатор читал как «нет прогресса», `on_disk` — устаревший последний
  успешный замер. Контроль — та же правка без удаления: события нет. Для
  пользователя — ложный «AV stall» в `status` и трее; критерий S11 «нет
  ложных событий при рабочей гидратации» нарушен.
- **F31 (итерация 5, стенд 2026-12-19 18:08–18:12, Integration #2, проба S12p,
  сборка 1.5.0+20261219.6ac4a1ff без итерации 4, Defender исключён, serve
  --verbose) — ложное событие основы C на файле, удалённом во время
  гидратации требования.** Правка холодного 256 МиБ; после ответа монолита
  редактор убит и файл удалён через 0,3 с — во время гидратации задачи «весь
  файл». Движок распространил удаление (`ACK_DELETE status=0x0` в
  18:10:59.018), явные джобы не открыли файл в backend (`errno=2`), гидратация
  завершилась ошибкой `FETCH_WHOLE_FILE … result=err … CfHydratePlaceholder:
  HRESULT 0x80070185` (ERROR_CLOUD_FILE_UNSUCCESSFUL — общий отказ платформы,
  об удалении не говорит); в 18:10:59.071 — `FETCH_AV_STALL … elapsed=1s
  on_disk=0 events=1 files=1 basis=whole-file-hydration-failed` и маркер, хотя
  путь файла к этому моменту уже не существовал. Хук основы C различает
  только отмену гидратации и не проверяет наличие файла наблюдения — то, что
  итерация 4 (D17) дала циклу наблюдения для основы B. Для пользователя —
  ложный «AV stall» в `status` и трее после его же удаления файла.
- **F32 (итерация 6, стенд 2026-12-19 22:34, Integration #2, сессия int2i,
  проба S12p в составе s12, сборка линии с итерацией 5, Defender исключён,
  serve --verbose) — ложное событие основы A на файле, удалённом после
  ответа монолита.** Правка холодного 256 МиБ (FileID 121887); монолит
  отвечен в 22:34:30.550; через 0,84 с редактор закрыт, файл удалён
  (`ACK_DELETE status=0x0` в 22:34:31.854); задача «весь файл» стартовала, её
  явные джобы платформа отвергла — три с `CfExecute: HRESULT 0x8007018e`, две
  с `status=0xc0000034`; `FETCH_WHOLE_FILE … result=err waited=1251ms
  dur=157ms` (`CfHydratePlaceholder: HRESULT 0x80070185`); в 22:34:31.963 —
  `FETCH_AV_STALL … timeout_off=134221824 timeout_len=44736512 elapsed=1s
  on_disk=-1 events=1 files=1 basis=whole-file-fetch-answered-then-request-timeout`
  и маркер, хотя пути файла уже не было. CANCEL_FETCH_DATA до джоб не дошёл,
  Debug-записей подавления нет: хук основы C (итерация 5) к повторной проверке
  записи уже не застал наблюдение — его сняла ветка пары. Ветка основы A в
  `noteAVScan` фиксирует событие сразу, без проверки наличия файла
  наблюдения. Следствие: третья проверка S11 («`status` → none») — FAIL на
  остаточных счётчиках (`AV stall: events=1 files=1
  first=2026-12-19T19:34:31Z`).

Следствия: чинить плейсхолдер или способ дегидратации не нужно — нужно (1)
видеть AV-stall в движке и сообщать remedy, (2) закрыть защищённые хендлы по
документации API, (3) зафиксировать AV-исключение sync root как условие
развёртывания (итерация 2: как рекомендацию, а не как причину stall), (4)
дать админ-команду ремонта «зомби», (5) основать событие детектора также на
посадке данных, а не только на паре джоб (итерация 3), (6) не сообщать о
stall по файлу наблюдения, которого уже нет (итерации 4, 5 и 6). Прежший дизайн
этого change (пересоздание в serve, named-pipe канал) снят premis'ами F22–F26
— таблица «почему отвергнуто» в design.md.

## What Changes

- **Диагностика AV-stall в движке** (`pkg/cfprovider/avstall.go` `[НОВЫЙ]`): детектор
  распознаёт последовательность «FETCH_DATA с `RequiredLength == FileSize` (не
  explicit, вне сеанса явной гидратации; инициатор не учитывается — итерация 2)
  отвечен успешно, затем поздняя джоба того же файла отвергнута фильтром с
  `0x8007018e`». Событие → Warn `FETCH_AV_STALL` с точным текстом remedy
  («the engine must hydrate whole-file requirements itself (FETCH_WHOLE_FILE in
  the serve log); if the events persist, add a Defender exclusion for <root>»),
  не чаще 1 раза в 10 минут; счётчики событий и файлов; маркер
  приложения `[progress] av-stall: events=<N> files=<K> last=<unix>` (INFO, без
  путей); строка `AV stall:` в `clouddrive status`. Легальные whole-file запросы
  (mmap-секции) без таймаута событием не считаются; текст Warn прямо говорит,
  что движок видит только диапазон запроса ядра, и перечисляет известные
  источники пары (итерация 2).
  **Итерация 3 (F29):** у события три основы, названные в `basis=` записи:
  пара (сохранена); «монолитный whole-file запрос отвечен успешно, а посадка
  данных не прогрессирует `AVScanLandGrace` (30 с)» — цикл наблюдения меряет
  `OnDiskDataSize` каждые `AVScanLandPoll` (1 с), прогресс — рост
  `OnDiskDataSize` или успешная explicit-джоба того же файла; «неудачная
  гидратация требования» — `FETCH_WHOLE_FILE … result=err` при живом
  наблюдении (сразу), кроме отмены гидратации потребителем или другим
  процессом. Одно требование платформы — одно событие. Запись без
  отвергнутой джобы несёт `timeout_off=-1 timeout_len=-1`; добавлен ключ
  `on_disk=`; `remedy` оканчивается «if the events persist». Счётчики, маркер,
  `status` и файл состояния не меняются. Для гейта S10 на сборке линии
  (где гидратация требования уже лечит stall) — тег сборки `nowholefile`,
  отключающий только постановку задачи гидратации требования.
  **Итерация 4 (F30):** наблюдение посадки снимается без события, когда
  STANDARD-запрос пути файла отвечает «пути нет» (`fs.ErrNotExist`: файл
  удалён или перемещён); событие «нет посадки» фиксируется только по
  успешному замеру тика решения — отказ замера иного рода наблюдение не
  снимает и события не даёт (сценарий «Замер недоступен» итерации 3
  переписан: прежде — событие с `on_disk=-1`). Две Debug-записи детектора
  (verbose): `av-stall: landing watch dropped, file gone fileID=… err=…` и
  первая на наблюдение `av-stall: landing watch measure failed fileID=…
  err=…`. Формат записи `FETCH_AV_STALL`, счётчики, маркер, `status` и файл
  состояния не меняются.
  **Итерация 5 (F31):** событие «неудачная гидратация требования»
  фиксируется только если файл наблюдения на месте — перед записью хук
  проверяет путь из снимка монолита тем же STANDARD-запросом, что и цикл
  наблюдения (вне мьютекса, с повторной проверкой записи): пути нет либо по
  нему другая запись (обычный файл или плейсхолдер с иной FileIdentity) —
  наблюдение снято без события; проверка не дала определённого ответа (отказ
  доступа, удаление ещё в полёте, истечение потолка) — событие сразу не
  фиксируется, решение остаётся за циклом наблюдения. То же правило «другая
  запись по пути» — в цикле наблюдения. Замер посадки и проверка пути
  получают потолок времени `stateQueryTimeout` (3 с — тот же, что у роутера
  ingest): STANDARD-запрос по записи в pending-delete блокируется в CreateFile.
  Debug-записи (verbose): `av-stall: whole-file hydration failed, event
  suppressed fileID=… reason=path-gone|file-replaced …`, `av-stall:
  whole-file hydration failed, event deferred fileID=… err=…`, `av-stall:
  landing watch dropped, file replaced fileID=…`. Текст истинного события
  `whole-file-hydration-failed`, формат записи, счётчики, маркер, `status` и
  файл состояния не меняются.
  **Итерация 6 (F32):** событие по паре фиксируется не в момент отвергнутой
  джобы, а циклом наблюдения — после проверки тем же STANDARD-запросом, что
  плейсхолдер этого FileID на месте по пути из снимка монолита: файла нет
  либо по пути другая запись — событие подавлено; проверка не дала
  определённого ответа — пара ждёт следующего замера не дольше окна пары.
  Классификация пары не меняется (отвергнутой может быть любая джоба файла,
  включая явную гидратацию). Debug-записи (verbose): `av-stall: request
  timeout pair, event suppressed fileID=… reason=path-gone` либо
  `reason=file-replaced`, `av-stall: request timeout pair, event deferred
  fileID=… err=…`, `av-stall: request timeout pair, event dropped fileID=…
  reason=unconfirmed …`. Текст истинного события, счётчики, маркер, `status`
  и файл состояния не меняются.
- **Защищённые хендлы закрываются `CfCloseHandle`.** Биндинг `cfapi.CfCloseHandle`
  `[НОВЫЙ]`; гейт дегидратации (`cloudDriveDehydrateGate.Close`) и остальные
  места, где значение `CfOpenFileWithOplock` «закрывалось» kernel `CloseHandle`
  (`SetInSyncStateByPath`, `SetPinStateByPath`, `HydrateRangeByPath`,
  `defaultHydrateRange`), переходят на `CfCloseHandle`.
- **Runbook и требование конфигурации:** `docs/en/deployment/
  agio-drive-antivirus-exclusion.md` `[НОВЫЙ]` и требования «Исключение sync root
  из real-time антивируса рекомендуется» и «Stall требования весь файл не
  зависит от антивируса» (итерация 2; до неё — «Ленивая гидратация требует
  исключения sync root из real-time антивируса» как обязательное условие);
  модификатор 0x8 не помогает; отключение Streaming превращает stall в полную
  гидратацию за ~12 с (отклонено).
- **«Зомби»: класс аномалии + админ-команда.** Предикат «рассогласованный
  плейсхолдер» (`IsInconsistentPlaceholder` `[НОВЫЙ]`) и подкоманда `clouddrive
  repair-inconsistent META-URL PATH [--apply] [--keep-hydrated]` `[НОВЫЙ]`:
  по умолчанию только отчёт; с `--apply` — явная гидратация, сверка SHA-256
  диска с `hash` backend, затем дегидратация тем же примитивом; ничего не
  отбрасывается до доказательства.

Не меняется: примитив дегидратации (гейты, update, класс G — по указанию
оркестратора), `RunDehydrate`, контракты `dehydrate`/`hydrate`/`pin`/`repair`,
политика регистрации sync root (`cloudDriveRegister`), serve-пути
update-дегидратации, формат `FETCH_JOB`.

## Non-goals

- НЕ пересоздавать плейсхолдеры через `createEntry` ни из serve, ни из CLI; НЕ
  добавлять IPC/канал управления serve; НЕ вызывать `CfDehydratePlaceholder`,
  `CfRevertPlaceholder`; НЕ удерживать oplock-гейт «до успокоения»; НЕ
  переводить дегидратацию на pin → unpinned.
- НЕ менять модификаторы и политики регистрации (`cloudDriveRegister`,
  cmd/clouddrive.go:581-583); НЕ добавлять 0x4/0x8; НЕ отключать Streaming.
- НЕ менять `Dehydrate`, `dehydratePlaceholder`, класс G, `RunDehydrate`,
  грамматику `[progress] dehydrate-tree:`.
- НЕ менять обработку FETCH_DATA: детектор только наблюдает; ответ фильтру
  (статус, данные, бюджеты watchdog) остаётся прежним; fail-fast ответ на
  «монолитный» FETCH не вводится.
- Итерация 3: детектор НЕ гидрирует файл, НЕ ставит флаг отмены и НЕ трогает
  постановку задачи гидратации требования в сборке без тега `nowholefile`;
  НЕ менять `osStore.Hydrate`, `wholeFileSettle*`, формат и уровень Warn
  записи `FETCH_WHOLE_FILE` в сборке по умолчанию; НЕ менять `pkg/cfapi`
  (предикат отмены гидратации — в `avstall.go`). НЕ вводить переключатель env.
  Тег сборки `nowholefile` — только тест-сборка гейта S10, в релизные сборки
  не входит (решение о сборке — вне change). НЕ менять маркер `av-stall`,
  строку `AV stall:` и формат файла `av-stall.txt`.
- Итерация 4: НЕ менять `pkg/cfapi` (предикат «пути нет» — `avScanPathGone` в
  `avstall.go`, `errors.Is(err, fs.ErrNotExist)`); НЕ разрешать путь файла
  повторно по индексу при исчезновении; НЕ менять блокировки цикла наблюдения,
  константы `AVScanLand*` и основы A и C (окно R17 design.md — проба, не
  правка итерации 4; закрыто итерацией 5); НЕ вводить счётчик отказавших
  тиков (событие B требует замера в самом тике решения).
- Итерация 5: НЕ менять `pkg/cfapi` (правило «файл наблюдения на месте» —
  `avScanClassifyFile` в `avstall.go`, по `InodeIdentity()`); НЕ менять
  гидратацию требования (`osStore.Hydrate`, `runWholeFileHydrate`,
  `wholeFileOnDisk`), ingest и обработку `NOTIFY_FILE_DELETED` (второй сигнал
  об удалении не вводится — остаток R21 design.md); НЕ вводить состояние
  «отложено» с таймером (решение — за циклом наблюдения); НЕ менять текст
  истинного события `whole-file-hydration-failed`, счётчики, маркер,
  `status`, файл состояния, константы `AVScanLand*` и значение
  `stateQueryTimeout` (используется существующий потолок роутера ingest).
- Итерация 6: НЕ менять `pkg/cfapi`, классификатор `avScanClassify` (явные и
  сеансные джобы остаются второй половиной пары), хук C, фазы посадки тика,
  константы `AVScan*`; НЕ выполнять STANDARD-запрос на воркере FETCH
  (инвариант I1); НЕ вводить таймеры или горутины сверх цикла наблюдения;
  НЕ исключать вторую половину пары по NT-статусу ответа; НЕ снимать ожидающую
  пару из хука C (решение за оркестратором — O19 design.md).
- НЕ настраивать Defender из движка (исключения требуют прав администратора —
  решение об автоматизации за инсталлятором/приложением, вне этого change).
- НЕ добавлять Prometheus-реестр в `cmd` (его там нет — cmd/clouddrive.go:1608);
  счётчики детектора — in-process + файл состояния + маркер.
- НЕ читать содержимое файлов вне команды `repair-inconsistent --apply`; НЕ
  изменять записи backend; НЕ писать в каталог состояния из `dehydrate`.
- НЕ менять `pkg/meta`, `pkg/fs`, gRPC-контракты; НЕ добавлять зависимости в
  go.mod.
- App-сторона (разбор маркера `av-stall`, показ подсказки пользователю),
  инсталлятор, релиз — вне change.

## Related Requirements

BRD для agio Drive отсутствует — зафиксировано в `specs/index.md` («Замечания»:
бизнес-контекст живёт в архитектурном плане v13, changes ссылаются на SRS-001 и
ADR напрямую). SRS-001 (шифрование) к предмету отношения не имеет.

| Requirement | Якорь | Связь |
|---|---|---|
| ADR-005 Windows-транспорт V3 — провайдер Cloud Files API на Go | specs/decisions/ADR-005-cfapi-provider-windows-transport.md | Условие работоспособности нативных плейсхолдеров на Windows с Defender |
| Гидратация по требованию | openspec/specs/domain-cfapi-provider/spec.md:201 | AV-скан превращает ленивую гидратацию в stall; fetch-путь не меняется |
| Диагностика таймаутов фильтра и FETCH | spec.md:601 | Детектор над существующим таймлайном FETCH |
| fetch-job-diagnostics | spec.md:1819 | Запись `FETCH_AV_STALL` дополняет, не заменяя `FETCH_JOB` / `FETCH_CANCEL_REJECTED` |
| Формат и уровень маркеров | spec.md:965 | Маркер `av-stall` следует контракту: INFO, одна строка, фиксированный порядок ключей, без путей |
| Регистрация sync root | spec.md:46 | Не меняется; runbook фиксирует, что модификаторы 0x8/0xA не устраняют stall |

Неархивированные changes этой ветки: порядок влития —
`add-cfapi-dehydrate-primitive` → `fix-cfapi-dehydrate-lazy-open` → этот change
→ `fix-cfapi-write-cold-placeholder` (после его влития — стенд-гейт S11
итерации 2). Гидратация требования «весь файл» (V2) влита в линию; итерация 3
этого change выполняется поверх неё: хук исхода `FETCH_WHOLE_FILE …
result=err` и переключатель тега сборки — точки соприкосновения в
`pkg/cfprovider/fetch_wholefile.go`; гейты S10–S11 итерации 3 — после влития.
Дельта `## MODIFIED` адресует требование follow-up-1 «Примитив дегидратации
перечитывает состояние на эксклюзивном хендле» (способ закрытия гейта —
`CfCloseHandle` вместо kernel `CloseHandle`; premis'а follow-up-1 «CfCloseHandle
даёт monolith-вид» снята F22/F26 — это был Defender). Остальные требования
базового change и follow-up-1 не меняются.

## Capabilities

### New Capabilities

- `clouddrive-repair-inconsistent`: подкоманда `clouddrive repair-inconsistent` —
  отчёт и ремонт рассогласованного плейсхолдера («зомби»).

### Modified Capabilities

- `domain-cfapi-provider`: `## MODIFIED Requirements` — «Примитив дегидратации
  перечитывает состояние на эксклюзивном хендле»; `## ADDED Requirements` —
  «Защищённые хендлы освобождаются CfCloseHandle», «Детектор AV-stall
  распознаёт паттерн по данным фильтра», «Детектор AV-stall распознаёт
  отсутствие посадки данных», «Наблюдение посадки ограничено», «Замер посадки
  ограничен по времени» (итерация 5), «Событие пары подтверждается наличием
  файла» (итерация 6), «Неудачная
  гидратация требования — событие AV-stall», «Запись FETCH_AV_STALL и
  дедупликация», «Запись FETCH_AV_STALL различает основы события», «Маркер
  AV-stall для приложения», «Состояние детектора AV-stall в status»,
  «Исключение sync root из real-time антивируса рекомендуется», «Stall требования
  весь файл не зависит от антивируса».

## Impact

- Код: `pkg/cfprovider/avstall.go` `[НОВЫЙ]`, `pkg/cfprovider/inconsistent_cli.go`
  `[НОВЫЙ]`; `pkg/cfprovider/fetch.go` (два вызова детектора в `serveFetchJob`),
  `pkg/cfprovider/provider.go` (`WithAVScanStateFile` `[НОВЫЙ]`),
  `pkg/cfprovider/hydration.go` (`defaultHydrateRange`), `pkg/cfapi/cfapi.go`
  (`procCfCloseHandle`), `pkg/cfapi/operations.go` (`CfCloseHandle`,
  `FileAllocationSize`, три by-path обёртки), `pkg/cfapi/gate.go` (комментарий),
  `cmd/clouddrive.go` (`cloudDriveDehydrateGate.Close`, строка `AV stall:` в
  `cloudDriveStatus`, подкоманда `repair-inconsistent`, вынос
  `cloudDriveBackendSHA256` `[НОВЫЙ]`). Итерация 3: `pkg/cfprovider/avstall.go`
  (наблюдение посадки, основы «нет посадки» и «неудачная гидратация», предикат
  отмены гидратации `avScanHydrateAborted`, единый текст записи),
  `pkg/cfprovider/fetch_wholefile.go` (гвард тега `nowholefile` в
  `scheduleWholeFileHydration`, вызов `noteAVScanHydrateFailed` с ошибкой
  гидратации в ветке `result=err`), `pkg/cfprovider/fetch_wholefile_on.go`,
  `pkg/cfprovider/fetch_wholefile_off.go` `[НОВЫЙ]`, `pkg/cfprovider/provider.go`
  (`Stop`: `p.avScan.stopLanding()` до `awaitWorkers`); `pkg/cfprovider/fetch.go`
  и `cmd/clouddrive.go` итерацией 3 не меняются. Итерация 4:
  `pkg/cfprovider/avstall.go` (поле `avScanLandSample.gone`, поле
  `avScanLand.failNoted`, `avScanLandGone`, `avScanPathGone`; ветки
  `avScanLandClassify` и `avScanLandTick` — design.md «Итерация 4»);
  `pkg/cfapi`, `fetch.go`, `fetch_wholefile.go`, `provider.go` и
  `cmd/clouddrive.go` итерацией 4 не меняются. Итерация 5: только
  `pkg/cfprovider/avstall.go` (`avScanFileState`, `avScanClassifyFile`,
  `avScanMeasureOf`, две фазы `noteAVScanHydrateFailed`, ветка `file replaced`
  тика — design.md «Итерация 5»); `pkg/cfapi`, `fetch.go`,
  `fetch_wholefile.go`, `hydration.go`, `ingest.go`, `provider.go` и
  `cmd/clouddrive.go` итерацией 5 не меняются. Итерация 6: только
  `pkg/cfprovider/avstall.go` (`avScanPair`, реестр `pair`, подтверждение
  основы A в тике — design.md «Итерация 6»); `pkg/cfapi`, `fetch.go`,
  `fetch_wholefile.go`, `hydration.go`, `provider.go` и `cmd/clouddrive.go`
  итерацией 6 не меняются.
- Тесты: `pkg/cfapi/cfapi_test.go`, `pkg/cfprovider/avstall_test.go`,
  `pkg/cfprovider/inconsistent_cli_test.go`, `cmd/clouddrive_repair_inconsistent_test.go`,
  `cmd/clouddrive_status_test.go` `[НОВЫЙ]`; правки
  `cmd/clouddrive_dehydrate_test.go`. Итерация 3:
  `pkg/cfprovider/avstall_land_test.go` `[НОВЫЙ]`; правки
  `pkg/cfprovider/avstall_test.go` (золотой текст записи, остановка цикла
  наблюдения в тестах), `pkg/cfprovider/fetch_wholefile_test.go` (аргумент
  `reason` у `fetchWholeFileDropText`). Итерация 4: правки
  `pkg/cfprovider/avstall_land_test.go` (`TestAVScanPathGone`,
  `TestAVScanLandFileGone`, `TestAVScanLandMeasureUnavailable`; случаи
  `gone_*` и `measure_unavailable_*_wait` в `TestAVScanLandClassify`;
  подтест «отказ STANDARD-запроса» `TestAVScanLandProgressQuiet` перенесён).
  Итерация 5: правки `pkg/cfprovider/avstall_land_test.go`
  (`TestAVScanHydrateFailedFileGone`, `TestAVScanMeasureTimeout`, помощники
  `landSetIdentity` и `landBlockingPathStore`; подтесты в
  `TestAVScanLandFileGone`) и `pkg/cfprovider/avstall_test.go`
  (`TestAVScanClassifyFile`).
  Итерация 6: правки `pkg/cfprovider/avstall_land_test.go`
  (`TestAVScanPairFileGone`, `TestAVScanPairOneRequirementOneEvent`,
  `TestAVScanPairStopNoEmission`, `TestAVScanPairNoSyncIOOnAnswerPath`,
  помощник `landPairHold`; адаптация `TestAVScanLandOneRequirementOneEvent`,
  `TestAVScanLandWatchLimit`, `TestAVScanLandLatePairAfterStopNoEvent`) и
  `pkg/cfprovider/avstall_test.go` (`TestServeFetchJobNotifiesAVScan` —
  событие пары проверяется после тика).
- Контракт приложения: argv и маркеры существующих команд не меняются; новые
  `[progress] av-stall:` (serve) и `[progress] repair-inconsistent:` (команда
  ремонта). Итерация 3: в записи `FETCH_AV_STALL` добавлен ключ `on_disk=`,
  значения `basis=` перечислены в спеке; маркер, `status` и коды выхода без
  изменений.
- Стенд (Windows 26300): гейты S1–S11 (tasks.md, группы 8–10). Итерация 3: одно
  окно «Defender активен» — S1V/S2V на финальной сборке линии (с V2),
  S1-noV2/S2-noV2 на тест-сборке с тегом `nowholefile`; S10 — на тест-сборке,
  S11 — на финальной. Замена бинарника и рестарт движка — только по объявлению.
  Итерация 4: S12 (группа 11) — повтор W5k с удалением файла, контроль без
  удаления, S10 на тест-сборке с итерацией 4; полный S11 — на итоговой сборке.
  Итерация 5: S12p (группа 12) — удаление файла во время гидратации
  требования; регрессия S12a/S12b, S10 на тест-сборке с итерацией 5 и полный
  S11 — на итоговой сборке.
  Итерация 6: S12p в строгой редакции (группа 13) — удаление файла после
  ответа монолита с отвергнутыми явными джобами; регрессия S12a/S12b, S10,
  S1/S2 и полный S11 — на итоговой сборке.
- `docs/en/deployment/agio-drive-antivirus-exclusion.md` `[НОВЫЙ]` (итерация 4 —
  один пункт Limits; итерация 5 — ещё один пункт Limits; итерация 6 — ещё
  один пункт Limits).
- `pkg/meta`, `pkg/fs`, `pkg/chunk`, gRPC-контракты, метасервис — без изменений.
