## MODIFIED Requirements

### Requirement: Конфигурируемый таймаут fetch-watchdog

Провайдер SHALL поддерживать конфигурируемый таймаут fetch-watchdog — предел отсутствия
прогресса fetch-job гидрации: время с последнего события прогресса джобы (возврат `Pread`
с данными либо успешная передача фильтру), отсчитываемое пределом простоя после первой
успешной передачи фильтру; до первой передачи действует предел «Дедлайн первого байта
fetch-job». По истечении предела джоба SHALL быть оставлена по требованию «Зависшая без
прогресса fetch-джоба освобождает воркер» с причиной `stall`. Дефолт SHALL равняться
экспортируемой константе `DefaultFetchWatchdogTimeout` (60 секундам). Опция
`WithFetchWatchdogTimeout(d)` SHALL устанавливать таймаут; `d <= 0` SHALL выбирать
дефолт без отключения watchdog и без ошибки.

#### Scenario: Дефолт без использования опции
- **WHEN** провайдер построен `New` без `WithFetchWatchdogTimeout`
- **THEN** таймаут watchdog равен `DefaultFetchWatchdogTimeout`
- **Verified-by**: pkg/cfprovider/fetch_test.go::TestNewUsesDefaultFetchWatchdogTimeout

#### Scenario: Неположительные значения выбирают дефолт
- **WHEN** `WithFetchWatchdogTimeout` вызван с `0` или отрицательной длительностью
- **THEN** таймаут watchdog равен `DefaultFetchWatchdogTimeout`
- **Verified-by**: pkg/cfprovider/fetch_test.go::TestWithFetchWatchdogTimeout

#### Scenario: Настроенное значение исполняется
- **WHEN** таймаут настроен значением ниже 60 секунд, порционная fetch-job передала
  фильтру первую порцию и следующий вызов чтения backend не возвращает данные
- **THEN** по истечении настроенной длительности с последней передачи слот воркера
  освобождён, фильтру передан ровно один ответ со статусом
  `STATUS_CLOUD_FILE_REQUEST_CANCELED` на недоставленный остаток, залогировано ровно одно
  предупреждение с токеном `fetch-watchdog`
