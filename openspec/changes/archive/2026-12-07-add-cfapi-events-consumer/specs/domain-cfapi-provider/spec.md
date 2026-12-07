## MODIFIED Requirements

### Requirement: Сверка при старте

Сверка при старте serve SHALL состоять из локальной части и части по листингу hub.

Локальная часть SHALL выполняться без запросов листинга к hub: ставить в очередь
выгрузки локальные файлы без плейсхолдера и плейсхолдеры вне состояния in-sync, а в
очередь удаления — записи индекса, отсутствующие на диске в перечисленных локально
каталогах.

Часть по листингу hub SHALL в полном обходе: walk SHALL сверять каждую свою
запись-файл (известную индексу или усыновлённую) с записью hub по размеру (строго) и
времени модификации (с допуском 2 секунды): при совпадении — без мутаций и строк
журнала; при более новом локальном файле — постановка в очередь выгрузки существующим
механизмом (при `--read-only` — только предупреждение; при out-of-sync по фильтру —
ветка остаётся за очередью выгрузки сверки); при более новой записи hub — ревалидация
плейсхолдера: обновление size/mtime с дегидратацией (`CfUpdatePlaceholder`,
`UpdateFlagVerifyInSync|UpdateFlagDehydrate`) после супрессии собственного
watcher-события; при pinned или out-of-sync локальной записи — пропуск с
предупреждением; при разошедшемся размере и времени в пределах допуска — пропуск с
предупреждением без мутаций. Каталоги SHALL быть исключены из сверки свежести. Сверка
SHALL NOT писать в индекс и SHALL быть идемпотентной: рестарт без изменений выводит
ноль строк свежести. Строка `walk fresh: revalidated=<N> queued-upload=<N>
readonly=<N> pinned=<N> ambiguous=<N> out-of-sync=<N>` SHALL выводиться при ненулевой
сумме счётчиков.

Режим при запуске SHALL выбираться так: флаг `--events-subscription` выключен — полный
обход через `StartWalk`, как до этого изменения; флаг включён и курсор подписки
подтверждён — только локальная часть через `RunLocalScan`, листинг hub не
запрашивается; флаг включён и курсора нет, курсор отклонён или канал в `degraded` на
старте — полный обход через `RunWalk`.

При включённом флаге полный обход SHALL удалять локальные own-плейсхолдеры in-sync,
не pinned, без операций журнала, отсутствующие в успешно полученном листинге своего
каталога. Каталог, листинг которого не получен, SHALL обходиться без удалений.

#### Scenario: Восстановление после сбоя

- **WHEN** `serve` запускается после сбоя, в sync root есть изменённый плейсхолдер вне in-sync и удалённый плейсхолдер в наполненном каталоге
- **THEN** первый выгружается, второй удаляется в backend

#### Scenario: Правка с другой машины подтягивается на рестарте

- **WHEN** файл-плейсхолдер изменён клиентом с другой машины при выключенном `serve` (размер или время записи hub новее локального), затем `serve` перезапускается
- **THEN** при выключенном флаге `--events-subscription` walk ревалидирует плейсхолдер: size/mtime обновлены, локальный контент дегидратирован
- **AND** при включённом флаге и подтверждённом курсоре запись обновляется повтором событий с сохранённого курсора, а при отклонённом курсоре — полным обходом
- **AND** первое чтение файла возвращает новую версию содержимого (FETCH_DATA)

#### Scenario: Локальная правка при выключенном serve выгружается

- **WHEN** гидратированный файл-плейсхолдер изменён локально при выключенном `serve` (локальный mtime новее записи hub), затем `serve` перезапускается
- **THEN** при любом режиме локальная часть сверки ставит файл в очередь выгрузки
- **AND** после выгрузки содержимое и время доступны другим клиентам

#### Scenario: Рестарт без изменений

- **WHEN** `serve` перезапускается на неизменном корне
- **THEN** строка `walk fresh:` не выводится, ни один плейсхолдер не обновляется и не ставится в очередь

#### Scenario: Pinned устарел

- **WHEN** ревалидация встречает pinned-плейсхолдер с более новой записью hub
- **THEN** пропуск с предупреждением, без мутаций

#### Scenario: Двусторонняя правка

- **WHEN** размер локального файла и записи hub разошлись, а время модификации в пределах допуска
- **THEN** пропуск с предупреждением, без мутаций

#### Scenario: Старт с подтверждённым курсором без листинга hub

- **WHEN** serve запущен с `--events-subscription` и `events.cursor` с принятым курсором
- **THEN** `StartWalk` и `RunWalk` не вызваны, `RunLocalScan` вызван один раз, запросов листинга hub нет

