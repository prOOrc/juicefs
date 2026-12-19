# Proposal: fix-cfapi-write-cold-placeholder

## Why

Дефект P1 движка CfAPI (стенд 19.12.2026 08:10–09:43, Windows 26300, живой serve,
Defender исключён — антивирус ни при чём): **операции чужого процесса над
дегидрированным (холодным) плейсхолдером, требующие данных файла на диске,
завершаются двумя таймаутами по 60 с и теряются**.

- **A.** Редактор: `Open(ReadWrite)` 17 мс → `WriteByte` 7 мс → `Flush` висит
  60.5–121.3 с → «The cloud operation was not completed before the time-out
  period expired» → `Close` — то же; правка теряется. Независимо от способа
  дегидратации и от предварительного ленивого чтения всего файла.
- **B.** Монолит 4 МиБ отвечен успешно (`status=0x0 hresult=0x0`) за < 1.5 с,
  но `alloc=0` всё время висяка; между джобой на +1 с и джобой на +123 с
  фильтр не присылает ни одного колбэка.
- **C.** Размер не влияет: холодные 1 МиБ / 16 МиБ / 128 МиБ → `Flush` 60.6 /
  121.1 / 120.9 с, ошибка, `alloc=0`, правка теряется (порционная доставка не
  лечит).
- **D.** Явная гидратация во время висяка спасает запись: `clouddrive hydrate
  PATH` на +8 с → exit 0 за 560 мс, `alloc` 0 → 4194304, `Flush` завершился
  через ~0.6 с после гидратации, правка на месте, выгрузка доведена.
- **E.** Читатели сажают данные сами: ReadFile целиком холодного 1 МиБ →
  `alloc` = размер на +297 мс; ranged-чтение 256 КиБ → `alloc` = 262144; mmap
  (flags 0) 4–64 МиБ → 0.5–5.9 с, `alloc` = размер.
- **F.** Тот же класс у читателя: открытие холодного плейсхолдера с
  `FILE_FLAG_SEQUENTIAL_SCAN` + `CreateFileMapping` → 120.9 с → ошибка 426
  (`ERROR_CLOUD_FILE_ACCESS_DENIED`), `alloc=0` (3/3 на 16 МиБ); тот же файл с
  flags 0 / `WRITE_THROUGH` / `RANDOM` — mmap OK ~2 с. Так открывают файлы
  антивирус, обработчики свойств и миниатюр Explorer, индексатор поиска, плееры
  и NLE.
- **G.** Регистрация: HydrationPolicy Progressive + modifier StreamingAllowed
  (0x2) (cmd/clouddrive.go:602-605). Без Streaming требование файла целиком
  завершается полной гидратацией.
- **H.** (0.8) Форма требования у триггеров одинакова (`off=0 len=FileSize
  optional=0+0 flags=0x0`; рабочий mmap — та же форма, но данные сажаются).
  ReadFile под `FILE_FLAG_SEQUENTIAL_SCAN` идёт без stall (808 мс и 226 мс,
  `alloc=0`) — stall только при отображении секции. Опыт с гидратацией из CLI
  (`clouddrive hydrate` на +5 с при висящем отображении → `CANCEL_FETCH_DATA`,
  ошибка 398) оказался свойством пути CLI (регрессия stale-cancel линии
  int-d063b628 — отдельный change `fix-cfapi-stale-cancel`), а не механизма.
  `initiator=self` во всех строках трассы.
- **I.** (0.9, spike) RESTART_HYDRATION на неявное требование отвергается
  платформой (`HRESULT 0x8007017C`): рестарт применим только к провайдерам с
  политикой FULL. Явная гидратация из движка после ответа лечит оба триггера:
  правка 4 МиБ — `Flush` 2.5 с; правка 256 МиБ — 78.2 с, правка сохранена;
  sequential-отображение 16 МиБ — 4.7–6.3 с (3/3), 256 МиБ — 71.8 с; рабочие
  mmap 16 и 256 МиБ — гидратация не пускается.

