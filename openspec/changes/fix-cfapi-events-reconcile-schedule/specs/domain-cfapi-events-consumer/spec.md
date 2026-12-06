## MODIFIED Requirements

### Requirement: Курсор на диске

Курсор SHALL храниться в файле `events.cursor` в state-dir движка в формате JSON:
`{"protocol_version":1,"cursor":"<base64>","saved_at":"<RFC3339 UTC>","last_full_walk_at":"<RFC3339 UTC>","walk_pending":<bool>}`.
Поля `last_full_walk_at` и `walk_pending` SHALL быть необязательными: отсутствующее или
пустое `last_full_walk_at` означает «полный обход не завершался», отсутствующий
`walk_pending` — `false`. Запись SHALL быть атомарной: временный файл в том же каталоге,
`Sync`, `Rename` поверх `events.cursor`. Файл SHALL перезаписываться не чаще чем после 500
применённых событий или одного раза в 5 секунд и только при изменении позиции; безусловно —
после `WatchStarted`, при завершении работы, на старте и по завершении полного обхода.
SHALL сохраняться позиция последнего применённого батча, а не последнего полученного. Файл
отсутствующий, не разбираемый как JSON, длиннее 4096 байт или с `protocol_version`, не
равным 1, SHALL считаться отсутствующим. Неразбираемое `last_full_walk_at` SHALL означать
отсутствие только этой отметки, не всей записи.

#### Scenario: Атомарная запись

- **WHEN** курсор сохранён
- **THEN** в state-dir нет временного файла, а `events.cursor` разбирается и содержит сохранённый курсор

#### Scenario: Троттлинг

- **WHEN** применены 499 событий за 1 секунду и позиция изменилась
- **THEN** запись не выполнена; после 500-го события запись выполнена

#### Scenario: Повтор после рестарта

- **WHEN** применены события двух батчей, курсор первого сохранён, процесс завершён до сохранения второго
- **THEN** при следующем старте запрошен курсор первого батча

#### Scenario: Битый файл

- **WHEN** `events.cursor` содержит не-JSON содержимое
- **THEN** старт выполняется с пустым курсором без ошибки

#### Scenario: Обратная совместимость полей

- **WHEN** `events.cursor` записан без полей `last_full_walk_at` и `walk_pending`
- **THEN** курсор читается, отметка считается отсутствующей, признак — снятым
- **AND** запись с неразбираемой отметкой читается с тем же курсором и без отметки
- **AND** запись позиции после отметки сохраняет отметку и признак

