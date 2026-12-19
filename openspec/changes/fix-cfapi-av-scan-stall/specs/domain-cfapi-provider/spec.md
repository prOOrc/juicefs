# Spec Delta

## Purpose

Дельта к `domain-cfapi-provider`: защищённые хендлы `CfOpenFileWithOplock` закрываются `CfCloseHandle`; движок распознаёт AV-stall (real-time антивирус на sync root) и сообщает о нём в лог, маркером приложения и в `status`; фиксируется обязательное условие развёртывания — исключение sync root из real-time антивируса.

## MODIFIED Requirements

### Requirement: Примитив дегидратации перечитывает состояние на эксклюзивном хендле

Примитив SHALL открыть цель эксклюзивным oplock-хендлом и перечитать под ним до мутации InSyncState, ModifiedDataSize, PinState и FileIdentity; решающими SHALL быть значения этого чтения. Чтение — отдельным запросным хендлом; на хендле гейта только `CfSetPinState`, `CfUpdatePlaceholder` и `CfCloseHandle` (защищённый хендл закрывается только им). Открытие с ERROR_SHARING_VIOLATION или ERROR_CLOUD_FILE_IN_USE — до 10 раз с паузой 3 с, затем `busy`; иная ошибка — `open_failed`.

#### Scenario: Состояние изменилось после классификации

- **WHEN** при классификации по пути ModifiedDataSize был равен 0, а в чтении под oplock гейта он больше 0
- **THEN** примитив вернул отказ с кодом `not_synced`, мутации не вызывались

#### Scenario: Занятая цель

- **WHEN** все 10 попыток открытия цели `CfOpenFileWithOplock` (EXCLUSIVE|WRITE_ACCESS) вернули ERROR_SHARING_VIOLATION
- **THEN** примитив вернул отказ с кодом `busy`, мутации не вызывались

#### Scenario: Занятость снялась

- **WHEN** первые 9 попыток открытия вернули ERROR_SHARING_VIOLATION, десятая успешна
- **THEN** цель обработана, обновление выполнено ровно один раз

#### Scenario: Иная ошибка открытия

- **WHEN** первая попытка открытия вернула ошибку, отличную от ERROR_SHARING_VIOLATION и ERROR_CLOUD_FILE_IN_USE
- **THEN** примитив вернул отказ с кодом `open_failed`, повторных попыток и мутаций не было

#### Scenario: Состояние читается запросным хендлом

- **WHEN** гейт цели открыт и примитив читает состояние цели для гейтов
- **THEN** состояние прочитано `CfGetPlaceholderInfo` на запросном хендле (FILE_READ_ATTRIBUTES, полный совместный доступ), открытом по пути цели после открытия гейта и закрытом до первого мутирующего вызова; `CfGetPlaceholderInfo` на хендле гейта не вызывался
- **AND** для цели, не являющейся плейсхолдером, чтение возвращает ERROR_NOT_A_CLOUD_FILE, а не ошибку хендла гейта

#### Scenario: Закрытие гейта

- **WHEN** примитив завершил работу с открытым гейтом цели (любой исход)
- **THEN** хендл гейта закрыт вызовом `CfCloseHandle` ровно один раз
- **AND** `windows.CloseHandle` к значению, возвращённому `CfOpenFileWithOplock`, не вызывался

Verified-by: pkg/cfprovider/dehydrate_test.go::TestDehydrateGateRechecksState
Verified-by: pkg/cfprovider/dehydrate_test.go::TestDehydrateBusyBudget
Verified-by: pkg/cfapi/gate_test.go::TestIsSharingOrInUse
Verified-by: cmd/clouddrive_dehydrate_test.go::TestClouddriveDehydrateGateSnapshotUsesQueryHandle [follow-up-1 fix-cfapi-dehydrate-lazy-open]
Verified-by: cmd/clouddrive_dehydrate_test.go::TestClouddriveDehydrateGateClosedWithCfCloseHandle [НОВЫЙ ТЕСТ]

## ADDED Requirements

### Requirement: Защищённые хендлы освобождаются CfCloseHandle

Всякое значение, возвращённое `CfOpenFileWithOplock` (защищённый хендл), SHALL закрываться вызовом `CfCloseHandle` сразу после операции над ним — в гейте дегидратации, `SetInSyncStateByPath`, `SetPinStateByPath`, `HydrateRangeByPath` и гидратации диапазонов serve. Kernel `CloseHandle` к защищённому хендлу SHALL NOT применяться. Хендлы, открытые `CreateFile`, SHALL закрываться `CloseHandle`, как прежде.

#### Scenario: Закрытие по документации API

