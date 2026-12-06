## MODIFIED Requirements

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
