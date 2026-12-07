# domain-cfapi-events-consumer Specification

## Purpose

TBD - created by archiving change add-cfapi-events-consumer. Update Purpose after archive.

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
`heartbeat_interval_ms` из кадра задаёт интервал watchdog (значение 0 — 30000 мс).
`WatchCursorRejected` SHALL переводить канал в `syncing` с причиной `cursor-expired`
(EXPIRED) или `cursor-invalid` (INVALID) и инициировать повторную синхронизацию.
`WatchHeartbeat` и любой другой кадр SHALL обновлять время последнего кадра; курсор
кадра — сохраняемую позицию. `WatchEventBatch` SHALL ставиться в буфер; курсор батча —
позиция после последнего события батча.

#### Scenario: Сохранённый курсор подтверждён

- **WHEN** `events.cursor` содержит курсор K и сервер отвечает `WatchStarted`
- **THEN** запрос содержит `cursor = K` и `protocol_version = 1`, состояние `live`, полный обход не запускается

#### Scenario: Нет курсора — хвост

- **WHEN** `events.cursor` отсутствует
- **THEN** запрос содержит пустой `cursor`, `WatchStarted.cursor` сохраняется до начала обхода, состояние `syncing` до завершения обхода

#### Scenario: Курсор отклонён

- **WHEN** первый кадр — `WatchCursorRejected` с `EXPIRED`
- **THEN** состояние `syncing` с причиной `cursor-expired`, стрим закрывается, новый стрим открывается с пустым курсором

#### Scenario: Неподдерживаемая версия протокола

- **WHEN** `OpenWatchEvents` вернул `FailedPrecondition` с сообщением `events: unsupported protocol_version`
- **THEN** состояние `degraded` с причиной `protocol`, повторные попытки — не чаще одного раза в 60 секунд

Verified-by: TestOpenWatchEventsSendsProtocolVersionAndCursor [НОВЫЙ ТЕСТ, pkg/meta], TestEventsRunLiveSkipsHubWalk [НОВЫЙ ТЕСТ], TestEventsRunNoCursorRunsFullWalk [НОВЫЙ ТЕСТ], TestEventsCursorRejectedStartsTailSubscription [НОВЫЙ ТЕСТ], TestEventsProtocolRejectedDegrades [НОВЫЙ ТЕСТ]

### Requirement: Состояния канала и строки журнала

Канал SHALL иметь состояния `stopped`, `syncing`, `live`, `degraded`. Каждый переход
SHALL записываться одной строкой журнала формата
`[events] state=<state> reason=<reason>` без путей и без байтов курсора. Допустимые
`reason`: `live` — `cursor-accepted`, `walk-done`; `syncing` — `no-cursor`,
`cursor-expired`, `cursor-invalid`, `recovered`; `degraded` — `unimplemented`,
`protocol`, `permission`, `stream-timeout`; `stopped` — `shutdown`.

Переходы SHALL соответствовать таблице: `stopped→syncing` при старте `Run`;
`syncing→live` по `WatchStarted` с непустым сохранённым курсором или по завершении
полного обхода; `live→syncing` по `WatchCursorRejected`; `syncing|live→degraded` по
условиям требования «Деградация»; `degraded→live` по `WatchStarted` с подтверждённым
курсором; `degraded→syncing` по `WatchStarted` без курсора или с отклонённым
курсором; любой→`stopped` при отмене ctx serve.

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

Verified-by: TestEventsStateMachineTransitions [НОВЫЙ ТЕСТ], TestEventsDegradedNeverExitsProcess [НОВЫЙ ТЕСТ], TestEventsLogLinesHaveNoFatalAndNoPaths [НОВЫЙ ТЕСТ]

### Requirement: Курсор на диске

Курсор SHALL храниться в файле `events.cursor` в state-dir движка в формате JSON:
`{"protocol_version":1,"cursor":"<base64>","saved_at":"<RFC3339 UTC>"}`. Запись SHALL
быть атомарной: временный файл в том же каталоге, `Sync`, `Rename` поверх
`events.cursor`. Файл SHALL перезаписываться не чаще чем после 500 применённых
событий или одного раза в 5 секунд и только при изменении позиции; безусловно — после
`WatchStarted` и при завершении работы. SHALL сохраняться позиция последнего
применённого батча, а не последнего полученного. Файл отсутствующий, не разбираемый
как JSON, длиннее 4096 байт или с `protocol_version`, не равным 1, SHALL считаться
отсутствующим.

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