Verified-by: TestEventsCursorFileAtomic [НОВЫЙ ТЕСТ], TestEventsCursorFileThrottle [НОВЫЙ ТЕСТ], TestEventsCursorAppliedPosition [НОВЫЙ ТЕСТ], TestEventsCursorFileCorruptTreatedAsAbsent [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_cursor_test.go::TestEventsCursorRecordFields [НОВЫЙ ТЕСТ]

### Requirement: Состояния канала и строки журнала

Канал SHALL иметь состояния `stopped`, `syncing`, `live`, `degraded`. Каждый переход
SHALL записываться одной строкой журнала формата
`[events] state=<state> reason=<reason>` без путей и без байтов курсора. Допустимые
`reason`: `live` — `cursor-accepted`, `walk-done`; `syncing` — `no-cursor`,
`cursor-expired`, `cursor-invalid`, `recovered`, `reconcile-stale`, `walk-pending`;
`degraded` — `unimplemented`, `protocol`, `permission`, `stream-timeout`; `stopped` —
`shutdown`.

Переходы SHALL соответствовать таблице: `stopped→syncing` при старте `Run`;
`syncing→live` по `WatchStarted` с непустым сохранённым курсором — кроме старта, на котором
требуется полный обход (требования «Отметка полного обхода» и «Незавершённый обход»), — или
по завершении полного обхода; `live→syncing` по `WatchCursorRejected`;
`syncing|live→degraded` по условиям требования «Деградация»; `degraded→live` по
`WatchStarted` с подтверждённым курсором; `degraded→syncing` по `WatchStarted` без курсора
или с отклонённым курсором; любой→`stopped` при отмене ctx serve.

Строки канала SHALL быть обычными строками журнала движка: не содержать слово `FATAL`
в любом регистре, не изменять код завершения процесса и не завершать serve.

#### Scenario: Переходы по таблице

- **WHEN** на фейковом стриме проиграны кадры `WatchStarted`, `WatchCursorRejected`, ошибки `Unimplemented`, `FailedPrecondition`, `PermissionDenied`
- **THEN** последовательность состояний и `reason` каждой строки совпадают с таблицей этого требования

#### Scenario: Деградация не роняет процесс

- **WHEN** канал переходит в `degraded`
- **THEN** строка `[events] state=degraded ...` записана, `Run` продолжает работу, serve не завершён

#### Scenario: Нет слова FATAL и нет путей

- **WHEN** проиграны все переходы и все классы ошибок
- **THEN** ни одна строка канала не соответствует `(?i)\bfatal\b` и ни одна не содержит абсолютного пути

#### Scenario: Старт с долгом обхода

- **WHEN** на старте сохранённый курсор подтверждён, отметка полного обхода отсутствует
- **THEN** записаны строки `[events] state=syncing reason=reconcile-stale`, затем `[events] state=live reason=walk-done`
- **AND** строка `[events] state=live reason=cursor-accepted` в этом прогоне не записана

Verified-by: TestEventsStateMachineTransitions [НОВЫЙ ТЕСТ], TestEventsDegradedNeverExitsProcess [НОВЫЙ ТЕСТ], TestEventsLogLinesHaveNoFatalAndNoPaths [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_stream_test.go::TestEventsStartupStaleMarkRunsFullWalk [НОВЫЙ ТЕСТ]

## ADDED Requirements

### Requirement: Отметка полного обхода

Подписчик SHALL сохранять в `events.cursor` момент окончания каждого успешного полного обхода. На старте с подтверждённым курсором, когда признак незавершённого обхода не установлен, SHALL применяться первое сработавшее правило: отметка отсутствует, не разбирается или с неё прошло больше `ReconcileInterval` — состояние `syncing` с причиной `reconcile-stale` и полный обход с причиной `reconcile-stale` до перехода в `live` (переход — с причиной `walk-done`); иначе — состояние `live` с причиной `cursor-accepted`, локальная часть сверки и планирование периодического обхода от отметки на момент `last_full_walk_at + ReconcileInterval + джиттер`. Такой стартовый обход SHALL считаться первым полным обходом процесса (исключение стартового обхода требования «Повторная синхронизация»), события во время него SHALL применяться, а неудачный обход SHALL повторяться при каждом следующем `WatchStarted` до успешного завершения.

#### Scenario: Отметка отсутствует

- **WHEN** `events.cursor` содержит принятый курсор и не содержит `last_full_walk_at`
- **THEN** `RunWalk` вызван один раз с причиной `reconcile-stale`, `RunLocalScan` не вызван, состояния — `syncing` (`reconcile-stale`), затем `live` (`walk-done`)

#### Scenario: Отметка старше периода

- **WHEN** `last_full_walk_at` отстоит от старта на 25 часов
- **THEN** исход совпадает со сценарием «Отметка отсутствует»

#### Scenario: Отметка свежая

- **WHEN** `last_full_walk_at` отстоит от старта на 2 часа
- **THEN** состояние `live` (`cursor-accepted`), `RunWalk` не вызван, `RunLocalScan` вызван один раз
- **AND** отложен обход с причиной `scheduled-24h` на отметку плюс 24 часа плюс джиттер, строка `[events] reconcile scheduled_at=` записана

#### Scenario: События во время стартового обхода

- **WHEN** во время обхода по устаревшей отметке доставлено `FILE_CREATED`
- **THEN** событие применено до перехода канала в `live`

Verified-by: pkg/cfprovider/events_stream_test.go::TestEventsStartupStaleMarkRunsFullWalk [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_stream_test.go::TestEventsStartupStaleMarkOlderThanInterval [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_stream_test.go::TestEventsStartupFreshMarkArmsReconcileFromMark [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_stream_test.go::TestEventsStartupWalkFailureRetriedOnNextWatchStarted [НОВЫЙ ТЕСТ]

### Requirement: Незавершённый обход

При начале каждого полного обхода подписчик SHALL устанавливать в `events.cursor` признак `walk_pending`; снимать признак SHALL только успешное завершение полного обхода — вместе с обновлением `last_full_walk_at`. На старте с установленным признаком и сохранённым курсором подписчик SHALL запросить сохранённую позицию и SHALL выполнить полный обход с причиной `walk-pending` до перехода канала в `live`; состояние до завершения обхода — `syncing` с причиной `walk-pending`; события после сохранённой позиции SHALL доставляться и применяться. Признак без сохранённого курсора SHALL обрабатываться как старт без курсора. Отклонение сервером сохранённой позиции SHALL обрабатываться по общему правилу отклонённого курсора.

#### Scenario: Обрыв обхода до завершения

- **WHEN** полный обход начат и процесс остановлен до его завершения
- **THEN** `events.cursor` содержит `walk_pending = true`
- **AND** при следующем старте `OpenWatchEvents` вызван с сохранённым курсором, `RunWalk` вызван один раз с причиной `walk-pending`, состояния — `syncing` (`walk-pending`), затем `live` (`walk-done`)
- **AND** после обхода признак в файле снят, отметка обновлена

#### Scenario: Успешное завершение снимает признак

- **WHEN** полный обход, начатый с установленным признаком, завершился успешно
- **THEN** `walk_pending = false`, `last_full_walk_at` равен моменту окончания обхода

#### Scenario: Отклонённая позиция при незавершённом обходе

- **WHEN** на старте с признаком `walk_pending` сервер отвечает `WatchCursorRejected`
- **THEN** выполняется повторная синхронизация по правилу отклонённого курсора, полный обход выполнен

Verified-by: pkg/cfprovider/events_stream_test.go::TestEventsWalkPendingRepeatsWalkOnRestart [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_walk_test.go::TestEventsFullWalkMarksPendingAndDone [НОВЫЙ ТЕСТ]
