## Purpose

Дельта к `domain-cfapi-provider`: CANCEL_FETCH_DATA применяется только к адресату — не более чем к одному активному заданию той же передачи, опознанному по `RequestKey` либо по равенству обязательного диапазона диапазону отмены; поздняя отмена на уже отвеченный запрос, отмена с чужим диапазоном и отмена без диапазона не отменяют ни одного задания. Явная гидратация файла из CLI-процесса открывает файл одним защищённым хендлом и закрывает его после последнего диапазона. Защищённый хендл закрывается ровно одним `CfCloseHandle`; результат вызова не трактуется.

## MODIFIED Requirements

### Requirement: Отмена гидратации

CANCEL_FETCH_DATA SHALL останавливать адресованное задание между порциями чтения и SHALL NOT останавливать ни одного другого задания. Адресат — активное задание той же передачи: по `RequestKey` либо по равенству обязательного диапазона диапазону отмены; точные правила — в сценариях. Один колбэк ставит флаг не более чем одному заданию. Буфер отменённого задания SHALL возвращаться в пул. Адресация SHALL NOT менять статус и данные ответа на FETCH_DATA.

#### Scenario: Прерванное чтение
- **WHEN** начато чтение крупного файла и дескриптор закрывается до завершения
- **THEN** поступает CANCEL_FETCH_DATA, задание отвечает статусом отмены, число горутин процесса возвращается к значению до чтения

#### Scenario: Поздняя отмена отвеченного запроса
- **WHEN** задание [0, 8 МиБ) передачи отвечено и снято с учёта, активны задания [8 МиБ, 8 МиБ + 4 КиБ) и [8 МиБ, 16 МиБ) той же передачи, поступает CANCEL_FETCH_DATA с `FileOffset=0`, `Length=8388608`, `RequestKey=0`
- **THEN** ни одно активное задание не получает флаг отмены
- **Verified-by**: pkg/cfapi/dispatcher_cancel_test.go::TestDispatcherCancelLateEchoAfterAnswer [НОВЫЙ ТЕСТ]

#### Scenario: Широкий диапазон не является адресом
- **WHEN** активны задания [8 МиБ, 8 МиБ + 4 КиБ) и [8 МиБ, 16 МиБ) одной передачи, поступает отмена с `FileOffset=0`, `Length=16777216`
- **THEN** ни одно задание не получает флаг отмены
- **Verified-by**: pkg/cfapi/dispatcher_cancel_test.go::TestDispatcherCancelWideRangeIsNotAddress [НОВЫЙ ТЕСТ]

#### Scenario: Точный диапазон среди пересекающихся заданий
- **WHEN** активны задания [8 МиБ, 8 МиБ + 4 КиБ) и [8 МиБ, 16 МиБ) одной передачи, поступает отмена с `FileOffset=8388608`, `Length=4096`
- **THEN** флаг получает только задание [8 МиБ, 8 МиБ + 4 КиБ)
- **Verified-by**: pkg/cfapi/dispatcher_cancel_test.go::TestDispatcherCancelExactRangeAmongOverlapping [НОВЫЙ ТЕСТ]

#### Scenario: Отмена без диапазона
- **WHEN** при одном активном задании передачи поступает CANCEL_FETCH_DATA с `Length=0` и `RequestKey=0`
- **THEN** задание не получает флаг отмены
- **Verified-by**: pkg/cfapi/dispatcher_cancel_test.go::TestDispatcherCancelUnaddressedIgnored [НОВЫЙ ТЕСТ]

#### Scenario: Отмена раньше задания
- **WHEN** отмена с диапазоном R поступает до регистрации задания с диапазоном R той же передачи
- **THEN** задание обслуживается без флага отмены
- **Verified-by**: pkg/cfapi/dispatcher_cancel_test.go::TestDispatcherCancelBeforeFetch [НОВЫЙ ТЕСТ]

#### Scenario: Явный RequestKey
- **WHEN** активны задания одной передачи с `RequestKey=1` и `RequestKey=2`, поступает отмена с `RequestKey=1`
- **THEN** флаг получает только задание с `RequestKey=1`
- **AND WHEN** затем остаётся активным только задание с `RequestKey=2` и поступает отмена с `RequestKey=99` и `Length=0`
- **THEN** ни одно задание не получает флаг отмены
- **Verified-by**: pkg/cfapi/dispatcher_test.go::TestDispatcherCancelFetchDataRequestKey [ИЗМЕНЁН ТЕСТ]