Verified-by: TestEventsCursorFileAtomic [НОВЫЙ ТЕСТ], TestEventsCursorFileThrottle [НОВЫЙ ТЕСТ], TestEventsCursorAppliedPosition [НОВЫЙ ТЕСТ], TestEventsCursorFileCorruptTreatedAsAbsent [НОВЫЙ ТЕСТ]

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
сработавшую проверку из списка: локальной записи с именем P нет или её inode отличен
от I — применить как `FILE_CREATED`; локальная запись — plain, foreign или unknown —
конфликт без мутаций, Warn, счётчик; запись pinned — skip, Warn, счётчик; запись вне
in-sync — skip, Warn, счётчик; есть операция журнала на P — отложить по правилу
журнала; size события равен size записи и расхождение mtime не превышает 2 секунд —
без действий; иначе — `markSelfEvent(lower(rel))`, затем
`store.Update(localPath, makeFsMetadata(entry), UpdateFlagVerifyInSync|UpdateFlagDehydrate)`,
затем `fsys.InvalidateAttr(I)`. Расхождение size при mtime в допуске и mtime события
старше локального SHALL считаться расхождением.

#### Scenario: Версия новее

- **WHEN** локальный own-плейсхолдер in-sync inode I имеет size S1, событие — size S2 и mtime новее более чем на 2 секунды
- **THEN** вызван `store.Update` с метаданными события и флагами `UpdateFlagVerifyInSync|UpdateFlagDehydrate` после `markSelfEvent`

#### Scenario: Без изменений

- **WHEN** size совпадает и расхождение mtime не превышает 2 секунд
- **THEN** мутаций нет

#### Scenario: Pinned

- **WHEN** запись pinned
- **THEN** мутаций нет, записан Warn, счётчик `pinned` увеличен

#### Scenario: Локальная правка в полёте

- **WHEN** на P есть операция журнала
- **THEN** событие отложено, после исчезновения операции запись перечитана из меты и применено её текущее состояние

#### Scenario: Записи нет

- **WHEN** локальной записи с именем P нет
- **THEN** создан плейсхолдер с identity inode I

#### Scenario: Загрузка со старым mtime

- **WHEN** mtime события старше локального более чем на 2 секунды, size различается, запись in-sync и без операций журнала
- **THEN** вызван `store.Update` с метаданными события

Verified-by: TestEventsApplyFileWrittenUpdatesPlaceholder [НОВЫЙ ТЕСТ], TestEventsApplyFileWrittenNotChangedNoop [НОВЫЙ ТЕСТ], TestEventsApplyFileWrittenPinnedSkip [НОВЫЙ ТЕСТ], TestEventsApplyFileWrittenJournalDefers [НОВЫЙ ТЕСТ], TestEventsApplyFileWrittenMissingAsCreated [НОВЫЙ ТЕСТ], TestEventsApplyFileWrittenOlderMtimeApplied [НОВЫЙ ТЕСТ]

### Requirement: Применение FILE_CREATED

Для события `FILE_CREATED` с путём P и inode I применитель SHALL выполнять первую
сработавшую проверку: записи с именем P нет — `markSelfEvent`, `createEntry` с
identity inode I и флагами MARK_IN_SYNC|DEHYDRATE, `InvalidateEntry(parent, name)`;
plain-файл — конфликт без мутаций; own-плейсхолдер с inode I — без действий;
own-плейсхолдер с другим inode, старый in-sync, не pinned, нет операций журнала на P —
identity-first замена: удалить старый файл, удалить его запись индекса, создать новый;
own-плейсхолдер с другим inode в остальных состояниях — конфликт; foreign или unknown
— конфликт; есть операция журнала на P — отложить до исчезновения операции, затем
перечитать запись из меты и применить её текущее состояние.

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

- **WHEN** по пути P own-плейсхолдер in-sync, не pinned, без операций журнала, inode отличен от I
- **THEN** на диске одна запись с identity inode I, запись индекса содержит inode I

#### Scenario: Другой inode, старый с правками

- **WHEN** по пути P own-плейсхолдер вне in-sync
- **THEN** мутаций нет, записан Warn

