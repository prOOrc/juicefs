# domain-cfapi-provider Specification

## Purpose

Windows Cloud Files API (CfAPI/cldflt) provider of the AGIO Drive engine: a pure Go
binding to cldapi.dll (pkg/cfapi) and the sync provider on top of it (pkg/cfprovider) —
sync root registration/serve, namespace population, on-demand hydration (FETCH),
local-change ingest (upload), pin state, deletion propagation, and cleanup. Contract
surface of the binding is verified against gold layouts; provider behaviour is verified
by unit tests and live probes on a real sync root.

## Requirements

### Requirement: Провайдер синхронизации на Cloud Files API

Система SHALL предоставлять провайдер синхронизации Windows Cloud Files API в процессе Go: биндинг к `cldapi.dll` в пакете `pkg/cfapi` и движок в пакете `pkg/cfprovider`. Движок SHALL обращаться к `cldapi.dll` только через интерфейс, объявленный в `pkg/cfapi`, чтобы проверяться на подменной реализации без зарегистрированного sync root.

#### Scenario: Биндинг без cgo
- **WHEN** выполняется `go list -f "{{.CgoFiles}}" ./pkg/cfapi ./pkg/cfprovider`
- **THEN** для обоих пакетов вывод пуст

#### Scenario: Движок проверяется без Cloud Files API
- **WHEN** выполняется `go test ./pkg/cfprovider`
- **THEN** тесты очередей, отмены и классификации проходят на подменной реализации и не обращаются к `cldapi.dll`

### Requirement: Сверка layout структур биндинга

Пакет `pkg/cfapi` SHALL сверять размеры и смещения транскрибированных структур `CF_*` с эталонными значениями из `cldapi.h`. Источник, версия и SHA-256 файла SHALL быть записаны в `design.md`.

#### Scenario: Расхождение с эталоном
- **WHEN** размер или смещение любой структуры в `pkg/cfapi` отличается от эталонного значения
- **THEN** `go test ./pkg/cfapi` завершается ошибкой до первого вызова `cldapi.dll`

### Requirement: Обратные вызовы не блокируют

Функции, переданные в `CfConnectSyncRoot`, SHALL только копировать параметры в задание и ставить его в очередь. Обращения к hub, к диску и к `CfExecute` в них SHALL отсутствовать.

#### Scenario: Очередь без воркеров
- **WHEN** в тесте на диспетчер поступает 1000 событий FETCH_DATA при остановленных воркерах
- **THEN** все вызовы возвращаются суммарно менее чем за 1 секунду, счётчик операций ввода-вывода подменной реализации равен нулю

#### Scenario: Переполненная очередь
- **WHEN** очередь гидратации заполнена и поступает FETCH_DATA
- **THEN** задание не ставится в очередь и функция возвращает код ошибки

### Requirement: Регистрация sync root

Команда `juicefs clouddrive register` SHALL регистрировать каталог `%USERPROFILE%\AgioDrive` (флаг `--root`) через `CfRegisterSyncRoot` без идентичности пакета и SHALL создавать ключ реестра Explorer `SyncRootManager` с отображаемым именем. Политика population при регистрации SHALL быть `ALWAYS_FULL` по умолчанию (флаг `--population-policy`; значения 0/2 допустимы для диагностики и SHALL сопровождаться предупреждением о неполности namespace); политика управления плейсхолдерами SHALL по умолчанию иметь маску UNRESTRICTED CREATE|CONVERT|UPDATE (флаг `--management-policy`, маска 0..7). Повторная регистрация SHALL завершаться успешно без дублирования записей.

#### Scenario: Первая регистрация
- **WHEN** на томе NTFS выполняется `juicefs clouddrive register`
- **THEN** `juicefs clouddrive status` сообщает «зарегистрирован», каталог существует, ключ реестра содержит одну запись для этого sync root

#### Scenario: Повторная регистрация
- **WHEN** команда выполняется второй раз
- **THEN** код возврата 0, `status` сообщает «зарегистрирован», запись в реестре одна

#### Scenario: Корень не на NTFS
- **WHEN** `--root` указывает на каталог тома с файловой системой, отличной от NTFS
- **THEN** команда завершается с ненулевым кодом и именем файловой системы в сообщении, регистрация не выполняется

### Requirement: Отмена регистрации sync root

Команда `juicefs clouddrive unregister` SHALL удалять регистрацию sync root и его ключ реестра.

#### Scenario: Отмена регистрации
- **WHEN** выполняется `juicefs clouddrive unregister`
- **THEN** `status` сообщает «не зарегистрирован», ключ реестра отсутствует

### Requirement: Единственный экземпляр провайдера

На одном sync root SHALL работать не более одного процесса `juicefs clouddrive serve`.

#### Scenario: Второй экземпляр
- **WHEN** запущен `serve` и запускается второй `serve` с тем же `--root`
- **THEN** второй процесс завершается с ненулевым кодом до подключения к sync root, первый продолжает обслуживание

### Requirement: Маркер готовности sync root

Система SHALL выводить маркер готовности `OK, <имя тома> is ready` ровно один раз за запуск `serve`: после установки соединения с sync root и успешного заселения верхнего уровня hub.

Маркер SHALL означать готовность верхнего уровня sync root, а не полноту namespace: его вывод SHALL NOT зависеть от хода и завершения фонового walk. Полнота namespace SHALL обозначаться отдельной строкой `walk complete:`.

Пока hub недоступен или заселение верхнего уровня завершилось ошибкой, система SHALL NOT выводить маркер и SHALL повторять заселение с задержкой от 2с до 30с.

#### Scenario: Готовность
- **WHEN** hub доступен и верхний уровень hub заселён
- **THEN** маркер `OK, <имя тома> is ready` выводится ровно один раз
- **AND** маркер выводится до завершения фонового walk
- **AND** если walk завершается, строка `walk complete:` выводится позже маркера

#### Scenario: Hub недоступен
- **WHEN** hub недоступен при запуске `serve`
- **THEN** маркер не выводится
- **AND** заселение верхнего уровня повторяется с задержкой от 2с до 30с
- **AND** после восстановления hub маркер выводится после успешного заселения верхнего уровня

#### Scenario: Сбой в глубине
- **WHEN** во время фонового walk листинг каталога завершился перманентной ошибкой
- **THEN** маркер остаётся выведенным, `serve` продолжает работу
- **AND** счётчик `failed` в строках `walk:` увеличивается

