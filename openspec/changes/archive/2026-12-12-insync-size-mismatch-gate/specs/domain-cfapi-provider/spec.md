## ADDED Requirements

### Requirement: Проверка расхождения перед пропуском in-sync плейсхолдера в воркере
runIngest SHALL при результате повторной классификации «плейсхолдер in sync» перед пропуском задачи сверить локальный файл (osStore.StatOf) с записью бэкенда родительского каталога (backendEntryStat — свежий List без кэша) готовым compareVersion. Задача SHALL быть пропущена без выгрузки и без изменения состояния плейсхолдера, если сверка не вернула freshLocalNewer. При вердикте freshLocalNewer задача SHALL продолжаться по пути выгрузки.

#### Scenario: Расхождение подтверждено
- **WHEN** задача поставлена walk-ом для in-sync плейсхолдера; локальный размер 23, запись бэкенда 6, mtime локального файла новее более чем на freshMtimeSlack
- **THEN** задача не пропущена и идёт по пути выгрузки

#### Scenario: Листинг walk-а устарел
- **WHEN** задача поставлена walk-ом, а свежий List вернул размер записи бэкенда равным локальному
- **THEN** задача пропущена, состояние плейсхолдера не менялось, выгрузки нет

#### Scenario: Нет доказательства
- **WHEN** запись бэкенда отсутствует, либо List завершился ошибкой, либо версия бэкенда новее, либо mtime разошлись не более чем на freshMtimeSlack
- **THEN** задача пропущена, выгрузки нет

### Requirement: Сброс залипшего in-sync перед повторной выгрузкой
При вердикте freshLocalNewer на in-sync плейсхолдере воркер SHALL вызвать сброс состояния in sync в InSyncStateNotInSync (SetInSyncStateByPath) под бюджетом bounded-обёртки, до открытия файла на выгрузку. Для пути, живого в реестре зависших вызовов, попытка сброса SHALL не выполняться. Ошибка или таймаут сброса SHALL фиксироваться в логе тегом `insync_reset_failed` и НЕ прерывать задачу.

#### Scenario: Сброс выполнен
- **WHEN** сброс уложился в бюджет
- **THEN** задача продолжается по пути выгрузки not-in-sync плейсхолдера

#### Scenario: Сброс не уложился в бюджет
- **WHEN** сброс вернул ошибку или таймаут (в том числе под живым чужим оплоком)
- **THEN** в логе есть `insync_reset_failed` и задача продолжается по пути выгрузки

#### Scenario: Путь в реестре зависших вызовов
- **WHEN** для пути жива запись реестра зависших вызовов (любая фаза)
- **THEN** попытка сброса не выполняется, задача идёт по своим бюджетам

### Requirement: Поставленная walk-ом выгрузка in-sync плейсхолдера доезжает до выгрузки
Задача на выгрузку in-sync плейсхолдера, поставленная walk-ом напрямую в очередь воркера или через журнал, SHALL быть подтверждена без выгрузки только при отсутствии вердикта freshLocalNewer. При вердикте freshLocalNewer запись журнала SHALL подтверждаться только после успешной выгрузки.

#### Scenario: Реплей доезжает до выгрузки
- **WHEN** запись OpUpload для in-sync плейсхолдера (локально 23, бэкенд 6) реплеится
- **THEN** выгрузка выполнена, Ack выставлен ровно один раз

#### Scenario: Выгрузка завершилась ошибкой
- **WHEN** путь выгрузки вернул ошибку, включая stuck-исход
- **THEN** запись остаётся в журнале

### Requirement: Классификация close-completion in-sync плейсхолдера без верификационных задач
Классификатор close-completion SHALL для плейсхолдера in sync не создавать задачу при любом значении FileSize события; сравнение с бэкендом на classify-пути SHALL NOT выполняться.

#### Scenario: In-sync close с ненулевым размером
- **WHEN** close-completion для in-sync плейсхолдера с FileSize 23
- **THEN** задача не создана, запросов к бэкенду нет

### Requirement: Наблюдаемость лечения залипшего in-sync
Движок SHALL логировать каждое доказанное расхождение в воркере тегом `insync_size_mismatch_gate` с локальным и бэкендным размерами; неуспешный сброс — тегом `insync_reset_failed`.

#### Scenario: Маркеры в логе
- **WHEN** разошедшийся плейсхолдер обработан воркером
- **THEN** в логе есть строка с тегом `insync_size_mismatch_gate` и размерами локальным и бэкенда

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
watcher-события, а для pinned записи — с сохранением pinned и повторной гидратацией
(содержимое новой версии доступно офлайн); при разошедшемся размере и времени в
пределах допуска — пропуск с предупреждением без мутаций. Локальная запись с
невыгруженными правками при более новой записи hub SHALL сначала сохраняться
конфликтной копией по правилу требования «Конфликтные копии» capability
`domain-cfapi-events-consumer`, затем ревалидироваться; при невозможности создать копию —
пропуск с предупреждлением. Каталоги SHALL быть исключены из сверки свежести. Сверка
SHALL NOT писать в индекс и SHALL быть идемпотентной: рестарт без изменений выводит
ноль строк свежести. Строка `walk fresh: revalidated=<N> queued-upload=<N>
readonly=<N> pinned=<N> ambiguous=<N> out-of-sync=<N>` SHALL выводиться при ненулевой
сумме счётчиков; `pinned` SHALL считать обновлённые pinned-записи.