- **WHEN** выполнен `grep -n "CfOpenFileWithOplock(" -A 8 pkg/cfapi/operations.go pkg/cfapi/gate.go pkg/cfprovider/hydration.go cmd/clouddrive.go`
- **THEN** в каждом блоке значение хендла закрывается `CfCloseHandle` (гейт — через `cloudDriveCfCloseHandle` в `cmd/clouddrive.go`)

#### Scenario: Отказ закрытия гейта

- **WHEN** `CfCloseHandle` гейта дегидратации вернул ошибку после успешного обновления цели
- **THEN** исход цели не изменился, в логе одна Warn-запись с путём цели

#### Scenario: Обычные хендлы

- **WHEN** выполнены `PlaceholderStandardInfoByPath`, `ConvertToPlaceholderByPath`, `RevertPlaceholderByPath`
- **THEN** их хендлы `CreateFile` закрыты `windows.CloseHandle`

Verified-by: pkg/cfapi/cfapi_test.go::TestByPathPlainHandlesClosed [НОВЫЙ ТЕСТ]
Verified-by: cmd/clouddrive_dehydrate_test.go::TestClouddriveDehydrateGateClosedWithCfCloseHandle [НОВЫЙ ТЕСТ]

### Requirement: Детектор AV-stall распознаёт паттерн по данным фильтра

Движок SHALL считать событием AV-stall только пару джоб одного файла: FETCH_DATA с `RequiredOffset == 0` и `RequiredLength == FileSize` (размер не меньше AVScanMonolithFloor) от инициатора `foreign` или `unknown`, без флага explicit и вне сеанса явной гидратации, отвечена успешно; затем в течение AVScanPairWindow другая джоба того же файла отвергнута `CfExecute` с `0x8007018e` без предшествовавшего CANCEL_FETCH_DATA.

#### Scenario: Пара джоб одного файла

- **WHEN** монолитная джоба от инициатора `foreign` отвечена успешно, и через 2 минуты джоба того же `FileID` отвергнута `CfExecute` с `0x8007018e` без CANCEL_FETCH_DATA
- **THEN** зафиксировано одно событие AV-stall

#### Scenario: Только монолитная джоба

- **WHEN** монолитная джоба отвечена успешно, а отказов по файлу в окне не было
- **THEN** событий нет, время ответа запомнено по `FileID`

#### Scenario: Явная гидратация

- **WHEN** монолитная джоба несёт флаг explicit либо принадлежит сеансу явной гидратации
- **THEN** она не образует пары, событий нет

#### Scenario: Self-fetch

- **WHEN** монолитная джоба имеет инициатора `self`
- **THEN** она не образует пары, событий нет

#### Scenario: Отмена запросчиком

- **WHEN** джоба файла отвергнута `0x8007018e`, но до неё дошёл CANCEL_FETCH_DATA
- **THEN** события нет

#### Scenario: Монолит не отвечен

- **WHEN** сама монолитная джоба отменена сторожем и отвергнута `0x8007018e`
- **THEN** события нет

#### Scenario: Окно истекло

- **WHEN** между успешным ответом монолита и отказом прошло больше AVScanPairWindow
- **THEN** события нет