#### Scenario: Операция журнала на имя

- **WHEN** на P есть операция журнала
- **THEN** событие отложено; после завершения операции применено состояние записи из меты

Verified-by: TestEventsApplyFileCreatedCreatesPlaceholder [НОВЫЙ ТЕСТ], TestEventsApplyFileCreatedPlainConflictSkip [НОВЫЙ ТЕСТ], TestEventsApplyFileCreatedSameInodeNoop [НОВЫЙ ТЕСТ], TestEventsApplyFileCreatedIdentityFirstReplace [НОВЫЙ ТЕСТ], TestEventsApplyFileCreatedDirtyOldConflict [НОВЫЙ ТЕСТ], TestEventsApplyFileCreatedDeferredByJournal [НОВЫЙ ТЕСТ]

### Requirement: Применение FILE_DELETED

Для события `FILE_DELETED` с путём P применитель SHALL выполнять первую сработавшую
проверку: записи нет — без действий; own-плейсхолдер in-sync, не pinned, без операций
журнала — `markSelfEvent`, удалить файл, удалить запись индекса,
`InvalidateEntry(parent, name)`; есть правки, запись pinned, есть операция журнала,
plain или foreign — skip, Warn, счётчик; удаление вернуло ошибку класса busy —
отложить.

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

Verified-by: TestEventsApplyFileDeletedRemovesPlaceholder [НОВЫЙ ТЕСТ], TestEventsApplyFileDeletedDirtySkip [НОВЫЙ ТЕСТ], TestEventsApplyFileDeletedMissingNoop [НОВЫЙ ТЕСТ], TestEventsApplyFileDeletedBusyDefers [НОВЫЙ ТЕСТ]

### Requirement: Применение FILE_RENAMED

Для события `FILE_RENAMED` с путём N и `old_path` O применитель SHALL выполнять первую
сработавшую проверку: O пуст или записи по O нет — применить как `FILE_CREATED` с
путём N; имя N занято, есть операция журнала на O или N, запись по O pinned или вне
in-sync — skip, Warn, счётчик, запись остаётся на пути O; иначе — `markSelfEvent` для
O и N, `os.Rename` из O в N (identity записи сохраняется),
`indexAfterBackendRename(O, N)`, `InvalidateEntry` для старых родителя и имени и для
новых, `InvalidateAttr(inode)`; перенос вернул ошибку класса busy — отложить.

#### Scenario: Перенос с сохранением identity

- **WHEN** O — own-плейсхолдер in-sync, N свободно
- **THEN** файл находится по пути N с прежней identity, запись индекса перенесена на N, на O записи нет

#### Scenario: Старого нет

- **WHEN** записи по O нет
- **THEN** создан плейсхолдер по пути N с identity inode события

#### Scenario: Новое имя занято

- **WHEN** по пути N существует запись
- **THEN** мутаций нет, записан Warn, запись остаётся на пути O

Verified-by: TestEventsApplyFileRenamedPreservesIdentity [НОВЫЙ ТЕСТ], TestEventsApplyFileRenamedOldMissingCreatesNew [НОВЫЙ ТЕСТ], TestEventsApplyFileRenamedTargetBusyOrJournaledSkip [НОВЫЙ ТЕСТ]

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

Для события `DIR_DELETED` с путём P применитель SHALL: если P не существует — без
действий; если P пуст локально и нет операций журнала с путём под P — `markSelfEvent`,
удалить каталог, удалить запись индекса, `InvalidateEntry(parent, name)`; если P
непуст и каждая локальная запись в нём — own-плейсхолдер с отложенным удалением —
отложить; иначе — skip, Warn, счётчик.

#### Scenario: Пустой каталог

- **WHEN** P пуст и под P нет операций журнала
- **THEN** каталог удалён, запись индекса удалена

#### Scenario: Содержит локальное

- **WHEN** в P есть plain-файл
- **THEN** каталог не удалён, записан Warn

#### Scenario: Дети ждут закрытия

- **WHEN** в P один own-плейсхолдер с отложенным по busy удалением
- **THEN** событие отложено; после удаления ребёнка каталог удалён

