# Design: fix-cfapi-whole-file-single-read

Related Requirements: `domain-cfapi-provider` — дельта этого change: MODIFIED
«Явная гидратация по требованию весь файл ставится после ответа», «Задача весь
файл ждёт посадки данных читателем», «Отмена и отказы задачи весь файл» (три
объявлены в невлитой дельте
`openspec/changes/fix-cfapi-write-cold-placeholder/specs/domain-cfapi-provider/spec.md`)
и «Явная гидратация веером по смежным поддиапазонам» (действующая спека);
ADDED — накопитель, однократное чтение, конвейер, сброс, диагностика,
прозрачность. Соблюдаются без правок инварианты I1–I7 design.md
`fix-cfapi-write-cold-placeholder` и контракты неархивированных дельт
`add-fetch-aggregator`, `add-fetch-priority-lanes`,
`add-explicit-hydration-high`, `add-fetch-worker-release-antihang`,
`fix-cfapi-fetch-fail-fast`, `fix-cfapi-cancel-key-aliasing`. Строки кода —
линия @9afb487c (worktree `feature/fix-cfapi-single-read`). Раздел MODIFIED
дельты повторяет полный текст трёх требований дельты
`fix-cfapi-write-cold-placeholder` с изменениями этого change (архивируется
после неё); строки Verified-by без пометки ссылаются на существующие тесты
линии @9afb487c.

Обозначения: `T` = `cfapionly,nosqlite,nogspt,nogateway,nowebdav` — теги движка.
«Требование» — неявный FETCH_DATA `[0, FileSize)` с флагом 0 (предикат
`wholeFileRequirement`, pkg/cfprovider/fetch_wholefile.go:86-90). «Ответ» —
данные требования фильтру (производитель). «Посадка» — явная гидратация файла
движком (потребитель). «Накопитель» — `wholeFileLane` `[НОВЫЙ]`, память-only
удержание блоков файла между двумя чтениями. B = `fetchBlock` = 4 МиБ
(pkg/cfprovider/fetch.go:60), P = `hydrationPortion` = 8 МиБ
(pkg/cfprovider/hydration.go:62), W = `hydrationBlock` = 32 МиБ (:55).
«Потолок» — `wholeFileLaneFileCap` `[НОВЫЙ]`.

## Architectural Context

Действующие компоненты (сверены по коду @9afb487c):

- `pkg/cfprovider/fetch.go` — `serveFetchJob` (:496-894): мгновенный отказ по
  метке «битый» (:570), lookup сессии (:579), сессия-на-лету (:597-599),
  widening → RESTART (:600-643), обслуживание `fetchOrRead` (:646),
  `abandonAnswer` (:657-659), уступка полосы (:670-680), буфер живёт до ответа
  (:698), порции без перекрытий (:717-731), `TransferData` (:739),
  терминальная `FETCH_JOB` (:773), `finish()` (:813), постановка задачи V2
  (:821-824), детектор AV-stall (:831-833), `markPlaceholderBroken`
  (:837-839), FETCH-проба (:868-886). `fetchOrRead` (:1063-1081) — гвард
  агрегатора `sess == nil && len < windowBytes` (:1070-1071). `readFetch`
  (:1134-1283): буфер из пула (:1166), `openFetchFile` (:1176), порционная
  ветка (:1201-1203), `Pread` фрагментами B (:1227). `readFetchPortioned`
  (:1306-1416): порции ≤ P (:1333-1339), sub-`Pread` (:1348), немедленный
  `TransferData` порции (:1390). `openFetchFile` (:1034-1055) — свой хендл
  backend на задание (:1045). `fetchAggAnswer` (:1087-1112) — свой `open`
  (:1097-1105). `markPlaceholderBroken` (:1588-1610) — сброс окон агрегатора
  (:1606-1608). `fetchBackend`/`fetchFile` (:91-97).
- `pkg/cfprovider/fetch_wholefile.go` — V2: константы (:41-64), `wholeFileTask`
  (:67-71), `wholeFileRequirement` (:86-90), `scheduleWholeFileHydration`
  (:105-129), `wholeFileDone` (:133-137), исполнители вне пула (:142-163),
  `wholeFileSettle` (:170-195), `wholeFileOnDisk` (:199-205),
  `runWholeFileHydrate` (:213-232), тексты записей (:240-252).
- `pkg/cfprovider/hydration.go` — `osStore.Hydrate` (:365-421): сессия
  widening'а (:397), `splitRanges` (:294-321), `hydrateRanges` (:427-446),
  `defaultHydrateRange` (:504-516), сводка `HYDRATE_SUMMARY`
  (`hydrationSummaryText` :340-348). Реестр: `add` (:217-223), `remove`
  (:253-272), `lookup` (:276-288). Правила widening'а (:134-150): расширение
  только при `len < block` и `off+len < end`.
- `pkg/cfapi/operations.go` — последовательная гидратация на одном
  защищённом хендле: `HydrateHandle` (:498-502), `OpenHydrateHandle`
  (:508-514), `Range` (:520-528; «диапазоны 8 МиБ = один FETCH явной
  гидратации HIGH-полосы»), `Close` (:531-537). Используется CLI-гидрацией
  (`runHydrateFile`, pkg/cfprovider/hydrate_cli.go:310-352; `HydrateChunk` :66,
  интерфейс `HydrateFile` :89-96) — тот же примитив, что проверяют гейты
  H1/H2 скрипта `gates-wholefile.ps1`.
- `pkg/cfprovider/fetch_aggregator.go` — коалесценция только джоб `len < B`
  (`windowBytes` :472, гвард `serve` :517-518); сброс `resetByIno` (:1499) из
  событий (events_apply.go:733-735 — замена содержания записи; :1037-1039 —
  удаление/замена файла); буферы окон — `make([]byte, …)` кучи Go (:1311).
- `pkg/cfprovider/fetch_run.go` — часы прогресса: `arm` (:95-117), `progress`
  (:123-130), пределы `limitOf` (:134-141: до первой передачи
  `DefaultFetchFirstByteTimeout` 30 с, после — `DefaultFetchWatchdogTimeout`
  60 с; provider.go:72, :63), abandon (:210).
- Стор: `getDefaultChunkConf` (cmd/object.go:485-501) — `CacheSize`,
  `CacheDir`, `CacheFullBlock`, `Readahead`, `Prefetch` не заданы;
  `CacheEnabled()` = `CacheSize > 0` (pkg/chunk/cached_store.go:780-782);
  `SelfCheck` ставит `CacheDir = "memory"` (:681-688), `newCacheManager`
  возвращает `newMemStore` (pkg/chunk/cache_manager.go:109-111) с
  `capacity = CacheSize = 0` — `enabled()` ложь (pkg/chunk/mem_cache.go:47,
  :171-173). `rSlice.ReadAt` (:86-172): обычный слайс и кэш выключен —
  `loadRange` (:146-152, :830-886), полный блок — через `group.Execute`
  (:154-163); шифрованный слайс — `readEncryptedBlock` (:180-230), всегда
  полный блок под singleflight; запись удаляется по завершении
  (pkg/chunk/singleflight.go:39-65, :59). VFS read-ahead выключен:
  `readAheadMax = min(Chunk.Readahead, …)` = 0 (pkg/vfs/reader.go:794).
- `pkg/cfprovider/events_apply.go` — применение событий файла; точки сброса
  окон агрегатора :733-735 и :1037-1039.
- `pkg/cfprovider/provider.go` — `Provider` (:86-213): `fbackend` (:96),
  `bufs` (:105), `hydration` (:111), поля V2 (:115-117), `clock` (:204);
  `New` (:427); `Stop` (:875-966): слив `wholeFileCh` (:905-915),
  `fetchAgg.resetAll` (:920-922). `DefaultFetchWorkers = 4` (:53).