### Requirement: Плейсхолдеры из метаданных hub

Система SHALL заселять sync root плейсхолдерами из метаданных hub полным рекурсивным обходом (walk) в два такта: верхний уровень — синхронно до маркера готовности, остальные уровни — фоновым walk, который запускается сразу после маркера и его не блокирует.

Walk SHALL обходить каждый каталог hub ровно один раз за запуск, начиная с каталогов верхнего уровня, и SHALL создавать плейсхолдеры записей каталога только после существования плейсхолдера самого каталога.

Каждая запись hub SHALL создаваться поштучно create-примитивом: реальная запись (новый пустой файл или новый каталог) конвертируется в плейсхолдер через `CfConvertToPlaceholder` с идентификатором записи hub в качестве FileIdentity. Система SHALL NOT записывать данные файла при создании и SHALL NOT перезаписывать существующую запись с тем же именем.

Файл-плейсхолдер SHALL иметь логический размер и время модификации из hub и SHALL оставаться дегидратированным: чтение его данных приводит к колбэку FETCH_DATA.

Ошибка create-примитива на одной записи SHALL влиять только на эту запись: созданная для неё реальная запись удаляется, ошибка фиксируется, остальные записи каталога создаются.

Walk SHALL быть идемпотентным: запись hub, имя которой уже существует в каталоге локально, повторно не создаётся. Классификация занятого имени SHALL быть идентичност-первой: запись, известная индексу по inode, SHALL пропускаться без предупреждения и без дублирования в журнале; запись, не известная индексу, SHALL классифицироваться по STANDARD-информации локальной записи (`CfGetPlaceholderInfo`): если FileIdentity локальной записи равен inode записи hub, запись SHALL усыновляться — индекс пополняется, запись учитывается как пропущенная, локальная запись SHALL NOT создаваться заново и SHALL NOT перезаписываться; если локальная запись не является плейсхолдером, несёт чужой FileIdentity или STANDARD-запрос не дал определённого ответа, запись SHALL считаться конфликтом: пропускается с одним предупреждением на каталог, walk продолжается, локальная запись не изменяется. Атрибутное состояние записи (RECALL_ON_DATA_ACCESS и связанные флаги) SHALL NOT быть решающим признаком классификации. Путь FETCH-наполнения каталога SHALL использовать ту же классификацию. При известном inode SHALL NOT выполняться STANDARD-запрос идентичности.

Транзиентная ошибка листинга каталога SHALL обрабатываться повтором с задержкой от 1с до 30с; перманентная — пропуском поддерева с предупреждением и продолжением walk. Строка `walk complete:` SHALL выводиться ровно один раз: когда очередь пуста и нет каталогов, ожидающих повтора.

Во время работы walk система SHALL выводить строку прогресса с префиксом `walk:` и счётчиками `dirs`, `files`, `skipped`, `conflicts`, `failed`, `pending`, `elapsed` не чаще одного раза в 5 секунд. Усыновлённые записи учитываются в `skipped`; при ненулевом количестве усыновлений система SHALL выводить отдельную строку `walk adopt: entries=<N>`.

#### Scenario: Верхний уровень
- **WHEN** `serve` запускается при доступном hub
- **THEN** записи верхнего уровня hub создаются плейсхолдерами синхронно, до вывода маркера готовности
- **AND** сразу после маркера запускается фоновый walk, начиная с каталогов верхнего уровня

#### Scenario: Дочерний каталог
- **WHEN** фоновый walk обрабатывает дочерний каталог hub
- **THEN** каждая его запись создаётся отдельным create-примитивом: реальная запись и конверсия в плейсхолдер
- **AND** подкаталоги ставятся в очередь walk после создания записей каталога
- **AND** записи, чьи имена уже существуют локально, не создаются повторно

#### Scenario: Перезапуск без дублей
- **WHEN** `serve` запускается повторно на уже заселённом sync root при неизменном hub и сохранённом state-dir
- **THEN** walk пропускает все существующие плейсхолдеры без предупреждений
- **AND** в журнал не добавляется ни одной записи
- **AND** записи, не созданные из-за прерывания предыдущего запуска, создаются

#### Scenario: Состояние созданного файла
- **WHEN** walk создаёт файл-плейсхолдер для записи hub размером N
- **THEN** логический размер плейсхолдера равен N, время модификации равно времени модификации записи hub
- **AND** чтение данных плейсхолдера приводит к колбэку FETCH_DATA

#### Scenario: Отказ конверсии записи
- **WHEN** create-примитив завершается ошибкой на одной записи каталога
- **THEN** созданная для неё реальная запись удаляется, в индекс она не попадает
- **AND** ошибка фиксируется счётчиком `failed` и предупреждением на каталог
- **AND** остальные записи каталога создаются

#### Scenario: Конфликт имён
- **WHEN** в обрабатываемом каталоге локально существует запись, которая не является плейсхолдером, несёт чужой FileIdentity или чей STANDARD-запрос не дал определённого ответа, и в hub есть запись с тем же именем
- **THEN** плейсхолдер для записи hub не создаётся
- **AND** выводится одно предупреждение на каталог с количеством и примерами имён
- **AND** локальная запись не изменяется

#### Scenario: Усыновление синхронизированного плейсхолдера
- **WHEN** рестарт-walk встречает локальную запись, чьи спец-атрибуты очищены фильтром (CF_PLACEHOLDER_STATE=0), но STANDARD-запрос подтверждает плейсхолдер с FileIdentity, равным inode записи hub, и запись отсутствует в индексе
- **THEN** запись усыновляется: индекс пополняется, запись учитывается как пропущенная
- **AND** предупреждение о конфликте не выводится, локальная запись не изменяется
- **AND** выводится строка `walk adopt: entries=<N>`

#### Scenario: Ошибка STANDARD-запроса
- **WHEN** STANDARD-запрос идентичности локальной записи завершается ошибкой
- **THEN** запись считается конфликтом без создания, усыновления и дегидратации
- **AND** следующая классификация этой записи повторяется на последующем walk

#### Scenario: Сбой листинга в глубине
- **WHEN** листинг каталога во время фонового walk завершается транзиентной ошибкой
- **THEN** каталог повторяется с задержкой от 1с до 30с
- **AND** строка `walk complete:` не выводится, пока каталог не обработан
- **AND** доступ к заселённым каталогам и гидрация не прерываются