Verified-by: TestEventsApplyDirDeletedRemovesEmptyDir [НОВЫЙ ТЕСТ], TestEventsApplyDirDeletedNonEmptySkip [НОВЫЙ ТЕСТ], TestEventsApplyDirDeletedDefersBehindBusyChildren [НОВЫЙ ТЕСТ]

### Requirement: Применение DIR_MOVED

Для события `DIR_MOVED` с путём N и `old_path` O применитель SHALL выполнять первую
сработавшую проверку: O пуст или записи по O нет — применить как `DIR_CREATED` с
путём N; O и N существуют локально — N считать авторитетным и удалить поддерево O,
если под O нет операций журнала, нет pinned записей и нет занятых дескрипторов, иначе
skip, Warn; O существует, N нет, под O есть операция журнала — skip, Warn, счётчик;
иначе — достроить отсутствующие родительские каталоги N, `markSelfEvent` для O и N,
`os.Rename` из O в N, `indexAfterBackendDirRename(O, N)`, `InvalidateEntry` для старых
и новых родителя и имени, `InvalidateAttr(inode)`; перенос вернул ошибку класса busy —
отложить.

#### Scenario: Перенос каталога

- **WHEN** O существует, N свободно, под O нет операций журнала
- **THEN** поддерево находится по пути N с прежними identity детей, записи индекса перенесены на префикс N, под O нет записей индекса

#### Scenario: Новое поддерево уже построено

- **WHEN** O и N существуют, под O нет операций журнала и pinned
- **THEN** поддерево O удалено, N не изменён

#### Scenario: Под старым есть журнал

- **WHEN** под O есть операция журнала
- **THEN** мутаций нет, записан Warn

#### Scenario: Дескрипторы заняты

- **WHEN** `os.Rename` вернул ошибку класса busy
- **THEN** событие отложено, при освобождении дескрипторов перенос выполнен

Verified-by: TestEventsApplyDirMovedRenamesTreeAndMigratesIndex [НОВЫЙ ТЕСТ], TestEventsApplyDirMovedNewExistsCleansOld [НОВЫЙ ТЕСТ], TestEventsApplyDirMovedJournaledSkip [НОВЫЙ ТЕСТ], TestEventsApplyDirMovedBusyDefers [НОВЫЙ ТЕСТ]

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
регистре; новое событие с тем же ключом SHALL заменять отложенное. Повторная проверка
SHALL выполняться раз в 2 секунды. Срок отложения SHALL составлять 60 секунд для
причины busy и 600 секунд для причины journal; по истечении срока событие SHALL
сниматься с отложения с Warn и счётчиком. При освобождении запись SHALL
перечитываться из меты и применяться её текущее состояние; удаление SHALL выполняться
только при отсутствии записи в мете. Отложенные события SHALL NOT блокировать
применение последующих событий и SHALL NOT удерживать продвижение курсора.

#### Scenario: Busy-таймаут

- **WHEN** дескриптор не освобождён 60 секунд
- **THEN** событие снято, мутаций нет, Warn, счётчик

#### Scenario: Новое событие заменяет отложенное

- **WHEN** на пути с отложенным `FILE_DELETED` доставлен `FILE_CREATED`
- **THEN** в очереди отложенных одна запись для этого пути

#### Scenario: Перечитывание из меты

- **WHEN** отложенное по журналу `FILE_CREATED` освобождено
- **THEN** состояние взято из Lookup меты, а не из полей события

Verified-by: TestEventsBusyDeferralTimesOut [НОВЫЙ ТЕСТ], TestEventsDeferredCoalescesByPath [НОВЫЙ ТЕСТ], TestEventsDeferredRereadsFromMeta [НОВЫЙ ТЕСТ]

### Requirement: Инварианты применителя

Применитель SHALL соблюдать: plain-файл не перезаписывается и не удаляется; запись
pinned не мутируется; in-sync не присваивается записи с правками; при несовпадении
inode решение принимает identity; используются только существующие примитивы
(`createEntry`, `store.Update`, `os.Remove`, `os.Rename`, операции индекса,
`markSelfEvent`, инвалидаторы `fs.FileSystem`); в журнал выгрузки не пишется ни одна
операция; каждая мутация предваряется `markSelfEvent`; после применения вызываются
`InvalidateEntry` и `InvalidateAttr`; при удалении файл удаляется раньше записи
индекса; путь события с компонентом `..` или выходящий за root игнорируется со
счётчиком; поле `xattrs` не применяется.

