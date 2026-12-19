# Proposal: fix-cfapi-hydration-restart-rejected

## Why

Явная гидратация движком (`osStore.Hydrate`: pin-revalidate, задача «весь
файла» change `fix-cfapi-write-cold-placeholder`, `ReadHydrated`) файла класса
«поддиапазон короче блока W» висит минуты и завершается ошибкой: widening
сессии отвечает на поддиапазоны `RESTART_HYDRATION`, платформа его отвергает,
а код бросает джобу без ответа. Стенд 2026-12-19, сборка линии `98a2cbce`,
serve `--verbose`, Defender исключён (лог
`serve-int2c.log.err`, строки ниже — этого файла).

Факты (код — по дереву `98a2cbce`):

- **F1 — класс размеров.** `osStore.Hydrate` регистрирует одну сессию `[0, S)`
  с блоком W = 32 МиБ (pkg/cfprovider/hydration.go:397) и режет диапазон
  `splitRanges` (:294-321): S ≤ W — один поддиапазон, иначе F = workers/2
  поддиапазонов по S/F. Для W < S < F·W каждый поддиапазон, кроме последнего,
  короче W. На стенде F = 6 (`workers=12`, лог :15): 32 < S < 192 МиБ; при
  дефолтных четырёх воркерах (pkg/cfprovider/provider.go:53, F = 2): 32 < S <
  64 МиБ.
- **F2 — widening применён там, где расширять нечего.** `serveFetchJob`
  расширяет любую джобу любой найденной реестром сессии, если `len < W` и
  `off+len < конец сессии` (pkg/cfprovider/fetch.go:579, :600-603;
  hydration.go:134-150). Сессию `[0, S)` движок открыл сам (hydration.go:397),
  и её джобы — его собственные поддиапазоны `CfHydratePlaceholder`.
  Архивный дизайн change `add-explicit-self-hydration` регистрировал сессию
  на каждый поддиапазон (design.md:93-94, :112-113 архива): собственная джоба
  была бы хвостом своей сессии и не расширялась бы. Одна сессия на файл
  оставляет хвостом только последний поддиапазон.
- **F3 — платформа отвергает RESTART.** 10 из 10 попыток за сессию стенда:
  `FETCH_DATA fileID=…: restart hydration failed: CfExecute: HRESULT
  0x8007017c` (ERROR_CLOUD_FILE_INVALID_REQUEST), терминальная запись
  `FETCH_JOB … phase=restarted … hresult=0x8007017c` (лог :491831-491858 —
  `clockwork\wh-144311\e.bin`, :492125-492136 — `clockwork\mm-144549\m64.bin`).
  Джобы — explicit (`flags=0x2`), `initiator=self`, один TransferKey на файл,
  с optional-диапазоном на остаток файла (лог :491817-491845).
- **F4 — код бросает джобу.** После отказа ветка ставит `hydrateFailed`, пишет
  терминал `phase=restarted` с `hrFail` и делает `return nil` — без
  `TRANSFER_DATA` (fetch.go:615-641); комментарий исхода («ответа у фильтра
  нет — исходный запрос завершится таймаутом фильтра и пере-запросом»)
  описывает отказ, а не обработку. Нарушен инвариант «ровно один `CfExecute`
  на задание» (спека «Гидратация по требованию») и требование
  «Терминальность FETCH-гидрации».
