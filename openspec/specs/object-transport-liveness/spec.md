# object-transport-liveness Specification

## Purpose

Живость общего HTTP-транспорта к объектному хранилищу: ограниченный срок жизни
соединений, TCP keep-alive и повторение запроса на истёкшем соединении, чтобы
выгрузка и гидратация данных не застревали на деградировавшем соединении.

## Requirements

### Requirement: Object transport connection lifetime

Каждое соединение с объектным хранилищем, установленное общим HTTP-транспортом,
SHALL иметь срок жизни 5 минут с момента установки при адресации именем хоста и
IP-литералом. Первый Read или Write после истечения срока SHALL закрыть соединение
ровно одним Close. До истечения срока соединение SHALL быть прозрачным для
вызывающего кода; ошибка установки соединения SHALL возвращаться без изменений.

#### Scenario: Прозрачность до истечения срока
- **WHEN** соединение установлено, срок жизни не истёк, через него выполняются запись и чтение
- **THEN** данные проходят в исходном виде, соединение не закрывается
- **Verified-by**: pkg/object/restful_test.go::TestLifetimeConnTransparentBeforeDeadline [НОВЫЙ ТЕСТ]

#### Scenario: Чтение после истечения срока
- **WHEN** срок жизни соединения истёк и выполняется чтение
- **THEN** чтение возвращает ошибку, соединение закрыто
- **Verified-by**: pkg/object/restful_test.go::TestLifetimeConnReadAfterDeadlineClosesConn [НОВЫЙ ТЕСТ]

#### Scenario: Запись после истечения срока
- **WHEN** срок жизни соединения истёк и выполняется запись
- **THEN** запись возвращает ошибку, соединение закрыто
- **Verified-by**: pkg/object/restful_test.go::TestLifetimeConnWriteAfterDeadlineClosesConn [НОВЫЙ ТЕСТ]

#### Scenario: Ровно одно закрытие
- **WHEN** после истечения срока чтение и запись вызываются повторно, в том числе параллельно
- **THEN** соединение закрывается ровно один раз
- **Verified-by**: pkg/object/restful_test.go::TestLifetimeConnClosesUnderlyingConnExactlyOnce [НОВЫЙ ТЕСТ]

#### Scenario: Адресация именем хоста и IP-литералом
- **WHEN** соединение устанавливается по имени хоста и отдельно по IP-литералу
- **THEN** каждое установленное соединение получает срок жизни 5 минут
- **Verified-by**: pkg/object/restful_test.go::TestDialContextWrapsEveryConnWithLifetime [НОВЫЙ ТЕСТ]

#### Scenario: Ошибка установки соединения
- **WHEN** соединение установить не удалось
- **THEN** вызывающий код получает ошибку установки, соединение не создаётся
- **Verified-by**: pkg/object/restful_test.go::TestDialContextDialErrorPassesThrough [НОВЫЙ ТЕСТ]

### Requirement: Connection lifetime covers data request budget

Срок жизни соединения SHALL вмещать не менее четырёх бюджетов одиночного запроса
данных (`GetTimeout`, `PutTimeout`) при конфигурации по умолчанию. Запрос, начатый
на истёкшем свободном соединении, SHALL выполняться на новом соединении; повторяемый
запрос SHALL завершаться успешно.

#### Scenario: Бюджеты по умолчанию укладываются в срок жизни
- **WHEN** хранилище чанков построено с таймаутами запросов по умолчанию, а также с конфигурацией клиентского движка
- **THEN** срок жизни соединения не меньше четырёх таймаутов чтения и четырёх таймаутов записи
- **Verified-by**: pkg/chunk/cached_store_test.go::TestRequestTimeoutsFitObjectConnMaxLifetime [НОВЫЙ ТЕСТ]; cmd/object_test.go::TestDefaultChunkConfFitsObjectConnMaxLifetime [НОВЫЙ ТЕСТ]

#### Scenario: Повторяемый запрос на истёкшем свободном соединении
- **WHEN** соединение истекло, находясь в пуле свободных, и на нём начинается запрос без тела (GET, HEAD или DELETE)
- **THEN** запрос выполняется на новом соединении и завершается с кодом 200
- **Verified-by**: pkg/object/restful_test.go::TestClientRequestSurvivesExpiredIdleConn [НОВЫЙ ТЕСТ]

### Requirement: TCP keep-alive on object transport connections

Соединения с объектным хранилищем SHALL устанавливаться с включёнными TCP keep-alive
пробами. Период проб SHALL равняться 15 секундам — стандартному периоду
`net.Dialer`, — и SHALL NOT превышать его. Таймаут установки соединения SHALL
составлять 10 секунд.

#### Scenario: Период keep-alive проб
- **WHEN** строится диалер общего HTTP-транспорта
- **THEN** период keep-alive проб равен 15 секундам и не превышает стандартный период `net.Dialer`, таймаут установки — 10 секундам
- **Verified-by**: pkg/object/restful_test.go::TestNewDialerEnablesTCPKeepAlive [НОВЫЙ ТЕСТ]
