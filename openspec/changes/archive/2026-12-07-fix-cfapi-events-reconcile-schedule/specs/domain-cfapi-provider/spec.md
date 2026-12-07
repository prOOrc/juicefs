## MODIFIED Requirements

### Requirement: Сверка при старте

Сверка при старте serve SHALL состоять из локальной части и части по листингу hub.

Локальная часть SHALL выполняться без запросов листинга к hub: ставить в очередь
выгрузки локальные файлы без плейсхолдера и плейсхолдеры вне состояния in-sync, а в
очередь удаления — записи индекса, отсутствующие на диске в перечисленных локально
каталогах.

Часть по листингу hub SHALL в полном обходе: walk SHALL сверять каждую свою
запись-файл (известную индексу или усыновлённую) с записью hub по размеру (строго) и
временем модификации (с допуском 2 секунды): при совпадении — без мутаций и строк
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
обход через `StartWalk`, как до этого изменения; флаг включён, курсор подписки
подтверждён, полный обход завершался в пределах периода периодического обхода
(`last_full_walk_at` в `events.cursor` свежая) и незавершённого обхода нет — только
локальная часть через `RunLocalScan`, листинг hub не запрашивается; флаг включён и
курсора нет, курсор отклонён, канал в `degraded` на старте, отметка полного обхода
отсутствует или устарела либо прошлый полный обход не завершён — полный обход через
`RunWalk`.

При включённом флаге полный обход SHALL удалять локальные own-плейсхолдеры in-sync,
не pinned, без операций журнала, отсутствующие в успешно полученном листинге своего
каталога. Каталог, листинг которого не получен, SHALL обходиться без удалений.

#### Scenario: Восстановление после сбоя

- **WHEN** serve запускается после сбоя, в sync root есть изменённый плейсхолдер вне in-sync и удалённый плейсхолдер в наполненном каталоге
- **THEN** первый выгружается, второй удаляется в backend

#### Scenario: Правка с другой машины подтягивается на рестарте

- **WHEN** файл-плейсхолдер изменён клиентом с другой машины при выключенном serve (размер или время записи hub новее локального), затем serve перезапускается
- **THEN** при выключенном флаге `--events-subscription` walk ревалидирует плейсхолдер: size/mtime обновлены, локальный контент дегидратирован
- **AND** при включённом флаге и подтверждённом курсоре запись обновляется повтором событий с сохранённого курсора, а при отклонённом курсоре, устаревшей отметке полного обхода или незавершённом обходе — полным обходом
- **AND** первое чтение файла возвращает новую версию содержимого (FETCH_DATA)

#### Scenario: Локальная правка при выключенном serve выгружается

- **WHEN** гидратированный файл-плейсхолдер изменён локально при выключенном serve (локальный mtime новее записи hub), затем serve перезапускается
- **THEN** при любом режиме локальная часть сверки ставит файл в очередь выгрузки
- **AND** после выгрузки содержимое и время доступны другим клиентам

#### Scenario: Рестарт без изменений

- **WHEN** serve перезапускается на неизменном корне
- **THEN** строка `walk fresh:` не выводится, ни один плейсхолдер не обновляется и не ставится в очередь

#### Scenario: Pinned устарел

- **WHEN** ревалидация встречает pinned-плейсхолдер с более новой записью hub
- **THEN** пропуск с предупреждением, без мутаций

#### Scenario: Двусторонняя правка

- **WHEN** размер локального файла и записи hub разошлись, а время модификации в пределах допуска
- **THEN** пропуск с предупреждением, без мутаций

#### Scenario: Старт с подтверждённым курсором без листинга hub

- **WHEN** serve запущен с `--events-subscription`, `events.cursor` с принятым курсором и отметкой полного обхода моложе 24 часов
- **THEN** `StartWalk` и `RunWalk` не вызваны, `RunLocalScan` вызван один раз, запросов листинга hub нет

#### Scenario: Устаревший листинг не вызывает выгрузку

- **WHEN** при включённом флаге walk видит own-плейсхолдер in-sync без операций журнала с mtime новее записи листинга
- **THEN** очередь выгрузки не изменилась, счётчик `stale_listing` увеличен

#### Scenario: Призрак удаляется полным обходом

- **WHEN** при включённом флаге локальный own-плейсхолдер in-sync, не pinned, без операций журнала отсутствует в листинге hub
- **THEN** плейсхолдер и запись индекса удалены

#### Scenario: Старт с подтверждённым курсором и устаревшей отметкой

- **WHEN** serve запущен с `--events-subscription`, `events.cursor` с принятым курсором и без отметки полного обхода (или отметка старше 24 часов, или прошлый обход не завершён)
- **THEN** `RunWalk` вызван один раз до перехода канала в `live`, `RunLocalScan` не вызван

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
Verified-by: TestEventsStartupStaleMarkRunsFullWalk [НОВЫЙ ТЕСТ, fix-cfapi-events-reconcile-schedule]
Verified-by: TestEventsStartupFreshMarkArmsReconcileFromMark [НОВЫЙ ТЕСТ, fix-cfapi-events-reconcile-schedule]
