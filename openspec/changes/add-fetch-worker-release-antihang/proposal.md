# add-fetch-worker-release-antihang

## Why
Живая диагностика стенда 16.12 (движок 2d3ec2c6-lanes, `--fetch-lanes` ON, workers=12,
watchdog 60 s — дефолт):

- Пользовательский фетч (grading, 4 ГБ) ждал первый байт 240 с: `fetch started` ~23:16:08,
  предупреждение `fetch-watchdog … last phase=read` в 23:17:08, первое окно данных
  только в 23:20:08. Холодный фетч на чистом пуле даёт первый байт за 413 мс.
- Стартовый шторм: после старта движка `active` растёт 1→9 с `bytes=0` восемь и больше
  минут, `failed=9`; все 12 воркеров заняты «зомби», пользовательский фетч стоит в очереди.
- Зомби-цикл fileID=64323 (CUORdiPANE_15Sec, 1.3 ГБ): `FETCH_JOB canceled bytes=0
  elapsed=120s/202s/323s/421s/707s cause=filter-cancel status=0xc000cf1b`, повторный
  CfExecute платформы, финал `portion failed err=0x8007018e` — по кругу до перезагрузки.
- Спам `fetch-probe-failed`: проба открывает файл `GENERIC_READ|GENERIC_WRITE` без
  `FILE_SHARE_DELETE` (pkg/cfapi/cfapi.go:373-389) и получает ERROR_SHARING_VIOLATION
  при параллельной гидратации.

Причины в коде (HEAD 3c534445):

- сторож только предупреждает: `time.AfterFunc` → Warn (pkg/cfprovider/fetch.go:384-394),
  слот воркера освобождается лишь по возврату `handleFetchData` (fetch.go:272-299);
- у джобы нет дедлайна: `mctx` — потомок контекста пула serve (fetch.go:789), `job.Cancel`
  проверяется до старта (fetch.go:873) и между порциями (fetch.go:931, :1011); внутри
  заблокированного `f.Pread` проверки нет;
- re-issue платформы для того же файла заводит новую джобу, пока прежняя ещё жива:
  дедупликации по (файл, диапазон) и паузы на файл нет;
- meta-Read hang-класс починен на ветке (7c762156+ffe56a64), но деплой прокси на стенд не
  подтверждён — движок обязан быть устойчив и без этого.

## What Changes
- **Abandon вместо warn-only.** Watchdog становится пределом отсутствия прогресса
  (время с последней успешной передачи фильтру). По истечении джоба оставляется: слот
  воркера освобождается немедленно, ответ фильтру — ровно один, статус отмены, из
  горутины-обработчика после возврата блокирующего вызова.
- **Дедлайн первого байта.** Новый флаг `--fetch-first-byte-timeout` (дефолт 30 с): нет
  прогресса чтения и ни одного байта в трансфер с момента старта read-фазы — джоба
  оставляется тем же механизмом.
- **Дедупликация и пауза на файл.** В полосах: перекрывающиеся FETCH_DATA одного файла
  одного класса размера не выполняются параллельно (HIGH не ждёт LOW); после abandon и
  после отвергнутого фильтром ответа — экспоненциальная пауза файла 2 с → 30 с.
- **Проба.** `PlaceholderStandardInfoByPath` открывает запись только на чтение со
  полным совместным доступом; проба пропускается, пока у файла есть другие живые джобы.
- **CLI `clouddrive hydrate`** (отдельный трек, задача 6): пакетная гидрация файла или
  поддерева диапазонами по 8 МиБ с маркерами прогресса — исполнитель для приложения
  agio-drive (change аппа `add-recursive-pin-hydrate-dehydrate`).

## Capabilities
### New Capabilities
- `clouddrive-hydrate`: контракт подкоманды `clouddrive hydrate PATH [--recursive]`
  (классификация, диапазоны, маркеры `[progress] hydrate-tree:`, коды выхода, предел
  отсутствия прогресса).
### Modified Capabilities
- `domain-cfapi-provider`:
  - MODIFIED «Конфигурируемый таймаут fetch-watchdog» — предел простоя и abandon вместо
    предупреждения;
  - MODIFIED «Флаг fetch-watchdog-timeout команды clouddrive» — значение флага задаёт
    предел простоя;
  - MODIFIED «Изоляция пула гидратации» — уточнение: `clouddrive hydrate` выполняет
    `CfHydratePlaceholder` из CLI-процесса, вне пула воркеров serve;
  - ADDED «Дедлайн первого байта fetch-job», «Флаг fetch-first-byte-timeout команды
    clouddrive», «Зависшая без прогресса fetch-джоба освобождает воркер»,
    «Перекрывающиеся FETCH_DATA одного файла не выполняются параллельно», «Backoff файла
    после abandon и отвергнутых ответов», «FETCH-проба не конкурирует за доступ и
    пропускается при живой гидратации файла».