- **AND** после возврата вызова чтения второго ответа фильтру нет
- **Verified-by**: pkg/cfprovider/fetch_run_test.go::TestFetchStallWatchdogAbandonsAfterFirstPortion [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_test.go::TestFetchWatchdogKillsStalledFetch [ПЕРЕПИСАН: warn-only → abandon]

#### Scenario: Прогресс исключает оставление
- **WHEN** порционная fetch-job передаёт порции чаще предела
- **THEN** джоба не оставляется и завершается успешно, предупреждений `fetch-watchdog` нет
- **Verified-by**: pkg/cfprovider/fetch_run_test.go::TestFetchStallProgressRearms [НОВЫЙ ТЕСТ]

### Requirement: Флаг fetch-watchdog-timeout команды clouddrive

Команда `clouddrive` SHALL предоставлять duration-флаг `--fetch-watchdog-timeout`
со значением по умолчанию 60 секунд; serve-экшен SHALL передавать значение флага
провайдеру через `WithFetchWatchdogTimeout`. Провайдер SHALL логировать
эффективное значение таймаута при старте (подстрока `fetch watchdog timeout`,
без токена `fetch-watchdog`). Флаг задаёт предел отсутствия прогресса fetch-job после
первой передачи фильтру (требование «Конфигурируемый таймаут fetch-watchdog»).

#### Scenario: Флаг зарегистрирован на родителе
- **WHEN** построена команда `clouddrive`
- **THEN** среди её флагов есть DurationFlag `--fetch-watchdog-timeout` со значением по умолчанию 60 секунд
- **Verified-by**: cmd/clouddrive_flag_test.go::TestFetchWatchdogTimeoutFlagRegistered

#### Scenario: Значение флага доходит до провайдера
- **WHEN** serve-экшен прочитал `--fetch-watchdog-timeout 15m`
- **THEN** провайдер построен с `WithFetchWatchdogTimeout(15m)` и лог старта показывает эффективный fetch watchdog timeout `15m0s`
- **Verified-by**: pkg/cfprovider/fetch_test.go::TestWithFetchWatchdogTimeout; лог-строка старта — гейт 7.1 (tasks)

### Requirement: Изоляция пула гидратации

Гидратация и выгрузка SHALL выполняться разными пулами. Воркеры гидратации SHALL NOT вызывать `CfHydratePlaceholder`, `CfSetPinState` и write-API `pkg/fs`. Подкоманда `clouddrive hydrate` SHALL выполнять `CfHydratePlaceholder` из CLI-процесса — вне пула воркеров serve.

#### Scenario: Выгрузка ожидает гидратации
- **WHEN** в тесте все воркеры выгрузки ожидают данных гидратации
- **THEN** задания FETCH_DATA продолжают выполняться

#### Scenario: CLI hydrate вне пула
- **WHEN** выполняется `clouddrive hydrate PATH` при работающем serve
- **THEN** `CfHydratePlaceholder` вызывается горутинами CLI-процесса, а воркеры FETCH_DATA serve-процесса `CfHydratePlaceholder` не вызывают
- **Verified-by**: pkg/cfprovider/hydrate_cli_test.go::TestRunHydrateRangesAreSequential8MiB [НОВЫЙ ТЕСТ — Range вызывается из RunHydrate]; изоляция воркеров — pkg/cfprovider/fetch_test.go (существующие тесты пула без вызовов платформы гидратации)

## ADDED Requirements

### Requirement: Дедлайн первого байта fetch-job

Провайдер SHALL поддерживать дедлайн первого байта: если с момента старта read-фазы
fetch-job и до первой успешной передачи фильтру ни одного события прогресса (возврат
`Pread` с данными) не было дольше `fetchFirstByteTimeout`, джоба SHALL быть оставлена по
требованию «Зависшая без прогресса fetch-джоба освобождает воркер» с причиной
`first-byte`. Дефолт SHALL равняться экспортируемой константе
`DefaultFetchFirstByteTimeout` (30 секундам); опция `WithFetchFirstByteTimeout(d)` SHALL
устанавливать значение, `d <= 0` SHALL выбирать дефолт. RESTART-ответ сессии явной
гидратации SHALL терминализировать джобу и под дедлайн не попадать.

#### Scenario: первый байт не пришёл
- **WHEN** read-фаза джобы началась, ни один `Pread` не вернул данных и передач фильтру
  не было дольше `fetchFirstByteTimeout`
- **THEN** слот воркера освобождён, фильтру передан ровно один ответ со статусом
  `STATUS_CLOUD_FILE_REQUEST_CANCELED`, залогировано предупреждение с токеном
  `fetch-first-byte` и подстрокой `worker released`
- **Verified-by**: pkg/cfprovider/fetch_run_test.go::TestFetchFirstByteAbandonsStalledRead [НОВЫЙ ТЕСТ]

#### Scenario: прогресс чтения перезаряжает дедлайн
- **WHEN** каждый `Pread` возвращает данные быстрее `fetchFirstByteTimeout`, но медленнее
  того же предела целиком вся джоба читается дольше
- **THEN** джоба не оставляется и отвечает успешно
- **Verified-by**: pkg/cfprovider/fetch_run_test.go::TestFetchFirstByteProgressRearms [НОВЫЙ ТЕСТ]

#### Scenario: дефолт и неположительные значения
- **WHEN** провайдер построен `New` без опции, либо `WithFetchFirstByteTimeout` вызван с
  `0` или отрицательной длительностью
- **THEN** дедлайн равен `DefaultFetchFirstByteTimeout`
- **Verified-by**: pkg/cfprovider/fetch_run_test.go::TestFetchFirstByteDefaultAndSetter [НОВЫЙ ТЕСТ]

### Requirement: Флаг fetch-first-byte-timeout команды clouddrive

Команда `clouddrive` SHALL предоставлять duration-флаг `--fetch-first-byte-timeout` со
значением по умолчанию 30 секунд; serve-экшен SHALL передавать значение флага провайдеру
через `WithFetchFirstByteTimeout`. Провайдер SHALL логировать эффективное значение при
старте (подстрока `fetch first byte timeout`).

#### Scenario: Флаг зарегистрирован на родителе
- **WHEN** построена команда `clouddrive`
- **THEN** среди её флагов есть DurationFlag `--fetch-first-byte-timeout` со значением по умолчанию 30 секунд
- **Verified-by**: cmd/clouddrive_flag_test.go::TestFetchFirstByteTimeoutFlagRegistered [НОВЫЙ ТЕСТ]

#### Scenario: Значение флага доходит до провайдера
- **WHEN** служба serve прочитала `--fetch-first-byte-timeout 45s`
- **THEN** провайдер построен с `WithFetchFirstByteTimeout(45s)` и лог старта показывает `fetch first byte timeout 45s`
- **Verified-by**: pkg/cfprovider/fetch_run_test.go::TestFetchFirstByteTimeoutValueReachesProvider [НОВЫЙ ТЕСТ]; лог-строка старта — гейт 7.1 (tasks)

### Requirement: Зависшая без прогресса fetch-джоба освобождает воркер

Когда fetch-job оставлена (abandon) по дедлайну первого байта или пределу простоя,
провайдер SHALL:

1. освободить слот воркера немедленно — не дожидаясь возврата блокирующего вызова
   backend: при полосах воркер вызывает `done` ровно один раз (декремент `runHigh`/`runLow`
   ровно один), в legacy FIFO воркер берёт следующую джобу очереди;
2. отменить контекст backend-вызова джобы;
3. передать фильтру ровно один ответ со статусом `STATUS_CLOUD_FILE_REQUEST_CANCELED` на
   недоставленный остаток запрошенного диапазона — из горутины-обработчика после возврата
   блокирующего вызова; второй ответ SHALL отсутствовать;
4. залогировать одно предупреждение: `fetch-first-byte path=<…> fileID=<…>: … worker
   released` либо `fetch-watchdog path=<…> fileID=<…>: … worker released`; терминальная
   запись `FETCH_JOB` — `phase=canceled` с `cause=watchdog`;
5. вернуть буфер джобы в пул и снять джобу с учёта диспетчера ровно один раз.

Позднее завершение обработчика оставленной джобы SHALL NOT менять счётчики полос.

#### Scenario: воркер свободен
- **WHEN** единственный воркер занят джобой, заблокированной в чтении backend, и истёк предел
- **THEN** другая джоба полосы берётся тем же пулом и отвечает до возврата заблокированного вызова
- **Verified-by**: pkg/cfprovider/fetch_run_test.go::TestFetchRunAbandonReleasesWorkerSlot [НОВЫЙ ТЕСТ]

#### Scenario: ответ ровно один
- **WHEN** заблокированный вызов оставленной джобы возвращается после abandon
- **THEN** фильтру передан ровно один ответ (статус отмены), `CfExecute` для джобы вызван
  ровно один раз, `hydrateActive` вернулось к значению до джобы, буфер в пуле
- **Verified-by**: pkg/cfprovider/fetch_run_test.go::TestFetchRunAbandonSingleAnswerAndTerminal [НОВЫЙ ТЕСТ]

#### Scenario: счётчики полос симметричны
- **WHEN** оставленная джоба была взята из полосы и успела запросить уступку до abandon
- **THEN** `active` снапшота полос уменьшается ровно на 1, `yielding` возвращается к значению до уступки
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesYieldingCompensationOnAbandon [НОВЫЙ ТЕСТ]

### Requirement: Перекрывающиеся FETCH_DATA одного файла не выполняются параллельно

When полосы включены, планировщик SHALL NOT отдавать воркеру ждущую джобу J, пока
выполняется джоба R, у которой тот же `FileID`, обязательный диапазон пересекается с
диапазоном J, тот же класс размера (обе короче 4 МиБ либо обе не короче 4 МиБ) и R
находится в HIGH либо в той же полосе, что J. HIGH-джоба SHALL NOT ждать LOW-джобу. Такая
джоба J SHALL оставаться в своей полосе и браться после терминала или abandon джобы R.
Правило SHALL учитываться в выборе головы полосы, в решении об уступке LOW-джобы и в
переносе головы LOW при старении. В legacy FIFO правило SHALL NOT действовать.

#### Scenario: re-issue во время активной джобы
- **WHEN** выполняется джоба файла F на диапазоне [0, 64 МиБ) и в ту же полосу поступает
  джоба файла F на [0, 32 МиБ)
- **THEN** вторая джоба не берётся воркером до терминала первой и не читает backend параллельно
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesOverlapBlocked [НОВЫЙ ТЕСТ]

#### Scenario: HIGH не ждёт LOW
- **WHEN** выполняется LOW-джоба файла F и в HIGH поступает перекрывающаяся джоба файла F
  того же класса размера
- **THEN** HIGH-джоба берётся воркером, не дожидаясь LOW-джобы
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesOverlapBlocked [НОВЫЙ ТЕСТ]

#### Scenario: мелкая не ждёт гиганта
- **WHEN** выполняется джоба файла F длиной 64 МиБ и поступает джоба файла F длиной 4 КиБ
  с пересекающимся диапазоном
- **THEN** мелкая джоба берётся, не дожидаясь гиганта
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesOverlapBlocked [НОВЫЙ ТЕСТ]

#### Scenario: освобождение после abandon
- **WHEN** выполняемая джоба файла F оставлена
- **THEN** перекрывающаяся ждущая джоба файла F перестаёт блокироваться правилом
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesOverlapReleasedByAbandon [НОВЫЙ ТЕСТ]

### Requirement: Backoff файла после abandon и отвергнутых ответов

When полосы включены, после терминала джобы файла с исходом abandon либо с ошибочным
HRESULT `CfExecute` (в том числе отвергнутый ответ-отмена `0x8007018e`) планировщик SHALL
удерживать следующие джобы этого `FileID` в полосах, не занимая воркер: 2 секунды после
первого такого исхода, удвоение при каждом следующем, потолок 30 секунд в первых трёх
исходах серии. С четвёртого исхода серии и далее пауза SHALL эскалировать: кап удваивается
за каждый новый abandon — 60 секунд, 120 секунд, 240 секунд, 480 секунд — до потолка
10 минут и SHALL держаться на нём стабильно (амендимент D8 17.12: перманентно зависающие
на backend-чтении файлы SHALL NOT ретраиться каждые 30 секунд вечно). Серия SHALL
продолжаться, пока исходы файла приходят не позже IdleTTL от КОНЦА последней паузы
(`now <= until + IdleTTL`) — кап не сбрасывается собственным потолком; терминал
`completed` файла, чтение-отказ (EIO, EOF, «не найдено») и RESTART-ответ SHALL снимать
удержание целиком — следующая серия начинается с базы. Запись SHALL удаляться после
тишины дольше `until + IdleTTL`; следующий abandon после такой тишины SHALL начинать
новую серию с базы (файл «зажил заново»). Разблокировка SHALL происходить сигналом
планировщика не позднее `PausePoll` после истечения паузы. В legacy FIFO удержание
SHALL NOT действовать.

#### Scenario: пауза растёт
- **WHEN** файл F дал три терминала подряд с исходом abandon
- **THEN** пауза перед следующей джобой F составляет 2 с, 4 с, 8 с; джобы F в паузе воркер
  не занимает
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesBackoffHoldsAndResets [НОВЫЙ ТЕСТ]

#### Scenario: пауза эскалирует и держится на потолке
- **WHEN** файл F дал подряд 12 терминалов с исходом abandon (каждый следующий — после
  истечения паузы плюс время выполнения, как в реальном цикле)
- **THEN** паузы перед следующими джобами F — 2 с, 4 с, 8 с, 60 с, 120 с, 240 с, 480 с,
  далее 10 минут стабильно (сброса на 2 с у потолка нет); файл в паузе воркером не
  занимает
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesBackoffEscalatesAfterRepeatedAbandons [НОВЫЙ ТЕСТ]

#### Scenario: успех снимает паузу
- **WHEN** файл F в паузе завершил джобу с `completed`
- **THEN** следующая джоба F берётся без паузы
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesBackoffHoldsAndResets [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesBackoffEscalatesAfterRepeatedAbandons [НОВЫЙ ТЕСТ]

#### Scenario: отказ чтения не начинает паузу
- **WHEN** терминал джобы файла F — ошибка чтения backend
- **THEN** пауза для F не начинается
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesBackoffNoHoldOnReadError [НОВЫЙ ТЕСТ]

#### Scenario: TTL от конца паузы
- **WHEN** запись файла с паузой 10 минут обрабатывается TTL-чисткой при `now < until +
  IdleTTL`
- **THEN** запись не удаляется; при тишине дольше `until + IdleTTL` запись вычищается,
  следующий abandon файла начинает новую серию с базы (attempts=1, пауза 2 с)
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesBackoffLongCapBeatsIdleTTL [НОВЫЙ ТЕСТ]

### Requirement: FETCH-проба не конкурирует за доступ и пропускается при живой гидратации файла

`PlaceholderStandardInfoByPath` SHALL открывать запись для STANDARD-запроса с доступом
`GENERIC_READ` и режимом совместного доступа `FILE_SHARE_READ | FILE_SHARE_WRITE |
FILE_SHARE_DELETE`; `FILE_FLAG_BACKUP_SEMANTICS` SHALL применяться только к каталогам.
`openPlaceholderHandle` (convert/update/revert) SHALL сохранять прежний режим открытия.
FETCH-проба после ответа SHALL пропускаться — без открытия файла и без записи
`fetch-probe-failed` — пока у `FileID` джобы есть другие джобы между стартом выполнения и
`finish()` дольше grace-окна 50 миллисекунд: проба переоценивает счётчик живых джоб в
течение grace и пропускается, если занятость файла длится дольше окна. Микросекундное
перекрытие быстрых последовательных джоб того же файла разрешается затишьем внутри окна —
проба выполняется (последняя джоба серии пробует всегда). Джоба, у которой таких других
джоб нет, SHALL выполнять пробу.

#### Scenario: режим открытия запроса
- **WHEN** вычисляется режим открытия для STANDARD-запроса
- **THEN** доступ `GENERIC_READ`, шаринг `FILE_SHARE_READ|FILE_SHARE_WRITE|FILE_SHARE_DELETE`,
  `FILE_FLAG_BACKUP_SEMANTICS` — только для каталога
- **Verified-by**: pkg/cfapi/cfapi_query_test.go::TestPlaceholderQueryOpenMode [НОВЫЙ ТЕСТ]

#### Scenario: нет конфликта доступа с читателем
- **WHEN** файл открыт другим хендлом без совместного доступа на запись и удаление и
  выполняется `PlaceholderStandardInfoByPath`
- **THEN** запрос не завершается ошибкой ERROR_SHARING_VIOLATION
- **Verified-by**: pkg/cfapi/cfapi_query_test.go::TestPlaceholderStandardInfoNoSharingViolation [НОВЫЙ ТЕСТ]

#### Scenario: проба пропускается при живой гидратации
- **WHEN** ответ джобы файла F отправлен, а у файла F есть другая джоба между стартом и `finish()`
- **THEN** проба не открывает файл, `fetch-probe-failed` не пишется
- **Verified-by**: pkg/cfprovider/fetch_run_test.go::TestFetchProbeSkippedWhileFileHydrating [НОВЫЙ ТЕСТ]

#### Scenario: последняя джоба пробует
- **WHEN** ответ джобы файла F отправлен и других живых джоб файла F нет
- **THEN** проба выполняется
- **Verified-by**: pkg/cfprovider/fetch_run_test.go::TestFetchProbeSkippedWhileFileHydrating [НОВЫЙ ТЕСТ]
