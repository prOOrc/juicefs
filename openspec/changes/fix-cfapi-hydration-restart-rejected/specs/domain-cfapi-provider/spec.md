## Purpose

Дельта к `domain-cfapi-provider`: расширение мелких FETCH-джоб ответом `RESTART_HYDRATION` (widening) применяется только к сессиям-на-лету и только для неявных джоб; сессия явной гидратации, открытая потоком `osStore.Hydrate`, никогда не выпускает `RESTART_HYDRATION` и гасит widening перекрытых сессий-на-лету того же файла. Явная джоба (флаг ExplicitHydration колбэка) не создаёт сессию-на-лету и не обслуживается ею. Отказ платформы на `RESTART_HYDRATION` не оставляет задание без ответа: задание обслуживается данными общим путём, отказ учитывается одной Warn-записью `FETCH_RESTART_REJECTED`. Сводка `HYDRATE_SUMMARY` потока `osStore.Hydrate` несёт `restarts=0 widening=na`.

## MODIFIED Requirements

### Requirement: Расширение мелких FETCH-джобов сессии явной гидратации

Когда FETCH_DATA приходит для файла с активной сессией-на-лету, Length < W и
Offset + Length < конец сессии, движок SHALL отвечать `CfExecute` типа
`CF_OPERATION_TYPE_RESTART_HYDRATION` (Flags = None, без TransferData-данных);
размер повторных запросов определяет платформа. Явная джоба (флаг
ExplicitHydration колбэка) SHALL NOT получать RESTART_HYDRATION ни в одной
сессии. Сессия потока `osStore.Hydrate` и перекрытая ею сессия-на-лету SHALL NOT
выпускать RESTART_HYDRATION.