Verified-by: pkg/cfprovider/avstall_test.go::TestAVScanClassify [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/avstall_test.go::TestServeFetchJobNotifiesAVScan [НОВЫЙ ТЕСТ]

### Requirement: Запись FETCH_AV_STALL и дедупликация

На каждое событие детектор SHALL увеличивать счётчики `events` и `files`; Warn-запись `FETCH_AV_STALL` с `basis=`, `note=` и `remedy="real-time antivirus scan of the sync root: add a Defender exclusion for <корень>"` SHALL выводиться не чаще одного раза в AVScanWarnInterval (10 минут). Запись SHALL прямо указывать, что движок видит только диапазон запроса ядра, а whole-file запросы приходят и от memory-mapped секций.

#### Scenario: Первое событие

- **WHEN** зафиксировано первое с момента запуска serve событие AV-stall
- **THEN** выведена Warn-запись `FETCH_AV_STALL` с путём файла, размером, параметрами обеих джоб, `events=1 files=1` и текстом remedy с путём корня

#### Scenario: Повтор в пределах интервала

- **WHEN** второе событие зафиксировано через 1 минуту после Warn-записи
- **THEN** новых Warn-записей нет, счётчик `events` равен 2

#### Scenario: Интервал истек

- **WHEN** событие зафиксировано спустя 11 минут после прошлой Warn-записи
- **THEN** выведена новая Warn-запись с текущими счётчиками

Verified-by: pkg/cfprovider/avstall_test.go::TestAVScanStallTextGolden [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/avstall_test.go::TestAVScanEmissionDedup [НОВЫЙ ТЕСТ]

### Requirement: Маркер AV-stall для приложения

Одновременно с Warn-записью детектор SHALL выводить уровнем INFO строку `[progress] av-stall: events=<int> files=<int> last=<unix-секунды>` — одну строку, фиксированный порядок ключей, без путей и кавычек. В остальное время строка SHALL NOT выводиться. Обработка FETCH_DATA от детектора SHALL NOT меняться.

#### Scenario: Маркер

- **WHEN** зафиксировано событие и выводится Warn-запись
- **THEN** в выводе процесса появилась строка `[progress] av-stall: events=1 files=1 last=<unix-секунды события>` уровня INFO

#### Scenario: Тишина

- **WHEN** событий AV-stall нет или идёт интервал дедупликации
- **THEN** строк `[progress] av-stall:` в выводе нет

#### Scenario: Обработка FETCH_DATA не меняется

- **WHEN** детектор зафиксировал событие
- **THEN** статус ответа фильтра, данные и бюджеты FETCH_DATA те же, что без детектора

Verified-by: pkg/cfprovider/avstall_test.go::TestFormatAVScanMarkerGolden [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/avstall_test.go::TestAVScanEmissionDedup [НОВЫЙ ТЕСТ]

### Requirement: Состояние детектора AV-stall в status

Счетчики детектора с момента запуска serve SHALL сохраняться в файле `av-stall.txt` каталога состояния (JSON: `events`, `files`, `first`, `last`) при старте serve и на каждое событие. `clouddrive status` без аргументов SHALL печатать последней строкой `AV stall: <значение>`: `n/a` без каталога состояния, `none` без событий, `corrupt` при файле состояния, который не разобран (Warn с путём и причиной), иначе счётчики и время первого и последнего события.

#### Scenario: Нет файла состояния

- **WHEN** файла `av-stall.txt` в каталоге состояния нет либо `events` равен 0
- **THEN** `status` печатает `AV stall:   none`

#### Scenario: Есть события

- **WHEN** файл состояния содержит `events=3 files=2` и время первого и последнего события
- **THEN** `status` печатает `AV stall:   events=3 files=2 first=<RFC3339> last=<RFC3339>`

#### Scenario: Перезапуск serve

- **WHEN** serve запущен заново
- **THEN** файл состояния перезаписан нулевыми счётчиками

#### Scenario: Испорченный файл состояния

- **WHEN** файл `av-stall.txt` существует, но его содержимое не разбирается
- **THEN** `status` печатает `AV stall:   corrupt`; в логе serve Warn с путём файла и причиной

Verified-by: pkg/cfprovider/avstall_test.go::TestAVScanStateRoundTrip [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/avstall_test.go::TestAVScanStatusLine [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/avstall_test.go::TestAVScanStateResetOnStart [НОВЫЙ ТЕСТ]
Verified-by: cmd/clouddrive_status_test.go::TestClouddriveStatusAVStallLine [НОВЫЙ ТЕСТ]

### Requirement: Ленивая гидратация требует исключения sync root из real-time антивируса

Развёртывание на Windows с real-time антивирусом SHALL исключать путь sync root из сканирования при открытии: без исключения каждое открытие плейсхолдера с доступом к данным завершается таймаутом фильтра (~121 с), а дегидратация неэффективна. Модификатор `ALLOW_FULL_RESTART_HYDRATION` SHALL NOT считаться устраняющим stall; отключение `STREAMING_ALLOWED` отклонено — полная гидратация при первом открытии. Условие SHALL описываться в docs/en/deployment/agio-drive-antivirus-exclusion.md.

#### Scenario: Документация

- **WHEN** выполнен `grep -n "add a Defender exclusion" docs/en/deployment/agio-drive-antivirus-exclusion.md`
- **THEN** вывод непуст

#### Scenario: Стенд с исключением

- **WHEN** путь sync root добавлен в исключения Defender и чужой процесс открывает плейсхолдер с доступом к данным
- **THEN** открытие завершается не дольше 2 с, событий AV-stall нет

#### Scenario: Стенд без исключения

- **WHEN** исключение снято и чужой процесс открывает тот же плейсхолдер
- **THEN** открытие длится около 121 с, детектор зафиксировал событие AV-stall

#### Scenario: Модификаторы регистрации

- **WHEN** sync root зарегистрирован с модификатором `ALLOW_FULL_RESTART_HYDRATION` под активным антивирусом без исключения
- **THEN** stall сохраняется; запуск без `STREAMING_ALLOWED` полностью гидратирует файл при открытии
