## ADDED Requirements

### Requirement: Явная гидратация pinned-плейсхолдеров движком

Движок SHALL получать контент для собственных потоков гидрации (pin-гидрация,
revalidate-гидрация) явным вызовом платформы `CfHydratePlaceholder` на диапазон
`[0, размер плейсхолдера)` вместо чтения дегидрированного контента через sync root
path.

#### Scenario: Pinned dehydrated файл
- **WHEN** поток гидрации обрабатывает плейсхолдер с дегидрированными диапазонами
- **THEN** движок выпускает `CfHydratePlaceholder`-вызовы, покрывающие `[0, placeholderSize)`, до любого чтения контента через sync root path
- **AND** каждый FETCH_DATA, порождённый этими вызовами, обслуживается общим fetch-пулом
- **Verified-by**: pkg/cfprovider/hydrate_explicit_test.go::TestHydrateExplicitBeforeRead [НОВЫЙ ТЕСТ]

#### Scenario: Отказ явной гидратации
- **WHEN** любой `CfHydratePlaceholder`-вызов потока гидрации завершился ошибкой
- **THEN** поток возвращает ошибку и не читает контент плейсхолдера через sync root path
- **Verified-by**: pkg/cfprovider/hydrate_explicit_test.go::TestHydrateFailureSkipsRead [НОВЫЙ ТЕСТ]

#### Scenario: Уже полностью гидратированный плейсхолдер
- **WHEN** поток гидрации обрабатывает полностью гидратированный плейсхолдер
- **THEN** поток завершается без FETCH_DATA-джобов
- **Verified-by**: pkg/cfprovider/hydrate_explicit_test.go::TestHydrateExplicitAlreadyHydrated [НОВЫЙ ТЕСТ]

### Requirement: Явная гидратация веером по смежным поддиапазонам

Движок SHALL разбивать гидратируемый диапазон не более чем на F смежных
поддиапазонов, гидратируемых параллельно, где F = max(1, workers/2). Длины
поддиапазонов SHALL отличаться не более чем на 1 байт, их объединение SHALL точно
равняться гидратируемому диапазону.

#### Scenario: Крупный файл
- **WHEN** placeholderSize > W и F >= 2
- **THEN** F поддиапазонов гидратируется параллельными `CfHydratePlaceholder`-вызовами
- **Verified-by**: pkg/cfprovider/hydrate_explicit_test.go::TestHydrationRangeSplit [НОВЫЙ ТЕСТ]

#### Scenario: Малый файл
- **WHEN** placeholderSize <= W
- **THEN** единственный `CfHydratePlaceholder`-вызов покрывает `[0, placeholderSize)`
- **Verified-by**: pkg/cfprovider/hydrate_explicit_test.go::TestHydrationRangeSplitSmall [НОВЫЙ ТЕСТ]

### Requirement: Расширение мелких FETCH-джобов сессии явной гидратации

Когда FETCH_DATA приходит для файла с активной сессией явной гидратации, запрошенный
Length < W и Offset + Length < конец сессии, движок SHALL отвечать `CfExecute` типа
`CF_OPERATION_TYPE_RESTART_HYDRATION` (Flags = None, FsMetadata/FileIdentity — как в
ответе, БЕЗ TransferData-данных в этом вызове), сигнализируя платформе перезапуск
гидрации файла; размер повторных запросов определяет платформа (в SDK 26100 параметры
RestartHydration не несут MinimumOffset/MinimumLength). Guard'ы — в сценариях.

#### Scenario: Мелкий fetch в сессии
- **WHEN** сессия покрывает [0, 216 МиБ) и FETCH_DATA пришёл с Offset 0, Length 4096
- **THEN** RESTART_HYDRATION выпущен (Flags=None, без TransferData-данных); платформа пере-запрашивает гидрацию файла своими порциями
- **Verified-by**: pkg/cfprovider/fetch_widen_test.go::TestFetchWideningDecision [НОВЫЙ ТЕСТ]

#### Scenario: Хвост сессии
- **WHEN** Offset + Length >= конец сессии
- **THEN** fetch обслуживается без RESTART_HYDRATION
- **Verified-by**: pkg/cfprovider/fetch_widen_test.go::TestFetchWideningTailAndLarge [НОВЫЙ ТЕСТ]