Диагноз (design.md, «Root Cause»): класс дефекта — **требование платформы «весь
файл» без самостоятельной посадки данных**, с двумя известными триггерами —
открытие на запись и создание секции после `FILE_FLAG_SEQUENTIAL_SCAN`.
Платформа выражает его неявным FETCH_DATA `[0, FileSize)`; при
`StreamingAllowed` ответ движка корректен, но данных на диске не появляется, и
ожидание завершается ошибкой. Обычные читатели при этом сажают данные сами.
Явная гидратация кладёт данные на диск и освобождает ожидающую операцию —
и запись, и создание секции (D, I) — единственный доказанный на стенде способ.

Приоритет владельца: «гидратация/дегидрация как часы» — правка холодного файла
обязана работать; ленивое чтение и явная гидратация — без регрессии.

## What Changes

- **Распознавание требования «весь файл».** Thunk FETCH_DATA копирует
  `CF_CALLBACK_INFO.FileSize` в задание (`cfapi.FetchDataJob.FileSize` `[НОВЫЙ]`
  поле). Требованием считается задание с `RequiredOffset == 0`,
  `RequiredLength == FileSize`, `FileSize >= wholeFileFloor` (1), без флага
  `CallbackFetchDataFlagExplicitHydration`. Инициатор (`ConnectionKey`) не
  используется; верхнего потолка размера нет.
- **Явная гидратация по требованию «весь файл».** После **успешного ответа** на
  такое задание (вне сессии, без метки «битый», без отмены) движок ставит
  задачу — неблокирующе, не более одной задачи на `FileID` одновременно.
  Задачу исполняют горутины **вне пула воркеров FETCH_DATA**
  (`wholeFileWorkers` = 32, очередь 1024).
- **Наблюдение посадки данных вместо фиксированной паузы.** Исполнитель читает
  `OnDiskDataSize` через 250 мс и не дольше 1 с: если читатель посадил данные
  (значение равно размеру файла или подрастает) — задача завершается без чтения
  backend; если посадки нет — вызывается существующий `osStore.Hydrate`
  (сессия widening'а, `CfHydratePlaceholder` через `CfOpenFileWithOplock`,
  сводка `HYDRATE_SUMMARY`).
- **Диагностика** `FETCH_WHOLE_FILE` — одна строка на задачу:
  `result=skip` (Debug), `result=ok` (Info), `result=err` (Warn), при отказе
  постановки — `result=drop reason=queue-full` (Debug). Новых маркеров
  `[progress]` нет.

Не меняется: форма ответа FETCH_DATA (монолит, порции ≤ P, агрегатор, полосы,
backoff, мгновенный отказ по метке «битый»), RESTART_HYDRATION и его гварды,
детектор AV-stall (`avstall.go`), политики и модификаторы регистрации, флаги
подключения, грамматика `[progress]`, argv команд.

## Non-goals

- НЕ менять форму ответа на FETCH_DATA: монолит/порции/агрегатор/сессии — как
  прежде; ровно один `CfExecute` на задание (порционные — без финального).
- НЕ вводить fail-fast отказ на требование «весь файл» (пользователь получил бы
  ошибку чтения; легальные whole-file запросы неотличимы по одному запросу).
- НЕ отвечать RESTART_HYDRATION на требование «весь файл»: вариант V3 отклонён
  платформой (`0x8007017C`, дизайн — design.md «Отклонённый вариант V3»).
- НЕ устранять двойное чтение больших файлов (кэш долей ответа, параллельный
  старт гидратации до ответа) — follow-up с оценкой в design.md («Follow-up»).
- НЕ менять модификаторы и политики регистрации (`cloudDriveRegister`): НЕ
  отключать Streaming (0x0), НЕ добавлять 0x4/0x8, НЕ переводить на Partial.
- НЕ включать `ConnectFlagRequireProcessInfo`, НЕ маршаллить `CFProcessInfo`.
- НЕ добавлять env-переключатели, CLI-флаги, файлы состояния, журналы;
  переключатель spike-сборки в линию не переносится.