#### Scenario: Один колбэк — одно задание
- **WHEN** активны два задания одной передачи с равными диапазонами и поступает отмена с этим диапазоном
- **THEN** флаг получает только задание, зарегистрированное первым
- **Verified-by**: pkg/cfapi/dispatcher_cancel_test.go::TestDispatcherCancelOneJobPerCallback [НОВЫЙ ТЕСТ]

#### Scenario: Повтор диапазона — эхо ответа
- **WHEN** задание с диапазоном R передачи снято с учёта менее чем за 10 с до отмены, затем зарегистрировано задание с диапазоном R той же передачи, поступает отмена с диапазоном R
- **THEN** задание не получает флаг отмены
- **AND WHEN** то же, но задание снято с учёта ранее чем за 10 с до отмены
- **THEN** задание получает флаг отмены
- **Verified-by**: pkg/cfapi/dispatcher_cancel_test.go::TestDispatcherCancelSameRangeEcho [НОВЫЙ ТЕСТ]

#### Scenario: Чужая передача
- **WHEN** активно задание передачи 42 с диапазоном R, поступает отмена с диапазоном R для передачи 43
- **THEN** задание не получает флаг отмены
- **Verified-by**: pkg/cfapi/dispatcher_cancel_test.go::TestDispatcherCancelOtherTransfer [НОВЫЙ ТЕСТ]

#### Scenario: Реестр хранит все задания передачи
- **WHEN** два задания одной передачи с `RequestKey=0` стоят в реестре и одно из них снято с учёта
- **THEN** число активных заданий равно 1, а второе задание получает флаг по отмене со своим диапазоном
- **Verified-by**: pkg/cfapi/dispatcher_cancel_test.go::TestDispatcherActiveFetchCountsAllJobsOfTransfer [НОВЫЙ ТЕСТ]

### Requirement: Защищённые хендлы освобождаются CfCloseHandle

Всякое значение, возвращённое `CfOpenFileWithOplock` (защищённый хендл), SHALL закрываться ровно одним вызовом `CfCloseHandle` по завершении операции над ним; для гидратации файла из CLI-процесса — после последнего диапазона файла. Вызов `CfCloseHandle` не имеет результата: регистр возврата SHALL NOT трактоваться как HRESULT. Kernel `CloseHandle` к защищённому хендлу SHALL NOT применяться. Хендлы, открытые `CreateFile`, SHALL закрываться `CloseHandle`, как прежде.

#### Scenario: Закрытие по документации API

- **WHEN** выполнен `grep -n "CfOpenFileWithOplock(" -A 8 pkg/cfapi/operations.go pkg/cfapi/gate.go pkg/cfprovider/hydration.go cmd/clouddrive.go`
- **THEN** в каждом блоке значение хендла закрывается `CfCloseHandle` ровно одним вызовом без разбора результата (гейт — через `cloudDriveCfCloseHandle` в `cmd/clouddrive.go`); `OpenHydrateHandle` в `pkg/cfapi/operations.go` — хендл закрывается в `(*HydrateHandle).Close` того же файла после последнего диапазона; `HydrateRangeByPath` в коде отсутствует

#### Scenario: Закрытие без результата

- **WHEN** закрыт защищённый хендл — гейт дегидратации после успешного обновления цели либо хендл гидратации CLI после последнего диапазона
- **THEN** `CfCloseHandle` вызван ровно один раз со значением, возвращённым `CfOpenFileWithOplock`, ни одной Warn-записи о закрытии, исход цели и файла определён операцией, а не закрытием
- **AND WHEN** `Close` гейта либо `(*HydrateHandle).Close` вызван повторно
- **THEN** второго вызова `CfCloseHandle` нет, `windows.CloseHandle` к значению не применялся

#### Scenario: Обычные хендлы

- **WHEN** выполнены `PlaceholderStandardInfoByPath`, `ConvertToPlaceholderByPath`, `RevertPlaceholderByPath`
- **THEN** их хендлы `CreateFile` закрыты `windows.CloseHandle`

Verified-by: pkg/cfapi/cfapi_test.go::TestByPathPlainHandlesClosed [НОВЫЙ ТЕСТ]
Verified-by: cmd/clouddrive_dehydrate_test.go::TestClouddriveDehydrateGateClosedWithCfCloseHandle [НОВЫЙ ТЕСТ — изменён коммитом 3]
Verified-by: pkg/cfprovider/hydrate_handle_test.go::TestRunHydrateSingleHandlePerFile [НОВЫЙ ТЕСТ]