#### Scenario: Уже крупный fetch
- **WHEN** Length >= W
- **THEN** fetch обслуживается без RESTART_HYDRATION
- **Verified-by**: pkg/cfprovider/fetch_widen_test.go::TestFetchWideningTailAndLarge [НОВЫЙ ТЕСТ]

#### Scenario: Нет сессии
- **WHEN** у файла нет активной сессии явной гидратации
- **THEN** fetch обслуживается неизменным путём
- **Verified-by**: pkg/cfprovider/fetch_widen_test.go::TestFetchWideningDecision [НОВЫЙ ТЕСТ]

#### Scenario: Один restart на offset
- **WHEN** RESTART_HYDRATION уже выпущен для offset и следующий fetch пришёл на тот же offset
- **THEN** fetch обслуживается без повторного RESTART_HYDRATION
- **Verified-by**: pkg/cfprovider/fetch_widen_test.go::TestFetchWideningOnePerOffset [НОВЫЙ ТЕСТ]

#### Scenario: Неэффективный restart
- **WHEN** fetch повторно пришёл на расширённый offset с Length < W/2
- **THEN** расширение отключается до конца сессии
- **Verified-by**: pkg/cfprovider/fetch_widen_test.go::TestFetchWideningIneffectiveGuard [НОВЫЙ ТЕСТ]

#### Scenario: Бюджет restart'ов исчерпан
- **WHEN** сессия выпустила более 2 × ceil(диапазон / W) + 8 RESTART_HYDRATION
- **THEN** расширение отключается до конца сессии
- **Verified-by**: pkg/cfprovider/fetch_widen_test.go::TestFetchWideningBudget [НОВЫЙ ТЕСТ]

### Requirement: Порционная доставка сессионных джобов крупнее порции

Когда джоба активной сессии явной гидратации имеет Length > P, движок SHALL доставлять
её последовательными `CfExecute` вызовами типа `CF_OPERATION_TYPE_TRANSFER_DATA`,
каждый не более P байт, покрывая диапазон джобы без пропусков и перекрытий. Память,
удерживаемая одной джобой, SHALL NOT превышать P плюс один backend-буфер чтения.
Джобы вне активных сессий явной гидратации — монолит (поведение прежнее).

#### Scenario: Джоба 32 МиБ
- **WHEN** сессионная джоба покрывает 32 МиБ и P = 8 МиБ
- **THEN** четыре TRANSFER_DATA вызова с длинами 8, 8, 8, 8 МиБ на смежных offset
- **Verified-by**: pkg/cfprovider/fetch_diagnostics_test.go::TestSessionDeliveryPortions [НОВЫЙ ТЕСТ]

#### Scenario: Малая сессионная джоба
- **WHEN** сессионная джоба имеет Length <= P
- **THEN** она доставляется одним TRANSFER_DATA вызовом
- **Verified-by**: pkg/cfprovider/fetch_diagnostics_test.go::TestSessionDeliverySmallJobMonolith [НОВЫЙ ТЕСТ]

#### Scenario: Foreign джоба
- **WHEN** джоба не принадлежит активной сессии явной гидратации
- **THEN** доставка неизменна (монолит)
- **Verified-by**: pkg/cfprovider/fetch_diagnostics_test.go::TestSessionDeliveryForeignUnchanged [НОВЫЙ ТЕСТ]

#### Scenario: Отмена между порциями
- **WHEN** джоба отменена (CANCEL_FETCH_DATA) между порциями
- **THEN** дальнейшие TRANSFER_DATA вызовы для джобы не выпускаются
- **Verified-by**: pkg/cfprovider/fetch_diagnostics_test.go::TestSessionDeliveryCancel [НОВЫЙ ТЕСТ]

#### Scenario: Короткое чтение backend
- **WHEN** backend вернул меньше байт, чем диапазон джобы
- **THEN** джоба завершается ошибкой и ни один TRANSFER_DATA не несёт байты за пределами доступных данных
- **Verified-by**: pkg/cfprovider/fetch_diagnostics_test.go::TestSessionDeliveryShortRead [НОВЫЙ ТЕСТ]

### Requirement: Блокировка неявной само-гидрации управляется конфигурацией

