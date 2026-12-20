# Spec Delta

## ADDED Requirements

### Requirement: Квитанция полноты источника при коммите выгрузки

Провайдер SHALL подтверждать версию выгрузки (`Truncate` и `Flush` write-API `pkg/fs`)
только при одновременном выполнении условий: прочитано байтов ровно столько, сколько было
в источнике на открытии; размер и mtime источника по дескриптору после чтения равны размеру
и mtime на открытии; пробы открытия источника без совместной записи до и после чтения
успешны. `Truncate` SHALL передавать число прочитанных байтов.

#### Scenario: Источник вырос во время чтения

- **WHEN** между открытием источника и концом чтения источник вырос — прочитано больше байтов, чем было на открытии
- **THEN** `Truncate` и `Flush` не вызываются, операция `OpUpload` пути ожидает в журнале
- **AND** в логе есть маркер `ingest_source_unstable` с reason=grew

#### Scenario: Источник изменил mtime

- **WHEN** размер источника после чтения равен размеру на открытии, а mtime по дескриптору отличается от mtime на открытии
- **THEN** `Truncate` и `Flush` не вызываются, операция `OpUpload` пути ожидает в журнале
- **AND** в логе есть маркер `ingest_source_unstable` с reason=mtime

#### Scenario: Источник открыт на запись до чтения

- **WHEN** проба открытия источника без совместной записи до чтения отвечает нарушением совместного доступа
- **THEN** содержимое источника не читается, `Create` и `OpenWrite` не вызываются
- **AND** операция `OpUpload` пути ожидает в журнале, кулдаун пути поставлен, в логе есть маркер `ingest_source_unstable` с reason=writer

#### Scenario: Писатель появился во время чтения

- **WHEN** проба до чтения успешна, а проба после чтения отвечает нарушением совместного доступа
- **THEN** `Truncate` и `Flush` не вызываются, финализация не выполняется, операция `OpUpload` пути ожидает в журнале
- **AND** в логе есть маркер `ingest_source_unstable` с reason=writer

#### Scenario: Источник полон и неподвижен

- **WHEN** все условия квитанции выполнены
- **THEN** `Truncate` вызывается с числом прочитанных байтов, выгрузка и финализация выполняются как раньше
- **AND** маркер `ingest_source_unstable` в логе отсутствует

