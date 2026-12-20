# Spec Delta

## MODIFIED Requirements

### Requirement: Окно агрегации fetch-джоб

Мелкие FETCH_DATA-джобы файла (len < B, B = 4 МиБ) SHALL обслуживаться
окном агрегации: окно якорится на off первой непокрытой джобы (min(B,
остаток файла)), заполнение — растущий префикс: синхронно диапазон джобы,
остаток фон-порциями ≤ 1 МиБ с публикацией порций. Вне префикса джоба SHALL
NOT ждать ЗАВЕРШЕНИЯ фона: своё окно-цель — ограниченное ожидание фронта
(≤ 2 c, в рамках ctx), ответ из буфера при докрытии; иначе — монолит.
Джобы len ≥ B — монолитом.

First-touch чанк: WHEN в окно приходит джоба-продолжение длиной менее
16 КиБ, intent-порог окна не достигнут и first-touch этого окна ещё не
выполнялся, провайдер SHALL прочитать одним Pread от опубликованного префикса
64 КиБ (не дальше конца окна) и опубликовать префикс; ответ джобе — из буфера
окна. First-touch SHALL выполняться не более одного раза на окно. Джоба без
продолжения (разрыв, повторное чтение) и джоба длиной от 16 КиБ first-touch
SHALL NOT запускать.

#### Scenario: Первая мелкая джоба открывает окно
- **WHEN** self-FETCH off=1048576 len=4096 приходит для файла без окон агрегации
- **THEN** синхронно прочитан диапазон джобы, джоба отвечена из окна; фон-заполнение остатка не стартует до intent-порога
- **Verified-by**: pkg/cfprovider/fetchagg_test.go::TestFetchAggFirstJobOpensWindow

#### Scenario: Последующие джобы отвечаются из буфера
- **WHEN** следующие self-FETCH того же файла приходят в пределах опубликованного префикса окна
- **THEN** джобы отвечены из буфера без backend-хода (нет open/Pread)
- **Verified-by**: pkg/cfprovider/fetchagg_test.go::TestFetchAggBufferHits

