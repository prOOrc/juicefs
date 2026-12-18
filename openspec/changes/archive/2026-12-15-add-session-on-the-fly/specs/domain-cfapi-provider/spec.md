## ADDED Requirements

### Requirement: Session-on-the-fly for pinned self-fetch

Self-FETCH файла без активной сессии, чей локальный плейсхолдер запинен, SHALL
создавать сессию-НА-ЛЕТУ `[offset до границы W, S_p)` block=W=32 МиБ в общем
реестре и обслуживать джобу по общим правилам сессий. Pin-проверка SHALL
выполняться только при создании, до регистрации сессии; синхронные запросы
состояния на пути ответа SHALL NOT выполняться. Условия создания, снятие после
unpin, отказ проверки и дедупликация — в сценариях.

#### Scenario: Первый self-fetch запиненного файла
- **WHEN** self-FETCH (initiator=self) приходит для запиненного плейсхолдера без активной сессии, offset 0, Length 4096, S_p = 4 МиБ
- **THEN** создана сессия-на-лету [0, 4 МиБ) block=W с бюджетом 2×ceil(диапазон/W)+8, помеченная on-the-fly
- **AND** джоба отвечена RESTART_HYDRATION (Flags=None) без чтения backend и без TRANSFER_DATA
- **Verified-by**: pkg/cfprovider/fetch_onthefly_test.go::TestFetchOnTheFlyPinnedSelfRestart [НОВЫЙ ТЕСТ]

#### Scenario: Файл не запинен
- **WHEN** self-FETCH приходит для плейсхолдера с PinState ≠ PINNED без активной сессии
- **THEN** сессия не создаётся, джоба обслуживается монолитом (поведение прежнее)
- **Verified-by**: pkg/cfprovider/fetch_onthefly_test.go::TestFetchOnTheFlyNotPinnedAndForeign [НОВЫЙ ТЕСТ]

#### Scenario: Foreign-инициатор
- **WHEN** FETCH чужого подключения приходит для запиненного файла без активной сессии
- **THEN** сессия-на-лету не создаётся, джоба обслуживается монолитом
- **Verified-by**: pkg/cfprovider/fetch_onthefly_test.go::TestFetchOnTheFlyNotPinnedAndForeign [НОВЫЙ ТЕСТ]

#### Scenario: Guard'ы widening'а действуют
- **WHEN** повторный fetch сессии-на-лету приходит на уже расширенный offset с Length < W/2
- **THEN** второй RESTART_HYDRATION не выпускается (джоба — монолит), расширение отключается до конца сессии — fetch на другом offset не рестартует
- **Verified-by**: pkg/cfprovider/fetch_onthefly_test.go::TestFetchOnTheFlyGuards [НОВЫЙ ТЕСТ]

#### Scenario: Снятие сессии после unpin
- **WHEN** файл с сессией-на-лету распинен (PinState ≠ PINNED) и приходит следующая self-джоба файла
- **THEN** сессия снимается асинхронно после терминала этой джобы (синхронной перепроверки на пути ответа нет)
- **AND** следующая джоба файла не находит сессию, не создаёт новой и обслуживается монолитом без RESTART_HYDRATION
- **Verified-by**: pkg/cfprovider/fetch_onthefly_test.go::TestFetchOnTheFlyUnpinAsyncRemoval [НОВЫЙ ТЕСТ]

#### Scenario: Отказ STANDARD-запроса в проверке снятия
- **WHEN** асинхронный watcher получает отказ STANDARD-запроса состояния (ошибка — не определённый ответ)
- **THEN** сессия остаётся в реестре и сессионные джобы продолжают рестартовать (снятие — только по определённому не-Pinned или определённому «не плейсхолдер»)
- **Verified-by**: pkg/cfprovider/fetch_onthefly_test.go::TestFetchOnTheFlyWatchErrorKeepsSession [НОВЫЙ ТЕСТ]

#### Scenario: Гоночное двойное создание
- **WHEN** два self-FETCH одного файла приходят параллельно и оба не находят сессии на lookup
- **THEN** в реестре оказывается одна сессия, покрывающая оба offset (второй гонец получает существующую сессию)
- **Verified-by**: pkg/cfprovider/fetch_onthefly_test.go::TestFetchOnTheFlyCreationDedup [НОВЫЙ ТЕСТ]

#### Scenario: Нет синхронного запроса состояния на пути ответа
- **WHEN** сессионная джоба обслуживается (любой исход, включая RESTART)
- **THEN** число STANDARD-запросов состояния (StandardInfoOf) на пути ответа не растёт: на джобу приходится только асинхронная проверка watcher'а после терминала
- **Verified-by**: pkg/cfprovider/fetch_onthefly_test.go::TestFetchOnTheFlyPinnedSelfRestart [НОВЫЙ ТЕСТ]