Требования полос (`fetch-priority-lanes`) в SoT ещё нет — change `add-fetch-priority-lanes`
не архивирован. Поэтому правила дедупликации и паузы оформлены ADDED-требованиями
`domain-cfapi-provider`, а MODIFIED существующих требований полос в этом change нет.

## Non-goals (запреты исполнителю)
- Не менять `Dispatcher` (канал FetchData, overflow), `OnCancelFetchData`
  (pkg/cfapi/dispatcher.go:240), формат параметров колбэков и статусы ответов CFAPI:
  abandon отвечает существующим `StatusCloudFileRequestCanceled` на недоставленный остаток.
- Не вводить новый NTSTATUS/HRESULT для abandon и не менять формат записи `FETCH_JOB`
  (cause остаётся `watchdog`); не менять формат маркеров `[progress] hydrate:` и
  `[progress] queue:` — это контракт приложения.
- Не отменять in-flight чтение внутри порции «силой» (non-goal `add-fetch-priority-lanes`
  сохраняется): abandon отменяет контекст backend-вызова джобы; возврат заблокированного
  вызова — на совести backend. Оставленная горутина-обработчик отвечает сама и ровно один раз.
- Не менять размеры окон и порций агрегатора, логику widening/RESTART сессий и
  `osStore.Hydrate` serve-процесса (hydration.go:366). RESTART-ответ терминален и под
  дедлайн первого байта не попадает.
- Не удлинять `--fetch-watchdog-timeout` и не добавлять резервы HIGH при нуле свободных
  воркеров — обе идеи держат зомби в слотах дольше.
- Не вводить IPC (named pipe, http), не менять supervision-контракт (argv + stdout-маркеры
  + terminate) и не добавлять обязательных argv: новый флаг опционален.
- Не редактировать существующие тесты, кроме `TestFetchWatchdogKillsStalledFetch`
  (pkg/cfprovider/fetch_test.go:1273): он фиксирует warn-only семантику, которую этот
  change заменяет; тест переписывается под abandon.
- Legacy FIFO (`--fetch-lanes=false`): там действует только abandon; дедупликация и пауза
  файла — только в полосах (документированное ограничение, откатный режим).
- CLI `clouddrive hydrate`: не менять `pin`/`unpin`/`repair`, не вводить IPC отмены
  (отмена — завершение дочернего процесса), не регистрировать сессии widening в
  CLI-процессе и не делать рекурсивный pin гидратирующим в самом фильтре.

## Impact
- `pkg/cfprovider/fetch_run.go` (новый), `pkg/cfprovider/fetch.go`,
  `pkg/cfprovider/fetch_lanes.go`, `pkg/cfprovider/provider.go`,
  `pkg/cfprovider/fetch_run_test.go`, `pkg/cfprovider/fetch_lanes_antihang_test.go`
  (новые), `pkg/cfprovider/fetch_test.go` (только переписанный
  `TestFetchWatchdogKillsStalledFetch`).
- `pkg/cfapi/cfapi.go` (новый `openPlaceholderQueryHandle`), `pkg/cfapi/cfapi_query_test.go`
  (новый), `pkg/cfapi/operations.go` (`HydrateRangeByPath`).
- `cmd/clouddrive.go` (флаг `--fetch-first-byte-timeout`, цепочка serve, подкоманда
  `hydrate`), `cmd/clouddrive_flag_test.go`/`cmd/clouddrive_hydrate_test.go`.
- `pkg/cfprovider/hydrate_cli.go`, `pkg/cfprovider/hydrate_cli_test.go` (новые).
- `pkg/meta`, `pkg/fs`, агрегатор, ingest не меняются.
- Побочный эффект: заблокированный `store.Hydrate` применителя событий и walk
  (events_apply.go:860, freshness.go:272/:286) теперь получает ошибку от
  `CfHydratePlaceholder` по abandon зависшего FETCH вместо вечного ожидания — горутина
  применителя освобождается.
- Ставится после `add-fetch-priority-lanes` (опирается на `fetchLanes`), независимо от
  деплоя мета-прокси.
