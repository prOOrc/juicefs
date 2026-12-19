## Purpose

Дельта к `domain-cfapi-provider`: расширение мелких FETCH-джоб ответом `RESTART_HYDRATION` (widening) применяется только к сессиям-на-лету; сессия явной гидратации, открытая потоком `osStore.Hydrate`, никогда не выпускает `RESTART_HYDRATION` и гасит widening перекрытых сессий-на-лету того же файла. Отказ платформы на `RESTART_HYDRATION` не оставляет задание без ответа: задание обслуживается данными общим путём, отказ учитывается одной Warn-записью `FETCH_RESTART_REJECTED`. Сводка `HYDRATE_SUMMARY` потока `osStore.Hydrate` несёт `restarts=0 widening=na`.

## MODIFIED Requirements

### Requirement: Расширение мелких FETCH-джобов сессии явной гидратации

Когда FETCH_DATA приходит для файла с активной сессией-на-лету, Length < W и
Offset + Length < конец сессии, движок SHALL отвечать `CfExecute` типа
`CF_OPERATION_TYPE_RESTART_HYDRATION` (Flags = None, FsMetadata/FileIdentity — как в
ответе, БЕЗ TransferData-данных в этом вызове); размер повторных запросов определяет
платформа. Для сессии потока `osStore.Hydrate` и перекрытой ею сессии-на-лету движок
SHALL NOT выпускать RESTART_HYDRATION при любом Length и Offset. Guard'ы — в сценариях.

#### Scenario: Мелкий fetch в сессии
- **WHEN** сессия-на-лету покрывает [0, 216 МиБ) и FETCH_DATA пришёл с Offset 0, Length 4096
- **THEN** RESTART_HYDRATION выпущен (Flags=None, без TransferData-данных); платформа пере-запрашивает гидратацию файла своими порциями
- **Verified-by**: pkg/cfprovider/fetch_widen_test.go::TestFetchWideningDecision [ИЗМЕНЁН ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_onthefly_test.go::TestFetchOnTheFlyPinnedSelfRestart

#### Scenario: Сессия явной гидратации движка
- **WHEN** сессия открыта потоком `osStore.Hydrate` на [0, 64 МиБ) и FETCH_DATA пришёл с Offset 11182080, Length 11182080 (Length < W, Offset + Length < конец сессии)
- **THEN** RESTART_HYDRATION не выпускается, джоба доставлена последовательными TRANSFER_DATA, покрывающими ровно запрошенный диапазон, терминальная запись `FETCH_JOB` — `phase=completed` с `hresult=0x0`
- **AND WHEN** сессия-на-лету того же файла перекрыта сессией потока `osStore.Hydrate` и FETCH_DATA пришёл внутри обеих сессий с Length < W
- **THEN** RESTART_HYDRATION не выпускается, джоба доставлена данными
- **Verified-by**: pkg/cfprovider/fetch_restart_rejected_test.go::TestFetchExplicitSessionSmallJobServedWithoutRestart [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_restart_rejected_test.go::TestHydrationSessionWideningOnlyOnTheFly [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_restart_rejected_test.go::TestFetchExplicitSessionDisablesOnTheFlyWidening [НОВЫЙ ТЕСТ]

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