- **F5 — таймлайн W2c** (write-open холодного 64 МиБ, fileID=108587). 14:43:28
  whole-file fetch `(0, 67108864)` отвечен за 7318 мс (:491761-491805);
  14:43:37 шесть explicit-джоб `off=0/11182080/22372352/33554432/44740608/
  55926784`, пять — `FETCH_RESTART … block=33554432 restarts=3..4 budget=12`
  и отказ; обслужен только последний поддиапазон (14:43:41, 3775 мс, :491875);
  14:44:12 `FETCH_AV_STALL … basis=whole-file-fetch-answered-no-landing
  elapsed=36s on_disk=11182080` (:491885) — детектор честно видит, что данные
  не садятся; 14:44:42 ядро сдаётся — `CANCEL_FETCH_DATA … flags=0x1
  class=timeout active=0 match=none` (:491887-491889), пере-запросы
  (`explicit=0`) трёх поддиапазонов обслужены за 2-5 с (:491916-491947), для
  остальных ядро вновь присылает `class=timeout` в 14:51 (:493014-493016);
  итог `FETCH_WHOLE_FILE … result=err
  dur=490297ms` и `HYDRATE_SUMMARY … ranges=6 dur=490291ms jobs=9 restarts=5
  widening=off result=err` (:493017-493018) — `CfHydratePlaceholder` последнего
  поддиапазона завершён `HRESULT 0x800701aa` (ERROR_CLOUD_FILE_REQUEST_TIMEOUT).
- **F6 — вторичные эффекты отказа.** Полосы на стенде включены (лог :16):
  терминал с `hrFail` классифицируется как Rejected (fetch.go:437-445), и пять
  отказов открывают паузу файла 2 → 4 → 8 → 16 → 30 с
  (pkg/cfprovider/fetch_lanes.go:693-727) — пере-запросы файла задерживаются
  сверх таймаута фильтра. Детектор AV-stall фиксирует ложное для класса
  событие «нет посадки». W7c (sequential-scan mmap холодного 64 МиБ):
  `HYDRATE_SUMMARY … ranges=6 dur=302762ms jobs=6 restarts=5 widening=on
  result=err` (:493012).
- **F7 — контроли проходят мимо класса.** 16 МиБ — один поддиапазон (хвост
  сессии, widening неприменим), `ranges=1 … restarts=0 result=ok`; 256 МиБ —
  шесть поддиапазонов по 42,67 МиБ ≥ W, `ranges=6 dur=55568ms jobs=6
  restarts=0 widening=on result=ok` (:495038). Ни один гейт не проверял
  размеров между 32 МиБ и 192 МиБ.
- **F8 — латентность.** Widening сессий и веер поддиапазонов введены одним
  change `add-explicit-self-hydration`
  (`openspec/changes/archive/2026-12-15-add-explicit-self-hydration`); его
  стенд-гейт T8 оценивал агрегат (МБ/мин, отсутствие джоб меньше 1 МиБ), а по
  данным стенда размеры класса гейтами не проверялись (проверялись 1, 4, 16 и
  256 МиБ). Регрессией последних правок дефект не является.

Итерация 2 — стенд G-R6 на сборке с коммитом 1 (линия `1fcac821`,
`1.5.0+20261219.6ac4a1ff`; лог `serve-int2d.log.err`, строки ниже — этого
файла; код — по дереву `1fcac821`):

- **F9 — путь в widening, не закрытый D1/D2.** pinmix: файл 64 МиБ запинен,
  через 3 с — `clouddrive hydrate`. Первая явная джоба платформы (`off=0
  len=8388608 flags=0x2 initiator=self`, :11748) не нашла сессии (:11750) и
  сама создала сессию-на-лету (:11751) → `FETCH_RESTART` (:11753) → Warn
  `FETCH_RESTART_REJECTED … hresult=0x8007017c` (:11755). Файл гидрирован
  страховкой D3 (джоба обслужена данными за 938 мс, :11765; CLI — за ~9,3 с),
  но по критерию гейта это FAIL: RESTART на явной джобе.
- **F10 — корень.** D1/D2 классифицировали сессии по происхождению, а не
  джобы по роду: `sessionOnTheFly` (pkg/cfprovider/fetch.go:917-933)
  вызывается для любой джобы без сессии, если инициатор self и плейсхолдер
  запинен (fetch.go:600-602); `lookup` (pkg/cfprovider/hydration.go:310-322)
  подбирает сессию только по диапазону. Все колбэки приходят на подключение
  движка (`initiator=self`), а CLI-гидрация — отдельный процесс без сессии
  `osStore.Hydrate`. Флаг ExplicitHydration на пути сессии не читал никто —
  только фидер полос (fetch.go:277), `fetchJobText`, детектор AV-stall и
  предикат «весь файл».