## ADDED Requirements

### Requirement: Запись CANCEL_FETCH_DATA несёт диапазон и класс исхода

Движок SHALL логировать каждый CANCEL_FETCH_DATA-колбэк одной Debug-записью `CANCEL_FETCH_DATA:` с полями в порядке `transferKey`, `requestKey`, `off`, `len`, `flags`, `class`, `active`, `match`. `active` — число активных заданий передачи в момент колбэка; `match` — одно из `none`, `unaddressed`, `echo`, `stale`, `request-key`, `range`.

#### Scenario: Поля записи
- **WHEN** диспетчер получает CANCEL_FETCH_DATA с `FileOffset=0`, `Length=8388608`
- **THEN** запись содержит `off=0 len=8388608`, `active=<число активных заданий передачи>` и `match=<класс исхода>`
- **Verified-by**: pkg/cfapi/dispatcher_cancel_test.go::TestDispatcherCancelLogFields [НОВЫЙ ТЕСТ]

#### Scenario: Не применённая отмена различима в трассе
- **WHEN** поступает отмена, не применённая ни к одному заданию
- **THEN** запись содержит `match=` со значением `none`, `unaddressed`, `echo` или `stale`
- **Verified-by**: pkg/cfapi/dispatcher_cancel_test.go::TestDispatcherCancelLogFields [НОВЫЙ ТЕСТ]

### Requirement: CLI-гидрация держит один защищённый хендл на файл

Явная гидратация файла из CLI-процесса (`clouddrive hydrate`, `repair-inconsistent --apply`) SHALL открывать файл одним `CfOpenFileWithOplock`, выполнять все диапазоны `CfHydratePlaceholder` на нём строго последовательно и закрывать его одним `CfCloseHandle` после последнего диапазона либо при раннем выходе. При отказе открытия файла диапазоны и закрытие SHALL NOT выполняться.

#### Scenario: Файл 20 МиБ
- **WHEN** гидрируется файл размером 20 МиБ
- **THEN** файл открыт один раз, выполнены диапазоны [0, 8 МиБ), [8 МиБ, 16 МиБ), [16 МиБ, 20 МиБ) в этом порядке, хендл закрыт один раз после последнего диапазона
- **Verified-by**: pkg/cfprovider/hydrate_handle_test.go::TestRunHydrateSingleHandlePerFile [НОВЫЙ ТЕСТ]

#### Scenario: Отказ диапазона
- **WHEN** второй диапазон файла вернул ошибку
- **THEN** третий диапазон не выполнялся, файл отмечен `state=failed code=hydrate_failed`, хендл закрыт ровно один раз
- **Verified-by**: pkg/cfprovider/hydrate_handle_test.go::TestRunHydrateHandleClosedOnRangeFailure [НОВЫЙ ТЕСТ]

#### Scenario: Отменённый контекст
- **WHEN** контекст команды отменён между диапазонами
- **THEN** новые диапазоны не начинаются, строка-итог не печатается, код выхода ненулевой, хендл закрыт ровно один раз
- **Verified-by**: pkg/cfprovider/hydrate_handle_test.go::TestRunHydrateHandleClosedOnContextCancel [НОВЫЙ ТЕСТ]

#### Scenario: Отказ открытия
- **WHEN** открытие файла вернуло ошибку
- **THEN** ни одного вызова гидратации диапазона и ни одного вызова закрытия, файл отмечен `state=failed code=hydrate_failed`
- **Verified-by**: pkg/cfprovider/hydrate_handle_test.go::TestRunHydrateOpenFailureFailsFile [НОВЫЙ ТЕСТ]

#### Scenario: repair-inconsistent с --apply
- **WHEN** `repair-inconsistent --apply` гидрирует файл размером 20 МиБ
- **THEN** файл открыт один раз, выполнены диапазоны [0, 8 МиБ), [8 МиБ, 16 МиБ), [16 МиБ, 20 МиБ) в этом порядке, хендл закрыт один раз — до шагов после гидратации (дегидратации нужен эксклюзивный oplock-хендл)
- **AND WHEN** `repair-inconsistent` запущен без `--apply`
- **THEN** файл для гидратации не открывался
- **Verified-by**: pkg/cfprovider/hydrate_handle_test.go::TestRepairInconsistentSingleHandlePerFile [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/hydrate_handle_test.go::TestRepairInconsistentCloseBeforeDehydrate [НОВЫЙ ТЕСТ]