- Стенд-скрипты (вне репо, `%TEMP%\jfs-build\`): `serve-manual.ps1 -ExePath
  <exe> [-Log <path>]` (ручной serve с `--verbose` — Debug-лог; остановка —
  `stop-manual.ps1`), `write-hang-observe.ps1 [-FileMiB N] [-MaxSec S] [-Keep]`
  (правка холодного файла в отдельном процессе, ежесекундные замеры `alloc`
  и счётчиков I/O serve), `mmap-matrix.ps1 -SizesMiB N [-Flags F] [-TimeoutSec S]`
  (создание секции в отдельном процессе), `ab-hydrate-test.ps1 [-FileMiB N]`
  (CLI-гидрация), `gates-wholefile.ps1 [-SkipBig] [-Only W1,W3]` (гейты V2 на
  движке под приложением — Info-лог), `edit-one.ps1 -Path P -At 8192`.
  Лог движка под приложением — Info: Debug-строки `GET chunks/…` и `FETCH_JOB`
  туда не попадают.
- Невлитые дельты линии: `add-fetch-aggregator`, `add-fetch-priority-lanes`,
  `add-explicit-hydration-high`, `add-fetch-worker-release-antihang`,
  `fix-cfapi-fetch-fail-fast`, `fix-cfapi-av-scan-stall`,
  `fix-cfapi-dehydrate-lazy-open`, `fix-cfapi-write-cold-placeholder` (V2),
  `fix-cfapi-cancel-key-aliasing`.

## Root Cause

### Факты → выводы

| Факт (стенд 19.12, Defender исключён) | Вывод |
|---|---|
| P6 (spike V2): правка 256 МиБ — ответ 28.2 с + наблюдение 1.25 с + гидратация 48.8 с = 78.2 с; первый `alloc` через ~35 с после старта правки | Время — сумма двух чтений; посадка начинается только после ответа и наблюдения |
| P3 (spike V2): sequential-отображение 256 МиБ — 25.6 + 1 + 46.2 = 71.8 с | То же для второго триггера |
| Оценка V2 для 1 ГиБ: ≈ 113 с + 195 с ≈ 310 с при платформенном ожидании ~120 с | Первая попытка правки, вероятно, таймаутится; повторная проходит по гидратированному файлу (R3 V2) |
| Гейты финальной сборки: правка холодного 4 МиБ — `Flush` 2.1 с; seq-mmap 16 МиБ — 4.6–5.8 с | Для малых файлов цена — 1–3 с на операцию: то же повторное чтение |
| Отвеченный монолит без посадки → потребитель ждёт ~120 с → ошибка 426 либо повтор запроса; тишина запроса ядра ≈ 60 с (F34) | Посадка обязана идти с прогрессом не реже 60 с; после ответа у посадки ~120 с |
| Кэш стора выключен (cmd/object.go:485-501; cached_store.go:780-782) | Повторное чтение любого блока — сетевой GET |
| Singleflight стора живёт только на время полёта (singleflight.go:39-65) | Дедупликация есть лишь у одновременных чтений, у последовательных — нет |
| Каждое задание открывает свой хендл (fetch.go:1045); буфер джобы возвращается пулу после ответа (:698) | Между неявным ответом и явными джобами нет общего источника данных |
| Агрегатор берёт только `len < B` (fetch.go:1070-1071) | Требование «весь файл» (≥ B) коалесценцией не покрывается |
| Холодный Pread стоит запрос, 290–500 мс и на 4 КиБ, и на блок (design.md `fix-cfapi-readahead-stale-stream`, F6) | Один поток ответа — ≈ 9.5 МБ/с (256 МиБ за 28.2 с); гидратация веером — ≈ 5.5 МБ/с (256 МиБ за 48.8 с); отсюда оценка 1 ГиБ: 113 с + 195 с |

### Механизм двойного чтения

1. Платформа присылает требование `[0, S)`. `serveFetchJob`: сессии нет
   (:579), метки нет, отмена не пришла → V2 пока ничего не ставит.
2. `fetchOrRead` (:646) → `readFetch`: при `S > P` порционный режим
   (:1162-1165, :1201-1203) → `readFetchPortioned` читает фрагментами B
   (:1348) и сразу отдаёт порции ≤ P (:1390). Каждый фрагмент — GET стора.
   Буфер порции один на задание (:1166); после ответа возвращается в пул
   (:698). Прочитанные байты нигде не сохраняются.
3. После `finish()` (:813) V2 ставит задачу (:821-824). Исполнитель 250 мс
   смотрит `OnDiskDataSize` до пяти раз (fetch_wholefile.go:170-195) — у
   требования без самостоятельной посадки роста нет — и вызывает
   `p.store.Hydrate(path)` (:225).
4. `osStore.Hydrate` открывает сессию [0, S) (:397), режет файл на F ≤ 6
   диапазонов и дёргает `CfHydratePlaceholder` (:427-446). Платформа
   присылает явные FETCH_DATA (флаг 0x2); воркеры пула обслуживают их тем же
   `readFetch` со своим хендлом (:1176) — **второй GET каждого блока**.
5. Данные садятся шагами по мере готовности диапазонов; операция доводится,
  но за сумму двух чтений.

Почему автоматического переиспользования нет — три независимых барьера:
агрегатор не берёт крупные джобы; задания изолированы (хендл и буфер на
задание); стор дедуплицирует только одновременные чтения. Убрать барьер можно
только общим источником данных между двумя чтениями.

### Почему нельзя просто держать файл в памяти до гидратации

В порядке V2 потребитель стартует после ответа — накопителю пришлось бы
держать весь файл: 1 ГиБ RAM, что запрещено инвариантом памяти. Диск под
открытый текст запрещён (SRS-001#NFR-SEC-1). Значит, для больших файлов
потребитель обязан идти **одновременно** с производителем, удерживая окно в
несколько порций, — а единственный способ посадить данные при
`StreamingAllowed` — явная гидратация, чьи колбэки приходят только по вызову
платформы из другого потока. Отсюда ключевой вопрос стенда: выпускает ли
платформа явные колбэки, пока неявное требование неотвечено (design.md V2,
F1: «поведение платформы … не измерено»).

### Оценка времени после change

| Файл | Сегодня (V2) | После change (оценка; проверяется гейтами) |
|---|---|---|
| 4 МиБ, правка | 2.1 с | ≈ 2.1 с минус время одного GET на повторное чтение; ответ и наблюдение те же |
| 16 МиБ, seq-mmap | 4.6–5.8 с | ответ (~1.8 с) + наблюдение (1.25 с) + посадка из памяти |
| 64 МиБ, правка | ≈ 7 + 1.25 + ≈ 13 с | ответ (~7 с) + наблюдение + посадка из памяти |
| 256 МиБ, правка (конвейер) | 78.2 с | ≈ время ответа (≈ 28–30 с) + хвост посадки последней порции |
| 1 ГиБ, правка (конвейер) | ≈ 310 с | ≈ время ответа (≈ 113–120 с) + хвост |

## Rejected Contours

| Контур | Вердикт | Почему |
|---|---|---|
| **F4 — включить кэш стора** (`CacheSize`/`CacheDir`/`CacheFullBlock` в `getDefaultChunkConf`, cmd/object.go:485-501) | Отвергнут | (1) Меняет путь ленивого чтения: с кэшем гвард `loadRange` сужается до `boff > 0 && len(p) <= blockSize/4` (cached_store.go:146-152) — блочно-выровненный короткий запрос незашифрованного тома (first-touch 64 КиБ агрегатора) превращается из Range GET в GET всего блока 4 МиБ с записью в кэш (:154-163, `shouldCache` :1210-1211): регрессия first-touch, инвариант I5. (2) Постоянный диск под state-dir вне учёта диска приложения и вторая запись на диск на **каждое** полное чтение клиента. (3) Время остаётся суммой: ответ + посадка с диска; выигрывает только второе слагаемое. (4) Сам по себе не покрывает одновременные чтения (explorer, п. 4) |
| **F1 — параллельный старт гидратации при распознавании** (без накопителя) | Недостаточен; остаётся экспериментом X-A | Сокращает время до max(ответ, посадка), но не число чтений: явные читатели веером идут с шести разных позиций, опережая производителя; без удержания блоки читаются дважды в разные моменты. Singleflight спасает только одновременные чтения шифрованного тома. Годится как спайк-патч: отвечает на вопрос о поведении платформы ~10 строками |
| **F2 — буфер порций ответа в памяти с выдачей «в такт»** (как он сформулирован: буфер порций ≤ W на задачу, TTL) | Принят в основе, обобщён | Порция ответа и явная джоба не совпадают границами (явные диапазоны `splitRanges` не выровнены: 256/6 ≈ 44.7 МиБ) — буфер обязан быть блочным. Потолок «W на задачу» не покрывает файлы > 32 МиБ и не ограничивает сумму; нужен потолок на файл и глобальный бюджет |
| **F3 — сначала посадка, потом ответ** (потребитель ведёт: явные джобы читают стор, ответ ждёт их) | Отвергнут | Ответ ждёт порции, держа воркер FETCH (4 воркера, provider.go:53): несколько крупных требований одновременно — все воркеры ждут порций, которые некому производить (явным джобам нужны те же воркеры) → взаимоблокировка. Плюс тишина ответа до готовности первой порции должна быть < 60 с. В конвейере этого change ведёт производитель, потребитель ждёт вне пула |
| Дисковый спилл накопителя / временный файл | Запрещён | SRS-001#NFR-SEC-1: открытый текст на диске запрещён |
| Противодавление (ответ замедляется до скорости посадки) | Отвергнуто | Новая точка ожидания на пути ответа; при зависшей посадке тормозила бы ответ на каждый порционный интервал. Ответ никогда не ждёт накопитель; отставание гасится вытеснением |
| RESTART_HYDRATION на требование «весь файл» (V3) | Отвергнут платформой | `0x8007017C` (design.md V2, P1) |
| Отключение Streaming, Partial, смена политики регистрации | Отвергнуто | Те же premis'ы, что у V2 |
| Правка `pkg/chunk` (opt-in кэширование отдельных чтений) | Отвергнута | Проведение признака от cfprovider через fs/vfs в chunk — межслойное изменение API чтения; вне границ change |

## Architecture Decision

**Реализуется накопитель требования «весь файл»** — память-only удержание
блоков B с потолком на файл и глобальным бюджетом, через которое каждое
задание файла (неявное и явные) читает backend: кто первый прочитал блок —
публикует, остальные получают копию. **Порядок работы зависит от размера:**

- **S ≤ `wholeFileLaneFileCap` (64 МиБ) — «после ответа».** Порядок V2 без
  изменений (ответ → наблюдение посадки → `osStore.Hydrate` веером); файл
  целиком удержан, явные джобы читают из накопителя.
- **S > потолка — «конвейер».** Задача ставится при распознавании требования;
  исполнитель вслед за ответом гидратирует файл последовательными диапазонами
  P на одном защищённом хендле, освобождая блоки посаженного диапазона.
  Удержание не зависит от размера файла. **Включается только при
  положительном исходе стенд-экспериментов группы 0** (раздел
  «Стенд-эксперименты»); при отрицательном — остаётся порядок «после ответа»
  с накопителем для всех размеров (вытеснение старейших сверх потолка).

Числа (обоснование — Decisions): `wholeFileLaneFileCap` = 64 МиБ,
`wholeFileLaneBudget` = 256 МиБ.

## Component Map

| Файл | Тип / функция | Статус | Роль |
|---|---|---|---|
| pkg/cfprovider/fetch_lane.go | `wholeFileLaneFileCap`, `wholeFileLaneBudget`, `wholeFileLane`, `wholeFileLanes`, `laneFile`, `wholeFileBlockRanges`, `fetchWholeFileLaneText`, `Provider.openWholeFileLane`, `Provider.wrapLaneFile`, `Provider.dropWholeFileLane`, `Provider.closeWholeFileLanes` | `[НОВЫЙ]` | Накопитель: реестр, блоки, потолки, обёртка хендла, сброс, запись диагностики |
| pkg/cfprovider/fetch_wholefile.go | `wholeFileTask` (+ `lane`, `fileKey`, `pipeline`), `wholeFileTask.finishLane`, `scheduleWholeFilePipeline`, `runWholeFileHydrate`, `runWholeFilePipeline`, `hydrateFollowing`, `openLaneHydrateFile` | изменён / `[НОВЫЙ]` | Задача двух порядков; конвейер |
| pkg/cfprovider/fetch.go | `serveFetchJob`: открытие накопителя при распознавании, уведомление о терминале, условие постановки; `openFetchFile`, `open`-замыкание `fetchAggAnswer`: обёртка; `markPlaceholderBroken`: сброс | изменён | Точки встраивания |
| pkg/cfprovider/provider.go | поля `lanes *wholeFileLanes`, `openHydrateFile func(string) (HydrateFile, error)`; `Stop`: `closeWholeFileLanes` | изменён | Состояние; inject-точка хендла |
| pkg/cfprovider/events_apply.go | два вызова `dropWholeFileLane` рядом с `resetByIno` | изменён | Сброс при изменении/удалении файла |
| pkg/cfprovider/hydration.go, pkg/cfapi/operations.go, fetch_aggregator.go, fetch_run.go, avstall.go | — | не меняются | `Hydrate`, реестр, `OpenHydrateHandle`, агрегатор, часы — как есть |
| pkg/cfprovider/fetch_lane_test.go | тесты 2.1–2.3 | `[НОВЫЙ]` | `// mutate_test_job_number: 70` |
| pkg/cfprovider/fetch_wholefile_pipeline_test.go | тесты 2.4–2.7 | `[НОВЫЙ]` | `// mutate_test_job_number: 71` |

## Execution Flow

### Файл не больше потолка — правка холодного 64 МиБ

1. Требование `[0, 64 МиБ)`. `serveFetchJob`: сессии нет, метки нет.
   **Новое:** `openWholeFileLane` — накопитель файла (ссылка на задание).
2. `fetchOrRead` → `readFetch` → порционный режим → `openFetchFile`
   возвращает хендл, обёрнутый `laneFile`. Каждый фрагмент B: промах →
   `inner.Pread` ровно блока → публикация → копия в буфер задания → порция P
   уходит `TransferData`, как прежде.
3. После ответа — задача V2 (как прежде). Исполнитель наблюдает посадку
   (250 мс × ≤ 5) — роста нет → `p.store.Hydrate(path)`.
4. Явные джобы гидратации приходят в сессию widening'а, обслуживаются
   `readFetchPortioned`; их хендл тоже обёрнут: **каждый блок — попадание**,
   `TransferData` из копии, данные садятся. Сеть не читается.
5. Задача завершена: `FETCH_WHOLE_FILE … result=ok`, при разрушении
   накопителя — `FETCH_WHOLE_LANE … store=67108864 lane=67108864 evicted=0
   peak=67108864 end=ok`. Память освобождена.

### Файл крупнее потолка — конвейер, правка холодного 1 ГиБ

1. Требование `[0, 1 ГиБ)`. При распознавании: `openWholeFileLane` и
   **`scheduleWholeFilePipeline`** — задача ставится до чтения backend
   (неблокирующе, дедуп по `FileID`, очередь та же).
2. Воркер FETCH (производитель) читает и отдаёт порции P, как прежде, —
   путь ответа не изменился. Накопитель отмечает непрерывно прочитанный
   префикс.
3. Исполнитель (вне пула): дожидается готовности первой порции, наблюдает
   посадку по правилу V2 (читатель сажает сам → `skip`, конвейер не
   стартует); посадки нет → открывает `openHydrateFile` (прод —
   `cfapi.OpenHydrateHandle`: один защищённый хендл на файл) и регистрирует
   сессию [0, S) с блоком P.
4. Для каждого диапазона `[off, min(off+P, S))`: дождаться готовности в
   накопителе → `Range(off, length)` → платформа присылает явную джобу ≤ P →
   воркер отвечает монолитом **из накопителя** → диапазон посажен →
   `releaseThrough(end)`: блоки диапазона освобождены.
5. Производитель опережает потребителя не более чем на потолок; при
   отставании посадки старейшие блоки вытесняются — такие диапазоны явные
   джобы читают из стора (корректно, но с повторным чтением: видно по
   `evicted=`).
6. Последний диапазон посажен: `HYDRATE_SUMMARY … result=ok`,
   `FETCH_WHOLE_FILE … result=ok`, `FETCH_WHOLE_LANE … mode=pipeline
   store=1073741824 lane=… evicted=0 peak=… end=ok`.

### Читатель, сажающий данные сам (mmap с обычными флагами, ReadFile целиком)

Накопитель открывается и заполняется ответом (≤ S ≤ потолка либо с
вытеснением). Задача: «после ответа» — первый замер видит посадку → `skip`;
«конвейер» — после готовности первой порции замеры видят рост `OnDiskDataSize`
→ `skip`. Блоки освобождены, запись `end=skip` уровня Debug, `lane=0`.
Второго чтения нет и сегодня — поведение сохранено, цена — краткое удержание.

### Потоковое чтение файла целиком (S2)

Как у V2: ответ стримится, чтение не ждёт; задача «после ответа» по
истечении наблюдения гидратирует файл — теперь из накопителя.

### Отмена и ошибки

- Пользователь закрыл редактор во время конвейера: платформа отменяет
  неявную джобу → ответ отмены на остаток (действующий путь) → терминал
  производителя; явные джобы тоже отменяются → `Range` возвращает ошибку →
  задача `result=err`, `HYDRATE_SUMMARY result=err`, накопитель разрушен при
  уходе последней ссылки.
- Отказ backend у производителя: ответ с кодом отказа, задача в конвейере
  продолжит ranges — явные джобы получат тот же отказ → `Range` ошибкой →
  `result=err`. Доказанное отсутствие объекта → `markPlaceholderBroken` →
  накопитель сброшен (fetch.go:1606-1608).
- Ошибка открытия хендла конвейера → Warn `FETCH_WHOLE_FILE … result=err`.
- `Stop` serve: исполнитель завершается по `stop` без записей, накопители
  сброшены (`closeWholeFileLanes`).

## Key Code Blocks

### pkg/cfprovider/fetch_lane.go `[НОВЫЙ]` — накопитель

```go
const (
	// wholeFileLaneFileCap — потолок удержания одного файла в накопителе.
	// Файл не больше потолка удерживается целиком: явные джобы гидратации
	// читают из накопителя, backend читается один раз. Крупнее — конвейер
	// (fetch_wholefile.go, runWholeFilePipeline) с удержанием окна.
	wholeFileLaneFileCap int64 = 64 << 20
	// wholeFileLaneBudget — потолок всех накопителей провайдера (память
	// сверх существующей). Блок сверх бюджета не публикуется: задание
	// читает backend как без накопителя.
	wholeFileLaneBudget int64 = 256 << 20
)

// wholeFileLane — накопитель одного файла: блоки fetchBlock, прочитанные из
// backend любым заданием файла. Только память (SRS-001#NFR-SEC-1: открытый
// текст на диск не пишется). Порядок блокировок: wholeFileLanes.mu →
// wholeFileLane.mu, обратный запрещён.
type wholeFileLane struct {
	fileID uint64
	path   string
	size   int64 // FileSize требования: чужой размер — мимо накопителя

	mu    sync.Mutex
	refs  int
	dead  bool
	blocks map[int64][]byte // индекс блока → данные
	order []int64          // очередь публикаций: вытеснение старейших
	used  int64

	// fetched — длина непрерывного префикса файла, прочитанного через
	// накопитель (попадание или промах); readIdx — прочитанные блоки впереди
	// префикса. Конвейер ждёт fetched >= конца диапазона.
	fetched  int64
	readIdx  map[int64]bool
	producerDone bool // терминал задания-требования (любой исход)
	changed  chan struct{} // закрывается при каждом изменении fetched/done/dead

	mode    string // after-answer | pipeline | none — ставится задачей
	end     string // ok | skip | err | no-task | reset | stopped
	store, served, evicted, peak int64
}

// wholeFileLanes — реестр накопителей провайдера (ключ — FileID).
type wholeFileLanes struct {
	mu    sync.Mutex
	byFile map[uint64]*wholeFileLane
	used  int64
}

func newWholeFileLanes() *wholeFileLanes

// open — накопитель файла со ссылкой вызывающего. Повторное требование того
// же файла получает существующий накопитель; накопитель с другим размером
// файла или помеченный dead заменяется новым.
func (ls *wholeFileLanes) open(fileID uint64, path string, size int64) *wholeFileLane

// lookup — накопитель для чтений задания (без ссылки): nil — нет файла в
// реестре или размер файла не совпал.
func (ls *wholeFileLanes) lookup(fileID, size int64) *wholeFileLane

// drop — сброс файла: накопитель помечен dead, блоки освобождены, из реестра
// снят; строка диагностики — при уходе последней ссылки (end=reset).
func (ls *wholeFileLanes) drop(fileID uint64)

// publish — копия успешно прочитанного блока; false — не опубликован (dead,
// блок уже есть, бюджет занят другими накопителями). Вытеснение старейших —
// до входа при превышении wholeFileLaneFileCap.
func (ls *wholeFileLanes) publish(l *wholeFileLane, idx int64, b []byte) bool

func (l *wholeFileLane) block(idx int64) ([]byte, bool)
func (l *wholeFileLane) retain()
func (l *wholeFileLane) release() // refs-- ; ноль → строка FETCH_WHOLE_LANE и освобождение
func (l *wholeFileLane) markRead(idx int64) // продвижение fetched
func (l *wholeFileLane) producerFinished()
func (l *wholeFileLane) releaseThrough(off int64) // блоки целиком ниже off
// awaitFetched — true: префикс готов либо производитель закончил (диапазон
// можно гидратировать: недостающие блоки явные джобы читают из backend);
// false — остановка serve.
func (l *wholeFileLane) awaitFetched(ctx context.Context, stop chan struct{}, off int64) bool
```

```go
// wholeFileBlockRanges — чистая функция: разрез [off, off+length) по границам
// блоков fetchBlock, ограниченный размером файла. Пары [начало, конец)
// непересекающиеся, в порядке возрастания, покрывают [off, min(off+length,
// size)), каждая лежит в одном блоке. Пусто, если off >= size или length <= 0.
func wholeFileBlockRanges(off, length, size int64) [][2]int64
```

```go
// laneFile — обёртка хендла backend заданий файла с накопителем (fetchFile).
// Pread: каждый блок диапазона — копия из накопителя (попадание) либо
// inner.Pread ровно блока [начало, min(начало+fetchBlock, size)) с публикацией
// (промах). Для фрагментов задания-требования (выровнены на fetchBlock от
// нуля) промах даёт тот же inner.Pread, что и без обёртки. off >= size —
// (0, io.EOF), как *fs.File.
type laneFile struct {
	lane  *wholeFileLane
	inner fetchFile
}

func (f *laneFile) Pread(ctx meta.Context, b []byte, off int64) (int, error)
func (f *laneFile) Close(ctx meta.Context) syscall.Errno { return f.inner.Close(ctx) }

// ReadCause — причина отказа внутреннего хендла (fail-fast по метке «битый»:
// fetchMissingCause адресует способность *fs.File, fetch.go:1534-1543).
func (f *laneFile) ReadCause() error
```

```go
// fetchWholeFileLaneText — единственная запись FETCH_WHOLE_LANE, одна на
// накопитель, при уходе последней ссылки. store — прочитано из backend через
// накопитель, lane — отдано из накопителя, evicted — вытеснено, peak — пик
// удержания, mode — порядок задачи, end — исход. Уровень: end=ok — Info,
// прочее — Debug.
func fetchWholeFileLaneText(fileID uint64, path string, size int64, mode, end string, store, served, evicted, peak int64) string {
	return fmt.Sprintf("FETCH_WHOLE_LANE fileID=%d path=%s size=%d mode=%s store=%d lane=%d evicted=%d peak=%d end=%s",
		fileID, path, size, mode, store, served, evicted, peak, end)
}
```

```go
// openWholeFileLane — накопитель требования при распознавании (до чтения
// backend): только операции над картой в памяти, без state-запросов. nil —
// реестра нет или путь плейсхолдера не раскрыт (задачи не будет).
func (p *Provider) openWholeFileLane(job *cfapi.FetchDataJob) *wholeFileLane

// wrapLaneFile — накопитель для чтений задания и обёртка хендла: файла нет в
// реестре или размер не совпал — хендл без обёртки.
func (p *Provider) wrapLaneFile(job *cfapi.FetchDataJob, f fetchFile) fetchFile

// dropWholeFileLane — сброс накопителя файла (событие изменения/удаления,
// метка «битый»). closeWholeFileLanes — сброс всех при Stop.
func (p *Provider) dropWholeFileLane(fileID uint64)
func (p *Provider) closeWholeFileLanes()
```

### pkg/cfprovider/fetch_wholefile.go — задача двух порядков

```go
// wholeFileTask — задача явной гидратации файла по требованию «весь файл».
type wholeFileTask struct {
	fileID   uint64
	path     string // локальный путь плейсхолдера (NormalizedPath или индекс)
	size     int64
	lane     *wholeFileLane // накопитель файла; ссылка задачи (nil — тесты V2)
	fileKey  int64          // CF_FILE_ID — ключ сессии конвейера
	pipeline bool           // true — конвейер (поставлена при распознавании)
}

// finishLane — исход задачи на накопителе и снятие ссылки задачи. nil-safe;
// на одном накопителе срабатывает один раз (первый вызов выигрывает), поэтому
// задачу можно передавать по значению, а в runWholeFileHydrate ставить
// отложенный вызов как страховку ранних выходов.
func (t wholeFileTask) finishLane(end string)

// openLaneHydrateFile — прод-реализация openHydrateFile: один защищённый
// хендл на файл (CfOpenFileWithOplock), диапазоны строго последовательно.
func openLaneHydrateFile(path string) (HydrateFile, error) {
	return cfapi.OpenHydrateHandle(path)
}
```

`scheduleWholeFileHydration(job)` сохраняет сигнатуру и текст (задача
порядка «после ответа», ссылка на накопитель задания); `[НОВЫЙ]`
`scheduleWholeFilePipeline(job)` — та же постановка с `pipeline: true` и
`fileKey: job.FileKey`; обе — через общий `[НОВЫЙ]` `enqueueWholeFile(job,
pipeline bool) bool` (дедуп по `FileID`, `select` с `default`, Debug-запись
`result=drop reason=queue-full`).

```go
// runWholeFilePipeline — конвейер (файл крупнее wholeFileLaneFileCap):
// задача поставлена при распознавании, исполнитель идёт вслед за ответом.
func (p *Provider) runWholeFilePipeline(ctx context.Context, stop chan struct{}, t wholeFileTask) {
	start := time.Now()
	first := min(hydrationPortion, t.size)
	if !t.lane.awaitFetched(ctx, stop, first) {
		return // остановка serve: без записей
	}
	switch p.wholeFileSettle(ctx, stop, t) {
	case wholeFileSettleStopped:
		return
	case wholeFileSettleLanded:
		logger.Debugf("%s", fetchWholeFileText(t.fileID, t.path, t.size, "skip", time.Since(start), 0, ""))
		t.finishLane("skip")
		return
	}
	waited := time.Since(start)
	hydrateStart := time.Now()
	err := p.hydrateFollowing(ctx, stop, t)
	dur := time.Since(hydrateStart)
	if errors.Is(err, errWholeFileStopped) {
		return
	}
	if err != nil {
		logger.Warnf("%s", fetchWholeFileText(t.fileID, t.path, t.size, "err", waited, dur, err.Error()))
		t.finishLane("err")
		return
	}
	logger.Infof("%s", fetchWholeFileText(t.fileID, t.path, t.size, "ok", waited, dur, ""))
	t.finishLane("ok")
}

// hydrateFollowing — гидратация вслед за ответом: один защищённый хендл на
// файл, диапазоны P строго по порядку; сессия widening'а с блоком P (диапазон
// P не расширяется RESTART'ом: widening требует len < block,
// hydration.go:137), снимается по завершении. Ровно одна HYDRATE_SUMMARY.
func (p *Provider) hydrateFollowing(ctx context.Context, stop chan struct{}, t wholeFileTask) error {
	f, err := p.openHydrateFile(t.path)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); cerr != nil {
			logger.Warnf("hydrate %s: close hydrate handle: %v", t.path, cerr)
		}
	}()
	var sess *hydrationSession
	if t.fileKey != 0 {
		sess = p.hydration.add(t.fileKey, 0, t.size, hydrationPortion)
		defer p.hydration.remove(t.fileKey, sess)
	}
	ranges := int((t.size + hydrationPortion - 1) / hydrationPortion)
	start := time.Now()
	var herr error
	for off := int64(0); off < t.size; off += hydrationPortion {
		if wholeFileStopped(ctx, stop) {
			return errWholeFileStopped
		}
		end := min(off+hydrationPortion, t.size)
		if !t.lane.awaitFetched(ctx, stop, end) {
			return errWholeFileStopped
		}
		if rerr := f.Range(off, end-off); rerr != nil {
			herr = fmt.Errorf("hydrate %s [%d,%d): %w", t.path, off, end, rerr)
			break
		}
		t.lane.releaseThrough(end)
	}
	jobs, restarts, widening := 0, 0, "na"
	if sess != nil {
		jobs, restarts, widening = sess.summaryState()
	}
	result, errText := "ok", ""
	if herr != nil {
		result, errText = "err", herr.Error()
	}
	text := hydrationSummaryText(t.path, t.size, ranges, time.Since(start), jobs, restarts, widening, result, errText)
	if herr != nil {
		logger.Warnf("%s", text)
	} else {
		logger.Infof("%s", text)
	}
	return herr
}
```

`[НОВЫЙ]` `errWholeFileStopped = errors.New("whole-file task stopped")`,
`wholeFileStopped(ctx, stop) bool`.

`runWholeFileHydrate` (:213-232) сохраняет сигнатуру (задача по значению —
существующие тесты зовут её так) и меняется точечно:

```go
	defer p.wholeFileDone(t.fileID)
	defer t.finishLane("stopped") // страховка ранних выходов; первый вызов выигрывает
	if t.pipeline {
		p.runWholeFilePipeline(ctx, stop, t)
		return
	}
```

Далее путь «после ответа» прежний; перед выходами добавляются
`t.finishLane("skip")` (Landed), `t.finishLane("err")` (отказ `Hydrate`),
`t.finishLane("ok")` (успех). Порядок задачи на накопителе
(`mode=after-answer|pipeline`) ставит `enqueueWholeFile` в момент постановки.

### pkg/cfprovider/provider.go — состояние

```go
	// Накопители требований «весь файл» (change
	// fix-cfapi-whole-file-single-read): реестр и открытие хендла конвейера
	// (прод — openLaneHydrateFile; inject-точка в тестах).
	lanes           *wholeFileLanes
	openHydrateFile func(path string) (HydrateFile, error)
```

В `New` (рядом с `wholeFileCh`, :449): `lanes: newWholeFileLanes()`,
`openHydrateFile: openLaneHydrateFile`. В `Stop` — после слива `wholeFileCh`
(:905-915): `p.closeWholeFileLanes()`.

### pkg/cfprovider/fetch.go — встраивание

До обслуживания (между концом блока widening :643 и `fetchOrRead` :646):

```go
	// Накопитель требования «весь файл» (change
	// fix-cfapi-whole-file-single-read): блоки ответа удерживаются для явных
	// джоб гидратации — backend читается один раз. Только операции над картой
	// в памяти (инвариант I2 V2). Файл крупнее потолка — конвейер: задача
	// ставится здесь, до чтения backend (fetch_wholefile.go).
	var lane *wholeFileLane
	scheduled := false
	if sess == nil && !broken && !job.Cancel.Load() && job.FileID != 0 && wholeFileRequirement(job) {
		lane = p.openWholeFileLane(job)
		if lane != nil {
			defer lane.release()
			if job.FileSize > wholeFileLaneFileCap {
				scheduled = p.scheduleWholeFilePipeline(job)
			}
		}
	}
```

После терминальной `FETCH_JOB` (:773) — уведомление накопителя (любой исход,
включая abandon; уступка полосы возвращает управление раньше и не попадает
сюда):

```go
	if lane != nil {
		lane.producerFinished()
	}
```

Условие постановки V2 после `finish()` (:821-824) получает `!scheduled`
(конвейер, не поставленный при распознавании из-за полной очереди или
занятого файла, получает задачу «после ответа» — страховка V2):

```go
	if !scheduled && status == cfapi.StatusSuccess && !term.hrFail && !broken && sess == nil && !job.Cancel.Load() &&
		job.FileID != 0 && wholeFileRequirement(job) {
		p.scheduleWholeFileHydration(job)
	}
```

`openFetchFile` (:1045-1054) — после успешного `Open`:

```go
	f = p.wrapLaneFile(job, f)
```

`fetchAggAnswer` (:1097-1105), `open`-замыкание — после успешного `Open`
(файлы требования короче B при включённом агрегаторе):

```go
		f = p.wrapLaneFile(job, f)
```

`markPlaceholderBroken` (:1606-1608):

```go
	p.dropWholeFileLane(job.FileID)
```

### pkg/cfprovider/events_apply.go — сброс по событиям

Рядом с каждым `e.p.fetchAgg.resetByIno(ev.GetInode())` (:734, :1038):

```go
		e.p.dropWholeFileLane(ev.GetInode())
```

## Стенд-эксперименты

Исполняет оркестратор **после закрытия текущего прогона гейтов** финальной
сборки (~12:45). Стенд: Windows 26300, Defender исключён. Цель — до
реализации конвейера измерить поведение платформы, которое кодом не
вычисляется, и зафиксировать параметры. Существующие скрипты — база, новых
не требуется: параметров `write-hang-observe.ps1`, `mmap-matrix.ps1`,
`ab-hydrate-test.ps1` и `serve-manual.ps1` достаточно. База гейтов текущей
сборки — текущий прогон (до спайка); после change он повторяется как G0.

### Сборка спайка

Worktree `exp/whole-file-lane-spike` от @9afb487c (кодер, задача 0.1; в
линию не вливается, как `exp/whole-file-spike` V2). Патч ~10 строк в
`pkg/cfprovider/fetch.go` и `fetch_wholefile.go`, переключатель env
`AGIO_SPIKE_WF` (только спайк):

- `schedule` (F1 без наблюдения): в `serveFetchJob` перед `fetchOrRead`
  (:646) при `sess == nil && !broken && !job.Cancel.Load() && job.FileID != 0
  && wholeFileRequirement(job)` вызвать `p.scheduleWholeFileHydration(job)`;
  в `runWholeFileHydrate` пропустить `wholeFileSettle` и сразу вызвать
  `p.store.Hydrate`. Существующий вызов после `finish()` остаётся — дедуп по
  `FileID` даёт одну задачу.
- `schedule-observe` (F1 с наблюдением): то же, но `wholeFileSettle`
  сохранён.
- Значение не задано — поведение линии (V2).

Debug-запись `SPIKE_WF mode=<…>` при старте serve. Проверка: BUILD, VET, TEST.

### Подготовка

1. Остановить приложение и движок (оркестратор). Собрать спайк: `BUILD`
   (tags `T`, `CGO_ENABLED=0`) в `%TEMP%\jfs-build\juicefs-cfapi-spike.exe`.
2. Задать режим: `$env:AGIO_SPIKE_WF = 'schedule'` в сессии запуска.
3. `serve-manual.ps1 -ExePath <спайк>` — движок с `--verbose`, лог
   `%TEMP%\jfs-build\serve-verbose-HHMMSS.log(.err)`; `$env:JFS_ENGINE_LOG =
   <лог>` для скриптов шагов. Остановка — `stop-manual.ps1`.
4. Перед каждым шагом — холодный файл: скрипты создают свой файл и ждут
   дегидратации (`Get-CfProbe`: REPARSE + RECALL, `alloc=0`). Для 512/1024
   МиБ подготовить файл заранее отдельным запуском
   `write-hang-observe.ps1 -FileMiB N -Keep` (его потолок ожидания
   дегидратации — 300 с; при выходе по потолку повторить шаг правки позже).
5. Свободное место тома — не менее 3 × размера крупнейшего файла; выгрузка
   1 ГиБ через движок — минуты.

### Измерения (как считать)

```powershell
$log = '<лог serve --verbose>'
# fileID файла — из строки колбэка
$id = (Select-String -Path $log -Pattern ('FETCH_DATA: .*fileID=(\d+) .*path="' + [regex]::Escape($file) + '"') |
       Select-Object -First 1).Matches[0].Groups[1].Value
# GET стора по файлу (ключ chunks/…/<id>_<индекс>_<размер>), форма RANGE = незашифрованный том
(Select-String -Path $log -Pattern ("GET chunks/\S+/{0}_\d+_\d+" -f $id)).Count
Select-String -Path $log -Pattern ("GET chunks/\S+/{0}_\d+_\d+" -f $id) | Select-Object -First 3
# порядок событий: явные колбэки (flags=0x2) против терминала неявной джобы
Select-String -Path $log -Pattern ('fileID={0} .*flags=0x2|FETCH_JOB .*fileID={0} .*phase=(completed|canceled|failed)' -f $id)
Select-String -Path $log -Pattern 'CANCEL_FETCH_DATA|fetch-watchdog|fetch first byte timeout|FETCH_WHOLE_FILE|HYDRATE_SUMMARY'
```

Числа операции — из вывода шага: `editor> flush <ms>` (`write-hang-observe.ps1`),
`map=<ms>` / `-> ok` / ошибка (`mmap-matrix.ps1`), ежесекундные строки
`+N.Ns attrs=[…] alloc=<байт>` — время первого `alloc>0` и ход посадки.

### Шаги

| # | Режим | Шаг | Что фиксируется |
|---|---|---|---|
| X0 | линия (V2) | `ab-hydrate-test.ps1 -FileMiB 64`; правка `write-hang-observe.ps1 -FileMiB 64` | Форма `GET chunks/…`: `RANGE(off,len)` — незашифрованный том; без RANGE — шифрованный/сжатый. База счёта: правка V2 = 2 × 16 GET, CLI-гидрация = 16 |
| X1 | `schedule` | `write-hang-observe.ps1 -FileMiB 256 -MaxSec 240` | **X-A:** приходят ли `flags=0x2` до `phase=completed` неявной джобы; идут ли порции ответа без остановок (каденс `FETCH_JOB … phase=piece`, нет Warn watchdog/first-byte); `CANCEL_FETCH_DATA` (`match=`); `Flush` и исход правки; время первого `alloc>0`; число GET (128 = чтения не совпали; меньше — совпали) |
| X2 | `schedule` | `mmap-matrix.ps1 -SizesMiB 256 -Flags 1048576 -TimeoutSec 240` | То же для sequential-отображения; ошибка/`map=<ms>` |
| X3 | `schedule-observe` | правка 256 МиБ | **X-B:** `FETCH_WHOLE_FILE … waited=` ≈ 1250 мс — STANDARD-запрос исполнителя при неотвеченном требовании не блокируется; ≫ 1250 мс — блокируется до ответа |
| X4 | `schedule` | `mmap-matrix.ps1 -SizesMiB 256 -Flags 0 -TimeoutSec 240` | **X-C:** читатель, сажающий сам, при параллельной явной гидратации: отмены, ошибки, время против базы V2 (25.9 с) |
| X5 | `schedule` | правка 512 МиБ и 1024 МиБ; seq-mmap 1024 МиБ (`-TimeoutSec 900`) | **X-D:** переживает ли операция > 120 с при растущем `alloc`; момент ошибки 426/повтора; доведена ли посадка. **X-E:** отменяет ли платформа неявную джобу после начала посадки |
| X6 | `schedule` | любой шаг выше | Число `fetch-phase=probe` против `probe-skip` на файл — цена FETCH-пробы при мелких диапазонах |

Все шаги X0–X6 — на ручном serve (`--verbose`): только там видны `GET chunks/…`,
`FETCH_JOB`, `FETCH_DATA … flags=` и `CANCEL_FETCH_DATA:`.

### Критерии выбора варианта

| Вопрос | Положительный исход | Отрицательный исход — что отменяет |
|---|---|---|
| **X-A** — явные колбэки при неотвеченном требовании | `flags=0x2` приходят до терминала неявной джобы, ответ без остановок, без CANCEL, операция доведена → **конвейер реализуется** (группы 1B, 2B) | Колбэки не приходят до ответа, либо ответ стопорится, либо CANCEL/сбой операции → **конвейер снимается целиком**: задачи 1B.x, 2B.x не выполняются; дельта переформулируется (proposal.md «Capabilities», tasks.md 0.9) |
| **X-B** — STANDARD-запрос в конвейере | `waited` ≈ 1250 мс → наблюдение посадки остаётся в `runWholeFilePipeline` | `waited` ≫ 1250 мс → из конвейера наблюдение убирается (задача 1B.4: без `wholeFileSettle`); тогда обязателен положительный X-C |
| **X-C** — читатель в конвейере | без отмен и ошибок, время ≤ база + 1 с | отмены/ошибки: при положительном X-B наблюдение остаётся (читатель уходит в `skip`); при отрицательном X-B — конвейер снимается |
| **X-D** — терпение > 120 с при прогрессе посадки | операция 512/1024 МиБ доведена без ошибки → гейт G6: «первая попытка без ошибки» | таймаут 120 с независимо от прогресса → конвейер всё равно даёт ≈ время ответа; G6 формулируется как W2 V2 (первая попытка может таймаутиться, файл гидратирован, повторная успешна) |
| **X-E** — отмена неявной джобы после начала посадки | производитель остановлен раньше конца → `producerFinished` по отмене уже предусмотрено; остаток явные джобы читают из стора — по-прежнему один раз | не наступает → путь без изменений |
| **X0** — шифрование тома | влияет только на трактовку счёта GET (singleflight одновременных) | F4 дополнительно ломает first-touch (Rejected Contours) — решение то же |

### Что пересматривается по исходам

- `wholeFileLaneFileCap` (64 МиБ), `wholeFileLaneBudget` (256 МиБ): по
  `peak=` и `evicted=` записи `FETCH_WHOLE_LANE` на гейтах G4–G6. `evicted>0`
  при конвейере — посадка отстаёт от ответа: потолок файла растёт в пределах
  бюджета; не помогает — вопрос владельцу (Open Questions).
- Наблюдение посадки в конвейере: X-B.
- Диапазон конвейера P (8 МиБ): по X6 — если FETCH-проба на каждый диапазон
  даёт заметный шторм `fetch-phase=probe`, диапазон укрупняется до W с
  сохранением порционной доставки.
- Формулировка G6 для 1 ГиБ: X-D.
- Сам конвейер: X-A, X-C.

### Исходы стенд-экспериментов

Заполняет оркестратор по шагам 0.3–0.9 tasks.md (до реализации групп 1B, 2B).

| # | Исход (числа, строки лога) | Вердикт | Что меняет в change |
|---|---|---|---|
| X0 | форма `GET chunks/…`; счёт на правку V2 / CLI-гидрацию 64 МиБ | том шифрованный / незашифрованный | трактовка счёта GET |
| X-A | первые `flags=0x2` против `phase=completed`; остановки ответа; `CANCEL_FETCH_DATA … match=`; `Flush`; первый `alloc>0` | конвейер реализуется / снимается | группы 1B, 2B; дельта-спека |
| X-B | `FETCH_WHOLE_FILE … waited=` в режиме `schedule-observe` | наблюдение остаётся / убирается | задача 1B.4 |
| X-C | рабочее mmap 256 МиБ: отмены, ошибки, время | читатель безопасен / нет | при отрицательных X-B и X-C конвейер снимается |
| X-D | правка 512/1024 МиБ: исход, время, `alloc` в момент исхода | ожидание > 120 с переживается / нет | формулировка G6 (4.7) |
| X-E | отменялась ли неявная джоба после начала посадки | да / нет | без изменений (путь предусмотрен) |
| X6 | `fetch-phase=probe` против `probe-skip` на файл | шторма нет / есть | диапазон конвейера P или follow-up |

Решение: конвейер — реализуется / снимается; наблюдение — остаётся /
убирается; `wholeFileLaneFileCap` = __ МиБ; `wholeFileLaneBudget` = __ МиБ.

## Invariants

- **L1 — ответ без изменений.** Для всякой FETCH_DATA-джобы статус, данные,
  число `CfExecute`, бюджеты часов, порядок ответов те же, что до change;
  накопитель меняет только источник байт. RESTART_HYDRATION на требование
  «весь файл» не выпускается.
- **L2 — путь ответа не ждёт.** Открытие накопителя, поиск и публикация
  блока — операции над памятью под короткими блокировками, без I/O; до
  `finish()` — ни одного `StandardInfoOf`, `StatOf`, `Hydrate`,
  `CfHydratePlaceholder`.
- **L3 — память ограничена.** Сумма удержаний ≤ `wholeFileLaneBudget`, на
  файл ≤ `wholeFileLaneFileCap`; блок освобождается при вытеснении, сбросе и
  уходе последней ссылки. Файл 1 ГиБ не требует 1 ГиБ RAM.
- **L4 — только память.** Блоки накопителя — открытый текст в куче Go (как
  буферы окон агрегатора, fetch_aggregator.go:1311); на диск не пишутся
  (SRS-001#NFR-SEC-1).
- **L5 — изоляция пула.** `CfHydratePlaceholder` вызывает только горутина
  исполнителя; воркер FETCH_DATA — только чтение через обёртку.
- **L6 — аккуратность данных.** В накопитель попадает только успешно
  прочитанный блок; несовпадение размера файла — чтение мимо накопителя;
  изменение содержания, удаление и метка «битый» сбрасывают накопитель.
- **L7 — отказ = отсутствие попадания.** Любой отказ внутри накопителя
  переводит задание на чтение backend; на ответ FETCH_DATA не влияет.
- **L8 — инварианты V2.** I1–I7 design.md `fix-cfapi-write-cold-placeholder`
  действуют без изменений.

## Decisions & Rationale

| # | Решение | Обоснование | Альтернатива, отклонённая |
|---|---|---|---|
| D1 | Накопитель в `pkg/cfprovider` — обёртка `fetchFile` | Единственная точка, где сходятся оба читателя (`openFetchFile` и `open` агрегатора); ноль правок `pkg/chunk`/`pkg/fs`/`pkg/vfs` | Кэш стора (F4), правка `pkg/chunk` |
| D2 | Блок = `fetchBlock` (4 МиБ) | Фрагменты задания-требования выровнены на B от нуля: промах даёт тот же `inner.Pread`, что без обёртки (D1 → I1); явные джобы с невыровненных границ режутся по блокам | Буфер порций (F2 в исходной формулировке): границы не совпадают |
| D3 | Двусторонний накопитель: публикует тот, кто первый прочитал | Не зависит от того, кто впереди; перекрытия и повторные требования (повтор запроса через 120 с) читают из накопителя | Только ответ публикует |
| D4 | Потолок 64 МиБ на файл, бюджет 256 МиБ | Память сверх существующей ограничена; 64 МиБ покрывает файлы, где повторное чтение стоит секунды; бюджет — 4 файла на потолке | Без потолка (1 ГиБ RAM); 32 МиБ (не покрывает 64 МиБ) |
| D5 | Файлы ≤ потолка — порядок V2 без изменений | Доказан на стенде (P2–P6); там, где файл целиком удержан, конвейер ничего не даёт, кроме риска | Конвейер для всех размеров |
| D6 | Файлы > потолка — конвейер: производитель ведёт, потребитель ждёт вне пула | Потребитель вне пула не отнимает воркеров у производителя; ответ идёт прежним путём — тишина < 60 с сохранена | Потребитель ведёт (F3): взаимоблокировка пула (Rejected Contours) |
| D7 | Конвейер — последовательные диапазоны P на одном хендле (`cfapi.OpenHydrateHandle`) | Веер F читает с F позиций сразу и опережает производителя на ~S/2 (256/6 ≈ 44.7 МиБ на диапазон): удержание выросло бы до сотен МиБ. Один хендл — требование «CLI-гидрация держит один защищённый хендл на файл» (fix-cfapi-cancel-key-aliasing); диапазон P = один FETCH явной гидратации (operations.go:516-519) | `osStore.Hydrate` веером, стартованный при распознавании (F1) |
| D8 | Сессия конвейера с блоком P | Явная джоба ≤ P не попадает в `sessionOnTheFly` (STANDARD-запрос на пути ответа при неотвеченном требовании — инцидент 12.12) и не расширяется RESTART'ом до W (hydration.go:137) | Без сессии; сессия с блоком W |
| D9 | Наблюдение посадки в конвейере — после готовности первой порции, по правилу V2 | Читатель, сажающий сам, виден на первом замере и уходит в `skip` (P5 V2); после ответа наблюдать поздно | Без наблюдения: явная гидратация для всех требований, включая читателей |
| D10 | Вытеснение старейших, без противодавления | Ответ никогда не ждёт накопитель (L2); отставание посадки выражается в `evicted=`, а не в стопе ответа | Противодавление |
| D11 | Отказ производителя не останавливает конвейер | После отмены неявной джобы посадка может быть ещё нужна (X-E); недостающие блоки явные джобы читают из стора — по-прежнему один раз | Остановка задачи по терминалу производителя |
| D12 | Сброс накопителя — в точках сброса окон агрегатора | Те же факты устаревания (содержание записи заменяется, файл удаляется); design.md add-fetch-aggregator D11 | Без сброса: устаревшие байты в явных джобах |
| D13 | Диагностика — отдельная запись `FETCH_WHOLE_LANE` | Текст и уровни `FETCH_WHOLE_FILE` — контракт гейтов и текстов `FETCH_AV_STALL`; существующий golden-тест не переписывается | Расширить `FETCH_WHOLE_FILE` ключами |
| D14 | Порядок задаётся размером файла константой, без флагов и env | Переключателей нет по правилам линии; исход спайка определяет, какие задачи выполняются | Флаг serve |

## Integration Points

- **`osStore.Hydrate`.** Вызывается задачами ≤ потолка, как в V2; для
  крупных файлов при конвейере не вызывается — поток `hydrateFollowing`
  пишет свою `HYDRATE_SUMMARY` тем же текстом.
- **Реестр сессий.** Конвейер держит сессию [0, S) с блоком P на время
  потока; её удаление вызывает `onRemove` → `fetchAgg.resetFile` (provider.go
  :647-650) — как у всякой сессии. Требование, повторённое платформой при
  живой сессии, обслуживается как сессионная джоба, без новой задачи.
- **Адресация отмены.** Не меняется. Явные диапазоны P не равны диапазону
  требования `[0, S)` при S > P, поэтому отмена явной джобы не адресуется
  производителю; отмена производителя обрабатывается действующим путём.
- **FETCH-проба.** Действует: во время ответа явные джобы видят живую
  гидратацию файла и пробу пропускают (fetch.go:868-886,
  `probeSkipForLiveHydration`); последняя джоба серии пробует всегда. Цена
  при мелких диапазонах — X6.
- **Агрегатор.** Для требования короче B при включённом агрегаторе хендл
  окна обёрнут; якорное чтение равно [0, S) — тот же `inner.Pread`. Окна
  агрегатора и накопитель удерживают один файл независимо.
- **Детектор AV-stall.** Явные джобы исключены флагом; пара «монолит →
  поздний отказ» после change не образуется чаще, чем в V2.
- **Выгрузка.** Не участвует: правка доезжает до close → `runIngest`, как в V2.
- **`Stop`.** Исполнители завершаются по `stop`; накопители сброшены после
  `awaitWorkers`. Заблокированный в `Range` исполнитель — тот же приём, что
  R7 V2.
- **Стенд.** Defender исключён. Info-лог движка под приложением содержит
  `FETCH_WHOLE_LANE … end=ok` и `HYDRATE_SUMMARY` — гейты читают их; счёт
  GET — только в `--verbose`.

## Stand Gates

Стенд: Windows 26300, движок линии с change под приложением (Info-лог),
Defender исключён. Порог времени — `T_max(S) = max(10 с, S / 1.6 МиБ/с)`
(D13 V2). Критерий однократного чтения — поле `store=` записи
`FETCH_WHOLE_LANE`: `store == size`. В Info-логе видны только `FETCH_WHOLE_FILE`,
`FETCH_WHOLE_LANE` (end=ok) и `HYDRATE_SUMMARY` — гейты формулируются через них
и исход операции; `FETCH_CANCEL`, `FETCH_JOB` и счёт GET — только в
`--verbose` (диагностика при разборе). Пороги — tasks.md, группа 4.

| # | Проверка | Порог |
|---|---|---|
| G0 | Гейты V2 без регрессии: `gates-wholefile.ps1` (W1–W6, H1, H2) | все PASS |
| G1 | Правка холодного 4 МиБ (W1) | `Flush` ≤ 5 с, правка сохранена, `FETCH_WHOLE_LANE … mode=after-answer store=4194304 end=ok` |
| G2 | Правка холодных 16 и 64 МиБ | `Flush` ≤ `T_max(S)`, `store == size`, `evicted=0` |
| G3 | seq-mmap 16 МиБ ×3, 64 МиБ | время ≤ `T_max(S)`, без 426, `store == size` |
| G4 | Правка холодного 256 МиБ (конвейер) | `Flush` ≤ `T_max(S)` без ошибки платформы; `mode=pipeline store == size`; `evicted=0` (иначе пересмотр D4) |
| G5 | seq-mmap 256 МиБ (конвейер) | время ≤ `T_max(S)`, без ошибки 426; `alloc == size`; `FETCH_WHOLE_FILE … result=ok`, `HYDRATE_SUMMARY … result=ok`, `mode=pipeline store == size` |
| G6 | Правка холодного 1 ГиБ | `store == 1073741824`; исход операции — по X-D (tasks.md 4.6) |
| G7 | Рабочее mmap (flags 0) 16 и 256 МиБ (W5a/W5b) | без гидратации движком: `FETCH_WHOLE_LANE … lane=0 end=skip` (Debug — виден только в `--verbose`; под приложением — отсутствие `FETCH_WHOLE_FILE … result=ok|err` и `HYDRATE_SUMMARY`), время ≤ база + 1 с |
| G8 | Ленивое чтение, CLI-гидрация 64/256 МиБ (H1/H2) | без изменений; ни одной `FETCH_WHOLE_LANE` вне требования «весь файл» |
| G9 | Отмена: закрыть редактор при конвейере 256 МиБ | `FETCH_WHOLE_FILE … result=err` и `HYDRATE_SUMMARY … result=err` (Warn), следующая правка успешна |
| G10 | Нет шторма и утечки: 100 правок холодных файлов ≤ 16 МиБ; память serve и число горутин до/после | одна `FETCH_WHOLE_LANE` на файл; рабочая группа serve возвращается к базе ± 10 % после последней задачи |

## Risks

| # | Риск | Митигация |
|---|---|---|
| R1 | Платформа не выпускает явные колбэки при неотвеченном требовании либо рвёт операцию | Конвейер включается только по X-A/X-C; при отрицательном исходе остаётся порядок «после ответа» (повторное чтение для файлов > потолка — Open Questions O1) |
| R2 | Посадка в конвейере отстаёт от ответа: вытеснение и повторное чтение части блоков | `evicted=` в диагностике; пересмотр потолка (D4); в пределе — порядок V2 по времени |
| R3 | STANDARD-запрос наблюдения блокируется при неотвеченном требовании (инцидент 12.12) | Исполнитель не держит воркера и не должен ответа — циклического ожидания нет; X-B; при блокировке наблюдение из конвейера убирается |
| R4 | Явная гидратация поверх читателя, сажающего самостоятельно (рабочий mmap крупного файла) | Наблюдение посадки (D9) уводит в `skip`; X-C; гейт G7 |
| R5 | Платформенное ожидание ~120 с на 1 ГиБ: первая попытка таймаутится | Время ≈ ответа вместо суммы; X-D; G6 формулируется по исходу; файл гидратирован, повторная попытка проходит |
| R6 | Рост памяти при потоке требований от читателей (каждое открывает накопитель) | Бюджет 256 МиБ; `skip` на первом замере разрушает накопитель; G10 |
| R7 | Устаревшие байты: содержание файла изменилось между ответом и гидратацией | Сброс в точках событий и метки «битый» (D12); окно жизни накопителя — время задачи |
| R8 | Alias inode: другой файл с тем же `FileID`, пока накопитель жив | Проверка размера файла при каждом lookup (несовпадение — мимо накопителя); сброс по событию удаления; окно жизни накопителя — время задачи; выделение inode метой не проверялось — при подозрении добавить в lookup сверку пути |
| R9 | FETCH-проба на каждый диапазон P конвейера — лишние List backend | Живая гидратация файла пропускает пробу; X6; при шторме диапазон укрупняется до W |
| R10 | Обёртка теряет `ReadCause` → потеря fail-fast по метке «битый» | `laneFile.ReadCause` делегирует; тест 2.3; grep-проверка задачи 3.9 |
| R11 | Двойная память малого файла при включённом агрегаторе (окно + накопитель) | ≤ B на файл на срок задачи; G10 |
| R12 | `CfHydratePlaceholder` исполнителя зависает | Исполнитель не занимает слот воркера; `Stop` ограничен `stopWait` (R7 V2) |

## Rollback

Персистентного состояния нет: откат — revert и пересборка. Файлы,
гидратированные за время работы change, остаются гидратированными (штатное
состояние плейсхолдера).

## Open Questions

- **O1 — файлы > потолка при отрицательном X-A.** Остаются с повторным
  чтением сверх потолка. Вопрос владельцу: принять как остаток либо
  открыть отдельный change (единственный оставшийся контур — кэш стора с
  ценами из Rejected Contours).
- **O2 — параметры потолков.** 64/256 МиБ — до гейтов G4–G6 (`peak=`,
  `evicted=`).
- **O3 — X6.** Цена FETCH-пробы при диапазоне P.
- **O4 — архивация.** Дельта адресует требования невлитой дельты V2: архивация
  этого change — строго после архивации `fix-cfapi-write-cold-placeholder`.
  Если `openspec validate --strict` не примет MODIFIED требований, которых
  ещё нет в `openspec/specs/`, — сначала архивировать V2.
- **O5 — чистота дерева.** `git status` worktree не выполнялся (у архитектора
  нет Bash): строки кода сверены чтением файлов @9afb487c. Перед apply
  основная сессия проверяет, что дерево без незакоммиченных правок.