- **F11 — охват.** За сессию int2d: одна сессия-на-лету, один `FETCH_RESTART`
  и один `FETCH_RESTART_REJECTED` — все на явной джобе; гейты класса
  W < S < F·W на сборке с коммитом 1 — PASS (`restarts=0 widening=na
  result=ok` на 48–160 МиБ). Побочные эффекты пути: синхронный
  STANDARD-запрос на пути ответа и девять pin-наблюдателей на девять джоб
  файла.

Что следует для дизайна: расширять имеет смысл только джобы, размеры которых
выбирает платформа (мелкие self-fetch запиненного файла — сессия-на-лету);
джобы, размеры которых выбрал движок, обслуживаются данными. Род джобы — флаг
ExplicitHydration колбэка — критерий наравне с происхождением сессии: явные
джобы в widening не участвуют. Отказ `CfExecute` любого типа не освобождает от
ответа на колбэк.

## What Changes

- **Widening — только для сессий-на-лету.** `hydrationSession.widening`
  (pkg/cfprovider/hydration.go:134) для сессии, открытой потоком
  `osStore.Hydrate` (`hydrationRegistry.add`), не выдаёт RESTART ни при каком
  Length и Offset: её джобы (поддиапазоны веера и любой другой fetch внутри
  диапазона) обслуживаются общим путём — монолитом либо порциями ≤ P.
- **Сессия явной гидратации гасит widening перекрытых сессий-на-лету.** При
  открытии сессии `osStore.Hydrate` расширение сессий-на-лету того же файла,
  перекрытых её диапазоном, отключается до их конца (`hydrationRegistry.add`) —
  правило для неявных мелких джоб файла на время гидратации.
- **Явные джобы не участвуют в widening (итерация 2).** Явная джоба (флаг
  ExplicitHydration колбэка) не создаёт сессию-на-лету (`sessionOnTheFly`
  возвращает nil до любого I/O — pkg/cfprovider/fetch.go:917) и не
  обслуживается ею: `hydrationRegistry.lookupFor(fileKey, offset, explicit)`
  пропускает сессии-на-лету. Явная джоба обслуживается сессией `osStore.Hydrate`,
  если она есть, иначе — общим путём без сессии (как CLI-гидрация незапиненного
  файла). `FETCH_JOB … session=` считается по тому же правилу: для CLI-гидрации
  запиненного файла — `session=off explicit=1`.
- **Отказ RESTART не оставляет джобу без ответа.** Если
  `CfExecute(RESTART_HYDRATION)` вернул ошибку, расширение сессии отключается
  до её конца, часы прогресса взводятся заново, джоба обслуживается общим
  путём — ровно один `TRANSFER_DATA` на запрошенный диапазон либо код отказа
  (pkg/cfprovider/fetch.go:613-641). Отказ фиксируется Warn-записью
  `FETCH_RESTART_REJECTED` и не учитывается счётчиком неудачных гидратаций;
  исход для планировщика полос определяется по финальному ответу.
- **HYDRATE_SUMMARY.** Поток `osStore.Hydrate` пишет `restarts=0 widening=na`
  (расширение неприменимо).

Не меняется: `splitRanges`, fanout, блок W и порция P; widening и guard'ы
сессий-на-лету для НЕявных джоб (один RESTART на offset, неэффективность,
бюджет); порционная доставка; форматы `FETCH_JOB`, `FETCH_RESTART`,
`FETCH_AV_STALL`, `FETCH_WHOLE_FILE`; детектор AV-stall
(pkg/cfprovider/avstall.go), задача «весь файл» (fetch_wholefile*.go),
планировщик полос, агрегатор, диспетчер, `pkg/cfapi`.