#### Scenario: Журнал выгрузки не затронут

- **WHEN** применены события всех семи типов
- **THEN** число операций журнала выгрузки не изменилось

#### Scenario: Супрессия самособытий

- **WHEN** применена любая мутация по пути P
- **THEN** `markSelfEvent` вызван для P до мутации

#### Scenario: Инвалидация кэшей

- **WHEN** применён `FILE_CREATED`
- **THEN** вызван `fs.InvalidateEntry` с родителем и именем события

#### Scenario: Путь за пределами root

- **WHEN** событие содержит `path = "/../x"`
- **THEN** мутаций нет, счётчик невалидных путей увеличен

Verified-by: TestEventsApplierNeverWritesUploadJournal [НОВЫЙ ТЕСТ], TestEventsMutationsSuppressSelfEvents [НОВЫЙ ТЕСТ], TestEventsCacheInvalidationAfterApply [НОВЫЙ ТЕСТ], TestEventsPathOutsideRootIgnored [НОВЫЙ ТЕСТ]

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

### Requirement: Окно пик-часов

Окно пик-часов SHALL определяться в UTC независимо от локальной зоны:
понедельник–пятница, с 06:00:00 по 09:59:59 UTC включительно. В окне автоматические
полные обходы, повторные синхронизации и запланированные обходы SHALL не запускаться;
запрошенный в окне обход SHALL переноситься на 10:00:00 UTC того же дня плюс джиттер
от 0 до 30 минут, а если этот момент не позже текущего времени — запускаться сразу с
учётом лимита 10 минут. Полный обход при старте процесса SHALL допускаться в окне.
Доставка и применение событий в окне SHALL не приостанавливаться.

#### Scenario: Внутри окна

- **WHEN** вторник 08:30:00 UTC и запрошена повторная синхронизация
- **THEN** обход запланирован на 10:00:00–10:30:00 UTC того же дня, состояние `syncing`, события применяются

#### Scenario: Вне окна

- **WHEN** суббота 08:30:00 UTC и запрошена повторная синхронизация
- **THEN** обход запущен сразу с учётом лимита 10 минут

#### Scenario: Старт в окне

- **WHEN** serve запущен в среду 07:00:00 UTC без курсора
- **THEN** полный обход запущен сразу

Verified-by: TestEventsPeakWindowUTC [НОВЫЙ ТЕСТ], TestEventsResyncDeferredByPeakHours [НОВЫЙ ТЕСТ], TestEventsStartupWalkAllowedInPeak [НОВЫЙ ТЕСТ]

### Requirement: Периодический reconciliation-walk

При включённой подписке полный обход SHALL запускаться через 24 часа после окончания
предыдущего полного обхода плюс джиттер от 0 до 30 минут. Если момент попадает в окно
пик-часов, обход SHALL переноситься на конец окна того же дня; если обход уже
выполняется — повторно проверяться через 1 час. Периодический обход SHALL выполняться
тем же кодом, что и стартовый полный обход, и SHALL применять правило согласования
обхода с применителем capability `domain-cfapi-provider`.

#### Scenario: Планирование

- **WHEN** полный обход завершился в понедельник 20:00:00 UTC
- **THEN** следующий назначен на вторник 20:00:00–20:30:00 UTC

#### Scenario: Попадание в окно

- **WHEN** предыдущий обход завершился в четверг 09:30:00 UTC
- **THEN** следующий назначен на пятницу 10:00:00–10:30:00 UTC

#### Scenario: Обход уже идёт

- **WHEN** сработал таймер и `RunWalk` вернул `ErrWalkRunning`
- **THEN** повторная проверка через 1 час, второй обход не запущен

Verified-by: TestEventsReconcileScheduledEvery24h [НОВЫЙ ТЕСТ], TestEventsReconcileDeferredByPeakHours [НОВЫЙ ТЕСТ]

### Requirement: Смена поколения полномочий

При уведомлении от клиента меты о смене поколения полномочий подписчик SHALL отменить
текущий стрим, открыть новый с применённым курсором без задержки backoff и
запланировать полный обход с причиной `authz` с учётом лимита 10 минут и окна
пик-часов. Стрим, завершённый с `PermissionDenied`, SHALL переводить канал в
`degraded` с причиной `permission`.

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