#### Scenario: Устаревший листинг не вызывает выгрузку

- **WHEN** при включённом флаге walk видит own-плейсхолдер in-sync без операций журнала с mtime новее записи листинга
- **THEN** очередь выгрузки не изменилась, счётчик `stale_listing` увеличен

#### Scenario: Призрак удаляется полным обходом

- **WHEN** при включённом флаге локальный own-плейсхолдер in-sync, не pinned, без операций журнала отсутствует в листинге hub
- **THEN** плейсхолдер и запись индекса удалены

Verified-by: pkg/cfprovider/freshness_test.go::TestCompareVersion
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessEqualNoMutations
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessStatError
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessDirSkipped
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessPathMismatchSkipped
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessLocalNewerQueuesUpload
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessLocalNewerReadOnly
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessLocalNewerOutOfSyncLeftToReconcile
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessBackendNewerRevalidates
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessBackendNewerPinnedSkips
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessBackendNewerOutOfSyncSkips
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessAmbiguousSkipsNoMutations
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessStateUnavailableSkips
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessAdoptDivergedSkipsNormalization
Verified-by: pkg/cfprovider/walk_test.go::TestWalkIdempotentSecondRun
Verified-by: TestEventsRunLiveSkipsHubWalk [НОВЫЙ ТЕСТ]
Verified-by: TestRunLocalScanQueuesPlainAndOutOfSync [НОВЫЙ ТЕСТ]
Verified-by: TestWalkLocalNewerInSyncNoJournalSkipsUpload [НОВЫЙ ТЕСТ]
Verified-by: TestWalkRemovesGhostPlaceholders [НОВЫЙ ТЕСТ или существующий тест walk — сверить по фактуре]

## ADDED Requirements

### Requirement: Точки входа обхода

`StartWalk` SHALL оставаться одноразовым за запуск с защитой `walkStarted` и сбросом
только в `Stop()`. Тело BFS SHALL быть вынесено в `walkCore`, используемое всеми
точками входа с теми же четырьмя воркерами и тем же инвариантом безопасного создания.
`RunWalk(ctx)` SHALL выполнять полный обход, возвращаться по завершении, быть
отменяемым через ctx и возвращать `ErrWalkRunning`, если другой обход выполняется.
`RunLocalScan(ctx)` SHALL выполнять локальную часть сверки без запросов листинга hub.

#### Scenario: Повторный обход без Stop

- **WHEN** `RunWalk` вызван дважды после завершения первого обхода
- **THEN** оба обхода выполнены и вернули nil

#### Scenario: Обходы не пересекаются

- **WHEN** `RunWalk` вызван во время выполнения другого обхода
- **THEN** второй вызов вернул `ErrWalkRunning` без запуска BFS

#### Scenario: StartWalk одноразовый

- **WHEN** `StartWalk` вызван дважды за запуск
- **THEN** второй вызов не запускает обход

Verified-by: TestRunWalkReentrantAndExclusive [НОВЫЙ ТЕСТ], TestProviderWithoutEventsStartsWalk [НОВЫЙ ТЕСТ]

### Requirement: Согласование обхода с применителем

Во время выполнения обхода применитель событий SHALL записывать каждый мутированный
путь в журнал касаний с номером последовательности. Обход SHALL запоминать номер
последовательности на старте и перед мутацией записи пропускать её, если путь записи
или какой-либо её родительский каталог записан в журнал касаний после старта обхода;
пропуск SHALL учитываться счётчиком. Журнал касаний SHALL хранить до 32768 записей;
при переполнении текущий обход SHALL отменяться и перезапускаться, не более двух
перезапусков на запуск, далее — без журнала касаний с Warn и счётчиком. Вне
выполнения обхода журнал касаний SHALL очищаться.

#### Scenario: Путь, изменённый применителем, обход не мутирует

- **WHEN** применитель удалил файл по пути P после начала обхода, а обход получает листинг, содержащий P
- **THEN** плейсхолдер по P не создан, счётчик пропусков увеличен

#### Scenario: Каталог, перенесённый применителем

- **WHEN** применитель перенёс каталог D после начала обхода, а обход обрабатывает запись D/x
- **THEN** запись D/x пропущена

#### Scenario: Переполнение

- **WHEN** во время обхода применитель мутировал 32769 путей
- **THEN** обход отменён и перезапущен; после третьего переполнения продолжен без журнала касаний с Warn

Verified-by: TestWalkTouchLogSkipsTouchedPaths [НОВЫЙ ТЕСТ], TestWalkTouchLogPrefixSkip [НОВЫЙ ТЕСТ], TestWalkTouchLogOverflowRestartsWalk [НОВЫЙ ТЕСТ]