Verified-by: pkg/cfprovider/ingest_test.go::TestRunIngestUnstableSourceNotCommitted [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/ingest_test.go::TestRunIngestWriterProbeDefersUpload [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/ingest_test.go::TestRunIngestStableSourceCommitsBytesRead [НОВЫЙ ТЕСТ]

### Requirement: Намерение выгрузки в журнале

Провайдер SHALL записывать операцию `OpUpload` пути в журнал операций до первого вызова
записи в backend по задаче выгрузки и SHALL снимать её по завершении задачи с успехом,
пропуском гейтом или отказом гварда. При отказе задачи и при остановке `serve` операция
SHALL оставаться в журнале. Replayer SHALL NOT запускать выгрузку по `OpUpload` пути с
идущей выгрузкой.

#### Scenario: Успешная выгрузка

- **WHEN** задача выгрузки завершена финализацией
- **THEN** записи `OpUpload` пути в журнале нет, в файле журнала нет строки этого ключа

#### Scenario: Обрыв выгрузки

- **WHEN** процесс `serve` остановлен после открытия backend-сессии выгрузки и до её завершения
- **THEN** в файле журнала ровно одна строка `OpUpload` пути

#### Scenario: Replayer и идущая выгрузка

- **WHEN** replayer выбирает `OpUpload` пути, по которому идёт выгрузка
- **THEN** вторая задача выгрузки пути не запускается, операция остаётся в журнале
- **AND** предупреждение `moved to tail` и счётчик ротаций не используются

#### Scenario: Удаление источника после начала записи

- **WHEN** источник удалён после `Create` записи backend и до подтверждения версии
- **THEN** в журнале ожидает `OpDelete` с inode созданной записи, операции `OpUpload` пути нет

#### Scenario: Пропуск гейтом

- **WHEN** задача снята гейтом без выгрузки (in-sync плейсхолдер, известный неизменённый файл)
- **THEN** намерение `OpUpload` пути снято

#### Scenario: Файл с постоянно открытым дескриптором

- **WHEN** задача выгрузки отложена пробой писателя, а дескриптор источника остаётся открытым на запись
- **THEN** в журнале ровно одна операция `OpUpload` пути, повторные пробы новых строк не добавляют
- **AND** поле `queued` прогресс-маркера `[progress] ingest:` учитывает эту операцию

Verified-by: pkg/cfprovider/ingest_test.go::TestRunIngestIntentAckedOnSuccess [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/ingest_test.go::TestRunIngestIntentLeftOnFailure [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/ingest_test.go::TestRunIngestCancelAfterCreateQueuesDelete [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/journal_test.go::TestJournalReplaySkipsInFlightUpload [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/ingest_test.go::TestRunIngestWriterProbeDefersUpload [НОВЫЙ ТЕСТ — сценарий «Файл с постоянно открытым дескриптором»]

### Requirement: Квитанция коммита и финализирующий повтор

После подтверждённых `Truncate` и `Flush` операция `OpUpload` пути SHALL нести размер и
mtime источника подтверждённой версии и признак подтверждения. Replay операции с
признаком SHALL NOT записывать данные в backend и SHALL выполнять только финализацию,
когда локальный файл совпадает с квитанцией по размеру и mtime, а запись backend — по
размеру. Повторный проход по уже финализированной операции SHALL завершаться без
обращений записи к backend и с маркером `journal_upload_noop`.

#### Scenario: Финализация не завершена до остановки

- **WHEN** `serve` остановлен между подтверждённым `Flush` и финализацией, затем запущен
- **THEN** replay не вызывает `Create`, `OpenWrite`, `Pwrite`, `Truncate` и `Flush`
- **AND** финализация выполнена, операция снята с учёта

#### Scenario: Второй проход

- **WHEN** операция с признаком подтверждения реплеится после завершённой финализации
- **THEN** обращений записи к backend нет, новых строк в журнале нет
- **AND** в логе есть маркер `journal_upload_noop`

#### Scenario: Файл изменён после подтверждения

- **WHEN** размер или mtime локального файла отличаются от квитанции операции
- **THEN** выполняется обычный путь выгрузки под гвардами источника

#### Scenario: Запись backend изменилась

- **WHEN** размер записи backend отличен от размера в квитанции операции
- **THEN** выполняется обычный путь выгрузки под гвардами источника

Verified-by: pkg/cfprovider/journal_test.go::TestJournalReplayFlushedOpFinalizesWithoutUpload [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/journal_test.go::TestJournalReplayFlushedOpBusyAtReplay [НОВЫЙ ТЕСТ — сценарий «Финализация не завершена до остановки»: файл занят при повторе — пауза цикла без перезалива]
Verified-by: pkg/cfprovider/journal_test.go::TestJournalReplaySecondPassNoop [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/journal_test.go::TestJournalReplayFlushedOpChangedSourceUploads [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/journal_test.go::TestJournalReplayFlushedOpBackendChanged [НОВЫЙ ТЕСТ — сценарий «Запись backend изменилась»: короче — достраивается, длиннее — гвард регресса]

### Requirement: Запрет регресса версии для непричинных задач выгрузки

Задача выгрузки, поставленная replay'ем журнала или сверкой, SHALL сниматься без записи в
backend, когда по пути есть запись backend размером больше размера источника, а mtime
источника не новее mtime записи более чем на 2 секунды. Задачи от событий закрытия и
записи пользователя SHALL обрабатываться как прежде. Отказ SHALL записываться
предупреждением с путём и причиной (маркер `upload-guard-refused reason=version-regression`).

#### Scenario: Replay с коротким устаревшим источником

- **WHEN** replay исполняет `OpUpload` пути; запись backend имеет размер 1 073 741 824 байта, источник — 67 108 864 байта, mtime источника не новее mtime записи более чем на 2 секунды
- **THEN** `Create`, `OpenWrite`, `Pwrite`, `Truncate` и `Flush` не вызываются, операция снята с учёта
- **AND** в логе есть предупреждение с путём и маркером `upload-guard-refused reason=version-regression`

#### Scenario: Replay достраивает частичную регистрацию

- **WHEN** replay исполняет `OpUpload` пути, источник длиннее записи backend
- **THEN** выгрузка выполняется, запись backend получает размер источника

#### Scenario: Локальная правка новее записи

- **WHEN** непричинная задача встречает источник короче записи backend и mtime источника новее mtime записи более чем на 2 секунды
- **THEN** выгрузка выполняется, запись backend получает размер источника

#### Scenario: Задача от события пользователя

- **WHEN** задача поставлена классификатором закрытия, источник короче записи backend и не новее её по mtime
- **THEN** выгрузка выполняется как раньше

#### Scenario: Запись backend недоступна

- **WHEN** листинг backend вернул ошибку или записи по пути нет
- **THEN** решение принимается по прежним правилам без маркера `version-regression`

Verified-by: pkg/cfprovider/journal_test.go::TestJournalReplayShorterStaleSourceRefused [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/journal_test.go::TestJournalReplayLongerSourceUploads [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/ingest_test.go::TestRunIngestOriginRegressionGuardTable [НОВЫЙ ТЕСТ]

### Requirement: Постоянство регистра незакоммиченных гидратаций

Записи регистра незакоммиченных FETCH-гидраций SHALL сохраняться в файле
`needsresize.journal` каталога состояния: повторная регистрация того же пути с теми же
размерами SHALL NOT добавлять строку; при коммите и истечении срока файл SHALL
переписываться без записи (временный файл с заменой). При старте `serve` регистр SHALL
загружаться из файла с отбрасыванием просроченных записей. Требование «Гвард размера
перед выгрузкой» SHALL применяться по восстановленной записи.

#### Scenario: Рестарт в окне гидратации

- **WHEN** регистр содержит незакоммиченную запись (путь, S_p, S_b), `serve` перезапущен, затем задача выгрузки встречает локальный файл размером S_p и запись backend размером S_b
- **THEN** тело не читается и не выгружается, запись backend не меняется
- **AND** пишется `upload-guard-refused (reason=hydration-echo)`

#### Scenario: Коммит и срок

- **WHEN** запись регистра коммитирована либо старше 1 часа на момент загрузки
- **THEN** после старта её в регистре нет

#### Scenario: Повторная регистрация

- **WHEN** один и тот же путь регистрируется N раз (N ≥ 2) с теми же S_p и S_b
- **THEN** в файле `needsresize.journal` одна строка этого пути

#### Scenario: Без каталога состояния

- **WHEN** файл регистра провайдеру не задан
- **THEN** регистр работает в памяти, как раньше

Verified-by: pkg/cfprovider/needsresize_test.go::TestNeedsResizePersistedAcrossRestart [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/needsresize_test.go::TestNeedsResizeFileRecordIdempotent [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/needsresize_test.go::TestUploadSizeGuardAfterRestart [НОВЫЙ ТЕСТ]

### Requirement: Идемпотентность журнала операций на диске

Повторная запись операции с тем же ключом и тем же содержимым SHALL NOT добавлять строку
в файл журнала. При загрузке файл, содержащий больше строк, чем различных ключей, SHALL
компактироваться до одной строки на ключ (содержимое — последняя строка ключа) до начала
replay. Число дописанных строк между компакциями SHALL NOT превышать 1024; компакция SHALL
выполняться при снятии последней операции, по порогу в цикле replayer'а и при закрытии
журнала.

#### Scenario: N отказов — одна строка

- **WHEN** операция `OpUpload` пути добавлена N раз (N ≥ 2) с тем же содержимым
- **THEN** в файле журнала одна строка этого ключа

#### Scenario: Загрузка файла с дублями

- **WHEN** файл журнала содержит 214 606 строк `upload` на 290 различных ключей
- **THEN** после загрузки файл содержит 290 строк, в памяти 290 операций
- **AND** в логе есть маркер `journal_load_compact`

#### Scenario: Порог строк

- **WHEN** с прошлой компакции дописано больше 1024 строк и операции остаются ожидающими
- **THEN** по завершении прохода replayer'а в файле по одной строке на ожидающую операцию

#### Scenario: Снятие последней операции

- **WHEN** `Ack` снимает последнюю ожидающую операцию
- **THEN** файл журнала не содержит строк операций

Verified-by: pkg/cfprovider/journal_test.go::TestJournalAddDuplicateKeySingleLine [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/journal_test.go::TestJournalLoadCompactsDuplicates [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/journal_test.go::TestJournalReplayFailuresDoNotGrowFile [НОВЫЙ ТЕСТ]
Verified-by: pkg/cfprovider/journal_test.go::TestJournalCompactThresholdBoundsLines [НОВЫЙ ТЕСТ]

## MODIFIED Requirements

### Requirement: Выгрузка новых и изменённых файлов

После закрытия последнего дескриптора нового или изменённого файла провайдер SHALL выгрузить содержимое локального файла в backend через write-API `pkg/fs`. Затем он SHALL преобразовать новый файл в плейсхолдер либо обновить существующий, пометив его синхронизированным. Провайдер SHALL отличать таймаут ограниченного запроса состояния плейсхолдера от определённого ответа «не плейсхолдер»: определённый ответ классифицируется как прежде; WHEN запрос состояния таймаутится для известной провайдеру записи, провайдер SHALL NOT создавать и исполнять выгрузку пути — ни при роутинге, ни при повторной классификации воркера — и SHALL писать предупреждение с путём и решением; WHEN запрос таймаутится для неизвестной записи, провайдер сохраняет фолбэк «plain → upload» и пишет предупреждение.

#### Scenario: Новый файл
- **WHEN** в sync root создаётся файл и его дескриптор закрывается
- **THEN** `juicefs clouddrive hash <путь>` совпадает с SHA-256 исходного файла, `juicefs clouddrive status <путь>` сообщает «плейсхолдер, in-sync»

#### Scenario: Изменённый плейсхолдер
- **WHEN** приложение изменяет плейсхолдер и закрывает файл
- **THEN** `hash` возвращает хеш нового содержимого, `status <путь>` сообщает in-sync

#### Scenario: Обрыв выгрузки
- **WHEN** процесс `serve` завершается во время выгрузки файла
- **THEN** операция выгрузки ожидает в журнале, локальный файл не изменяется
- **AND** после повторного запуска операция исполняется: подтверждённая до остановки версия не регистрируется повторно, регистрация backend приводится к полной версии файла, `hash` совпадает с локальным

#### Scenario: Рестарт после завершённой выгрузки
- **WHEN** `serve` перезапускается после выгрузки, завершённой финализацией
- **THEN** регистрация слайсов версии в backend не изменяется, новых записей журнала нет

#### Scenario: Таймаут на известном in-sync плейсхолдере
- **WHEN** запрос состояния таймаутится для пути, чья запись известна провайдеру
- **THEN** задание выгрузки не создаётся, объект в backend не пишется, в логе предупреждение

#### Scenario: Таймаут при повторной классификации воркера
- **WHEN** задание создано ранее и запрос состояния таймаутится при повторной классификации воркера для известной записи
- **THEN** задание снимается без записи в backend

#### Scenario: Определённый ответ «не плейсхолдер»
- **WHEN** запрос состояния возвращает определённую ошибку «не плейсхолдер»
- **THEN** файл выгружается как plain-файл, как до этого change'а

#### Scenario: Таймаут на неизвестной записи
- **WHEN** запрос состояния таймаутится для неизвестной провайдеру записи
- **THEN** файл выгружается как plain-файл, в логе предупреждение

#### Scenario: Роутинг не блокируется
- **WHEN** запрос состояния таймаутится
- **THEN** роутер возвращается в пределах того же временного ограничения, что и до этого change'а

Verified-by: pkg/cfprovider/journal_test.go::TestJournalReplayUploadOffline
Verified-by: pkg/cfprovider/journal_test.go::TestJournalReplayFlushedOpFinalizesWithoutUpload [НОВЫЙ ТЕСТ — сценарий «Обрыв выгрузки», остановка после подтверждённого Flush]
Verified-by: pkg/cfprovider/journal_test.go::TestJournalReplayInterruptedKeepsOp [НОВЫЙ ТЕСТ — сценарий «Обрыв выгрузки», остановка во время записи: операция остаётся, ровно одна строка]
Verified-by: pkg/cfprovider/journal_test.go::TestJournalReplaySecondPassNoop [НОВЫЙ ТЕСТ — сценарий «Рестарт после завершённой выгрузки»]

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
ветка остаётся за очередью выгрузки сверки); при более новой записи hub и ожидающей в
журнале либо исполняемой выгрузке пути — пропуск без мутаций со счётчиком
`upload-pending` (в том числе для pinned записи); при более новой записи hub —
ревалидация плейсхолдера: обновление size/mtime с дегидратацией (`CfUpdatePlaceholder`,
`UpdateFlagVerifyInSync|UpdateFlagDehydrate`) после супрессии собственного
watcher-события, а для pinned записи — с сохранением pinned и повторной гидратацией
(содержимое новой версии доступно офлайн); при разошедшемся размере и времени в
пределах допуска — пропуск с предупреждением без мутаций. Локальная запись с
невыгруженными правками при более новой записи hub SHALL сначала сохраняться
конфликтной копией по правилу требования «Конфликтные копии» capability
`domain-cfapi-events-consumer`, затем ревалидироваться; при невозможности создать копию —
пропуск с предупреждением. Каталоги SHALL быть исключены из сверки свежести. Сверка
SHALL NOT писать в индекс и SHALL быть идемпотентной: рестарт без изменений выводит
ноль строк свежести. Строка `walk fresh: revalidated=<N> queued-upload=<N>
readonly=<N> pinned=<N> ambiguous=<N> out-of-sync=<N> upload-pending=<N>` SHALL
выводиться при ненулевой сумме счётчиков; `pinned` SHALL считать обновлённые
pinned-записи, `upload-pending` — пропуски из-за незавершённой выгрузки пути.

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

#### Scenario: Незавершённая выгрузка при более новой записи hub

- **WHEN** сверка свежести встречает own-плейсхолдер in-sync с более новой записью hub, а по пути ожидает в журнале или исполняется выгрузка
- **THEN** `CfUpdatePlaceholder` и дегидратация не вызываются, локальный файл не изменяется
- **AND** счётчик `upload-pending` увеличен

#### Scenario: Pinned устарел

- **WHEN** ревалидация встречает pinned-плейсхолдер in-sync с более новой записью hub и по пути нет ожидающей или исполняемой выгрузки
- **THEN** плейсхолдер обновлён до записи hub (size/mtime), запись остаётся pinned, содержимое новой версии гидратировано, счётчик `pinned` увеличен

#### Scenario: Двусторонняя правка

- **WHEN** размер локального файла и записи hub разошлись, а время модификации в пределах допуска
- **THEN** пропуск с предупреждением, без мутаций

#### Scenario: Старт с подтверждённым курсором без листинга hub

- **WHEN** serve запущен с `--events-subscription`, `events.cursor` с принятым курсором и отметкой полного обхода моложе 24 часов
- **THEN** `StartWalk` и `RunWalk` не вызваны, `RunLocalScan` вызван один раз, запросов листинга hub нет

#### Scenario: Устаревший листинг не вызывает выгрузку

- **WHEN** при включённом флаге walk видит own-плейсхолдер in-sync без операций журнала с mtime новее записи листинга
- **THEN** задача выгрузки пути поставлена в очередь воркера, счётчик `stale_listing` увеличен
- **AND** выгрузка выполняется только после воркер-верификации по свежему листингу hub (требование «Проверка расхождения перед пропуском in-sync плейсхолдера в воркере»): при равенстве — пропуск без мутаций, при freshLocalNewer — сброс in-sync и выгрузка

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
Verified-by: pkg/cfprovider/freshness_test.go::TestCheckFreshnessBackendNewerPendingUploadSkips [НОВЫЙ ТЕСТ, fix-cfapi-replay-idempotency]