`CfConnectSyncProvider` SHALL получать флаг `BlockSelfImplicitHydration`
(consts.go:139, 0x8) тогда и только тогда, когда CLI-флаг serve
`--block-self-implicit-hydration` установлен. Значение по умолчанию SHALL быть
false (без флага — текущее поведение).

#### Scenario: Флаг выключен
- **WHEN** serve запущен без `--block-self-implicit-hydration`
- **THEN** connect-флаги не содержат `BlockSelfImplicitHydration`
- **Verified-by**: pkg/cfprovider/provider_connect_test.go::TestConnectFlagBlockSelfImplicit [НОВЫЙ ТЕСТ]

#### Scenario: Флаг включён
- **WHEN** serve запущен с `--block-self-implicit-hydration`
- **THEN** connect-флаги содержат `BlockSelfImplicitHydration`
- **Verified-by**: pkg/cfprovider/provider_connect_test.go::TestConnectFlagBlockSelfImplicit [НОВЫЙ ТЕСТ]

### Requirement: Итоговый лог-поток явной гидратации

Движок SHALL эмитить одну summary-запись на поток явной гидратации: путь, размер,
число поддиапазонов, длительность, число обслуженных джобов, число RESTART_HYDRATION,
флаг отключения расширения, результат (успех/ошибка).

#### Scenario: Завершённый поток
- **WHEN** поток явной гидратации завершился успехом или ошибкой
- **THEN** ровно одна summary-запись с перечисленными полями залогирована
- **Verified-by**: pkg/cfprovider/hydrate_explicit_test.go::TestHydrationSummaryLog [НОВЫЙ ТЕСТ]

### Requirement: Явная гидратация безопасна при истории AV cldapi

Механизм SHALL выставляться только после стенд-пробы T2 (явная гидратация
дегидратированного pinned mov на живом cldflt без AV/краха процесса); вызов
`CfHydratePlaceholder` SHALL выполняться с handle от `CfOpenFileWithOplock`
(не от произвольного CreateFile), вне FETCH-колбэк-потоков, с фиксированием
AV-профилики спайка 5.2(3) в design. При воспроизведении AV на T2 механизм
отключается и выполняется план B (запись + ACK_DATA внутри pending fetch).

#### Scenario: Стенд-проба перед включением
- **WHEN** T2 (проба явной гидратации на живом cldflt) выполняется на стенде
- **THEN** отсутствие AV/краха процесса в течение пробы зафиксировано в протоколе до включения механизма в основной путь
- **Verified-by**: openspec/changes/add-explicit-self-hydration/tasks.md::T2 [СТЕНД-ГЕЙТ]

## MODIFIED Requirements

### Requirement: Гидратация по требованию

По запросу FETCH_DATA провайдер SHALL читать данные через `pkg/fs` и передавать
их одним вызовом `CfExecute(TRANSFER_DATA)` в страница-выровненном буфере.
Каждое задание SHALL завершаться ровно одним `CfExecute`. Монолитный ответ —
для джоб ВНЕ активных сессий явной гидратации (foreign и малые — поведение
прежнее); джобы активной сессии явной гидратации SHALL обслуживаться по
ADDED-требованиям этого change: RESTART_HYDRATION (мелкий fetch) и порционная
доставка ≤ P (крупная джоба).

#### Scenario: Содержимое совпадает с backend
- **WHEN** вычисляется `sha256sum` файла размером не менее 1 GiB в sync root
- **THEN** результат совпадает с `juicefs clouddrive hash <путь>`

#### Scenario: Частичная гидратация
- **WHEN** читаются первые 4 MiB файла размером не менее 1 GiB
- **THEN** свободное место тома уменьшается менее чем на четверть логического размера файла

#### Scenario: Ровно один ответ на задание
- **WHEN** в тесте задание ВНЕ активных сессий явной гидратации проходит любые ветви завершения
- **THEN** `CfExecute` вызван для задания ровно один раз

#### Scenario: Сессионная джоба — исключение из монолита
- **WHEN** мелкий FETCH_DATA или джоба крупнее P приходит для файла с активной сессией явной гидратации
- **THEN** ответ формируется по ADDED-требованиям «Расширение мелких FETCH-джобов сессии явной гидратации» и «Порционная доставка сессионных джобов крупнее порции» (финальный ответ прерванной порционной доставки покрывает только остаток)