#### Scenario: Каталог, не достигнутый walk
- **WHEN** пользователь перечисляет каталог-плейсхолдер, который walk ещё не обработал
- **THEN** провайдер не получает колбэк FETCH_PLACEHOLDERS
- **AND** после обработки каталога walk его записи присутствуют в sync root

#### Scenario: Прерывание walk
- **WHEN** `serve` останавливается во время фонового walk
- **THEN** выводится строка `walk cancelled:`, а строка `walk complete:` не выводится
- **AND** при следующем запуске walk создаёт только отсутствующие записи

Verified-by: pkg/cfapi/identity_test.go::TestFileIdentityBytes
Verified-by: pkg/cfapi/identity_test.go::TestIsNotAPlaceholder
Verified-by: pkg/cfprovider/identity_test.go::TestClassifyIdentity
Verified-by: pkg/cfprovider/identity_test.go::TestClassifyOccupiedIdentityFirst
Verified-by: pkg/cfprovider/identity_test.go::TestClassifyOccupiedKnownNoStandardQuery
Verified-by: pkg/cfprovider/identity_test.go::TestClassifyOccupiedAbsentCreates
Verified-by: pkg/cfprovider/identity_test.go::TestBuildPopulatedDir
Verified-by: pkg/cfprovider/walk_test.go::TestWalkAdoptionNormalizesHydratedPlaceholder
Verified-by: pkg/cfprovider/walk_test.go::TestWalkAdoptionDehydratedSkipsNormalization
Verified-by: pkg/cfprovider/walk_test.go::TestWalkExistsReclassifyRestore

### Requirement: Локальные файлы не перезаписываются

Провайдер SHALL NOT перезаписывать и SHALL NOT удалять локальный файл, не являющийся плейсхолдером, при создании плейсхолдеров и при сверке.

#### Scenario: Одноимённый локальный файл
- **WHEN** в sync root лежит локальный файл с именем записи backend
- **THEN** файл остаётся на диске без изменений, в логе есть запись о конфликте

### Requirement: Гидратация по требованию

По запросу FETCH_DATA провайдер SHALL читать данные через `pkg/fs` и передавать их одним вызовом `CfExecute(TRANSFER_DATA)` в страница-выровненном буфере. Каждое задание SHALL завершаться ровно одним `CfExecute`.

#### Scenario: Содержимое совпадает с backend
- **WHEN** вычисляется `sha256sum` файла размером не менее 1 GiB в sync root
- **THEN** результат совпадает с `juicefs clouddrive hash <путь>`

#### Scenario: Частичная гидратация
- **WHEN** читаются первые 4 MiB файла размером не менее 1 GiB
- **THEN** свободное место тома уменьшается менее чем на четверть логического размера файла

#### Scenario: Ровно один ответ на задание
- **WHEN** в тесте задание проходит любые ветви завершения
- **THEN** `CfExecute` вызван для задания ровно один раз

### Requirement: Отмена гидратации

CANCEL_FETCH_DATA SHALL останавливать задание между порциями чтения. Буфер задания SHALL возвращаться в пул.

#### Scenario: Прерванное чтение
- **WHEN** начато чтение крупного файла и дескриптор закрывается до завершения
- **THEN** поступает CANCEL_FETCH_DATA, задание отвечает статусом отмены, число горутин процесса возвращается к значению до чтения

### Requirement: Pin и unpin

Команды `juicefs clouddrive pin` и `unpin` SHALL вызывать `CfSetPinState`; флаг `--recursive` SHALL применять состояние к каталогу рекурсивно. Состояние pin SHALL сохраняться между перезапусками провайдера.

Семантика гидратации pin (проба U5 27.11): pin одиночного файла SHALL инициировать немедленную гидратацию через платформу; рекурсивный pin SHALL применять только состояния pin (гидратация файлов каталога происходит лениво — при обращении к ним при работающем провайдере).

#### Scenario: Pin файла и чтение без провайдера
- **WHEN** выполнен `pin` файла при работающем `serve` (файл гидратирован), затем процесс `serve` завершён, сеть отключена
- **THEN** файл читается целиком, `sha256sum` совпадает с исходным

#### Scenario: Pin каталога
- **WHEN** выполнен `pin <каталог> --recursive`
- **THEN** состояние pinned применено рекурсивно ко всем записям каталога (атрибут pinned виден до обращения)
- **AND** провайдер не получает FETCH_PLACEHOLDERS; гидратация записей происходит при их чтении при работающем `serve`
- **AND** записи, прочитанные при работающем `serve`, остаются читаемыми после его завершения

#### Scenario: Unpin
- **WHEN** выполнен `unpin` файла
- **THEN** запись остаётся в каталоге, занятый файлом объём на диске меньше логического размера

### Requirement: Выгрузка новых и изменённых файлов

После закрытия последнего дескриптора нового или изменённого файла провайдер SHALL выгрузить содержимое локального файла в backend через write-API `pkg/fs`. Затем он SHALL преобразовать новый файл в плейсхолдер либо обновить существующий, пометив его синхронизированным.

#### Scenario: Новый файл
- **WHEN** в sync root создаётся файл и его дескриптор закрывается
- **THEN** `juicefs clouddrive hash <путь>` совпадает с SHA-256 исходного файла, `juicefs clouddrive status <путь>` сообщает «плейсхолдер, in-sync»

#### Scenario: Изменённый плейсхолдер
- **WHEN** приложение изменяет плейсхолдер и закрывает файл
- **THEN** `hash` возвращает хеш нового содержимого, `status <путь>` сообщает in-sync

#### Scenario: Обрыв выгрузки
- **WHEN** процесс `serve` завершается во время выгрузки файла
- **THEN** backend не содержит частичной версии файла, после повторного запуска файл выгружается и `hash` совпадает с локальным

### Requirement: Атомарность версии файла при выгрузке

Версия файла SHALL становиться видимой в backend одним подтверждением метаданных при `Flush` write-API `pkg/fs`. Отложенная выгрузка (write-back) SHALL быть отключена.

#### Scenario: Видимость версии
- **WHEN** выполняется выгрузка файла
- **THEN** до завершения `Flush` `hash` возвращает хеш предыдущей версии либо «не найден», после завершения — хеш новой версии

### Requirement: Распространение удалений, переименований и создания каталогов

