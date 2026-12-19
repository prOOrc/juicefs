# Spec Delta

## Purpose

Дельта к `domain-cfapi-provider`: защищённые хендлы `CfOpenFileWithOplock` закрываются `CfCloseHandle`; движок распознаёт неудовлетворённое требование платформы «весь файл» по трём основам — пара джоб одного файла, отсутствие посадки данных после успешного ответа, неудачная гидратация требования движком, — паттерн AV-stall с известными источниками: открытие холодного файла на запись, создание секции после `FILE_FLAG_SEQUENTIAL_SCAN`, real-time антивирус на sync root — и сообщает о нём в лог, маркером приложения и в `status`; фиксируется рекомендация развёртывания — исключение sync root из real-time антивируса.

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

Движок SHALL считать событием AV-stall пару джоб одного файла: FETCH_DATA с `RequiredOffset == 0` и `RequiredLength == FileSize` (не меньше AVScanMonolithFloor), без флага explicit и вне сеанса явной гидратации, отвечена успешно; затем в течение AVScanPairWindow джоба того же файла отвергнута `CfExecute` с `0x8007018e` без CANCEL_FETCH_DATA до неё.
Классификация SHALL NOT зависеть от инициатора. Событие по любой основе SHALL снимать ожидания того же `FileID` по остальным основам.

#### Scenario: Пара джоб одного файла

- **WHEN** монолитная джоба отвечена успешно, и через 2 минуты джоба того же `FileID` отвергнута `CfExecute` с `0x8007018e` без CANCEL_FETCH_DATA
- **THEN** зафиксировано одно событие AV-stall с `basis=whole-file-fetch-answered-then-request-timeout`

#### Scenario: Только монолитная джоба

- **WHEN** монолитная джоба отвечена успешно, посадка данных файла завершена, а отказов по файлу в окне не было
- **THEN** событий нет, время ответа запомнено по `FileID`

#### Scenario: Одно требование — одно событие

- **WHEN** зафиксировано событие по отсутствию посадки данных, затем в течение AVScanPairWindow джоба того же `FileID` отвергнута `0x8007018e` без CANCEL_FETCH_DATA
- **THEN** второго события нет
- **AND WHEN** зафиксировано событие по паре, затем с ответа монолита того же `FileID` прошло больше AVScanLandGrace
- **THEN** второго события нет

#### Scenario: Явная гидратация

- **WHEN** монолитная джоба несёт флаг explicit либо принадлежит сеансу явной гидратации
- **THEN** она не образует пары, событий нет

#### Scenario: Инициатор не влияет