#### Scenario: Ответ не ждёт чужой read-ahead
- **WHEN** джоба вне опубликованного префикса приходит, пока фон заполняет ДРУГОЕ окно файла (или фон не заполняет её окно), — либо когда фронт её собственного окна не дошёл за бюджет ожидания
- **THEN** джоба обслуживается обычным монолитным порядком без ожидания завершения фона
- **AND** исключение — джоба-продолжение в окне, целиком позади курсора, при истёкшем кулдауне переносов: она обслуживается по требованию «Инвариант потока агрегации» (перенос потока и синхронное продление, не монолит); в течение кулдауна такая джоба уходит монолитом и двигает фронтир последовательных чтений окна
- **Verified-by**: pkg/cfprovider/fetchagg_test.go::TestFetchAggNoWaitOnReadAhead
- **Verified-by**: pkg/cfprovider/fetchagg_stream_test.go::TestFetchAggRewindWithStaleFillAndReArm [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetchagg_stream_miss_test.go::TestFetchAggStreamContinuationAfterMiss [НОВЫЙ ТЕСТ]

#### Scenario: Джоба ждёт фронт заполнения своего окна ограниченно
- **WHEN** джоба вне опубликованного префикса приходит, пока фон заполняет ЕЁ окно-цель, и фронт докрывает её диапазон в рамках бюджета (≤ 2 c)
- **THEN** джоба отвечается из буфера без backend-хода
- **Verified-by**: pkg/cfprovider/fetchagg_test.go::TestFetchAggWaitFillFrontHit

#### Scenario: Bulk-джоба не агрегируется
- **WHEN** джоба с len ≥ B приходит для файла с активным окном
- **THEN** она обслуживается прежним монолитным порядком, окно не участвует
- **Verified-by**: pkg/cfprovider/fetchagg_test.go::TestFetchAggBulkUnchanged

#### Scenario: Вторая подряд-идущая мелкая джоба читает чанк 64 КиБ
- **WHEN** джоба off=0 len=4096 обслужена якорем окна, затем приходит джоба off=4096 len=4096
- **THEN** выполнен один Pread длиной 65536 с offset 4096, опубликованный префикс окна равен 69632, ответ равен данным backend, счётчик firstTouch равен 1
- **AND** для якоря и продолжения по 8192 байт — один Pread длиной 65536 с offset 8192 и префикс 73728
- **Verified-by**: pkg/cfprovider/fetchagg_stream_test.go::TestFetchAggFirstTouchChunkTable [НОВЫЙ ТЕСТ]

#### Scenario: Разовые чтения first-touch не запускают
- **WHEN** после якоря 4096 приходит джоба 4096 с разрывом (offset 65536) либо та же джоба off=0 повторно
- **THEN** счётчик firstTouch равен 0: джоба с разрывом обслужена синхронным продлением от префикса до своего конца, повторная — из буфера
- **AND** первое продолжение после first-touch в том же окне обслужено без второго first-touch (счётчик равен 1)
- **AND** пять джоб 4096 с несмежными смещениями в каждом из трёх файлов дают firstTouch, равный 0
- **Verified-by**: pkg/cfprovider/fetchagg_stream_test.go::TestFetchAggFirstTouchChunkTable [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetchagg_stream_test.go::TestFetchAggRandomAccessNoFirstTouchNoReadAhead [НОВЫЙ ТЕСТ]

#### Scenario: Джобы от 16 КиБ first-touch не получают
- **WHEN** за якорем len=16384 приходит джоба-продолжение len=16384
- **THEN** backend прочитал ровно 32768 байт (диапазоны двух джоб), счётчик firstTouch равен 0
- **Verified-by**: pkg/cfprovider/fetchagg_stream_test.go::TestFetchAggFirstTouchChunkTable [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetchagg_test.go::TestFetchAggIntentThreshold

#### Scenario: First-touch при подтверждённом intent не выполняется
- **WHEN** в окно, high-water обслуженных джоб которого не меньше intent-порога, приходит джоба-продолжение длиной менее 16 КиБ с off, равным фронтиру окна
- **THEN** first-touch не выполняется: счётчик firstTouch равен 0, метка touched окна не выставлена; джоба обслужена синхронным продлением от префикса, данные равны данным backend
- **Verified-by**: pkg/cfprovider/fetchagg_stream_invariants_test.go::TestFetchAggFirstTouchGuardedByIntentHigh [НОВЫЙ ТЕСТ]

### Requirement: Read-ahead окон агрегации

После 64 КиБ последовательного чтения из окна (intent-порог) провайдер SHALL
запустить фон-заполнение окна: при подтверждении порога джобой, обслуженной
синхронным продлением, — синхронно дочитав порцию ≥ 1 МиБ; при подтверждении
порога джобой, отвеченной из буфера, — без синхронного чанка. Окно с ранее
подтверждённым intent, не завершённое и не целиком позади курсора файла, при
следующей обслуженной джобе этого окна и отсутствии живого фон-заполнения
SHALL получить фон-заполнение — без синхронного чанка. При попадании чтений во
вторую половину ведущего окна SHALL создаваться следующее окно вперёд. На
файле SHALL быть не более 4 окон (≤ 16 МиБ); фон-заполнение — не более 2
горутин глобально; без intent-порога фон SHALL NOT стартовать.

#### Scenario: Intent-порог против разовых чтений
- **WHEN** из окна файла прочитано последовательно менее 64 КиБ и новые джобы не приходят
- **THEN** фон-заполнение окна не стартует; бэкенд не читает остаток окна
- **AND** при подтверждении intent синхронно дочитана порция ≥1 МиБ и запущен фон
- **Verified-by**: pkg/cfprovider/fetchagg_test.go::TestFetchAggIntentThreshold

#### Scenario: Read-ahead вперёд
- **WHEN** джобы файла продолжаются и попадают во вторую половину ведущего окна
- **THEN** создано следующее окно вперёд; суммарно на файл ≤ 4 окон (≤16 МиБ)
- **Verified-by**: pkg/cfprovider/fetchagg_test.go::TestFetchAggReadAhead

#### Scenario: Поезд окон переезжает за курсором
- **WHEN** последовательное/с-seek чтение уходит за спан 4 окон файла (файл на капе окон, в т.ч. seek к moov-атому в конце файла)
- **THEN** одно старое окно файла, целиком позади курсора (при отсутствии таких — старейшее незапиненное), вытесняется, и джоба якорит новое окно на своей позиции; чтение любого объёма держит hit-поток, монолиты ограничены
- **Verified-by**: pkg/cfprovider/fetchagg_test.go::TestFetchAggWindowTrainAdvance

#### Scenario: Intent подтверждён попаданиями в буфер
- **WHEN** джобы off=0 len=4096 и off=4096 len=4096 обслужены (first-touch, префикс 69632) и за ними приходят попадания в префикс до конца 65536
- **THEN** после попадания с концом 65536 фон-заполнение окна запущено, в логе запись `FETCH_AGG fileID=<…> event=read-ahead-started off=65536`, синхронно прочитано ровно 69632 байт (синхронного чанка 1 МиБ нет)
- **Verified-by**: pkg/cfprovider/fetchagg_stream_test.go::TestFetchAggIntentOnBufferHitStartsFill [НОВЫЙ ТЕСТ]

#### Scenario: Окно с подтверждённым intent снова получает фон
- **WHEN** окно с подтверждённым intent осталось не завершённым, курсор файла ушёл за конец этого окна и фон-заполнение завершился, затем в этом окне обслужена джоба-продолжение (перенос потока)
- **THEN** фон-заполнение запущено и его цель — это окно; синхронный чанк не выполнялся
- **Verified-by**: pkg/cfprovider/fetchagg_stream_test.go::TestFetchAggRewindWithStaleFillAndReArm [НОВЫЙ ТЕСТ]

### Requirement: Границы и сброс состояния агрегации

Суммарное число окон SHALL быть ограничено (default 8 = 32 МиБ памяти) с
вытеснением LRU; состояние файла (окна, хэндл, буферы) SHALL освобождаться по
TTL неактивности 60 с, при CANCEL_FETCH_DATA, unpin, удалении/сбросе сессии
файла (по любой причине), при событиях изменения/удаления файла, при
уведомлении NOTIFY_DEHYDRATE файла (после ответа ACK_DEHYDRATE) и при
shutdown; после сброса чтение по закрытому хэндлу исключено.

#### Scenario: Лимит памяти и вытеснение
- **WHEN** суммарные окна достигают глобального лимита и приходит мелкая джоба нового файла
- **THEN** вытесняется LRU-файл (буфер в free-list, хэндл закрыт); суммарно окон ≤ лимита
- **Verified-by**: pkg/cfprovider/fetchagg_test.go::TestFetchAggMemoryLimit

#### Scenario: TTL неактивности
- **WHEN** по файлу не было обслуженных джоб 60 с
- **THEN** окна и хэндл файла освобождены; следующая джоба открывает окно заново
- **Verified-by**: pkg/cfprovider/fetchagg_test.go::TestFetchAggTTL

#### Scenario: Сброс при отмене, unpin и изменении файла
- **WHEN** CANCEL_FETCH_DATA, unpin, удаление/сброс сессии файла (по любой причине) или shutdown приходят при активных окнах/фон-заполнении
- **THEN** буферы освобождены, фон остановлен, хэндл закрыт; чтение по закрытому хэндлу исключено
- **AND** WHEN событие изменения файла сбрасывает состояние по inode THEN в логе запись `event=reset reason=file-change windows=<число окон файла>`; сброс по чужому inode — no-op без записей
- **Verified-by**: pkg/cfprovider/fetchagg_test.go::TestFetchAggResetOnCancel
- **Verified-by**: pkg/cfprovider/fetchagg_test.go::TestFetchAggResetOnSessionRemove
- **Verified-by**: pkg/cfprovider/fetchagg_stream_invariants_test.go::TestFetchAggResetByInoReasonFileChange [НОВЫЙ ТЕСТ]

#### Scenario: Сброс при дегидратации
- **WHEN** приходит NOTIFY_DEHYDRATE файла, у которого есть состояние агрегации (окно и хэндл)
- **THEN** ACK_DEHYDRATE отправлен ровно один раз со статусом успеха; состояние файла удалено, хэндл закрыт, в логе запись `FETCH_AGG fileID=<…> event=reset reason=dehydrate windows=1`; состояние файла с другим inode не изменено, его хэндл открыт
- **AND** WHEN приходит NOTIFY_DEHYDRATE файла с состоянием THEN в момент ответа ACK_DEHYDRATE состояние агрегации ещё живо (сброс выполняется после ответа)
- **AND** WHEN уведомление приходит для inode без состояния агрегации THEN ACK_DEHYDRATE отправлен ровно один раз, записей сброса нет
- **Verified-by**: pkg/cfprovider/fetchagg_stream_test.go::TestNotifyDehydrateResetsAggregator [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetchagg_stream_invariants_test.go::TestNotifyDehydrateResetsAfterAck [НОВЫЙ ТЕСТ]

### Requirement: Наблюдаемость агрегации fetch

Попадания в буфер агрегации SHALL учитываться счётчиками; полные
диагностические записи FETCH_AGG SHALL выпускаться только на редкие события
(открытие окна, старт read-ahead, перенос потока, вытеснение, ошибка
заполнения, сброс), сводка по счётчикам — не чаще раза в 5 с. Перенос потока
SHALL выпускать запись `FETCH_AGG fileID=<inode> event=stream-rewind
reason=backward-stream from=<курсор до переноса> to=<курсор после> windows=<число
выведенных окон>` уровня Info не чаще одного раза в 30 секунд на файл; каждый
перенос и каждый first-touch SHALL учитываться счётчиками `rewinds=` и
`firstTouch=` сводки FETCH_AGG_SUMMARY.

#### Scenario: Диагностика без шторма
- **WHEN** идёт поток джоб из окна файла (сотни buffer-hit)
- **THEN** полные записи FETCH_AGG выпускаются только на редкие события; попадания учитываются счётчиками со сводкой не чаще раза в 5 с
- **Verified-by**: pkg/cfprovider/fetchagg_test.go::TestFetchAggDiagnostics

#### Scenario: Перенос потока виден одной записью без шторма
- **WHEN** выполнен первый перенос потока файла
- **THEN** в логе одна Info-запись `event=stream-rewind reason=backward-stream` с from, равным курсору до переноса, to, равным курсору после, и windows, равным числу выведенных окон
- **AND** WHEN в течение 30 секунд выполнены ещё два переноса этого файла THEN дополнительных записей нет, счётчик rewinds равен 3
- **Verified-by**: pkg/cfprovider/fetchagg_stream_test.go::TestFetchAggBackwardStreamRewindTable [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetchagg_stream_test.go::TestFetchAggStreamRewindTextAndSummary [НОВЫЙ ТЕСТ]

## ADDED Requirements

### Requirement: Инвариант потока агрегации

Состояние последовательного потока файла (курсор, поезд окон) SHALL NOT
переживать создавший его поток: WHEN джоба-продолжение приходит в окно целиком
позади курсора файла и кулдаун переносов (1 с) истёк, провайдер SHALL перенести
курсор к концу этой джобы и вывести из оборота окна файла впереди её окна;
сама джоба SHALL быть обслужена синхронным продлением окна, её окно SHALL стать
целью фон-заполнения и ведущим окном read-ahead. Перенос без джобы-продолжения
SHALL NOT выполняться.

#### Scenario: Продолжение позади курсора переносит поток
- **WHEN** курсор файла уведён джобой в окне [16 МиБ, 20 МиБ), затем приходит джоба-продолжение в окне [0, 4 МиБ)
- **THEN** курсор равен концу этой джобы; окна с off больше 0 помечены dead и удалены из списка окон файла (буферы незапиненных — в free-list), окно [0, 4 МиБ) сохранено; счётчик rewinds равен 1
- **AND** окно, лежащее позади окна продолжения, сохранено
- **Verified-by**: pkg/cfprovider/fetchagg_stream_test.go::TestFetchAggBackwardStreamRewindTable [НОВЫЙ ТЕСТ]

#### Scenario: Первый lazy-читатель после явной гидратации едет на поезде
- **WHEN** курсор файла 40 МиБ уведён к концу файла джобами 1 МиБ с шагом 8 МиБ, затем приходят 2048 джоб len=4096 подряд от offset 0
- **THEN** каждый ответ равен данным backend; выполнено не более 4 синхронных продлений и 0 промахов; окна [0, 4 МиБ) и [4 МиБ, 8 МиБ) заполнены к моменту проверки; выполнен ровно один перенос
- **Verified-by**: pkg/cfprovider/fetchagg_stream_test.go::TestFetchAggStaleCursorLazyReaderGetsFill [НОВЫЙ ТЕСТ]

#### Scenario: Чтение без продолжения поток не переносит
- **WHEN** приходит джоба с разрывом позади курсора либо повторное чтение из префикса
- **THEN** курсор не изменён, окна файла сохранены, счётчик rewinds равен 0, записей `event=stream-rewind` нет
- **Verified-by**: pkg/cfprovider/fetchagg_stream_test.go::TestFetchAggBackwardStreamRewindTable [НОВЫЙ ТЕСТ]

#### Scenario: Продолжение не позади курсора поток не переносит
- **WHEN** джобы файла идут подряд от начала и курсор равен концу предыдущей джобы
- **THEN** курсор равен концу последней джобы, счётчик rewinds равен 0, записей `event=stream-rewind` нет
- **AND** WHEN джоба в спане окна начата не позади фронтира и обслужена из окна THEN фронтир равен концу этой джобы
- **Verified-by**: pkg/cfprovider/fetchagg_stream_test.go::TestFetchAggBackwardStreamRewindTable [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetchagg_stream_miss_test.go::TestFetchAggStreamContinuationAfterMiss [НОВЫЙ ТЕСТ]

#### Scenario: Кулдаун переносов
- **WHEN** повторный перенос того же файла требуется в течение 1 секунды после предыдущего
- **THEN** переноса нет: курсор сохранён, окна вперёд не выведены; джоба-продолжение обслужена без переноса — синхронным продлением в своём окне, а при живом фон-заполнении файла — монолитом (сценарий «Монолит не разрывает цепочку продолжений»)
- **AND** WHEN по истечении секунды приходит новая джоба-продолжение в окне целиком позади курсора THEN перенос выполнен, счётчик rewinds увеличен на 1
- **Verified-by**: pkg/cfprovider/fetchagg_stream_test.go::TestFetchAggBackwardStreamRewindTable [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetchagg_stream_miss_test.go::TestFetchAggStreamContinuationAfterMiss [НОВЫЙ ТЕСТ]

#### Scenario: Монолит не разрывает цепочку продолжений
- **WHEN** продолжение потока приходит в окно, целиком позади курсора, в течение кулдауна переносов, пока фон-заполнение файла удерживается на чужом окне
- **THEN** джоба уходит монолитом: переноса нет, курсор сохранён, опубликованный префикс окна не изменён, счётчик misses увеличен на 1, счётчик rewinds не изменён; фронтир последовательных чтений окна равен концу этой джобы
- **AND** WHEN в тех же условиях уходит монолитом джоба с разрывом (offset больше фронтира) THEN фронтир окна и курсор файла не изменены
- **AND** WHEN кулдаун истёк и приходит следующая джоба-продолжение того же потока, пока чужой фон-заполнение ещё удерживается THEN перенос выполнен (счётчик rewinds увеличен на 1, чужое окно выведено из списка окон файла), джоба обслужена синхронным продлением окна с данными, равными данным backend; новых промахов нет
- **AND** WHEN после выхода чужого фон-заполнения освобождённый буфер выведенного окна возвращён в свободные THEN число живых плюс свободных буферов равно числу выделенных
- **AND** WHEN джоба-продолжение за фронтом своего окна-цели уходит монолитом по истечении бюджета ожидания THEN фронтир её окна равен концу этой джобы, опубликованный префикс и курсор файла не изменены
- **Verified-by**: pkg/cfprovider/fetchagg_stream_miss_test.go::TestFetchAggStreamContinuationAfterMiss [НОВЫЙ ТЕСТ]

#### Scenario: Перенос при живом фон-заполнении
- **WHEN** фон-заполнение файла удерживается на окне [16 МиБ, 20 МиБ), приходит джоба-продолжение в окне [0, 4 МиБ) (целиком позади курсора)
- **THEN** джоба обслужена синхронным продлением (не монолитом); перенос выполнен, окно [16 МиБ, 20 МиБ) выведено; хэндл файла не закрыт, фон-заполнение не отменено (ошибки Canceled нет); после отпускания фон-заполнение завершилось само; живых плюс свободных буферов равно числу выделенных
- **AND** WHEN при запаркованном на гейте фоне приходит якорь окна другого файла THEN свободных буферов нет (буфер выведенного окна остаётся у живого владельца); после отпускания гейта данные окна другого файла байт-в-байт, буфер выведенного окна освобождён владельцем
- **Verified-by**: pkg/cfprovider/fetchagg_stream_test.go::TestFetchAggRewindWithStaleFillAndReArm [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetchagg_stream_invariants_test.go::TestFetchAggRewindKeepsPinnedWindowBuffer [НОВЫЙ ТЕСТ]