#### Scenario: Мелкий fetch в сессии
- **WHEN** сессия-на-лету покрывает [0, 216 МиБ) и FETCH_DATA пришёл с Offset 0, Length 4096
- **THEN** RESTART_HYDRATION выпущен (Flags=None, без TransferData-данных); платформа пере-запрашивает гидратацию файла своими порциями
- **Verified-by**: pkg/cfprovider/fetch_widen_test.go::TestFetchWideningDecision [ИЗМЕНЁН ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_onthefly_test.go::TestFetchOnTheFlyPinnedSelfRestart

#### Scenario: Сессия явной гидратации движка
- **WHEN** сессия открыта потоком `osStore.Hydrate` на [0, 64 МиБ) и FETCH_DATA пришёл с Offset 11182080, Length 11182080 (Length < W, Offset + Length < конец сессии)
- **THEN** RESTART_HYDRATION не выпускается, джоба доставлена последовательными TRANSFER_DATA, покрывающими ровно запрошенный диапазон, терминальная запись `FETCH_JOB` — `phase=completed` с `hresult=0x0`
- **AND WHEN** сессия-на-лету того же файла перекрыта сессией потока `osStore.Hydrate` и НЕявный FETCH_DATA пришёл внутри обеих сессий с Length < W
- **THEN** RESTART_HYDRATION не выпускается, джоба доставлена данными
- **AND WHEN** в том же состоянии явный FETCH_DATA пришёл внутри обеих сессий
- **THEN** джоба обслуживается сессией потока `osStore.Hydrate`: её счётчик джоб растёт, счётчик джоб и guard'ы сессии-на-лету не меняются, pin-наблюдатель сессии-на-лету не запускается
- **Verified-by**: pkg/cfprovider/fetch_restart_rejected_test.go::TestFetchExplicitSessionSmallJobServedWithoutRestart [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_restart_rejected_test.go::TestHydrationSessionWideningOnlyOnTheFly [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_restart_rejected_test.go::TestFetchExplicitSessionDisablesOnTheFlyWidening [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_restart_rejected_test.go::TestFetchExplicitJobMixedCountsOnExplicitSession [НОВЫЙ ТЕСТ]

#### Scenario: Явная джоба вне сессии явной гидратации
- **WHEN** явный FETCH_DATA (флаг ExplicitHydration, инициатор self) приходит без сессии потока `osStore.Hydrate`, плейсхолдер запинен, Offset 0, Length 8 МиБ
- **THEN** RESTART_HYDRATION не выпускается, сессия-на-лету не создаётся, синхронного запроса состояния на пути ответа нет, джоба доставлена одним TRANSFER_DATA ровно запрошенного диапазона, терминальная запись `FETCH_JOB` — `session=off explicit=1 phase=completed` с `hresult=0x0`
- **Verified-by**: pkg/cfprovider/fetch_restart_rejected_test.go::TestFetchExplicitJobDoesNotCreateOnTheFlySession [НОВЫЙ ТЕСТ]

#### Scenario: Явная джоба при живой сессии-на-лету
- **WHEN** сессия-на-лету файла активна, сессии потока `osStore.Hydrate` нет, и явный FETCH_DATA пришёл внутри неё с Length < W
- **THEN** RESTART_HYDRATION не выпускается, счётчик джоб и guard'ы сессии-на-лету не меняются, джоба доставлена данными, терминальная запись `FETCH_JOB` — `session=off explicit=1 phase=completed` с `hresult=0x0`
- **AND WHEN** затем НЕявный FETCH_DATA с Length < W пришёл внутри сессии-на-лету
- **THEN** RESTART_HYDRATION выпущен — widening сессии-на-лету для неявных джоб сохранён
- **Verified-by**: pkg/cfprovider/fetch_restart_rejected_test.go::TestFetchExplicitJobSkipsOnTheFlySession [НОВЫЙ ТЕСТ]

#### Scenario: Хвост сессии
- **WHEN** Offset + Length >= конец сессии
- **THEN** fetch обслуживается без RESTART_HYDRATION
- **Verified-by**: pkg/cfprovider/fetch_widen_test.go::TestFetchWideningTailAndLarge [ИЗМЕНЁН ТЕСТ]

#### Scenario: Уже крупный fetch
- **WHEN** Length >= W
- **THEN** fetch обслуживается без RESTART_HYDRATION
- **Verified-by**: pkg/cfprovider/fetch_widen_test.go::TestFetchWideningTailAndLarge [ИЗМЕНЁН ТЕСТ]

#### Scenario: Нет сессии
- **WHEN** у файла нет активной сессии
- **THEN** fetch обслуживается неизменным путём
- **Verified-by**: pkg/cfprovider/fetch_widen_test.go::TestFetchWideningDecision [ИЗМЕНЁН ТЕСТ]

#### Scenario: Один restart на offset
- **WHEN** RESTART_HYDRATION уже выпущен для offset и следующий fetch пришёл на тот же offset
- **THEN** fetch обслуживается без повторного RESTART_HYDRATION
- **Verified-by**: pkg/cfprovider/fetch_widen_test.go::TestFetchWideningOnePerOffset [ИЗМЕНЁН ТЕСТ]

#### Scenario: Неэффективный restart
- **WHEN** fetch повторно пришёл на расширённый offset с Length < W/2
- **THEN** расширение отключается до конца сессии
- **Verified-by**: pkg/cfprovider/fetch_widen_test.go::TestFetchWideningIneffectiveGuard [ИЗМЕНЁН ТЕСТ]

#### Scenario: Бюджет restart'ов исчерпан
- **WHEN** сессия выпустила более 2 × ceil(диапазон / W) + 8 RESTART_HYDRATION
- **THEN** расширение отключается до конца сессии
- **Verified-by**: pkg/cfprovider/fetch_widen_test.go::TestFetchWideningBudget [ИЗМЕНЁН ТЕСТ]

### Requirement: Итоговый лог-поток явной гидратации

Движок SHALL эмитить одну summary-запись на поток явной гидратации: путь, размер,
число поддиапазонов, длительность, число обслуженных джобов, число
RESTART_HYDRATION, состояние расширения, результат (успех/ошибка). Состояние
расширения потока `osStore.Hydrate` — `na` (расширение неприменимо), число
RESTART_HYDRATION такого потока — 0.

#### Scenario: Завершённый поток
- **WHEN** поток явной гидратации завершился успехом или ошибкой
- **THEN** ровно одна summary-запись с перечисленными полями залогирована, `restarts=0`, `widening=na`
- **Verified-by**: pkg/cfprovider/hydrate_explicit_test.go::TestHydrationSummaryLog [ИЗМЕНЁН ТЕСТ]

### Requirement: Session-on-the-fly for pinned self-fetch

Неявный self-FETCH файла без активной сессии, чей локальный плейсхолдер запинен,
SHALL создавать сессию-НА-ЛЕТУ `[offset до границы W, S_p)` block=W=32 МиБ в общем
реестре и обслуживать джобу по общим правилам сессий; явная джоба (флаг
ExplicitHydration колбэка) SHALL NOT создавать сессию-на-лету и SHALL NOT
обслуживаться ею. Pin-проверка SHALL выполняться только при создании, до
регистрации сессии; синхронные запросы состояния на пути ответа SHALL NOT
выполняться.

#### Scenario: Первый self-fetch запиненного файла
- **WHEN** self-FETCH (initiator=self) приходит для запиненного плейсхолдера без активной сессии, offset 0, Length 4096, S_p = 4 МиБ
- **THEN** создана сессия-на-лету [0, 4 МиБ) block=W с бюджетом 2×ceil(диапазон/W)+8, помеченная on-the-fly
- **AND** джоба отвечена RESTART_HYDRATION (Flags=None) без чтения backend и без TRANSFER_DATA
- **Verified-by**: pkg/cfprovider/fetch_onthefly_test.go::TestFetchOnTheFlyPinnedSelfRestart

#### Scenario: Явная джоба не создаёт сессию-на-лету
- **WHEN** явный FETCH_DATA (флаг ExplicitHydration, инициатор self) приходит для запиненного плейсхолдера без активной сессии
- **THEN** сессия-на-лету не создаётся, STANDARD-запроса состояния на пути ответа нет, pin-наблюдатель не заводится, джоба обслуживается монолитом без RESTART_HYDRATION
- **AND WHEN** сессия-на-лету файла уже активна
- **THEN** явная джоба обслуживается вне её
- **Verified-by**: pkg/cfprovider/fetch_restart_rejected_test.go::TestFetchExplicitJobDoesNotCreateOnTheFlySession [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_restart_rejected_test.go::TestFetchExplicitJobSkipsOnTheFlySession [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_restart_rejected_test.go::TestFetchSessionStateOfExplicitJob [НОВЫЙ ТЕСТ]

#### Scenario: Файл не запинен
- **WHEN** self-FETCH приходит для плейсхолдера с PinState ≠ PINNED без активной сессии
- **THEN** сессия не создаётся, джоба обслуживается монолитом (поведение прежнее)
- **Verified-by**: pkg/cfprovider/fetch_onthefly_test.go::TestFetchOnTheFlyNotPinnedAndForeign

#### Scenario: Foreign-инициатор
- **WHEN** FETCH чужого подключения приходит для запиненного файла без активной сессии
- **THEN** сессия-на-лету не создаётся, джоба обслуживается монолитом
- **Verified-by**: pkg/cfprovider/fetch_onthefly_test.go::TestFetchOnTheFlyNotPinnedAndForeign

#### Scenario: Guard'ы widening'а действуют
- **WHEN** повторный fetch сессии-на-лету приходит на уже расширенный offset с Length < W/2
- **THEN** второй RESTART_HYDRATION не выпускается (джоба — монолит), расширение отключается до конца сессии — fetch на другом offset не рестартует
- **Verified-by**: pkg/cfprovider/fetch_onthefly_test.go::TestFetchOnTheFlyGuards

#### Scenario: Снятие сессии после unpin
- **WHEN** файл с сессией-на-лету распинен (PinState ≠ PINNED) и приходит следующая self-джоба файла
- **THEN** сессия снимается асинхронно после терминала этой джобы (синхронной перепроверки на пути ответа нет)
- **AND** следующая джоба файла не находит сессию, не создаёт новой и обслуживается монолитом без RESTART_HYDRATION
- **Verified-by**: pkg/cfprovider/fetch_onthefly_test.go::TestFetchOnTheFlyUnpinAsyncRemoval

#### Scenario: Отказ STANDARD-запроса в проверке снятия
- **WHEN** асинхронный watcher получает отказ STANDARD-запроса состояния (ошибка — не определённый ответ)
- **THEN** сессия остаётся в реестре и сессионные джобы продолжают рестартовать (снятие — только по определённому не-Pinned или определённому «не плейсхолдер»)
- **Verified-by**: pkg/cfprovider/fetch_onthefly_test.go::TestFetchOnTheFlyWatchErrorKeepsSession

#### Scenario: Гоночное двойное создание
- **WHEN** два self-FETCH одного файла приходят параллельно и оба не находят сессии на lookup
- **THEN** в реестре оказывается одна сессия, покрывающая оба offset (второй гонец получает существующую сессию)
- **Verified-by**: pkg/cfprovider/fetch_onthefly_test.go::TestFetchOnTheFlyCreationDedup

#### Scenario: Нет синхронного запроса состояния на пути ответа
- **WHEN** сессионная джоба обслуживается (любой исход, включая RESTART)
- **THEN** число STANDARD-запросов состояния (StandardInfoOf) на пути ответа не растёт: на джобу приходится только асинхронная проверка watcher'а после терминала
- **Verified-by**: pkg/cfprovider/fetch_onthefly_test.go::TestFetchOnTheFlyPinnedSelfRestart

## ADDED Requirements

### Requirement: Отвергнутый RESTART_HYDRATION не оставляет джобу без ответа

Когда `CfExecute` типа `CF_OPERATION_TYPE_RESTART_HYDRATION` завершился ошибкой,
движок SHALL NOT оставлять задание без ответа: расширение сессии отключается до
её конца, часы прогресса задания взводятся заново, задание обслуживается общим
путём — ровно один TRANSFER_DATA на запрошенный диапазон либо код отказа. Отказ
фиксируется Warn-записью `FETCH_RESTART_REJECTED` и SHALL NOT учитываться
счётчиком неудачных гидратаций.

#### Scenario: Отказ рестарта в сессии-на-лету
- **WHEN** сессия-на-лету выпустила RESTART_HYDRATION и `CfExecute` вернул HRESULT 0x8007017c
- **THEN** Warn-запись `FETCH_RESTART_REJECTED` с `hresult=0x8007017c`; ровно один TRANSFER_DATA со статусом успеха на запрошенный диапазон с данными backend; терминальная запись `FETCH_JOB` — `phase=completed` с `hresult=0x0`, записи `phase=restarted` нет; счётчик неудачных гидратаций не вырос
- **Verified-by**: pkg/cfprovider/fetch_restart_rejected_test.go::TestFetchRestartRejectedServesData [НОВЫЙ ТЕСТ]

#### Scenario: Расширение отключено после отказа
- **WHEN** после отвергнутого RESTART_HYDRATION приходит fetch той же сессии на другом offset
- **THEN** RESTART_HYDRATION не выпускается, джоба доставлена данными
- **Verified-by**: pkg/cfprovider/fetch_restart_rejected_test.go::TestFetchRestartRejectedDisablesWideningAndKeepsServing [НОВЫЙ ТЕСТ]

#### Scenario: Часы взведены после отказа
- **WHEN** после отвергнутого RESTART_HYDRATION backend не отдаёт первый байт дольше предела first-byte
- **THEN** слот воркера освобождён, задание отвечает статусом отмены на запрошенный диапазон, терминальная запись — `phase=canceled cause=watchdog`
- **Verified-by**: pkg/cfprovider/fetch_restart_rejected_test.go::TestFetchRestartRejectedRearmsFirstByteClock [НОВЫЙ ТЕСТ]

#### Scenario: Удержание полос по финальному ответу
- **WHEN** при включённых полосах отвергнутый RESTART_HYDRATION завершился успешным TRANSFER_DATA
- **THEN** пауза файла не начинается
- **AND WHEN** тот же отказ завершился отвергнутым TRANSFER_DATA
- **THEN** пауза файла начинается, терминальная запись несёт `hresult` отказа
- **Verified-by**: pkg/cfprovider/fetch_restart_rejected_test.go::TestFetchRestartRejectedLaneOutcomeFollowsFinalAnswer [НОВЫЙ ТЕСТ]