## Non-goals

- НЕ менять fanout, блок W, порцию P и `splitRanges`: резка «ровно F
  смежных поддиапазонов с длинами ±1 байт» — предмет спеки «Явная гидратация
  веером по смежным поддиапазонам»; смена резки маскирует дефект, а widening
  на чужих мелких джобах внутри сессии остался бы.
- НЕ менять `osStore.Hydrate`, `hydrateRanges`, `defaultHydrateRange`: сессия
  по-прежнему регистрируется (порционная доставка, `session=on`, счётчик
  `jobs=`, сброс окон агрегатора на удаление).
- НЕ менять widening и guard'ы сессий-на-лету для НЕявных джоб (спека
  «Session-on-the-fly for pinned self-fetch» меняется только в части явных
  джоб); НЕ повторять RESTART после отказа.
- НЕ снимать widening сессий-на-лету целиком и НЕ менять правило для неявных
  джоб: принятого RESTART стенд 19.12 не видел, но и свидетельства о вреде нет
  (design.md, Open Questions O5, гейт G-R8).
- НЕ выводить явные джобы из общего пути без сессии: окно агрегатора и предикат
  «весь файл» (`wholeFileRequirement`) работают для них как для любой джобы без
  сессии.
- НЕ классифицировать по длине джобы или инициатору и НЕ ограничиваться guard'ом
  вокруг самого RESTART (design.md, «Сравнение с альтернативами»).
- НЕ отвечать данными после принятого RESTART; НЕ менять обработку
  отвергнутого `TRANSFER_DATA` (Length=0, 0x8007018e) и ответов отмены.
- НЕ добавлять поля в `FETCH_JOB` и `FETCH_RESTART`; НЕ менять формат
  `HYDRATE_SUMMARY` (ключи те же, меняется значение `widening=`).
- НЕ менять код `avstall.go`, `fetch_wholefile*.go`, `fetch_lanes.go`,
  `fetch_aggregator.go`, `pkg/cfapi`, `pkg/cfapi/dispatcher.go`; правка
  устаревших комментариев «сессия widening'а» (`fetch_wholefile.go`,
  `placeholders.go`, `events_apply.go`) — задача 1.8, только комментарии
  (решение оркестратора по O3 design.md).
- НЕ вводить флаг конфигурации или переключатель отката — откат revert'ом
  коммита.
- НЕ выяснять правило cldflt, по которому отклонён RESTART (design.md, Open
  Questions O1): изменение не зависит от причины.
- Вне change — смежные наблюдения стенда (design.md, Open Questions O4 и
  раздел «Наблюдения стенда»): событие `FETCH_AV_STALL` после успешной
  гидратации контроля 256 МиБ с `result=ok` (int2c :496626, int2d :10896 —
  кандидат на отдельный change детектора); критерий гейта W5 неприменим к фазе
  монолита (W5k-1); выравнивание explicit-джобов к страницам относительно
  диапазонов `CfHydratePlaceholder`; двойное чтение backend для требования
  «весь файл»; мелкие чужие чтения внутри сессии двумя GET блока.

## Related Requirements

BRD для agio Drive отсутствует — зафиксировано в `specs/index.md` («Замечания»:
бизнес-контекст живёт в архитектурном плане v13, changes ссылаются на SRS-001 и
ADR напрямую). SRS-001 (шифрование) к предмету отношения не имеет.

