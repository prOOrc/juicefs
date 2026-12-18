# domain-cfapi-events-consumer Specification

## Purpose

Клиентский потребитель серверных событий JuiceFS (WatchEvents): процесс serve подписывается на стрим изменений тома через meta-прокси, применяет их к CfAPI-namespace на Windows (плейсхолдеры, гидрация, удаления, переносы) и держит сохранённый курсор применённой позиции. Замещает sync-на-рестарте живым каналом: правки с других машин подтягиваются без рестарта, полные обходы остаются на старте и периодических сверках. Возможность создана архивированием add-cfapi-events-consumer (30.11-07.12) и развита follow-up'ами v0.2: конфликтные копии правленных записей, обновление pinned с сохранением офлайн-копии, точность курсора, периодический сверочный обход по persisted-отметке, identity-first в разрушающих событиях, удаление окна пик-часов.

## Requirements

### Requirement: Флаг подписки на события

Подписчик на `WatchEvents` SHALL включаться флагом serve `--events-subscription`
(boolean, по умолчанию `false`). При выключенном флаге serve SHALL не вызывать
`WatchEvents`, не читать и не писать `events.cursor`, а после `WaitReady` вызывать
`StartWalk` — как до этого изменения. При включённом флаге serve SHALL держать не
более одного активного стрима `WatchEvents` на процесс; окно дедупликации, лимит
resync и лимит подписок считаются на процесс (один маунт — один процесс).

#### Scenario: Флаг выключен — поведение без изменений

- **WHEN** serve запущен без `--events-subscription`
- **THEN** RPC `WatchEvents` не вызывается, файл `events.cursor` не создаётся, после `WaitReady` вызывается `StartWalk`

#### Scenario: Флаг включён — одна подписка на процесс

- **WHEN** serve запущен с `--events-subscription`
- **THEN** после `WaitReady` открыт ровно один стрим `WatchEvents`; второй вызов `OpenWatchEvents` до закрытия первого не выполняется

Verified-by: TestProviderWithoutEventsStartsWalk [НОВЫЙ ТЕСТ], TestEventsSingleStreamPerProcess [НОВЫЙ ТЕСТ]

### Requirement: Открытие стрима и протокол

Подписчик SHALL открывать стрим методом `OpenWatchEvents` интерфейса
`meta.WatchEventsStreamer` с `protocol_version = 1` (`meta.WatchProtocolVersion`) и
курсором из `events.cursor`; при отсутствии курсора — с пустым `cursor` (хвост).
Заголовки сеанса (`x-session-id`, `authorization`) SHALL передаваться тем же
механизмом, что и в остальных RPC меты. Гарантии сервера по кадрам, курсору, кольцу и
catch-up определяются capability `domain-events-delivery` и здесь не переопределяются.

Первый кадр `WatchStarted` SHALL считаться подтверждением запрошенного курсора;
`heartbeat_interval_ms` из кадра задаёт интервал watchdog (значение 0 — 30000 мс). После
`WatchStarted` применённой позицией в памяти SHALL становиться курсор кадра (пустой курсор —
«применённой позиции нет»), а позиция предыдущего поколения стрима SHALL забываться.
Позиция `0-0` — старт окна удержания сервера — SHALL применяться в памяти процесса наравне
с прочими позициями, а в `events.cursor` SHALL записываться и читаться как пустой курсор:
после рестарта такая позиция означает отсутствие курсора (хвост и полный обход).
`WatchCursorRejected` SHALL переводить канал в `syncing` с причиной `cursor-expired`
(EXPIRED) или `cursor-invalid` (INVALID) и инициировать повторную синхронизацию.
`WatchHeartbeat` и любой другой кадр SHALL обновлять время последнего кадра.

`WatchEventBatch` SHALL ставиться в буфер, и позиция курсора SHALL продвигаться только после
применения последнего события батча: каждое событие батча SHALL нести в буфере позицию,
предшествующую батчу, а маркер конца батча — курсор батча (позиция после последнего события
батча). Позиция `WatchHeartbeat` SHALL становиться применённой не ранее, чем применены все
события, полученные по стриму до этого сердцебиения. Сохраняемой позицией — в памяти и на
диске — SHALL быть применённая позиция, определённая этими правилами.

#### Scenario: Сохранённый курсор подтверждён

- **WHEN** `events.cursor` содержит курсор K и сервер отвечает `WatchStarted`
- **THEN** запрос содержит `cursor = K` и `protocol_version = 1`, состояние `live`, полный обход не запускается

#### Scenario: Нет курсора — хвост

- **WHEN** `events.cursor` отсутствует
- **THEN** запрос содержит пустой `cursor`, `WatchStarted.cursor` сохраняется до начала обхода (позиция `0-0` — как пустой курсор), состояние `syncing` до завершения обхода

#### Scenario: Курсор отклонён

- **WHEN** первый кадр — `WatchCursorRejected` с `EXPIRED`
- **THEN** состояние `syncing` с причиной `cursor-expired`, стрим закрывается, новый стрим открывается с пустым курсором

#### Scenario: Неподдерживаемая версия протокола

- **WHEN** `OpenWatchEvents` вернул `FailedPrecondition` с сообщением `events: unsupported protocol_version`
- **THEN** состояние `degraded` с причиной `protocol`, повторные попытки — не чаще одного раза в 60 секунд

#### Scenario: Сердцебиение после неприменённых событий

- **WHEN** доставлен батч из трёх событий, применено одно, затем доставлен `WatchHeartbeat` с позицией H, большей курсора батча
- **THEN** применённая позиция в памяти и содержимое `events.cursor` равны позиции, предшествующей батчу, и не содержат H
- **AND** после применения остальных событий и маркеров применённая позиция в памяти равна H

#### Scenario: Обрыв внутри батча

- **WHEN** батч из 100 событий применён наполовину и с момента последней записи курсора прошло больше интервала троттлинга
- **THEN** `events.cursor` содержит позицию, не позднее предшествующей батчу; при следующем старте запрошена она и батч доставлен повторно целиком

#### Scenario: Позиция 0-0 на диске

- **WHEN** кольцо сервера пусто: `WatchStarted.cursor` и сердцебиения несут `0-0`
- **THEN** `events.cursor` содержит пустой курсор и при следующем старте запрошен пустой `cursor` с полным обходом
- **AND** переподключения в том же процессе выполняются с позицией `0-0` без полного обхода
- **AND** файл, содержащий `0-0` (записан прежней версией), при загрузке считается отсутствующим