Удаление, переименование и создание каталога в sync root SHALL передаваться в backend только для записей, известных провайдеру как плейсхолдеры. Удаление sync root SHALL NOT передаваться в backend.

Уведомление об удалении, путь которого находится в окне супрессии собственного события (мутация применителя событий), SHALL завершаться успешным ответом без обращения к backend и без изменения индекса. Уведомление о переименовании SHALL считаться эхом переноса, выполненного применителем событий, только если его пара путей (старый, новый) совпадает с парой, записанной применителем в пределах окна супрессии; такое эхо SHALL завершаться успешным ответом без обращения к backend и без изменения индекса. Уведомление о переименовании с иной парой путей SHALL обрабатываться как операция пользователя независимо от окна супрессии.

#### Scenario: Удаление плейсхолдера
- **WHEN** пользователь удаляет файл-плейсхолдер
- **THEN** `juicefs clouddrive ls <каталог>` больше не содержит запись

#### Scenario: Удаление локального файла до выгрузки
- **WHEN** удаляется новый локальный файл до завершения выгрузки
- **THEN** `ls` не содержит запись, задание выгрузки отменено

#### Scenario: Переименование
- **WHEN** переименовывается плейсхолдер
- **THEN** `ls` показывает запись под новым именем без старого

#### Scenario: Новый каталог
- **WHEN** в sync root создаётся каталог
- **THEN** `ls` родительского каталога содержит его

#### Scenario: Удаление sync root
- **WHEN** пользователь удаляет каталог sync root
- **THEN** `ls /` не пуст, при повторном запуске serve каталог пересоздаётся и регистрация действует

#### Scenario: Эхо удаления применителя

- **WHEN** применитель событий удалил плейсхолдер, и фильтр доставил уведомление об удалении того же пути
- **THEN** уведомление завершено успешным ответом, обращений удаления к backend нет, индекс не изменён

#### Scenario: Эхо переноса применителя

- **WHEN** применитель событий перенёс запись из O в N, и фильтр доставил уведомление о переименовании с парой путей (O, N)
- **THEN** уведомление завершено успешным ответом, обращений переименования к backend нет, индекс не изменён

#### Scenario: Переименование пользователя в окне

- **WHEN** применитель событий перенёс запись из O в N, затем в пределах окна супрессии пользователь переименовал N в M
- **THEN** переименование N в M передано в backend: `ls` показывает M без N