| Requirement | Якорь | Связь |
|---|---|---|
| ADR-005 Windows-транспорт V3 — провайдер Cloud Files API на Go | specs/decisions/ADR-005-cfapi-provider-windows-transport.md | Собственная гидратация движком — условие правки и mmap холодных плейсхолдеров |
| Гидратация по требованию | openspec/specs/domain-cfapi-provider/spec.md:201 | Инвариант «ровно один `CfExecute` на задание» восстанавливается для отказа RESTART; монолит для сессии `osStore.Hydrate` — обычная доставка; не меняется |
| Терминальность FETCH-гидрации | spec.md:1357 | Дефект нарушал (джоба без ответа до таймаута фильтра); восстанавливается ADDED-требованием |
| Явная гидратация pinned-плейсхолдеров движком | spec.md:1872 | Не меняется |
| Явная гидратация веером по смежным поддиапазонам | spec.md:1895 | Не меняется (смена резки отклонена) |
| Расширение мелких FETCH-джобов сессии явной гидратации | spec.md:1912 | MODIFIED: widening только сессий-на-лету и только для неявных джоб |
| Порционная доставка сессионных джобов крупнее порции | spec.md:1956 | Не меняется: поддиапазоны короче W доставляются порциями либо монолитом |
| Итоговый лог-поток явной гидратации | spec.md:2006 | MODIFIED: `widening=na`, `restarts=0` для потока `osStore.Hydrate` |
| Session-on-the-fly for pinned self-fetch | spec.md:2031 | MODIFIED (итерация 2): явные джобы не создают сессию-на-лету и не обслуживаются ею; widening и guard'ы для неявных джоб сохранены; отказ RESTART получает страховку ADDED-требованием |
| fetch-job-diagnostics | spec.md:1819 | Формат `FETCH_JOB` без изменений; `phase=restarted` — только принятый RESTART |
| fix-cfapi-write-cold-placeholder (дельта не архивирована) | openspec/changes/fix-cfapi-write-cold-placeholder/specs/domain-cfapi-provider/spec.md | Пост-шаг «весь файл» вызывает `osStore.Hydrate`: класс W < S < F·W закрыт; гейты W2/W7 дополняются развёрткой размеров (tasks.md, группа 5) |
| fix-cfapi-av-scan-stall (дельта не архивирована) | openspec/changes/fix-cfapi-av-scan-stall/specs/domain-cfapi-provider/spec.md | Ложное для класса основание «нет посадки» исчезает с устранением дефекта; код детектора не меняется |
| fix-cfapi-cancel-key-aliasing (дельта не архивирована) | openspec/changes/fix-cfapi-cancel-key-aliasing/specs/domain-cfapi-provider/spec.md | Гейт G-HYD-4 (`osStore.Hydrate` 256 МиБ) не затрагивается: поддиапазоны ≥ W |
| add-fetch-worker-release-antihang (дельта не архивирована) | openspec/changes/add-fetch-worker-release-antihang/specs/domain-cfapi-provider/spec.md:191 | «Backoff файла после abandon и отвергнутых ответов»: пауза более не начинается после отказа RESTART, завершившегося ответом данными (терминал `completed` снимает удержание); при отвергнутом и `TRANSFER_DATA` — начинается, как прежде; дельта не редактируется |
| add-fetch-worker-release-antihang (дельта не архивирована) | openspec/changes/add-fetch-worker-release-antihang/specs/domain-cfapi-provider/spec.md:75 | «Дедлайн первого байта fetch-job»: принятый RESTART-ответ по-прежнему терминализирует джобу и под дедлайн не попадает; отвергнутый `CfExecute(RESTART)` ответом не является — джоба возвращается под дедлайн; дельта не редактируется |

## Capabilities

### New Capabilities

Нет.

### Modified Capabilities

- `domain-cfapi-provider`: `## MODIFIED Requirements` — «Расширение мелких
  FETCH-джобов сессии явной гидратации» (widening только сессий-на-лету и
  только для неявных джоб; сценарии «Сессия явной гидратации движка», «Явная
  джоба вне сессии явной гидратации», «Явная джоба при живой
  сессии-на-лету»), «Итоговый лог-поток явной гидратации» (`widening=na`,
  `restarts=0`), «Session-on-the-fly for pinned self-fetch» (итерация 2:
  явные джобы не создают сессию-на-лету и не обслуживаются ею — сценарий
  «Явная джоба не создаёт сессию-на-лету»); `## ADDED Requirements` —
  «Отвергнутый RESTART_HYDRATION не оставляет джобу без ответа».