Режим при запуске SHALL выбираться так: флаг `--events-subscription` выключен — полный
обход через `StartWalk`, как до этого изменения; флаг включён, курсор подписки
подтверждён, полный обход завершался в пределах периода периодического обхода
(`last_full_walk_at` в `events.cursor` свежая) и незавершённого обхода нет — только
локальная часть через `RunLocalScan`, листинг hub не запрашивается; флаг включён и
курсора нет, курсор отклонён, канал в `degraded` на старте, отметка полного обхода
отсутствует или устарела либо прошлый полный обход не завершён — полный обход через
`RunWalk`.

При включённом флаге полный обход SHALL удалять локальные own-плейсхолдеры in-sync (в
том числе pinned), без операций журнала, отсутствующие в успешно полученном листинге
своего каталога. Каталог, листинг которого не получен, SHALL обходиться без удалений.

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

- **WHEN** ревалидация встречает pinned-плейсхолдер in-sync с более новой записью hub
- **THEN** плейсхолдер обновлён до записи hub (size/mtime), запись остаётся pinned, содержимое новой версии гидратировано, счётчик `pinned` увеличен

#### Scenario: Двусторонняя правка

- **WHEN** размер локального файла и записи hub разошлись, а время модификации в пределах допуска
- **THEN** пропуск с предупреждением, без мутаций

#### Scenario: Старт с подтверждённым курсором без листинга hub

- **WHEN** serve запущен с `--events-subscription`, `events.cursor` с принятым курсором и отметкой полного обхода моложе 24 часов
- **THEN** `StartWalk` и `RunWalk` не вызваны, `RunLocalScan` вызван один раз, запросов листинга hub нет

#### Scenario: Устаревший листинг не вызывает выгрузку

- **WHEN** при включённом флаге walk видит own-плейсхолдер in-sync без операций журнала с mtime новее записи листинга
- **THEN** задача выгрузки пути поставлена в очередь воркера, счётчик `stale_listing` увеличен
- **AND** выгрузка выполняется только после воркер-верификации по свежему листингу hub (требование «Проверка расхождения перед пропуском in-sync плейсхолдера в воркере»): при равенстве — пропуск без мутаций, при freshLocalNewer — сброс in-sync и выгрузка

#### Scenario: Призрак удаляется полным обходом

- **WHEN** при включённом флаге локальный own-плейсхолдер in-sync (pinned или нет), без операций журнала, отсутствует в листинге hub
- **THEN** плейсхолдер и запись индекса удалены

#### Scenario: Старт с подтверждённым курсором и устаревшей отметкой

- **WHEN** serve запущен с `--events-subscription`, `events.cursor` с принятым курсором и без отметки полного обхода (или отметка старше 24 часов, или прошлый обход не завершён)
- **THEN** `RunWalk` вызван один раз до перехода канала в `live`, `RunLocalScan` не вызван

#### Scenario: Правленная запись при более новой записи hub

- **WHEN** ревалидация встречает own-плейсхолдер вне in-sync с более новой записью hub
- **THEN** создана конфликтная копия локальной записи, плейсхолдер обновлён до записи hub, счётчик `revalidated` увеличен

Verified-by: pkg/cfprovider/freshness_test.go::TestCompareVersion
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessEqualNoMutations
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessStatError
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessDirSkipped
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessPathMismatchSkipped
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessLocalNewerQueuesUpload
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessLocalNewerReadOnly
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessLocalNewerOutOfSyncLeftToReconcile
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessBackendNewerRevalidates
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessBackendNewerOutOfSyncSkips
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessAmbiguousSkipsNoMutations
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessStateUnavailableSkips
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessAdoptDivergedSkipsNormalization
Verified-by: pkg/cfprovider/walk_test.go::TestWalkIdempotentSecondRun
Verified-by: TestEventsRunLiveSkipsHubWalk [fix-cfapi-events-reconcile-schedule]
Verified-by: TestRunLocalScanQueuesPlainAndOutOfSync [НОВЫЙ ТЕСТ]
Verified-by: TestWalkLocalNewerInSyncNoJournalSkipsUpload [НОВЫЙ ТЕСТ]
Verified-by: TestWalkRemovesGhostPlaceholders [fix-cfapi-events-v02-semantics: сценарий «Призрак удаляется полным обходом» без pinned остаётся в силе]
Verified-by: TestEventsStartupStaleMarkRunsFullWalk [fix-cfapi-events-reconcile-schedule]
Verified-by: TestEventsStartupFreshMarkArmsReconcileFromMark [fix-cfapi-events-reconcile-schedule]
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessBackendNewerPinnedRevalidates [ЗАМЕНЯЕТ TestCheckFreshnessBackendNewerPinnedSkips, fix-cfapi-events-v02-semantics]
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessBackendNewerOutOfSyncConflictCopy [ЗАМЕНЯЕТ TestCheckFreshnessBackendNewerOutOfSyncSkips, fix-cfapi-events-v02-semantics]
Verified-by: pkg/cfprovider/events_walk_test.go::TestWalkRemovesPinnedGhost [НОВЫЙ ТЕСТ, fix-cfapi-events-v02-semantics; гейт Q6]