#### Scenario: Позиция предыдущего поколения

- **WHEN** курсор K отклонён (`EXPIRED`), новый стрим открыт с пустым курсором, `WatchStarted` подтвердил позицию S и стрим разорван до применения событий
- **THEN** повторное подключение запрошено с позицией S, а не K

Verified-by: TestOpenWatchEventsSendsProtocolVersionAndCursor [НОВЫЙ ТЕСТ, pkg/meta], TestEventsRunLiveSkipsHubWalk [НОВЫЙ ТЕСТ], TestEventsRunNoCursorRunsFullWalk [НОВЫЙ ТЕСТ], TestEventsCursorRejectedStartsTailSubscription [НОВЫЙ ТЕСТ], TestEventsProtocolRejectedDegrades [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsBatchCursorAdvancesAfterLastEvent [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_stream_test.go::TestEventsCrashInsideBatchReplaysBatch [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_stream_test.go::TestEventsHeartbeatWaitsForAppliedEvents [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_cursor_test.go::TestEventsCursorFileNeverStoresWindowStart [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_stream_test.go::TestEventsResetDropsPreviousGenerationPosition [НОВЫЙ ТЕСТ]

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

### Requirement: Реконнект, сердцебиение и сон

При разрыве стрима подписчик SHALL переподключаться через задержку
`min(60с, 1с × 2^(n−1)) × (1 + jitter[0; 0,2])`, где n — число подряд неудачных
попыток; n SHALL сбрасываться после `WatchStarted`. Подписчик SHALL считать канал
разорванным, если с момента последнего кадра прошло `3 × heartbeat_interval_ms`,
отменять стрим и переподключаться с применённым курсором. Ожидание SHALL опираться на
монотонные часы. При заполненной очереди читатель SHALL приостановить `Recv`;
события SHALL отбрасываться только по дедупликации.

Действие по статусу окончания стрима SHALL соответствовать таблице: `Unimplemented` —
`degraded(unimplemented)`, повтор через 60 с; `FailedPrecondition` версии протокола —
`degraded(protocol)`, повтор через 60 с; `PermissionDenied` — `degraded(permission)`,
повтор через 60 с или по смене поколения полномочий; `ResourceExhausted` «subscription
limit reached» — повтор через 60 с; `ResourceExhausted` «slow consumer» —
переподключение с применённым курсором; `InvalidArgument` с
`WatchCursorRejected(INVALID)` — `syncing(cursor-invalid)`; `OutOfRange` с
`WatchCursorRejected(EXPIRED)` — `syncing(cursor-expired)`; `Aborted` «superseded by a
newer stream» — выход читателя устаревшего поколения без изменения состояния;
`Internal` «no session for rpc», `Unavailable`, `EOF`, `Canceled` и прочие —
реконнект по задержке.

#### Scenario: Задержка растёт и ограничена

- **WHEN** пять подряд неудачных попыток открытия стрима
- **THEN** задержки равны 1, 2, 4, 8, 16 секунд, умноженным на коэффициент из [1; 1,2], и не превышают 60 секунд

#### Scenario: Три пропущенных сердцебиения

- **WHEN** heartbeat_interval_ms = 30000 и кадры не приходят 90 секунд
- **THEN** стрим отменён и открыт заново с применённым курсором

#### Scenario: Выход из сна

- **WHEN** monotonic-часы сдвинуты на 200 секунд вперёд без кадров
- **THEN** при первом тике watchdog стрим отменён и открыт заново

#### Scenario: Slow consumer

- **WHEN** стрим завершён с `ResourceExhausted` «events: slow consumer»
- **THEN** переподключение выполняется без задержки backoff и с последним применённым курсором

#### Scenario: Замещённый стрим

- **WHEN** читатель стрима поколения 1 получает `Aborted` «events: superseded by a newer stream» при открытом стриме поколения 2
- **THEN** читатель поколения 1 завершается, состояние и счётчик реконнектов не изменяются

Verified-by: TestEventsReconnectBackoffWithJitter [НОВЫЙ ТЕСТ], TestEventsWatchdogThreeMissedHeartbeats [НОВЫЙ ТЕСТ], TestEventsWakeFromSleepReconnects [НОВЫЙ ТЕСТ], TestEventsSlowConsumerResumesWithCursor [НОВЫЙ ТЕСТ], TestEventsStreamSupersededStaleReaderExits [НОВЫЙ ТЕСТ]

### Requirement: Деградация

Канал SHALL переходить в `degraded`, когда стрим завершён со статусом `Unimplemented`,
либо `FailedPrecondition` с сообщением `events: unsupported protocol_version`, либо
`PermissionDenied`, либо когда стрим не устанавливается 120 секунд подряд. В
`degraded` пространство имён SHALL обновляться полным обходом при старте serve, чтение
контента SHALL оставаться доступным, процесс SHALL продолжать работу, попытки
установить стрим SHALL выполняться не чаще одного раза в 60 секунд. При восстановлении
стрима канал SHALL переходить в `live` при подтверждённом курсоре и в `syncing` при
отсутствующем или отклонённом курсоре. Ошибка канала SHALL быть причиной завершения
процесса serve в нуле случаев.

#### Scenario: Мост выключен

- **WHEN** стрим завершён со статусом `Unimplemented` при старте serve
- **THEN** состояние `degraded` с причиной `unimplemented`, запущен полный обход, состояние остаётся `degraded` до появления стрима

#### Scenario: Превышено время без стрима

- **WHEN** стрим не устанавливается 119 секунд подряд
- **THEN** состояние остаётся прежним; после 120 секунд — `degraded` с причиной `stream-timeout`

#### Scenario: Восстановление

- **WHEN** в состоянии `degraded` стрим открыт и `WatchStarted` пришёл с подтверждённым сохранённым курсором
- **THEN** состояние `live`, обход не запущен

Verified-by: TestEventsProtocolRejectedDegrades [НОВЫЙ ТЕСТ], TestEventsRunDegradedRunsFullWalk [НОВЫЙ ТЕСТ], TestEventsStateMachineDegradedAfterTimeout [НОВЫЙ ТЕСТ], TestEventsDegradedNeverExitsProcess [НОВЫЙ ТЕСТ]

### Requirement: Дедупликация, порядок и неизвестные типы

Событие с `uuid`, присутствующим в окне 10000 последних обработанных uuid на процесс,
SHALL отбрасываться с увеличением счётчика; позиция курсора при этом SHALL двигаться.
События SHALL применяться последовательно в порядке получения. Событие с типом
`UNKNOWN` или с номером типа вне диапазона 1..7 SHALL игнорироваться с увеличением
счётчика; стрим SHALL продолжать работу.

#### Scenario: Повтор пакета

- **WHEN** один и тот же батч доставлен дважды
- **THEN** мутации выполнены один раз, счётчик дедупликации увеличен на число повторов

#### Scenario: Удаление и создание с одним именем

- **WHEN** доставлены `FILE_DELETED` inode1 и `FILE_CREATED` inode2 с одним путём
- **THEN** на диске одна запись с identity inode2

#### Scenario: Неизвестный тип

- **WHEN** доставлено событие с type = 0 и событие с type = 99
- **THEN** мутаций нет, счётчик неизвестных увеличен на 2, следующий батч применён

Verified-by: TestEventsDedupWindowDropsDuplicateUUID [НОВЫЙ ТЕСТ], TestEventsAppliedInArrivalOrder [НОВЫЙ ТЕСТ], TestEventsUnknownTypeIgnored [НОВЫЙ ТЕСТ]

### Requirement: Буфер и память

Очередь событий SHALL вмещать до 8192 событий и до 16 МиБ полезной нагрузки; окно
дедупликации — до 10000 uuid; журнал касаний — до 32768 записей; очередь отложенных —
до 4096 записей. Суммарная память этих структур SHALL не превышать 32 МиБ. При
заполнении очереди читатель SHALL приостановить `Recv`, а не отбрасывать события.

#### Scenario: Нагрузка в пределах бюджета

- **WHEN** в очередь поставлены 8192 события размером 2 КиБ каждое
- **THEN** учтённый размер структур не превышает 32 МиБ и ни одно событие не отброшено

Verified-by: TestEventsBufferMemoryBudget [НОВЫЙ ТЕСТ]

### Requirement: Применение FILE_WRITTEN

Для события `FILE_WRITTEN` с путём P и inode I применитель SHALL выполнять первую
сработавшую проверку: локальной записи с именем P нет или её inode отличен от I — применить
как `FILE_CREATED`; запись — plain, foreign или unknown — конфликт без мутаций, Warn,
счётчик; есть операция журнала на P — отложить по правилу журнала; size события равен size
записи и расхождение mtime не превышает 2 секунд — без действий; запись вне in-sync (есть
правки) — конфликтная копия правленной записи по требованию «Конфликтные копии», затем
создание плейсхолдера с метаданными события, как для отсутствующей записи; иначе —
`markSelfEvent(lower(rel))`, затем
`store.Update(localPath, makeFsMetadata(entry), UpdateFlagVerifyInSync|UpdateFlagDehydrate)`,
затем для pinned записи — гидратация записи (содержимое новой версии становится доступно
локально), затем `fsys.InvalidateAttr(I)`. Расхождение size при mtime в допуске и mtime
события старше локального SHALL считаться расхождением. Pinned запись SHALL обновляться до
версии события и SHALL оставаться pinned; сбой гидратации SHALL записываться Warn без отмены
обновления.

#### Scenario: Версия новее

- **WHEN** локальный own-плейсхолдер in-sync inode I имеет size S1, событие — size S2 и mtime новее более чем на 2 секунды
- **THEN** вызван `store.Update` с метаданными события и флагами `UpdateFlagVerifyInSync|UpdateFlagDehydrate` после `markSelfEvent`

#### Scenario: Без изменений

- **WHEN** size совпадает и расхождение mtime не превышает 2 секунд
- **THEN** мутаций нет

#### Scenario: Pinned

- **WHEN** запись pinned in-sync, событие новее более чем на 2 секунды
- **THEN** вызван `store.Update` с метаданными события после `markSelfEvent`, затем `store.Hydrate`
- **AND** запись остаётся pinned, счётчик `pinned` увеличен

#### Scenario: Локальная правка в полёте

- **WHEN** на P есть операция журнала
- **THEN** событие отложено, после исчезновения операции запись перечитана из меты и применено её текущее состояние

#### Scenario: Записи нет

- **WHEN** локальной записи с именем P нет
- **THEN** создан плейсхолдер с identity inode I

#### Scenario: Загрузка со старым mtime

- **WHEN** mtime события старше локального более чем на 2 секунды, size различается, запись in-sync и без операций журнала
- **THEN** вызван `store.Update` с метаданными события

#### Scenario: Pinned с правками

- **WHEN** запись pinned вне in-sync, событие несёт более новую версию
- **THEN** создана конфликтная копия правленной записи (pin уходит вместе с ней), на пути P создан плейсхолдер версии события без pinned

#### Scenario: Правки без pinned

- **WHEN** запись вне in-sync, событие несёт иную версию
- **THEN** создана конфликтная копия правленной записи, на пути P создан плейсхолдер версии события

#### Scenario: Своё эхо выгрузки

- **WHEN** запись вне in-sync, size и mtime события совпадают с локальными в пределах допуска
- **THEN** мутаций нет, конфликтной копии нет

Verified-by: TestEventsApplyFileWrittenUpdatesPlaceholder [НОВЫЙ ТЕСТ], TestEventsApplyFileWrittenNotChangedNoop [НОВЫЙ ТЕСТ], TestEventsApplyFileWrittenJournalDefers [НОВЫЙ ТЕСТ], TestEventsApplyFileWrittenMissingAsCreated [НОВЫЙ ТЕСТ], TestEventsApplyFileWrittenOlderMtimeApplied [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsApplyFileWrittenPinnedUpdatesAndHydrates [ЗАМЕНЯЕТ TestEventsApplyFileWrittenPinnedSkip, fix-cfapi-events-v02-semantics]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsApplyFileWrittenDirtyConflictCopy [НОВЫЙ ТЕСТ, fix-cfapi-events-v02-semantics]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsApplyFileWrittenOwnUploadEchoNoConflict [НОВЫЙ ТЕСТ, fix-cfapi-events-v02-semantics]

### Requirement: Применение FILE_CREATED

Для события `FILE_CREATED` с путём P и inode I применитель SHALL выполнять первую
сработавшую проверку: записи с именем P нет — `markSelfEvent`, `createEntry` с identity
inode I и флагами MARK_IN_SYNC|DEHYDRATE, `InvalidateEntry(parent, name)`; plain-файл —
конфликт без мутаций; own-плейсхолдер с inode I — без действий; есть операция журнала на P —
отложить до исчезновения операции, затем перечитать запись из меты и применить её текущее
состояние; own-плейсхолдер с другим inode, старый in-sync (pinned или нет) — identity-first
замена: удалить старый файл, удалить его запись индекса, создать новый; own-плейсхолдер с
другим inode, старый с правками — конфликтная копия старой записи по требованию
«Конфликтные копии», затем та же замена; foreign или unknown — конфликт. Отказ создания
конфликтной копии SHALL оставлять событие конфликтом без мутаций.

#### Scenario: Имя свободно

- **WHEN** записи с именем P нет
- **THEN** создан плейсхолдер с identity inode I, мутации предшествует `markSelfEvent`

#### Scenario: Plain-файл с именем

- **WHEN** по пути P существует plain-файл
- **THEN** файл не изменён и не удалён, записан Warn, счётчик конфликтов увеличен

#### Scenario: Тот же inode

- **WHEN** по пути P own-плейсхолдер с inode I
- **THEN** мутаций нет

#### Scenario: Другой inode, старый чистый

- **WHEN** по пути P own-плейсхолдер in-sync (pinned или нет), без операций журнала, inode отличен от I
- **THEN** на диске одна запись с identity inode I, запись индекса содержит inode I

#### Scenario: Другой inode, старый с правками

- **WHEN** по пути P own-плейсхолдер вне in-sync, inode отличен от I
- **THEN** создана конфликтная копия старой записи, на диске одна запись с identity inode I

#### Scenario: Операция журнала на имя

- **WHEN** на P есть операция журнала
- **THEN** событие отложено; после завершения операции применено состояние записи из меты

#### Scenario: Не удалось создать копию

- **WHEN** у старой записи с правками конфликтная копия не создана
- **THEN** мутаций нет, записан Warn, счётчик конфликтов увеличен

Verified-by: TestEventsApplyFileCreatedCreatesPlaceholder [НОВЫЙ ТЕСТ], TestEventsApplyFileCreatedPlainConflictSkip [НОВЫЙ ТЕСТ], TestEventsApplyFileCreatedSameInodeNoop [НОВЫЙ ТЕСТ], TestEventsApplyFileCreatedIdentityFirstReplace [НОВЫЙ ТЕСТ], TestEventsApplyFileCreatedDeferredByJournal [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsApplyFileCreatedDirtyOldConflictCopy [ЗАМЕНЯЕТ TestEventsApplyFileCreatedDirtyOldConflict, fix-cfapi-events-v02-semantics]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsApplyConflictCopyFailureKeepsLocal [НОВЫЙ ТЕСТ, fix-cfapi-events-v02-semantics]

### Requirement: Применение FILE_DELETED

Для события `FILE_DELETED` с путём P и inode I применитель SHALL выполнять первую
сработавшую проверку: записи нет — без действий; inode I ненулевой и отличен от inode
записи — skip, Warn, счётчик конфликтов (по пути находится другой файл); own-плейсхолдер
in-sync (pinned или нет) без операций журнала — `markSelfEvent`, удалить файл, удалить
запись индекса, `InvalidateEntry(parent, name)`; есть правки, есть операция журнала, plain
или foreign — skip, Warn, счётчик; удаление вернуло ошибку класса busy — отложить.

#### Scenario: Чистый плейсхолдер

- **WHEN** P — own-плейсхолдер in-sync без операций журнала
- **THEN** файл удалён, запись индекса удалена, мутации предшествует `markSelfEvent`

#### Scenario: Локальная правка

- **WHEN** P — плейсхолдер вне in-sync
- **THEN** файл не удалён, записан Warn

#### Scenario: Записи нет

- **WHEN** локальной записи с именем P нет
- **THEN** мутаций нет

#### Scenario: Файл занят

- **WHEN** удаление вернуло ошибку класса busy
- **THEN** событие отложено, при освобождении дескриптора файл удалён

#### Scenario: Другой файл по пути

- **WHEN** по P находится own-плейсхолдер с inode 700, событие `FILE_DELETED` несёт inode 701
- **THEN** мутаций нет, записан Warn, счётчик конфликтов увеличен
- **AND** событие с нулевым inode применяется по пути как прежде

#### Scenario: Pinned файл

- **WHEN** P — own-плейсхолдер in-sync pinned без операций журнала
- **THEN** файл удалён, запись индекса удалена

Verified-by: TestEventsApplyFileDeletedRemovesPlaceholder [НОВЫЙ ТЕСТ], TestEventsApplyFileDeletedDirtySkip [НОВЫЙ ТЕСТ], TestEventsApplyFileDeletedMissingNoop [НОВЫЙ ТЕСТ], TestEventsApplyFileDeletedBusyDefers [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsIdentityMismatchSkips [fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsFileDeletedEchoSuppressedInIngest [fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsApplyFileDeletedPinnedRemoves [НОВЫЙ ТЕСТ, fix-cfapi-events-v02-semantics]

### Requirement: Применение FILE_RENAMED

Для события `FILE_RENAMED` с путём N, `old_path` O и inode I применитель SHALL выполнять
первую сработавшую проверку: O пуст, записи по O нет или inode записи по O отличен от
ненулевого I — применить как `FILE_CREATED` с путём N; есть операция журнала на O или N —
skip, Warn, счётчик, запись остаётся на пути O; запись по O вне in-sync (есть правки) — skip,
Warn, счётчик: запись остаётся на пути O и выгружается по нему; N занято записью plain или
foreign — skip, Warn, счётчик; N занято own-плейсхолдером с правками — конфликтная копия
записи-цели по требованию «Конфликтные копии», затем перенос; N занято чистым
own-плейсхолдером (in-sync, pinned или нет, без операций журнала) — удалить цель (файл, затем
запись индекса) и продолжить; иначе — `markSelfEvent` для O и N, запомнить пару (O, N) как
собственный перенос, `os.Rename` из O в N (identity записи сохраняется), восстановить
in-sync записи, `indexAfterBackendRename(O, N)`, `InvalidateEntry` для старых родителя и
имени и для новых, `InvalidateAttr(inode)`; удаление цели или перенос вернули ошибку класса
busy — отложить. Запись, бывшая in-sync до переноса, SHALL оставаться in-sync после него:
если состояние записи после переноса — вне in-sync, применитель SHALL повторно поставить
in-sync (`store.SetInSync`).

#### Scenario: Перенос с сохранением identity

- **WHEN** O — own-плейсхолдер in-sync, N свободно
- **THEN** файл находится по пути N с прежней identity, запись индекса перенесена на N, на O записи нет

#### Scenario: Старого нет

- **WHEN** записи по O нет
- **THEN** создан плейсхолдер по пути N с identity inode события

#### Scenario: Новое имя занято

- **WHEN** по пути N существует plain-файл или foreign-запись
- **THEN** мутаций нет, записан Warn, запись остаётся на пути O

#### Scenario: Новое имя занято чистым плейсхолдером

- **WHEN** по пути N — own-плейсхолдер in-sync (pinned или нет), без операций журнала, отличный от источника
- **THEN** цель удалена (файл, затем запись индекса), источник перенесён на N, в индексе inode источника указывает на N, записи цели нет

#### Scenario: По старому пути другой файл

- **WHEN** по O находится own-плейсхолдер с inode, отличным от ненулевого inode события
- **THEN** запись по O не тронута, событие применено как `FILE_CREATED` с путём N

#### Scenario: In-sync сохраняется после переноса

- **WHEN** после выполненного применителем переноса состояние записи — own вне in-sync
- **THEN** `store.SetInSync` вызван ровно один раз по новому пути

#### Scenario: Эхо переноса применителя

- **WHEN** после переноса применителем фильтр доставляет уведомление о переименовании с парой путей (O, N)
- **THEN** обращений к backend нет, журнал операций пуст, запись индекса остаётся на N

#### Scenario: Pinned источник

- **WHEN** O — own-плейсхолдер in-sync pinned, N свободно
- **THEN** файл находится по пути N, оставаясь pinned, запись индекса перенесена на N

#### Scenario: Правленная цель

- **WHEN** по пути N — own-плейсхолдер вне in-sync, O — own-плейсхолдер in-sync
- **THEN** создана конфликтная копия записи-цели, источник перенесён на N

#### Scenario: Правленный источник

- **WHEN** O — own-плейсхолдер вне in-sync
- **THEN** мутаций нет, записан Warn, запись остаётся на пути O

Verified-by: TestEventsApplyFileRenamedPreservesIdentity [НОВЫЙ ТЕСТ], TestEventsApplyFileRenamedOldMissingCreatesNew [НОВЫЙ ТЕСТ], TestEventsApplyFileRenamedTargetBusyOrJournaledSkip [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsIdentityMismatchSkips [fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsFileRenamedOverCleanGhost [fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsFileRenamedKeepsInSync [fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsFileRenamedEchoSuppressedInIngest [fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsApplyFileRenamedPinnedSourceMoves [НОВЫЙ ТЕСТ, fix-cfapi-events-v02-semantics]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsApplyFileRenamedDirtyTargetConflictCopy [НОВЫЙ ТЕСТ, fix-cfapi-events-v02-semantics]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsApplyFileRenamedDirtySourceStays [НОВЫЙ ТЕСТ, fix-cfapi-events-v02-semantics]

### Requirement: Применение DIR_CREATED

Для события `DIR_CREATED` с путём P применитель SHALL: если запись P существует — без
действий; если родительский каталог P существует локально — `markSelfEvent`, создать
плейсхолдер каталога через `createEntry`; если родителя нет — запросить у меты
отсутствующие компоненты пути от корня и создать их, затем P; если путь занят
plain-записью или на него есть операция журнала — skip, Warn, счётчик.

#### Scenario: Родитель известен

- **WHEN** родительский каталог P существует локально
- **THEN** создан плейсхолдер каталога P с identity inode события

#### Scenario: Родителя нет

- **WHEN** ни одного из a и a/b не существует локально, событие — DIR_CREATED a/b/c
- **THEN** созданы a, a/b, a/b/c с identity inode из меты, выполнено три запроса Lookup

#### Scenario: Уже существует

- **WHEN** каталог P существует
- **THEN** мутаций нет

Verified-by: TestEventsApplyDirCreatedBuildsParentChain [НОВЫЙ ТЕСТ], TestEventsApplyDirCreatedExistsNoop [НОВЫЙ ТЕСТ]

### Requirement: Применение DIR_DELETED

Для события `DIR_DELETED` с путём P и inode I применитель SHALL: если P не существует — без
действий; если inode I ненулевой и отличен от inode записи — skip, Warn, счётчик конфликтов;
если P пуст локально и нет операций журнала с путём под P — `markSelfEvent`, удалить
каталог (pinned или нет), удалить запись индекса, `InvalidateEntry(parent, name)`; если P
непуст и каждая локальная запись в нём — own-плейсхолдер с отложенным удалением — отложить;
иначе — skip, Warn, счётчик.

#### Scenario: Пустой каталог

- **WHEN** P пуст и под P нет операций журнала
- **THEN** каталог удалён, запись индекса удалена

#### Scenario: Содержит локальное

- **WHEN** в P есть plain-файл
- **THEN** каталог не удалён, записан Warn

#### Scenario: Дети ждут закрытия

- **WHEN** в P один own-плейсхолдер с отложенным по busy удалением
- **THEN** событие отложено; после удаления ребёнка каталог удалён

#### Scenario: Другой каталог по пути

- **WHEN** по P находится own-каталог с inode, отличным от ненулевого inode события
- **THEN** мутаций нет, записан Warn, счётчик конфликтов увеличен

#### Scenario: Pinned каталог

- **WHEN** P — пустой own-каталог pinned без операций журнала под ним
- **THEN** каталог удалён, запись индекса удалена

Verified-by: TestEventsApplyDirDeletedRemovesEmptyDir [НОВЫЙ ТЕСТ], TestEventsApplyDirDeletedNonEmptySkip [НОВЫЙ ТЕСТ], TestEventsApplyDirDeletedDefersBehindBusyChildren [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsIdentityMismatchSkips [fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsDirDeletedEchoSuppressedInIngest [fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsApplyDirDeletedPinnedRemoves [НОВЫЙ ТЕСТ, fix-cfapi-events-v02-semantics]

### Requirement: Применение DIR_MOVED

Для события `DIR_MOVED` с путём N, `old_path` O и inode I применитель SHALL выполнять первую
сработавшую проверку: O пуст, записи по O нет или inode записи по O отличен от ненулевого
I — применить как `DIR_CREATED` с путём N; O и N существуют локально и inode записи N
совпадает с I — N считать авторитетным и удалить поддерево O (включая pinned записи в нём),
если под O нет операций журнала и нет занятых дескрипторов, иначе skip, Warn; O и N
существуют, но N — другой каталог (записи индекса N нет или её inode отличен от I) — skip,
Warn, счётчик конфликтов; O существует, N нет, под O есть операция журнала — skip, Warn,
счётчик; иначе — достроить отсутствующие родительские каталоги N, `markSelfEvent` для O и
N, запомнить пару (O, N) как собственный перенос, `os.Rename` из O в N,
`indexAfterBackendDirRename(O, N)`, `InvalidateEntry` для старых и новых родителя и имени,
`InvalidateAttr(inode)`; перенос вернул ошибку класса busy — отложить.

#### Scenario: Перенос каталога

- **WHEN** O существует, N свободно, под O нет операций журнала
- **THEN** поддерево находится по пути N с прежними identity детей, записи индекса перенесены на префикс N, под O нет записей индекса

#### Scenario: Новое поддерево уже построено

- **WHEN** O и N существуют, запись индекса N имеет inode события, под O нет операций журнала
- **THEN** поддерево O удалено, N не изменён

#### Scenario: Под старым есть журнал

- **WHEN** под O есть операция журнала
- **THEN** мутаций нет, записан Warn

#### Scenario: Дескрипторы заняты

- **WHEN** `os.Rename` вернул ошибку класса busy
- **THEN** событие отложено, при освобождении дескрипторов перенос выполнен

#### Scenario: Другой каталог по пути

- **WHEN** по O или по N находится own-каталог с inode, отличным от ненулевого inode события
- **THEN** этот каталог не тронут: в первом случае событие применено как `DIR_CREATED` с путём N, во втором — мутаций нет, Warn, счётчик конфликтов

#### Scenario: Pinned в старом поддереве

- **WHEN** O и N существуют, запись индекса N имеет inode события, под O нет операций журнала, но есть pinned записи
- **THEN** поддерево O удалено, N не изменён

Verified-by: TestEventsApplyDirMovedRenamesTreeAndMigratesIndex [НОВЫЙ ТЕСТ], TestEventsApplyDirMovedNewExistsCleansOld [НОВЫЙ ТЕСТ], TestEventsApplyDirMovedJournaledSkip [НОВЫЙ ТЕСТ], TestEventsApplyDirMovedBusyDefers [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsIdentityMismatchSkips [fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsDirMovedEchoSuppressedInIngest [существующий тест]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsApplyDirMovedPinnedOldSubtreeRemoved [НОВЫЙ ТЕСТ, fix-cfapi-events-v02-semantics]

### Requirement: Синтетические события границы

События `*_DELETED` с `parent = 0` и `name = ""` SHALL применяться по полю `path`;
inode родителя для инвалидации кэша SHALL определяться Lookup-цепочкой по `path` до
мутации. Событие `DIR_DELETED` с `path = "/"` SHALL игнорироваться с Warn и счётчиком
`root_moved`; sync root SHALL оставаться на месте. Синтетические `*_CREATED` SHALL
применяться по `path` как обычные события создания.

#### Scenario: Удаление за границей

- **WHEN** доставлено `FILE_DELETED` с `parent = 0`, `name = ""`, `path = "/a/b.txt"`
- **THEN** локальный файл a/b.txt удалён по правилу FILE_DELETED

#### Scenario: Перенесён корень

- **WHEN** доставлено `DIR_DELETED` с `path = "/"`
- **THEN** мутаций нет, sync root существует, счётчик `root_moved` увеличен

Verified-by: TestEventsSyntheticBoundaryDeleteUsesPath [НОВЫЙ ТЕСТ], TestEventsRootMovedIgnored [НОВЫЙ ТЕСТ]

### Requirement: Отложенные события

Отложенное событие SHALL храниться в очереди отложенных с ключом — путём в нижнем
регистре; новое событие с тем же ключом SHALL заменять отложенное и сбрасывать паузу
повторов. Повторная проверка SHALL выполняться с нарастающей паузой: 1 секунда, 2, 4, 8,
16, далее 32 секунды. Срок отложения SHALL составлять 60 секунд для причины busy и 60
секунд для причины journal; по истечении срока событие SHALL сниматься с отложения с Warn и
счётчиком. Очередь отложенных SHALL существовать только в памяти процесса и SHALL NOT
сохраняться между запусками. При освобождении запись SHALL перечитываться из меты и
применяться её текущее состояние; удаление SHALL выполняться только при отсутствии записи в
мете. Отложенные события SHALL NOT блокировать применение последующих событий и SHALL NOT
удерживать продвижение курсора.

#### Scenario: Busy-таймаут

- **WHEN** дескриптор не освобождён 60 секунд
- **THEN** событие снято, мутаций нет, Warn, счётчик

#### Scenario: Новое событие заменяет отложенное

- **WHEN** на пути с отложенным `FILE_DELETED` доставлен `FILE_CREATED`
- **THEN** в очереди отложенных одна запись для этого пути, пауза повтора — 1 секунда

#### Scenario: Перечитывание из меты

- **WHEN** отложенное по журналу `FILE_CREATED` освобождено
- **THEN** состояние взято из Lookup меты, а не из полей события

#### Scenario: Таймаут ожидания журнала

- **WHEN** операция журнала на пути держится 60 секунд
- **THEN** событие снято с отложения, мутаций нет, Warn, счётчик

#### Scenario: Нарастающая пауза

- **WHEN** отложенное событие шесть раз подряд откладывается снова
- **THEN** паузы между попытками равны 1, 2, 4, 8, 16, 32 секундам

#### Scenario: Очередь не переживает рестарт

- **WHEN** процесс остановлен с непустой очередью отложенных и запущен снова
- **THEN** очередь отложенных пуста; неприменённые события повторяются по сохранённому курсору

Verified-by: TestEventsBusyDeferralTimesOut [НОВЫЙ ТЕСТ], TestEventsDeferredCoalescesByPath [НОВЫЙ ТЕСТ], TestEventsDeferredRereadsFromMeta [НОВЫЙ ТЕСТ]
Verified-by: TestEventsDeferredBackoffAndDeadline [НОВЫЙ ТЕСТ, fix-cfapi-events-v02-semantics]

### Requirement: Инварианты применителя

Применитель SHALL соблюдать: plain-файл не перезаписывается и не удаляется; запись с
невыгруженными правками (вне in-sync) не перезаписывается и не удаляется — её правки
сохраняются конфликтной копией (требование «Конфликтные копии») либо запись остаётся на
месте; состояние pinned SHALL NOT препятствовать серверным изменениям: удаление, обновление
содержимого и перенос применяются к чистым pinned-записям наравне с прочими, а после
обновления содержимого pinned-запись SHALL оставаться pinned; in-sync не присваивается записи
с правками; при несовпадении inode решение принимает identity — перед разрушающей или
перемещающей мутацией inode события (если он ненулевой) SHALL совпадать с inode локальной
записи; используются только существующие примитивы (`createEntry`, `store.Update`,
`store.SetInSync`, `store.Revert`, `store.Hydrate`, `os.Remove`, `os.Rename`, операции
индекса, `markSelfEvent`, `markSelfRename`, чтение и запись обычного файла для конфликтной
копии, инвалидаторы `fs.FileSystem`); в журнал выгрузки не пишется ни одна операция; каждая
мутация предваряется `markSelfEvent`, а после её завершения окно супрессии SHALL
переводставляться; каждая разрушающая или замещающая локальный объект мутация применителя
SHALL объявлять запись реестра собственных мутаций до системного вызова (требование
«Self-Mutation Identity Registry» capability `domain-cfapi-provider`) и завершать её после
мутации в той же точке, где перевставляется окно супрессии; путь мутации SHALL записываться
в журнал касаний до начала мутации; перенос SHALL запоминать пару путей для опознания эха;
после применения вызываются `InvalidateEntry` и `InvalidateAttr`; при удалении файл удаляется
раньше записи индекса; путь события с компонентом `..` или выходящий за root игнорируется
со счётчиком; поле `xattrs` не применяется.

#### Scenario: Журнал выгрузки не затронут

- **WHEN** применены события всех семи типов по чистым записям
- **THEN** число операций журнала выгрузки не изменилось

#### Scenario: Супрессия самособытий

- **WHEN** применена любая мутация по пути P
- **THEN** `markSelfEvent` вызван для P до мутации; при живой записи реестра решение принимает реестр, окно — фолбэк

#### Scenario: Инвалидация кэшей

- **WHEN** применён `FILE_CREATED`
- **THEN** вызван `fs.InvalidateEntry` с родителем и именем события

#### Scenario: Путь за пределами root

- **WHEN** событие содержит `path = "/../x"`
- **THEN** мутаций нет, счётчик невалидных путей увеличен

#### Scenario: Сверка идентичности

- **WHEN** доставлены `FILE_DELETED`, `DIR_DELETED`, `FILE_RENAMED`, `DIR_MOVED` с ненулевым inode, отличным от inode локальной записи по пути
- **THEN** ни одна локальная запись не удалена и не перенесена, счётчик конфликтов увеличен на четыре

#### Scenario: Окно после мутации

- **WHEN** мутация применителя завершилась через 9 секунд после `markSelfEvent`
- **THEN** через 6 секунд после завершения мутации путь всё ещё подавлен, запись реестра завершена с фактическим исходом мутации

#### Scenario: Эхо собственных мутаций

- **WHEN** применитель удалил файл или каталог, перенёс файл или каталог, и фильтр доставил уведомления об этих операциях
- **THEN** в backend не ушло ни одного удаления или переименования, журнал операций пуст

#### Scenario: Pinned не блокирует

- **WHEN** доставлены удаление, запись и перенос чистых pinned-записей
- **THEN** все три события применены, ни одно не пропущено по признаку pinned

#### Scenario: Конфликтная копия вне очереди применителя

- **WHEN** применитель создал конфликтную копию правленной записи
- **THEN** применитель не ставил её в очередь выгрузки и не писал операций журнала; копия — обычный файл, подлежащий выгрузке существующим механизмом

#### Scenario: Mutation declares registry record before syscall

- **WHEN** применитель выполняет мутацию, удаляющую или замещающую локальный объект по пути P
- **THEN** запись реестра объявлена до системного вызова и завершена после него с фактическим исходом (идентичности удалённого и размещённого объекта)

Verified-by: TestEventsApplierNeverWritesUploadJournal [НОВЫЙ ТЕСТ], TestEventsMutationsSuppressSelfEvents [НОВЫЙ ТЕСТ], TestEventsCacheInvalidationAfterApply [НОВЫЙ ТЕСТ], TestEventsPathOutsideRootIgnored [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsIdentityMismatchSkips [fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsSuppressionRearmedAfterMutation [fix-cfapi-events-echo-identity]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsApplyFileDeletedPinnedRemoves [fix-cfapi-events-v02-semantics]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsMutationSettlesRegistryRecord [НОВЫЙ ТЕСТ]

### Requirement: Повторная синхронизация

Повторная синхронизация SHALL запускаться по причинам: курсор отсутствует на старте,
курсор отклонён, восстановление после `degraded` без курсора. Повторная синхронизация
SHALL выполнять: открыть стрим с пустым курсором, сохранить `WatchStarted.cursor` до
начала обхода, выполнить полный обход, затем перевести канал в `live`. Полный обход
SHALL выполняться не чаще одного раза в 10 минут на процесс, кроме первого при старте.
В состоянии `syncing` хвостовая подписка SHALL оставаться активной и события SHALL
применяться. До выполнения отложенного обхода состояние SHALL оставаться `syncing`.

#### Scenario: Курсор устарел

- **WHEN** `WatchCursorRejected` EXPIRED
- **THEN** открыт стрим с пустым курсором, его стартовый курсор сохранён, запущен полный обход, затем состояние `live`

#### Scenario: Лимит частоты

- **WHEN** полный обход завершился 9 минут назад и запрошен новый
- **THEN** обход запущен через 1 минуту

#### Scenario: Отложенный обход не останавливает доставку

- **WHEN** состояние `syncing` и обход отложен
- **THEN** события применяются, состояние `syncing`

Verified-by: TestEventsResyncRateLimited [НОВЫЙ ТЕСТ], TestEventsSyncingAppliesWhileWalkPending [НОВЫЙ ТЕСТ]

### Requirement: Периодический reconciliation-walk

При включённой подписке полный обход SHALL запускаться через 24 часа после окончания
предыдущего полного обхода плюс джиттер от 0 до 30 минут, в любой день и час. Если обход
уже выполняется — повторно проверяться через 1 час. Периодический обход SHALL выполняться
тем же кодом, что и стартовый полный обход, и SHALL применять правило согласования
обхода с применителем capability `domain-cfapi-provider`.

#### Scenario: Планирование

- **WHEN** полный обход завершился в понедельник 20:00:00 UTC
- **THEN** следующий назначен на вторник 20:00:00–20:30:00 UTC

#### Scenario: Попадание в окно

- **WHEN** предыдущий обход завершился в четверг 09:30:00 UTC — момент, который прежде считался окном пик-часов
- **THEN** переноса нет: следующий назначен на пятницу 09:30:00–10:00:00 UTC

#### Scenario: Обход уже идёт

- **WHEN** сработал таймер и `RunWalk` вернул `ErrWalkRunning`
- **THEN** повторная проверка через 1 час, второй обход не запущен

Verified-by: TestEventsReconcileScheduledEvery24h [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_walk_test.go::TestEventsWalkNotDeferredByFormerPeakWindow [ЗАМЕНЯЕТ TestEventsReconcileDeferredByPeakHours, fix-cfapi-events-v02-semantics]

### Requirement: Смена поколения полномочий

При уведомлении от клиента меты о смене поколения полномочий подписчик SHALL отменить
текущий стрим, открыть новый с применённым курсором без задержки backoff и
запланировать полный обход с причиной `authz` с учётом лимита 10 минут. Стрим,
завершённый с `PermissionDenied`, SHALL переводить канал в `degraded` с причиной
`permission`.

#### Scenario: Переустановка подписки

- **WHEN** колбэк смены поколения вызван при открытом стриме
- **THEN** старый стрим отменён, новый открыт с применённым курсором, без задержки backoff, запланирован полный обход с причиной `authz`

#### Scenario: Право отозвано

- **WHEN** стрим завершён с `PermissionDenied` «events: permission revoked»
- **THEN** состояние `degraded` с причиной `permission`

Verified-by: TestAuthzGenerationChangeInvokesHook [НОВЫЙ ТЕСТ, pkg/meta], TestEventsAuthzGenerationChangeResubscribes [НОВЫЙ ТЕСТ]

### Requirement: Режим без записи

При запуске serve с `--read-only` применитель SHALL применять события по общим
правилам этого capability. Применитель SHALL ставить операции в очередь выгрузки в
нуле случаев в любом режиме.

#### Scenario: Удалённое изменение в read-only

- **WHEN** serve запущен с `--read-only` и `--events-subscription`, доставлен `FILE_DELETED` для чистого плейсхолдера
- **THEN** плейсхолдер удалён, очередь выгрузки не изменилась

Verified-by: TestEventsReadOnlyAppliesRemoteChanges [НОВЫЙ ТЕСТ]

### Requirement: Завершение работы

При отмене ctx serve подписчик SHALL остановить читатель стрима, завершить применяемую
мутацию в течение 5 секунд, сохранить применённый курсор и записать строку
`[events] state=stopped reason=shutdown`; только после этого SHALL вызываться
`provider.Stop()`.

#### Scenario: Курсор сохранён при завершении

- **WHEN** применён батч и сразу отменён ctx serve
- **THEN** `events.cursor` содержит курсор этого батча, временный файл отсутствует

Verified-by: TestEventsShutdownFlushesCursor [НОВЫЙ ТЕСТ]

### Requirement: Метрики и гигиена журналов

Подписчик SHALL регистрировать в переданном реестре метрики с именами
`cfapi_events_state`, `cfapi_events_frames_total`, `cfapi_events_reconnects_total`,
`cfapi_events_applied_total`, `cfapi_events_deferred`, `cfapi_events_buffered_events`,
`cfapi_events_buffer_bytes`, `cfapi_events_cursor_saves_total`,
`cfapi_events_walks_total`, `cfapi_events_walk_skipped_touched_total`,
`cfapi_events_stale_listing_skipped_total`, `cfapi_events_apply_seconds`,
`cfapi_events_delivery_latency_seconds`; при `nil`-реестре регистрация SHALL быть
no-op. Метки и строки журнала SHALL не содержать путей файловой системы и секретов;
для корреляции SHALL использоваться inode и тип. Строка `[events] stats` SHALL
записываться раз в 10 минут при работе канала.

#### Scenario: Толерантная регистрация

- **WHEN** `InitEventsMetrics(nil)`
- **THEN** паники нет, метрики не регистрируются

#### Scenario: Журналы без путей и секретов

- **WHEN** применены события с путями и проиграны все ошибки
- **THEN** строки канала не содержат абсолютных путей, содержимого конфигурационных файлов и значений токенов

Verified-by: TestEventsMetricsTolerantRegistration [НОВЫЙ ТЕСТ], TestEventsLogLinesHaveNoFatalAndNoPaths [НОВЫЙ ТЕСТ]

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

### Requirement: Конфликтные копии

Когда событие требует заменить или удалить own-плейсхолдер с невыгруженными правками (вне in-sync), применитель SHALL сначала создать конфликтную копию: содержимое правленной записи SHALL переноситься под новым именем того же каталога — `<имя без расширения> (conflict YYYY-MM-DD HH-MM)<расширение>`, где дата и время — локальное время модификации правленной записи. При занятом таком имени SHALL использоваться ближайший свободный суффикс ` (2)`, ` (3)` и далее перед расширением. Конфликтная копия SHALL быть обычным файлом (не плейсхолдером) с тем же содержимым: её выгрузка выполняется существующим механизмом выгрузки, применитель SHALL NOT ставить её в очередь выгрузки и SHALL NOT писать для неё операции журнала. После создания копии исходная запись SHALL заменяться состоянием события. При невозможности создать копию событие SHALL пропускаться со skip, Warn и счётчиком, правленная запись SHALL оставаться без изменений.

#### Scenario: Имя конфликтной копии

- **WHEN** правленная запись `doc.txt` имеет локальное время модификации 2026-12-07 11:30
- **THEN** копия названа `doc (conflict 2026-12-07 11-30).txt` в том же каталоге

#### Scenario: Занятое имя

- **WHEN** имя `doc (conflict 2026-12-07 11-30).txt` уже занято
- **THEN** копия названа `doc (conflict 2026-12-07 11-30) (2).txt`

#### Scenario: Копия — обычный файл

- **WHEN** конфликтная копия создана
- **THEN** по её пути находится обычный файл с содержимым правленной записи, у исходного имени — запись состояния события

#### Scenario: Отказ создания копии

- **WHEN** конфликтную копию создать не удалось
- **THEN** событие пропущено со skip и Warn, правленная запись не изменена

#### Scenario: Конфликтная копия в read-only

- **WHEN** serve запущен с `--read-only` и событие требует заменить правленную запись
- **THEN** конфликтная копия создана локально, очередь выгрузки не изменилась

Verified-by: pkg/cfprovider/events_conflict_test.go [НОВЫЙ ФАЙЛ]::TestConflictName [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_conflict_test.go [НОВЫЙ ФАЙЛ]::TestConflictNameCollision [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsApplyFileWrittenDirtyConflictCopy [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsApplyConflictCopyFailureKeepsLocal [НОВЫЙ ТЕСТ]