## Impact

- Код (коммит 1): `pkg/cfprovider/hydration.go` (`hydrationSession.widening`,
  `hydrationSession.summaryState`, `hydrationSession.wideningOff` `[НОВЫЙ]`,
  `hydrationRegistry.add`, комментарии заголовка и `Hydrate`),
  `pkg/cfprovider/fetch.go` (ветка RESTART в `serveFetchJob`, комментарий
  блока сессии), `pkg/cfprovider/fetch_diagnostics.go`
  (`fetchRestartRejectedText` `[НОВЫЙ]` — чистая функция текста записи),
  `pkg/cfprovider/fetch_wholefile.go`, `pkg/cfprovider/placeholders.go`,
  `pkg/cfprovider/events_apply.go` — только комментарии (задача 1.8,
  решение оркестратора по O3 design.md).
- Код (коммит 2, итерация 2): `pkg/cfprovider/hydration.go`
  (`hydrationRegistry.lookupFor` `[НОВЫЙ]`, `lookup` — обёртка,
  `fetchSessionStateOf` — параметр `explicit`, комментарий `add`),
  `pkg/cfprovider/fetch.go` (`serveFetchJob` — `lookupFor`, `sessionOnTheFly`
  — guard для явной джобы, комментарии), `pkg/cfprovider/fetch_diagnostics.go`
  (`fetchExplicitOf` `[НОВЫЙ]`, `logFetchJob`). Строки и роли — design.md
  «Component Map (итерация 2)».
- Тесты (коммит 1): `pkg/cfprovider/fetch_restart_rejected_test.go` `[НОВЫЙ]`
  (`// mutate_test_job_number: 65`); правки `pkg/cfprovider/fetch_widen_test.go`
  (сессии widening-сценариев — на-лету), `pkg/cfprovider/fetch_run_test.go`
  (`TestFetchRestartStopsProgressClock`), `pkg/cfprovider/fetch_broken_test.go`
  (`TestFetchBrokenRefusalBypassesAggregatorAndWidening`),
  `pkg/cfprovider/hydrate_explicit_test.go` (`TestHydrationSummaryLog` —
  `widening=na`; комментарий `TestHydrateExplicitBeforeRead`),
  `pkg/cfprovider/placeholders_test.go` (поле `fakeStore.restartErr` —
  инъекция отказа CfExecute(RESTART_HYDRATION) в юнитах).
- Тесты (коммит 2): в том же `fetch_restart_rejected_test.go` — новые
  `TestFetchExplicitJobDoesNotCreateOnTheFlySession`,
  `TestFetchExplicitJobSkipsOnTheFlySession`,
  `TestFetchExplicitJobMixedCountsOnExplicitSession`,
  `TestFetchSessionStateOfExplicitJob`; правка
  `TestFetchExplicitSessionDisablesOnTheFlyWidening` (неявная джоба).
- Стенд (Windows 26300): гейты G-R1 … G-R6 (tasks.md, группа 5): повтор W2c и
  W7c, развёртка 48/96/128/160 МиБ, контроли 16 и 256 МиБ, pin-driven
  session-on-the-fly, pin-revalidate класса; итерация 2 — гейты G-R7 … G-R10
  (группа 6): повтор pinmix и pinotf на сборке коммита 2 (критерий — ни одного
  `FETCH_RESTART` / `FETCH_RESTART_REJECTED` на явных джобах, сессии-на-лету
  для CLI-гидрации не создаются), pinmix-live, дым W2c/W7c. Замена бинарника и
  рестарт движка — только по объявлению.
- Персистентного состояния изменение не имеет; каталог состояния, journal'ы,
  метки «битый», argv, маркеры `[progress]`, `pkg/meta`, `pkg/fs`,
  gRPC-контракты — без изменений.