Verified-by: pkg/cfprovider/ingest_test.go (существующие тесты распространения удаления и переименования)
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsFileDeletedEchoSuppressedInIngest [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsDirDeletedEchoSuppressedInIngest [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsFileRenamedEchoSuppressedInIngest [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_apply_test.go::TestEventsUserRenameAfterApplierRenamePropagated [НОВЫЙ ТЕСТ]

### Requirement: Отложенные операции при недоступном hub

Операция записи, не выполненная из-за недоступности hub, SHALL сохраняться в журнале каталога состояния и повторяться с нарастающей паузой до успеха, в том числе после перезапуска `serve`. Локальная копия файла SHALL оставаться на диске до успешного подтверждения.

#### Scenario: Создание офлайн
- **WHEN** файл создаётся при недоступном hub, затем `serve` перезапускается после восстановления доступа
- **THEN** `hash` совпадает с локальным файлом, `status <путь>` сообщает in-sync, журнал не содержит операций

#### Scenario: Удаление офлайн
- **WHEN** плейсхолдер удаляется при недоступном hub, затем доступ восстанавливается
- **THEN** после повтора `ls` не содержит запись

### Requirement: Сверка при старте

Сверка при старте serve SHALL состоять из локальной части и части по листингу hub.

Локальная часть SHALL выполняться без запросов листинга к hub: ставить в очередь
выгрузки локальные файлы без плейсхолдера и плейсхолдеры вне состояния in-sync, а в
очередь удаления — записи индекса, отсутствующие на диске в перечисленных локально
каталогах.

Часть по листингу hub SHALL в полном обходе: walk SHALL сверять каждую свою
запись-файл (известную индексу или усыновлённую) с записью hub по размеру (строго) и
временем модификации (с допуском 2 секунды): при совпадении — без мутаций и строк
журнала; при более новом локальном файле — постановка в очередь выгрузки существующим
механизмом (при `--read-only` — только предупреждение; при out-of-sync по фильтру —
ветка остаётся за очередью выгрузки сверки); при более новой записи hub — ревалидация
плейсхолдера: обновление size/mtime с дегидратацией (`CfUpdatePlaceholder`,
`UpdateFlagVerifyInSync|UpdateFlagDehydrate`) после супрессии собственного
watcher-события, а для pinned записи — с сохранением pinned и повторной гидратацией
(содержимое новой версии доступно офлайн); при разошедшемся размере и времени в
пределах допуска — пропуск с предупреждением без мутаций. Локальная запись с
невыгруженными правками при более новой записи hub SHALL сначала сохраняться
конфликтной копией по правилу требования «Конфликтные копии» capability
`domain-cfapi-events-consumer`, затем ревалидироваться; при невозможности создать копию —
пропуск с предупреждлением. Каталоги SHALL быть исключены из сверки свежести. Сверка
SHALL NOT писать в индекс и SHALL быть идемпотентной: рестарт без изменений выводит
ноль строк свежести. Строка `walk fresh: revalidated=<N> queued-upload=<N>
readonly=<N> pinned=<N> ambiguous=<N> out-of-sync=<N>` SHALL выводиться при ненулевой
сумме счётчиков; `pinned` SHALL считать обновлённые pinned-записи.

Режим при запуске SHALL выбираться так: флаг `--events-subscription` выключен — полный
обход через `StartWalk`, как до этого изменения; флаг включён, курсор подписки
подтверждён, полный обход завершался в пределах периода периодического обхода
(`last_full_walk_at` в `events.cursor` свежая) и незавершённого обхода нет — только
локальная часть через `RunLocalScan`, листинг hub не запрашивается; флаг включён и
курсора нет, курсор отклонён, канал в `degraded` на старте, отметка полного обхода
отсутствует или устарела либо прошлый полный обход не завершён — полный обход через
`RunWalk`.

При включённом флаге полный обход SHALL удалять локальные own-плейсхолдеры in-sync (в
том числе pinned), без операций журнала, отсутствующие в успешно полученном листинге
своего каталога. Каталог, листинг которого не получен, SHALL обходиться без удалений.

#### Scenario: Восстановление после сбоя

- **WHEN** serve запускается после сбоя, в sync root есть изменённый плейсхолдер вне in-sync и удалённый плейсхолдер в наполненном каталоге
- **THEN** первый выгружается, второй удаляется в backend

#### Scenario: Правка с другой машины подтягивается на рестарте

- **WHEN** файл-плейсхолдер изменён клиентом с другой машины при выключенном serve (размер или время записи hub новее локального), затем serve перезапускается
- **THEN** при выключенном флаге `--events-subscription` walk ревалидирует плейсхолдер: size/mtime обновлены, локальный контент дегидратирован
- **AND** при включённом флаге и подтверждённом курсоре запись обновляется повтором событий с сохранённого курсора, а при отклонённом курсоре, устаревшей отметке полного обхода или незавершённом обходе — полным обходом
- **AND** первое чтение файла возвращает новую версию содержимого (FETCH_DATA)

#### Scenario: Локальная правка при выключенном serve выгружается

- **WHEN** гидратированный файл-плейсхолдер изменён локально при выключенном serve (локальный mtime новее записи hub), затем serve перезапускается
- **THEN** при любом режиме локальная часть сверки ставит файл в очередь выгрузки
- **AND** после выгрузки содержимое и время доступны другим клиентам

#### Scenario: Рестарт без изменений

- **WHEN** serve перезапускается на неизменном корне
- **THEN** строка `walk fresh:` не выводится, ни один плейсхолдер не обновляется и не ставится в очередь

#### Scenario: Pinned устарел

- **WHEN** ревалидация встречает pinned-плейсхолдер in-sync с более новой записью hub
- **THEN** плейсхолдер обновлён до записи hub (size/mtime), запись остаётся pinned, содержимое новой версии гидратировано, счётчик `pinned` увеличен

#### Scenario: Двусторонняя правка

- **WHEN** размер локального файла и записи hub разошлись, а время модификации в пределах допуска
- **THEN** пропуск с предупреждением, без мутаций

#### Scenario: Старт с подтверждённым курсором без листинга hub

- **WHEN** serve запущен с `--events-subscription`, `events.cursor` с принятым курсором и отметкой полного обхода моложе 24 часов
- **THEN** `StartWalk` и `RunWalk` не вызваны, `RunLocalScan` вызван один раз, запросов листинга hub нет

#### Scenario: Устаревший листинг не вызывает выгрузку

- **WHEN** при включённом флаге walk видит own-плейсхолдер in-sync без операций журнала с mtime новее записи листинга
- **THEN** очередь выгрузки не изменилась, счётчик `stale_listing` увеличен

#### Scenario: Призрак удаляется полным обходом

- **WHEN** при включённом флаге локальный own-плейсхолдер in-sync (pinned или нет), без операций журнала, отсутствует в листинге hub
- **THEN** плейсхолдер и запись индекса удалены

#### Scenario: Старт с подтверждённым курсором и устаревшей отметкой

- **WHEN** serve запущен с `--events-subscription`, `events.cursor` с принятым курсором и без отметки полного обхода (или отметка старше 24 часов, или прошлый обход не завершён)
- **THEN** `RunWalk` вызван один раз до перехода канала в `live`, `RunLocalScan` не вызван

#### Scenario: Правленная запись при более новой записи hub

- **WHEN** ревалидация встречает own-плейсхолдер вне in-sync с более новой записью hub
- **THEN** создана конфликтная копия локальной записи, плейсхолдер обновлён до записи hub, счётчик `revalidated` увеличен

Verified-by: pkg/cfprovider/freshness_test.go::TestCompareVersion
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessEqualNoMutations
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessStatError
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessDirSkipped
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessPathMismatchSkipped
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessLocalNewerQueuesUpload
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessLocalNewerReadOnly
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessLocalNewerOutOfSyncLeftToReconcile
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessBackendNewerRevalidates
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessBackendNewerOutOfSyncSkips
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessAmbiguousSkipsNoMutations
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessStateUnavailableSkips
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessAdoptDivergedSkipsNormalization
Verified-by: pkg/cfprovider/walk_test.go::TestWalkIdempotentSecondRun
Verified-by: TestEventsRunLiveSkipsHubWalk [fix-cfapi-events-reconcile-schedule]
Verified-by: TestRunLocalScanQueuesPlainAndOutOfSync [НОВЫЙ ТЕСТ]
Verified-by: TestWalkLocalNewerInSyncNoJournalSkipsUpload [НОВЫЙ ТЕСТ]
Verified-by: TestWalkRemovesGhostPlaceholders [fix-cfapi-events-v02-semantics: сценарий «Призрак удаляется полным обходом» без pinned остаётся в силе]
Verified-by: TestEventsStartupStaleMarkRunsFullWalk [fix-cfapi-events-reconcile-schedule]
Verified-by: TestEventsStartupFreshMarkArmsReconcileFromMark [fix-cfapi-events-reconcile-schedule]
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessBackendNewerPinnedRevalidates [ЗАМЕНЯЕТ TestCheckFreshnessBackendNewerPinnedSkips, fix-cfapi-events-v02-semantics]
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessBackendNewerOutOfSyncConflictCopy [ЗАМЕНЯЕТ TestCheckFreshnessBackendNewerOutOfSyncSkips, fix-cfapi-events-v02-semantics]
Verified-by: pkg/cfprovider/events_walk_test.go::TestWalkRemovesPinnedGhost [НОВЫЙ ТЕСТ, fix-cfapi-events-v02-semantics; гейт Q6]

### Requirement: Изоляция пула гидратации

Гидратация и выгрузка SHALL выполняться разными пулами. Воркеры гидратации SHALL NOT вызывать `CfHydratePlaceholder`, `CfSetPinState` и write-API `pkg/fs`.

#### Scenario: Выгрузка ожидает гидратации
- **WHEN** в тесте все воркеры выгрузки ожидают данных гидратации
- **THEN** задания FETCH_DATA продолжают выполняться

### Requirement: Режим без записи

Флаг `--read-only` команды `serve` SHALL отключать передачу локальных изменений в backend.

#### Scenario: Файл в режиме без записи
- **WHEN** `serve --read-only` и в sync root создаётся файл
- **THEN** `ls` не содержит запись, файл остаётся на диске без изменений

### Requirement: Сборка прототипа с CGO

Прототип SHALL собираться командой `CGO_ENABLED=1 go build ./cmd` под mingw gcc без изменений `pkg/compress`.

#### Scenario: Сборка
- **WHEN** выполняется `CGO_ENABLED=1 go build ./cmd`
- **THEN** исполняемый файл создан, `git diff agio-drive-v2 -- pkg/compress` пуст

### Requirement: Использование существующих механизмов доступа

Доступ к метаданным SHALL выполняться через `meta.NewClient` с URI `grpc://` и параметрами `oidc-*`. Учётные данные объектного хранилища SHALL получаться теми же STS-провайдерами, что в `juicefs mount` (`cmd/render_mount.go`, `cmd/sts_refresher.go`). Bucket и параметры хранения SHALL браться из format, отданного hub. Новый код получения учётных данных SHALL отсутствовать.

#### Scenario: Механизмы доступа не изменены
- **WHEN** выполняется `git diff agio-drive-v2 -- pkg/meta pkg/chunk cmd/sts_refresher.go`
- **THEN** вывод пуст, в каталоге `specs/` этого change есть только `domain-cfapi-provider`

### Requirement: Cleanup-режим осиротевших плейсхолдеров

Команда `juicefs clouddrive cleanup --root <корень>` SHALL анализировать каталог корня без подключённого провайдера и без мутаций (dry-run по умолчанию): классифицировать каждую запись по STANDARD-информации (плейсхолдер / не-плейсхолдер / неизвестно / ссылка) и выводить отчёт с счётчиками и планом действий. При работающем провайдере на корне (или вложенном живом sync root) команда SHALL отказывать без мутаций.

#### Scenario: Dry-run без мутаций
- **WHEN** выполняется `cleanup --root X` без флагов на корне с осиротевшими плейсхолдерами
- **THEN** выводится отчёт классификации и план, файловая система, реестр и state-dir не изменяются

#### Scenario: Провайдер работает
- **WHEN** выполняется `cleanup --root X` при живом `serve` на этом корне
- **THEN** команда завершается отказом до первой мутации

Verified-by: pkg/cfprovider/cleanup_test.go::TestCleanupClassifyAndDryRun
Verified-by: pkg/cfprovider/cleanup_test.go::TestCleanupByAttributesFallback
Verified-by: pkg/cfprovider/cleanup_test.go::TestCleanupDryRunNestedLiveRootSkips
Verified-by: pkg/cfprovider/cleanup_test.go::TestCleanupApplyNestedLiveRootRefuses
Verified-by: pkg/cfprovider/cleanup_test.go::TestCleanupRefuseMutexHeld
Verified-by: pkg/cfprovider/cleanup_test.go::TestCleanupRefusePreconditions
Verified-by: pkg/cfprovider/cleanup_test.go::TestCleanupStateDirUntouched

### Requirement: Уровни применения cleanup

С мутационными флагами SHALL применяться уровни: `--apply` — revert плейсхолдеров в обычные записи через `CfRevertPlaceholder` с пост-проверкой; `--apply --delete-files` — дополнительно удаление подтверждённо-reverted записей, а при отказе revert'а (живой факт U-C1: revert — provider-mediated, на мёртвом провайдере HRESULT 0x80070194) — прямое удаление доказанно дегидратированных сирот (контент в backend, fallback `removed-direct`; каталог — только пустой) с пост-проверкой отсутствия; гидратированная сирота при отказе revert'а SHALL давать ошибку с rescue-указанием (возможен локальный контент, отсутствующий в backend) и SHALL NOT удаляться; запись, классифицированная только по атрибутам (STANDARD не дал доказательства), SHALL NOT удаляться через fallback; `--apply --delete-files --unregister` — дополнительно снятие регистрации sync root и очистка ключа реестра, выполняемое ПОСЛЕДНИМ шагом после revert/удалений (CfUnregisterSyncRoot удаляет дегидратированные скелеты и материализует гидратированные). Команда SHALL NOT удалять записи, не бывшие плейсхолдерами; SHALL NOT использовать рекурсивное удаление каталогов; каталоги SHALL удаляться только пустыми. Применение к реальным корням SHALL выполняться владельцем отдельно (в настоящем change — только dry-run проверка).

#### Scenario: Revert и удаление
- **WHEN** выполняется `cleanup --root X --apply --delete-files` на dry-run-плане с плейсхолдерами
- **THEN** каждый плейсхолдер revertnut и после подтверждения удалён
- **AND** обычные файлы и каталоги с обычными файлами внутри сохранены

#### Scenario: Сирота с мёртвым провайдером
- **WHEN** revert дегидратированного плейсхолдера падает (провайдер не отвечает) и передан `--delete-files`
- **THEN** запись удаляется напрямую с пост-проверкой отсутствия и учитывается как `removed-direct`
- **AND** гидратированная сирота в том же прогоне даёт ошибку с rescue-указанием и остаётся на месте

#### Scenario: Идемпотентность
- **WHEN** cleanup выполняется повторно после успешного применения
- **THEN** dry-run показывает ноль плейсхолдеров

Verified-by: pkg/cfapi/operations_test.go::TestRevertPlaceholderByPathPlainFile
Verified-by: pkg/cfprovider/cleanup_test.go::TestCleanupApplyRevertNoDelete
Verified-by: pkg/cfprovider/cleanup_test.go::TestCleanupApplyDeleteFiles
Verified-by: pkg/cfprovider/cleanup_test.go::TestCleanupApplyDirRevertBlocked
Verified-by: pkg/cfprovider/cleanup_test.go::TestCleanupPostCheckKeepsFile
Verified-by: pkg/cfprovider/cleanup_test.go::TestCleanupRegisteredRequiresUnregister
Verified-by: pkg/cfprovider/cleanup_test.go::TestCleanupUnregisterAfterRevert
Verified-by: pkg/cfprovider/cleanup_test.go::TestCleanupDehydratedFallbackDirectRemove
Verified-by: pkg/cfprovider/cleanup_test.go::TestCleanupHydratedRevertFailureKeepsError
Verified-by: pkg/cfprovider/cleanup_test.go::TestCleanupIdempotentSecondRun

### Requirement: Дегидратация по API-пути (NOTIFY_DEHYDRATE)

Провайдер SHALL регистрировать `CF_CALLBACK_TYPE_NOTIFY_DEHYDRATE` в таблице колбэков `CfConnectSyncRoot`: фильтр в API-пути дегидратации (`CfDehydratePlaceholder`) посылает провайдеру уведомление и блокирует вызывающий процесс до `CF_OPERATION_TYPE_ACK_DEHYDRATE`, поэтому отсутствие регистрации и ACK блокирует дегидратацию навсегда (расследование 29.11: таймаут 60 с сбрасывается любой операцией провайдера на соединении). `CF_CALLBACK_TYPE_NOTIFY_DEHYDRATE_COMPLETION` SHALL NOT регистрироваться (информационный, optional по cfapi.h).

Обработчик уведомления SHALL отвечать ровно одним ACK с `CompletionStatus=StatusSuccess` и без действий в backend: к моменту in-sync контент записи уже в backend (инвариант выгрузки), DehydrationPolicy при регистрации не задаётся, validate-политики нет. ACK SHALL быть безусловным, в том числе в read-only-режиме провайдера (дегидратацию выполняет фильтр, провайдеру распространять нечего). Переполнение очереди задания трактуется как в остальных notify-классах: задание отбрасывается без блокировки колбэка (blocked-style уведомление при этом остаётся без ответа — известный trade-off этапа 1, принятый для всех notify-очередей единообразно).

#### Scenario: CLI dehydrate завершается
- **WHEN** выполняется `placeholder dehydrate` по in-sync плейсхолдеру под корнем живого провайдера
- **THEN** `CfDehydratePlaceholder` завершается за доли секунды: провайдер отвечает ACK_DEHYDRATE немедленно
- **AND** запись остаётся плейсхолдером с контентом в backend (RECALL_ON_DATA_ACCESS, UNPINNED)

#### Scenario: Ровно один ACK, backend нетронут
- **WHEN** диспетчер доставляет задание NOTIFY_DEHYDRATE
- **THEN** отправляется ровно один ACK_DEHYDRATE со StatusSuccess, независимо от режима провайдера
- **AND** backend, индекс и журнал не затрагиваются

Verified-by: pkg/cfapi/dispatcher_test.go::TestDispatcherNotifyDehydrateQueue
Verified-by: pkg/cfprovider/ingest_test.go::TestNotifyDehydrateAcksSuccessOnce
Verified-by: pkg/cfprovider/ingest_test.go::TestNotifyDehydrateReadOnlyStillAcks
Verified-by: pkg/cfapi/dispatcher_test.go::TestCallbackTable
Verified-by: pkg/cfprovider/provider_test.go::TestProviderStartStop

### Requirement: Счётчики прогресса

`clouddrive serve` SHALL вести неотрицательные счётчики с момента старта процесса: гидрация — `active` (задания FETCH в работе), `queued` (ожидающие, без active), `done` (завершённые задания), `failed` (неудачные задания), `bytes` (прочитанные байты); выгрузка — `active` (выгрузки в работе), `queued` (файлы, ожидающие выгрузки, без active), `done` (файлы, доведённые до in-sync), `failed` (неудачные выгрузки), `bytes` (выгруженные байты).

#### Scenario: Монотонность
- **WHEN** завершаются задания гидрации и выгрузки
- **THEN** `done` и `bytes` только растут, `active` и `queued` неотрицательны

Verified-by: pkg/cfprovider/progress_test.go::TestHydrateCounters
Verified-by: pkg/cfprovider/progress_test.go::TestIngestCounters
Verified-by: pkg/cfprovider/progress_test.go::TestProgressSnapshotQueuedNonNegative

### Requirement: Периодический маркер гидрации

Пока `active>0` или `queued>0`, движок SHALL выводить раз в 2 секунды строку `[progress] hydrate: active=<int> queued=<int> done=<int> failed=<int> bytes=<int>`. По завершении серии SHALL выводиться одна финальная строка с `active=0 queued=0`. В простое строка SHALL NOT выводиться.

#### Scenario: Серия pin
- **WHEN** в живой serve поступают задания FETCH (например, от `clouddrive pin --recursive`), затем очередь исчерпана
- **THEN** в выводе есть строки с шагом 2 секунды и одна финальная с `active=0 queued=0`

Verified-by: pkg/cfprovider/progress_test.go::TestProgressEmissionRule
Verified-by: pkg/cfprovider/progress_test.go::TestProgressReporterFakeTicker

### Requirement: Периодический маркер выгрузки

Аналогично для выгрузки: пока `active>0` или `queued>0`, движок SHALL выводить раз в 2 секунды строку `[progress] ingest: active=<int> queued=<int> done=<int> failed=<int> bytes=<int>` плюс одну финальную строку серии с `active=0 queued=0`.

#### Scenario: Копирование папки
- **WHEN** пользователь копирует папку в маунт и файлы проходят выгрузку
- **THEN** в выводе есть строки с шагом 2 секунды, `done` растёт по мере перехода файлов в in-sync, в конце финальная строка с `active=0`

Verified-by: pkg/cfprovider/progress_test.go::TestProgressEmissionRule
Verified-by: pkg/cfprovider/progress_test.go::TestProgressReporterFakeTicker
Verified-by: pkg/cfprovider/progress_test.go::TestIngestCounters

### Requirement: Финальный маркер walk с полной статистикой

Строки `walk complete:` и `walk cancelled:` SHALL содержать тот же набор ключей, что и периодическая строка `walk:` (`dirs`, `files`, `skipped`, `conflicts`, `failed`, `pending`, `elapsed`), ровно один раз за walk.

#### Scenario: Короткий walk
- **WHEN** walk длится меньше 5 секунд (периодических строк `walk:` нет)
- **THEN** строка `walk complete:` содержит итоговые `files` и `dirs`

Verified-by: pkg/cfprovider/walk_test.go::TestWalkCompleteFinalLineKeys
Verified-by: pkg/cfprovider/walk_test.go::TestWalkCancel

### Requirement: Формат и уровень маркеров

Маркеры прогресса SHALL выводиться уровнем INFO без флага verbose, одной строкой, с фиксированным порядком ключей, без кавычек и путей файлов в значениях.

#### Scenario: Уровень по умолчанию
- **WHEN** serve запущен без verbose
- **THEN** строки `[progress] hydrate:` и `[progress] ingest:` присутствуют в выводе процесса

Verified-by: pkg/cfprovider/progress_test.go::TestFormatProgressGolden

### Requirement: Точки входа обхода

`StartWalk` SHALL оставаться одноразовым за запуск с защитой `walkStarted` и сбросом
только в `Stop()`. Тело BFS SHALL быть вынесено в `walkCore`, используемое всеми
точками входа с теми же четырьмя воркерами и тем же инвариантом безопасного создания.
`RunWalk(ctx)` SHALL выполнять полный обход, возвращаться по завершении, быть
отменяемым через ctx и возвращать `ErrWalkRunning`, если другой обход выполняется.
`RunLocalScan(ctx)` SHALL выполнять локальную часть сверки без запросов листинга hub.

#### Scenario: Повторный обход без Stop

- **WHEN** `RunWalk` вызван дважды после завершения первого обхода
- **THEN** оба обхода выполнены и вернули nil

#### Scenario: Обходы не пересекаются

- **WHEN** `RunWalk` вызван во время выполнения другого обхода
- **THEN** второй вызов вернул `ErrWalkRunning` без запуска BFS

#### Scenario: StartWalk одноразовый

- **WHEN** `StartWalk` вызван дважды за запуск
- **THEN** второй вызов не запускает обход

Verified-by: TestRunWalkReentrantAndExclusive [НОВЫЙ ТЕСТ], TestProviderWithoutEventsStartsWalk [НОВЫЙ ТЕСТ]

### Requirement: Согласование обхода с применителем

Во время выполнения обхода применитель событий SHALL записывать каждый мутируемый путь в
журнал касаний с номером последовательности — до начала мутации и повторно после её
завершения. Обход — полный обход и локальная часть сверки `RunLocalScan` — SHALL
запоминать номер последовательности на старте и перед мутацией записи пропускать её, если
путь записи или какой-либо её родительский каталог записан в журнал касаний после старта
обхода; пропуск SHALL учитываться счётчиком. Журнал касаний SHALL хранить до 32768 записей;
при переполнении текущий обход SHALL отменяться и перезапускаться, не более двух
перезапусков на запуск, далее — без журнала касаний с Warn и счётчиком. Вне выполнения
обхода журнал касаний SHALL очищаться.

#### Scenario: Путь, изменённый применителем, обход не мутирует

- **WHEN** применитель удалил файл по пути P после начала обхода, а обход получает листинг, содержащий P
- **THEN** плейсхолдер по P не создан, счётчик пропусков увеличен

#### Scenario: Каталог, перенесённый применителем

- **WHEN** применитель перенёс каталог D после начала обхода, а обход обрабатывает запись D/x
- **THEN** запись D/x пропущена

#### Scenario: Переполнение

- **WHEN** во время обхода применитель мутировал 32769 путей
- **THEN** обход отменён и перезапущен; после третьего переполнения продолжен без журнала касаний с Warn

#### Scenario: Мутация в работе

- **WHEN** применитель удалил локальный файл записи, но ещё не снял её запись индекса, а очередь удаления сверки рассматривает эту запись
- **THEN** операция удаления в журнал не поставлена, счётчик пропусков увеличен

#### Scenario: Локальная часть сверки

- **WHEN** во время `RunLocalScan` применитель мутировал путь, который локальная часть сверки собиралась поставить в очередь удаления
- **THEN** запись пропущена, как в полном обходе

Verified-by: TestWalkTouchLogSkipsTouchedPaths [НОВЫЙ ТЕСТ], TestWalkTouchLogPrefixSkip [НОВЫЙ ТЕСТ], TestWalkTouchLogOverflowRestartsWalk [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/events_walk_test.go::TestLocalScanSkipsTouchedEntries [НОВЫЙ ТЕСТ, fix-cfapi-events-echo-identity]

### Requirement: Ключ задания выгрузки

Каждое задание, которое сверка ставит в очередь выгрузки (локальная часть сверки `RunLocalScan` и `reconcileDir` полного обхода), SHALL использовать в качестве ключа задания полный относительный путь записи в нижнем регистре — тот же формат, что у заданий классификации закрытия, сверки свежести и повторов журнала. Коалесцирование SHALL объединять только задания одной и той же записи: одноимённые записи разных каталогов SHALL ставиться как отдельные задания и SHALL выгружаться оба.

#### Scenario: Одноимённые записи в локальной сверке

- **WHEN** локальная часть сверки находит `a/doc.txt` без плейсхолдера и `b/doc.txt` — плейсхолдер вне in-sync
- **THEN** в очередь выгрузки переданы два задания с ключами `/a/doc.txt` и `/b/doc.txt`

#### Scenario: Одноимённые записи в reconcileDir

- **WHEN** `reconcileDir` вызывается для двух каталогов, в каждом есть одноимённая запись, подлежащая выгрузке
- **THEN** поставлены два задания с ключами, равными нижнему регистру полных путей записей

#### Scenario: Одноимённые записи не схлопываются

- **WHEN** коалесер получает задания с ключами `/a/doc.txt` и `/b/doc.txt` до истечения задержки
- **THEN** в пул выгрузки выходят оба задания

Verified-by: pkg/cfprovider/events_walk_test.go::TestLocalScanQueuesUploadKeyedByPath [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/reconcile_test.go::TestReconcileQueuesUploadKeyedByPath [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/ingest_test.go::TestDebouncerKeepsSameNameInDifferentDirs [НОВЫЙ ТЕСТ]

### Requirement: Идентичность при повторе удаления

Повтор удаления из журнала операций, операция которого несёт ненулевой inode, SHALL перед обращением к backend сверять inode записи backend по пути операции. Запись backend с иным inode SHALL NOT удаляться: операция снимается с учёта как исполненная, устаревшая запись индекса снимается, пишется предупреждение. При совпадении inode, нулевом inode операции или недоступном запросе записи SHALL выполняться удаление по пути, как прежде.

#### Scenario: По пути другой inode

- **WHEN** операция удаления несёт inode 41, а по её пути в backend находится запись с inode 42
- **THEN** удаления в backend нет, операция снята, записи 41 в индексе нет

#### Scenario: Inode совпадает

- **WHEN** inode записи backend совпадает с inode операции
- **THEN** запись удалена в backend, как прежде

#### Scenario: Inode операции неизвестен

- **WHEN** операция удаления несёт нулевой inode
- **THEN** запись удаляется в backend по пути, как прежде

Verified-by: pkg/cfprovider/journal_test.go::TestJournalDeleteVerifiesInode [НОВЫЙ ТЕСТ]