- НЕ пересоздавать плейсхолдеры; НЕ добавлять канал управления serve; НЕ вызывать
  `CfDehydratePlaceholder`, `CfRevertPlaceholder`; НЕ удерживать oplock-гейт; НЕ
  переводить на pin → unpinned; НЕ настраивать Defender.
- НЕ менять детектор AV-stall (`pkg/cfprovider/avstall.go`, его тексты, маркер и
  файл состояния): снятие гварда инициатора и тексты `FETCH_AV_STALL` — итерация 2
  change `fix-cfapi-av-scan-stall` (группа 9 его tasks.md).
- НЕ исправлять регрессию stale-cancel пути CLI (`clouddrive hydrate`) —
  отдельный change `fix-cfapi-stale-cancel`; здесь только ссылка.
- НЕ править `pkg/meta`, `pkg/vfs`, `pkg/chunk`, `pkg/fs`, gRPC-контракты; НЕ
  добавлять зависимости в go.mod, НЕ использовать replace.
- НЕ переписывать существующие тесты (fetch_test.go, fetch_run_test.go,
  fetch_diagnostics_test.go, fetchagg_test.go, fetch_onthefly_test.go,
  fetch_widen_test.go, fetch_lanes*_test.go, hydrate_explicit_test.go,
  fetch_broken_test.go, avstall_test.go, pkg/cfapi/*_test.go).
- НЕ менять автовыгрузку, коммит FETCH-гидрации, needsResize, дегидратацию.
- App-сторона, инсталлятор, релиз — вне change.

## Related Requirements

BRD для agio Drive отсутствует — зафиксировано в `specs/index.md` («Замечания»:
бизнес-контекст живёт в архитектурном плане v13, changes ссылаются на SRS-001 и
ADR напрямую). SRS-001 (шифрование) к предмету отношения не имеет.

| Requirement | Якорь | Связь |
|---|---|---|
| ADR-005 Windows-транспорт V3 — провайдер Cloud Files API на Go | specs/decisions/ADR-005-cfapi-provider-windows-transport.md | Условие работоспособности нативных плейсхолдеров: запись и sequential-отображение холодного файла |
| Гидратация по требованию | openspec/specs/domain-cfapi-provider/spec.md:201 | Ответ на требование «весь файл» не меняется; добавляется пост-шаг — задача явной гидратации |
| Плейсхолдеры из метаданных hub | spec.md:103 | «Файл-плейсхолдер … остаётся дегидрированным: чтение приводит к FETCH_DATA» — чтение по-прежнему лениво; правка более не теряется |
| Выгрузка новых и изменённых файлов | spec.md:255 | Правка холодного файла доезжает до выгрузки (сегодня теряется до close) |
| Явная гидратация pinned-плейсхолдеров движком | spec.md:1872 | Исполнитель переиспользует `osStore.Hydrate` (тот же примитив, что pin/revalidate) |
| Явная гидратация безопасна при истории AV cldapi | spec.md:2017 | `CfHydratePlaceholder` — хендл от `CfOpenFileWithOplock`, вне FETCH-колбэк-потоков: исполнитель им и является |
| Изоляция пула гидратации | spec.md:816 (+ невлитая дельта add-fetch-worker-release-antihang) | Воркеры FETCH_DATA по-прежнему не вызывают `CfHydratePlaceholder` — только исполнитель |
| Не-блокирующая проба FETCH | spec.md:1376 | Задача ставится после `finish()`; на пути ответа нет ни одного state-запроса |
| Итоговый лог-поток явной гидратации | spec.md:2006 | Сводка `HYDRATE_SUMMARY` остаётся одной на поток `osStore.Hydrate` |
| fetch-job-diagnostics | spec.md:1819 | `FETCH_WHOLE_FILE` дополняет, не заменяя `FETCH_JOB` |
| Формат и уровень маркеров | spec.md:965 | Новых маркеров `[progress]` нет |
| fix-cfapi-fetch-fail-fast (невлитая дельта) | openspec/changes/fix-cfapi-fetch-fail-fast/specs/domain-cfapi-provider/spec.md | Мгновенный отказ по метке «битый» остаётся раньше требования «весь файл» |
| fix-cfapi-av-scan-stall (код в линии, дельта не архивирована) | openspec/changes/fix-cfapi-av-scan-stall/specs/domain-cfapi-provider/spec.md | После change пара «монолит → таймаут» не возникает при успешной гидратации; снятие гварда инициатора, тексты `FETCH_AV_STALL` и runbook — итерация 2 того change (группа 9 его tasks.md, worktree `fix-cfapi-followups`) |
| fix-cfapi-stale-cancel (проектируется, отдельный архитектор) | — | Регрессия пути CLI `clouddrive hydrate`: отмена при живом ожидающем отображении; `osStore.Hydrate` — тот же примитив, что у CLI; в движке отмены нет (design.md, R1) |

## Capabilities

### New Capabilities

Нет.

### Modified Capabilities

- `domain-cfapi-provider` — только `## ADDED Requirements`: «Требование весь
  файл распознаётся по размеру файла колбэка», «Явная гидратация по требованию
  весь файл ставится после ответа», «Задача весь файл ждёт посадки данных
  читателем», «Исполнители явной гидратации по требованию весь файл не входят в
  пул FETCH», «Отмена и отказы задачи весь файл», «Диагностика
  FETCH_WHOLE_FILE», «Требование весь файл не меняет прочие пути FETCH».

Раздела `## MODIFIED Requirements` в дельте нет: выбранный дизайн не меняет
ни один действующий контракт. Ответ на FETCH_DATA формируется прежними
правилами («Гидратация по требованию»), воркеры по-прежнему не вызывают
`CfHydratePlaceholder` («Изоляция пула гидратации»), на пути ответа нет
state-запросов («Не-блокирующая проба FETCH»), RESTART-гварды не затронуты
(«Расширение мелких FETCH-джобов сессии явной гидратации»).

## Impact

- Код: `pkg/cfapi/callbacks.go` (поле `FetchDataJob.FileSize`, копирование в
  `fetchDataCallback`); `pkg/cfprovider/fetch_wholefile.go` `[НОВЫЙ]`
  (`wholeFileFloor`, `wholeFileSettlePoll`, `wholeFileSettleMax`,
  `wholeFileQueueCap`, `wholeFileWorkers`, `wholeFileTask`,
  `wholeFileSettleVerdict`, `wholeFileRequirement`, `wholeFileLanding`,
  `fetchWholeFileText`, `fetchWholeFileDropText`,
  `Provider.scheduleWholeFileHydration`, `Provider.wholeFileDone`,
  `Provider.startWholeFileHydrators`, `Provider.wholeFileWorker`,
  `Provider.wholeFileSettle`, `Provider.wholeFileOnDisk`,
  `Provider.runWholeFileHydrate`);
  `pkg/cfprovider/fetch.go` (один вызов `scheduleWholeFileHydration` после
  `finish()` в `serveFetchJob`, запуск исполнителей в `startFetchPool`);
  `pkg/cfprovider/provider.go` (поля `wholeFileMu`, `wholeFileInflight`,
  `wholeFileCh`; канал в `New`).
- Тесты: `pkg/cfapi/callbacks_test.go` `[НОВЫЙ]`,
  `pkg/cfprovider/fetch_wholefile_test.go` `[НОВЫЙ]` (`// mutate_test_job_number: 50`).
- Диагностика: новые записи `FETCH_WHOLE_FILE`; `FETCH_JOB`, `FETCH_CANCEL`,
  `HYDRATE_SUMMARY`, `FETCH_AV_STALL`, `FETCH_AGG*` без изменений.
- Каталог состояния, journal'ы, метки «битый», argv, маркеры `[progress]` — без
  изменений. Персистентного состояния новый механизм не имеет — откат чист.
- Стенд (Windows 26300): эксперименты 0.8 и 0.9 (spike) выполнены; гейты W1–W9
  приёмки на прод-сборке (tasks.md, группа 4). Замена бинарника, рестарт движка и
  переключение исключения Defender — только оркестратором.
- `pkg/meta`, `pkg/vfs`, `pkg/chunk`, `pkg/fs`, gRPC-контракты, метасервис — без
  изменений.