- **WHEN** монолитная джоба пришла на подключение движка (все колбэки приходят на него)
- **THEN** она образует первую половину пары, как и джоба любого другого подключения: путь и размер файла читаются, класс — monolith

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
Verified-by: pkg/cfprovider/avstall_test.go::TestAVScanProbeSizeReadsPathAndSize [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/avstall_land_test.go::TestAVScanLandOneRequirementOneEvent [НОВЫЙ ТЕСТ]

### Requirement: Детектор AV-stall распознаёт отсутствие посадки данных

После успешного монолитного ответа движок SHALL замерять OnDiskDataSize файла каждые AVScanLandPoll. Прогресс — рост OnDiskDataSize либо успешная explicit-джоба того же файла. Событие AV-stall SHALL фиксироваться, если с последнего прогресса прошло не меньше AVScanLandGrace, замер тика успешен и OnDiskDataSize меньше размера файла.
Тик с отказавшим замером SHALL продолжать наблюдение без события.
AVScanLandGrace SHALL превышать wholeFileSettleMax; AVScanLandGrace + AVScanLandPoll — меньше 60 с.

#### Scenario: Нет посадки

- **WHEN** монолитная джоба отвечена успешно, посадка не растёт, и с ответа прошло AVScanLandGrace и ещё один замер
- **THEN** зафиксировано одно событие с `basis=whole-file-fetch-answered-no-landing`, `timeout_off=-1`, `timeout_len=-1`

#### Scenario: Гидратация идёт

- **WHEN** OnDiskDataSize растёт либо приходит успешная explicit-джоба того же файла не реже чем каждые 10 секунд
- **THEN** событие не фиксируется, пока продолжается прогресс, как бы долго ни длилась посадка

#### Scenario: Посадка завершена

- **WHEN** замер показал OnDiskDataSize не меньше размера файла
- **THEN** наблюдение снято, событий нет

#### Scenario: Замер недоступен

- **WHEN** STANDARD-запрос отказал на всех замерах ошибкой, отличной от «пути нет», и с последнего прогресса прошло больше AVScanLandGrace
- **THEN** событий нет, счётчики `events` и `files` не изменились, наблюдение продолжается и снимается без события при возрасте AVScanLandMaxAge

#### Scenario: Отказ замера в тике решения

- **WHEN** посадка файла под наблюдением росла, затем STANDARD-запрос отказывал дольше AVScanLandGrace, а следующий замер успешен и посадка не выросла
- **THEN** за время отказов событий нет, а на первом успешном замере зафиксировано одно событие с `basis=whole-file-fetch-answered-no-landing` и `on_disk=` этого замера

#### Scenario: Замер восстановился с ростом

- **WHEN** STANDARD-запрос отказал в тике, на который истекла AVScanLandGrace, а следующий замер показал рост OnDiskDataSize
- **THEN** зафиксирован прогресс, событий нет, отсчёт AVScanLandGrace начат заново

#### Scenario: Файл исчез во время наблюдения

- **WHEN** посадка файла под наблюдением росла, затем файл удалён или перемещён и с последнего прогресса прошло больше AVScanLandGrace
- **THEN** событий нет: запись с `on_disk=` прежнего замера не выводится, счётчики `events` и `files` не изменились, маркера нет

Verified-by: pkg/cfprovider/avstall_land_test.go::TestAVScanLandClassify [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/avstall_land_test.go::TestAVScanLandSpecConstants [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/avstall_land_test.go::TestAVScanLandNoLanding [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/avstall_land_test.go::TestAVScanLandProgressQuiet [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/avstall_land_test.go::TestAVScanLandMeasureUnavailable [НОВЫЙ ТЕСТ, итерация 4 — сценарии «Замер недоступен», «Отказ замера в тике решения», «Замер восстановился с ростом»]
Verified-by: pkg/cfprovider/avstall_land_test.go::TestAVScanLandFileGone [НОВЫЙ ТЕСТ, итерация 4 — сценарий «Файл исчез во время наблюдения»]
Verified-by: pkg/cfprovider/avstall_land_test.go::TestAVScanLandExplicitJobProgress [НОВЫЙ ТЕСТ]
Verified-by: openspec/changes/fix-cfapi-av-scan-stall/tasks.md::11.5 (S12 — файл исчез во время наблюдения посадки) — сценарии «Отказ замера в тике решения», «Файл исчез во время наблюдения»; S12c (подгейт S12, S10 на тест-сборке с итерацией 4) — сценарий «Нет посадки» по успешному замеру [СТЕНД-ГЕЙТ]

### Requirement: Наблюдение посадки ограничено

Наблюдение посадки SHALL сниматься без события, когда OnDiskDataSize не меньше размера файла, запись перестала быть плейсхолдером, пути файла нет либо по нему плейсхолдер с иной FileIdentity, возраст наблюдения достиг AVScanLandMaxAge.
«Пути нет» SHALL означать ошибку STANDARD-запроса, разворачивающуюся в `fs.ErrNotExist`; ошибка иного рода SHALL NOT снимать наблюдение. Число файлов под наблюдением SHALL не превышать AVScanLandWatchLimit.

#### Scenario: Потолок числа файлов

- **WHEN** под наблюдением AVScanLandWatchLimit файлов и монолит ещё одного файла отвечен успешно
- **THEN** новый файл не наблюдается, событие по отсутствию посадки по нему не возникает

#### Scenario: Возраст наблюдения

- **WHEN** посадка продолжала расти, с ответа монолита прошло AVScanLandMaxAge, а посадка не завершена
- **THEN** наблюдение снято без события

#### Scenario: Запись перестала быть плейсхолдером

- **WHEN** STANDARD-запрос ответил, что запись файла не плейсхолдер
- **THEN** наблюдение снято, событий нет

#### Scenario: Файл удалён или перемещён

- **WHEN** файл под наблюдением удалён или перемещён и STANDARD-запрос пути из снимка монолита ответил ERROR_FILE_NOT_FOUND либо ERROR_PATH_NOT_FOUND
- **THEN** наблюдение снято без события на этом тике, счётчики `events` и `files` не изменились, дальнейших замеров по файлу нет, выведена одна Debug-запись `av-stall: landing watch dropped, file gone fileID=<FileID>`
- **AND WHEN** путь файла появился снова и монолит того же `FileID` отвечен успешно
- **THEN** файл поставлен под наблюдение заново, отсутствие посадки по нему фиксируется событием, как прежде

#### Scenario: Запись заменена во время замера

- **WHEN** во время замера, ответившего «пути нет», монолит того же `FileID` отвечен успешно и заменил запись наблюдения
- **THEN** новое наблюдение остаётся в реестре, событий нет, Debug-записи снятия нет

#### Scenario: По пути другой плейсхолдер

- **WHEN** во время наблюдения STANDARD-запрос пути из снимка монолита ответил плейсхолдером с FileIdentity, отличной от FileID наблюдения
- **THEN** наблюдение снято без события, счётчики `events` и `files` не изменились, выведена одна Debug-запись `av-stall: landing watch dropped, file replaced fileID=<FileID>`

#### Scenario: Ошибка замера иного рода

- **WHEN** STANDARD-запрос отказал ошибкой, отличной от «пути нет» (отказ доступа, занятость, отказ `CfGetPlaceholderInfo`, истечение потолка замера)
- **THEN** наблюдение не снято, событий нет, выведена одна Debug-запись `av-stall: landing watch measure failed fileID=<FileID>` на наблюдение

#### Scenario: Остановка serve

- **WHEN** serve остановлен
- **THEN** цикл наблюдения завершён, событий нет

Verified-by: pkg/cfprovider/avstall_land_test.go::TestAVScanLandWatchLimit [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/avstall_land_test.go::TestAVScanLandMaxAgeAndNotPlaceholder [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/avstall_land_test.go::TestAVScanLandLoopStopsAndRestarts [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/avstall_land_test.go::TestAVScanPathGone [НОВЫЙ ТЕСТ, итерация 4 — предикат «пути нет» по формам ошибки]
Verified-by: pkg/cfprovider/avstall_land_test.go::TestAVScanLandFileGone [НОВЫЙ ТЕСТ, итерация 4 — сценарии «Файл удалён или перемещён», «Запись заменена во время замера»; итерация 5 — сценарий «По пути другой плейсхолдер»]
Verified-by: pkg/cfprovider/avstall_land_test.go::TestAVScanLandMeasureUnavailable [НОВЫЙ ТЕСТ, итерация 4 — сценарий «Ошибка замера иного рода»]
Verified-by: pkg/cfprovider/avstall_test.go::TestAVScanClassifyFile [НОВЫЙ ТЕСТ, итерация 5 — правило «файл наблюдения на месте» по идентичности]
Verified-by: pkg/cfprovider/avstall_land_test.go::TestAVScanMeasureTimeout [НОВЫЙ ТЕСТ, итерация 5 — сценарий «Ошибка замера иного рода» по истёкшему потолку]
Verified-by: openspec/changes/fix-cfapi-av-scan-stall/tasks.md::11.5 (S12 — файл исчез во время наблюдения посадки) — сценарий «Файл удалён или перемещён» [СТЕНД-ГЕЙТ]

### Requirement: Замер посадки ограничен по времени

Замер посадки цикла наблюдения и проверка пути при записи `FETCH_WHOLE_FILE … result=err` SHALL прерываться по истечении потолка STANDARD-запроса `stateQueryTimeout`. Истечение потолка SHALL трактоваться как ошибка замера иного рода, а не как «пути нет». Один зависший замер SHALL NOT останавливать замеры остальных файлов.

#### Scenario: STANDARD-запрос завис

- **WHEN** STANDARD-запрос пути файла под наблюдением не завершился за `stateQueryTimeout`
- **THEN** замер считается отказавшим ошибкой иного рода: наблюдение не снято, событий нет, Debug-запись `av-stall: landing watch measure failed fileID=<FileID>` выведена один раз на наблюдение, замеры остальных файлов цикла продолжаются

#### Scenario: Проверка пути зависла

- **WHEN** STANDARD-запрос пути по записи `FETCH_WHOLE_FILE … result=err` не завершился за `stateQueryTimeout`
- **THEN** событие сразу не фиксируется, наблюдение продолжается по правилам наблюдения посадки, выведена Debug-запись `av-stall: whole-file hydration failed, event deferred fileID=<FileID>`

Verified-by: pkg/cfprovider/avstall_land_test.go::TestAVScanMeasureTimeout [НОВЫЙ ТЕСТ, итерация 5]

### Requirement: Неудачная гидратация требования — событие AV-stall

При живом наблюдении посадки запись `FETCH_WHOLE_FILE … result=err` того же FileID SHALL фиксироваться как событие AV-stall сразу, если путь из снимка монолита ведёт к плейсхолдеру этого FileID либо к плейсхолдеру без определённой FileIdentity. Отмена гидратации (код из `avScanHydrateAbortCodes`), отсутствие наблюдения, исчезновение файла наблюдения и неопределённая проверка пути SHALL NOT давать события. Исходы `result=skip` и `result=ok` SHALL NOT давать события.

#### Scenario: Гидратация не удалась

- **WHEN** наблюдение посадки файла живо, путь из снимка монолита ведёт к плейсхолдеру этого FileID и задача гидратации требования завершилась ошибкой с кодом вне `avScanHydrateAbortCodes` — записью `FETCH_WHOLE_FILE … result=err`
- **THEN** сразу зафиксировано одно событие с `basis=whole-file-hydration-failed`, `timeout_off=-1`, `timeout_len=-1`

#### Scenario: Отмена гидратации потребителем

- **WHEN** наблюдение посадки файла живо и задача гидратации требования завершилась с кодом отмены: ERROR_OPERATION_ABORTED, ERROR_REQUEST_ABORTED, ERROR_CLOUD_FILE_REQUEST_ABORTED, ERROR_CLOUD_FILE_REQUEST_CANCELED или их NT-формой
- **THEN** записи `FETCH_AV_STALL` и маркера нет, счётчики не изменились, наблюдение посадки и ожидание пары того же FileID сняты

#### Scenario: Гидратация успешна

- **WHEN** задача гидратации требования завершилась с `result=ok` или `result=skip` и посадка данных завершена
- **THEN** событий нет

#### Scenario: Без наблюдения

- **WHEN** запись `result=err` пришла для файла без живого наблюдения посадки
- **THEN** события нет

#### Scenario: Файл удалён во время гидратации

- **WHEN** наблюдение посадки файла живо, задача гидратации требования завершилась ошибкой с кодом вне `avScanHydrateAbortCodes`, а STANDARD-запрос пути из снимка монолита ответил «пути нет»
- **THEN** записей `FETCH_AV_STALL` и маркера нет, счётчики не изменились, наблюдение посадки снято, ожидание пары сохранено, выведена Debug-запись `av-stall: whole-file hydration failed, event suppressed fileID=<FileID> reason=path-gone`

#### Scenario: По пути другая запись

- **WHEN** наблюдение посадки файла живо, задача гидратации требования завершилась ошибкой с кодом вне `avScanHydrateAbortCodes`, а по пути из снимка монолита — обычная запись либо плейсхолдер с иной FileIdentity
- **THEN** записей `FETCH_AV_STALL` и маркера нет, наблюдение снято, выведена Debug-запись `av-stall: whole-file hydration failed, event suppressed fileID=<FileID> reason=file-replaced`

#### Scenario: Проверка пути не дала ответа

- **WHEN** наблюдение посадки файла живо, задача гидратации требования завершилась ошибкой с кодом вне `avScanHydrateAbortCodes`, а STANDARD-запрос пути из снимка отказал ошибкой, отличной от «пути нет», либо не завершился за `stateQueryTimeout`
- **THEN** событие сразу не фиксируется, наблюдение продолжается по правилам наблюдения посадки, выведена Debug-запись `av-stall: whole-file hydration failed, event deferred fileID=<FileID>`

#### Scenario: Отложенный отказ фиксируется наблюдением

- **WHEN** после отложенной записи `result=err` замеры восстановились, посадка не растёт и с последнего прогресса прошло AVScanLandGrace
- **THEN** зафиксировано одно событие с `basis=whole-file-fetch-answered-no-landing`

#### Scenario: Наблюдение снято во время проверки

- **WHEN** во время STANDARD-запроса пути наблюдение снято (событие, снятие тиком, остановка serve) или заменено повторным монолитом
- **THEN** запись `result=err` события не фиксирует, Debug-записи подавления нет

Verified-by: pkg/cfprovider/avstall_land_test.go::TestAVScanLandHydrateFailed [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/avstall_land_test.go::TestRunWholeFileHydrateErrNotifiesAVScan [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/avstall_land_test.go::TestAVScanHydrateAborted [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/avstall_land_test.go::TestAVScanHydrateFailedFileGone [НОВЫЙ ТЕСТ, итерация 5 — сценарии «Файл удалён во время гидратации», «По пути другая запись», «Проверка пути не дала ответа», «Отложенный отказ фиксируется наблюдением», «Наблюдение снято во время проверки»]
Verified-by: pkg/cfprovider/avstall_test.go::TestAVScanClassifyFile [НОВЫЙ ТЕСТ, итерация 5]
Verified-by: pkg/cfprovider/avstall_land_test.go::TestAVScanMeasureTimeout [НОВЫЙ ТЕСТ, итерация 5 — сценарий «Проверка пути не дала ответа» по истёкшему потолку]
Verified-by: openspec/changes/fix-cfapi-av-scan-stall/tasks.md::12.5 (S12p — файл удалён во время гидратации требования) — сценарии «Файл удалён во время гидратации», «Проверка пути не дала ответа» [СТЕНД-ГЕЙТ]

### Requirement: Запись FETCH_AV_STALL и дедупликация

На каждое событие детектор SHALL увеличивать счётчики `events` и `files`; Warn-запись `FETCH_AV_STALL` SHALL выводиться не чаще AVScanWarnInterval (10 минут).
Запись SHALL говорить, что движок видит только диапазон запроса ядра, и SHALL NOT называть антивирус единственной причиной. Основу события SHALL называть поле `basis=`.

#### Scenario: Первое событие

- **WHEN** зафиксировано первое с момента запуска serve событие AV-stall
- **THEN** выведена Warn-запись `FETCH_AV_STALL` с путём файла, размером, параметрами монолитной джобы, `basis=`, `events=1 files=1` и `remedy` со ссылкой на гидратацию требования движком и на исключение Defender с путём корня

#### Scenario: Повтор в пределах интервала

- **WHEN** второе событие зафиксировано через 1 минуту после Warn-записи
- **THEN** новых Warn-записей нет, счётчик `events` равен 2

#### Scenario: Интервал истек

- **WHEN** событие зафиксировано спустя 11 минут после прошлой Warn-записи
- **THEN** выведена новая Warn-запись с текущими счётчиками

Verified-by: pkg/cfprovider/avstall_test.go::TestAVScanStallTextGolden [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/avstall_test.go::TestAVScanEmissionDedup [НОВЫЙ ТЕСТ]

### Requirement: Запись FETCH_AV_STALL различает основы события

`basis=` SHALL называть основу события одним из значений `whole-file-fetch-answered-then-request-timeout`, `whole-file-fetch-answered-no-landing`, `whole-file-hydration-failed`. Когда отвергнутой джобы нет, `timeout_off=` и `timeout_len=` SHALL равняться -1; `on_disk=` SHALL нести последний замер посадки либо -1.

#### Scenario: Основа — пара

- **WHEN** событие зафиксировано по паре джоб
- **THEN** запись несёт `basis=whole-file-fetch-answered-then-request-timeout`, `timeout_off=` и `timeout_len=` отвергнутой джобы, `on_disk=-1`

#### Scenario: Основа — нет посадки

- **WHEN** событие зафиксировано по отсутствию посадки данных
- **THEN** запись несёт `basis=whole-file-fetch-answered-no-landing`, `timeout_off=-1`, `timeout_len=-1`, `on_disk=` последнего замера

#### Scenario: Основа — неудачная гидратация

- **WHEN** событие зафиксировано по записи `FETCH_WHOLE_FILE … result=err`
- **THEN** запись несёт `basis=whole-file-hydration-failed`, `timeout_off=-1`, `timeout_len=-1`

Verified-by: pkg/cfprovider/avstall_test.go::TestAVScanStallTextGolden [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/avstall_land_test.go::TestAVScanLandStallTextGolden [НОВЫЙ ТЕСТ]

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

### Requirement: Исключение sync root из real-time антивируса рекомендуется

Развёртывание с real-time антивирусом на sync root SHOULD исключать путь sync root из сканирования: без этого каждое открытие плейсхолдера с доступом к данным оборачивается требованием «весь файл» — гидратацией файла движком или stall.
Модификатор `ALLOW_FULL_RESTART_HYDRATION` SHALL NOT считаться устраняющим stall; отключение `STREAMING_ALLOWED` отклонено — полная гидратация при первом открытии.
Рекомендация описывается в docs/en/deployment/agio-drive-antivirus-exclusion.md.

#### Scenario: Документация

- **WHEN** выполнен `grep -n "does not depend on the antivirus" docs/en/deployment/agio-drive-antivirus-exclusion.md`
- **THEN** вывод непуст

#### Scenario: Стенд с исключением

- **WHEN** путь sync root добавлен в исключения Defender и чужой процесс открывает плейсхолдер с доступом к данным без записи и без отображения секции
- **THEN** открытие завершается не дольше 2 с, событий AV-stall нет

#### Scenario: Стенд без исключения

- **WHEN** исключение снято и чужой процесс открывает тот же плейсхолдер
- **THEN** возникает требование «весь файл»; на движке без гидратации требования детектор фиксирует событие AV-stall

#### Scenario: Модификаторы регистрации

- **WHEN** sync root зарегистрирован с модификатором `ALLOW_FULL_RESTART_HYDRATION` под активным антивирусом без исключения
- **THEN** stall сохраняется; запуск без `STREAMING_ALLOWED` полностью гидратирует файл при открытии

Verified-by: openspec/changes/fix-cfapi-av-scan-stall/tasks.md::9.5 (проверка: grep "does not depend on the antivirus" — вывод непуст)
Verified-by: openspec/changes/fix-cfapi-av-scan-stall/tasks.md::8.1 (S1-noV2 — тест-сборка без гидратации требования, Defender активен) — сценарий «Стенд без исключения» [СТЕНД-ГЕЙТ]
Verified-by: openspec/changes/fix-cfapi-av-scan-stall/tasks.md::8.2 (S4: mmap без Defender — нет FETCH_AV_STALL) — сценарий «Стенд с исключением», вместе с фактом стенда F22 (открытие 11 мс, proposal.md) [СТЕНД-ГЕЙТ]
Verified-by: openspec/changes/fix-cfapi-av-scan-stall/proposal.md (факт стенда F23) — сценарий «Модификаторы регистрации» (отдельного гейта нет: sync root с модификаторами 0x8 / 0x0 повторно не регистрируется)

### Requirement: Stall требования весь файл не зависит от антивируса

Stall требования «весь файл» SHALL считаться не зависящим от антивируса: правка холодного плейсхолдера и создание секции после `FILE_FLAG_SEQUENTIAL_SCAN` воспроизводятся при исключённом антивирусе.
Запись `FETCH_AV_STALL` SHALL перечислять все известные источники требования «весь файл» и SHALL NOT называть антивирус единственной причиной.

#### Scenario: Текст записи

- **WHEN** выводится Warn-запись `FETCH_AV_STALL` с основой пара либо отсутствие посадки
- **THEN** `note=` перечисляет открытие холодного файла на запись, создание секции после `FILE_FLAG_SEQUENTIAL_SCAN` и real-time антивирус, а `remedy=` ссылается на `FETCH_WHOLE_FILE` и на исключение Defender с путём корня
- **AND WHEN** основа записи — неудачная гидратация требования
- **THEN** `note=` отсылает к записи `FETCH_WHOLE_FILE … result=err`, `remedy=` тот же

#### Scenario: Стенд без антивируса

- **WHEN** путь sync root исключён из Defender и чужой процесс на движке без гидратации требования правит холодный плейсхолдер либо создаёт секцию после `FILE_FLAG_SEQUENTIAL_SCAN`
- **THEN** операция длится 60–121 с и завершается ошибкой, детектор зафиксировал событие AV-stall
- **AND** пока замеры посадки успешны, событие зафиксировано не позднее AVScanLandGrace плюс AVScanLandPoll после ответа движка с `basis=whole-file-fetch-answered-no-landing`

Verified-by: pkg/cfprovider/avstall_test.go::TestAVScanStallTextGolden [НОВЫЙ ТЕСТ]
Verified-by: openspec/changes/fix-cfapi-av-scan-stall/tasks.md::9.7 (S10) [СТЕНД-ГЕЙТ]
