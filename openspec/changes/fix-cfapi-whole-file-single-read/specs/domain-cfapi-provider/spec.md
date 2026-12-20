# Spec Delta

## ADDED Requirements

### Requirement: Накопитель требования весь файл

Для задания-требования «весь файл» вне сессии, без метки «битый» и отмены провайдер SHALL открыть накопитель файла и читать backend заданий файла того же размера через обёртку: блок `fetchBlock`, прочитанный неявным заданием, публикуется копией, повторное чтение блока SHALL отвечаться из накопителя. Явные задания (`flags=0x2`) SHALL читать блоки, но не публиковать. Удержание — только память: до `wholeFileLaneFileCap` на файл и `wholeFileLaneBudget` на все; сверх — вытеснение старейших.

#### Scenario: Второе чтение блока — из накопителя

- **WHEN** неявное задание файла с накопителем прочитало блок из backend, затем задание того же файла читает тот же блок
- **THEN** ответ второго задания байт-в-байт равен данным backend, счётчик байт, прочитанных из backend, не вырос
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestLaneFileServesCopyWithoutStore [НОВЫЙ ТЕСТ]

#### Scenario: Невыровненный запрос явного задания

- **WHEN** явное задание читает диапазон, начало или конец которого не совпадает с границей блока
- **THEN** каждый отсутствующий блок читается из backend ровно в запрошенных границах, без чтения всего блока и без публикации
- **AND WHEN** тот же диапазон читает неявное задание файла
- **THEN** backend прочитан ровно по числу пересекаемых блоков, каждый запрос — ровно блок, блоки опубликованы
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestLaneFileUnalignedSplitsByBlock [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestWholeFileBlockRanges [НОВЫЙ ТЕСТ]

#### Scenario: Потолок на файл

- **WHEN** удержание блоков файла превышает `wholeFileLaneFileCap`
- **THEN** вытеснен старейший блок, счётчики вытеснения и пика удержания выросли, последующее чтение вытесненного блока идёт в backend
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestWholeFileLanePutGetEvict [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestWholeFileLaneSpecConstants [НОВЫЙ ТЕСТ]

#### Scenario: Общий бюджет

- **WHEN** сумма удержаний всех накопителей достигла `wholeFileLaneBudget`
- **THEN** новый блок не публикуется, задание читает его из backend, уже опубликованные блоки остаются
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestWholeFileLaneBudgetShared [НОВЫЙ ТЕСТ]

#### Scenario: Другой размер файла

- **WHEN** задание файла с накопителем имеет `FileSize`, не равный размеру накопителя
- **THEN** задание обслуживается без накопителя
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestWholeFileLaneLookupSizeMismatch [НОВЫЙ ТЕСТ]

#### Scenario: Вне требования

- **WHEN** приходят ranged-джоба или задание без `FileSize` файла без накопителя
- **THEN** накопитель не открывается, обёртка не применяется
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestFetchWholeFileRangedNoLane [НОВЫЙ ТЕСТ]

#### Scenario: Сборка без гидратации требования

- **WHEN** требование «весь файл» обслуживается в сборке с тегом `nowholefile`
- **THEN** накопитель не открывается, записей `FETCH_WHOLE_LANE` нет
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestWholeFileLaneOffByBuildTag [НОВЫЙ ТЕСТ]

### Requirement: Одно чтение backend по классам размера файла

Сумма байт, прочитанных из backend заданиями файла с накопителем, SHALL равняться `FileSize`, если файл не больше `wholeFileLaneFileCap`; для файла крупнее потолка SHALL выполняться равенство с двумя чтениями первых `FileSize − wholeFileLaneFileCap` байт и одним чтением последних `wholeFileLaneFileCap` байт. Промах по блоку SHALL читаться из backend.

#### Scenario: Файл в пределах потолка

- **WHEN** требование файла размером не больше `wholeFileLaneFileCap` отвечено, посадки нет, задача гидратировала файл
- **THEN** явные задания гидратации отвечены из накопителя, сумма байт из backend равна размеру файла, `evicted=0`
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestFetchWholeFileAfterAnswerSingleRead [НОВЫЙ ТЕСТ]

#### Scenario: Файл крупнее потолка

- **WHEN** требование файла размером больше `wholeFileLaneFileCap` отвечено и задача гидратировала файл
- **THEN** сумма байт из backend равна `2 × FileSize − wholeFileLaneFileCap`, вытеснено `FileSize − wholeFileLaneFileCap` байт, последние `wholeFileLaneFileCap` байт прочитаны один раз
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestFetchWholeFileOversizeTailSingleRead [НОВЫЙ ТЕСТ]

#### Scenario: Правка холодного 4 МиБ

- **WHEN** чужой процесс правит холодный плейсхолдер 4 МиБ на прод-сборке
- **THEN** правка сохранена, в логе serve `FETCH_WHOLE_LANE` с `size=4194304`, `store=4194304`, `evicted=0` и `end=ok`
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.2 (G1) [СТЕНД-ГЕЙТ]

#### Scenario: Правка холодных 16 и 64 МиБ

- **WHEN** чужой процесс правит холодный плейсхолдер 16 МиБ или 64 МиБ
- **THEN** правка сохранена без ошибки, `FETCH_WHOLE_LANE` с `store`, равным `size`, и `evicted=0`
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.3 (G2) [СТЕНД-ГЕЙТ]

#### Scenario: Правка холодного 256 МиБ

- **WHEN** чужой процесс правит холодный плейсхолдер 256 МиБ не больше `wholeFileLaneFileCap`
- **THEN** правка доведена по правилам гейтов V2, `FETCH_WHOLE_LANE` с `size=268435456`, `store=268435456`, `evicted=0`
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.1 (G0) [СТЕНД-ГЕЙТ]

#### Scenario: Открытие с последовательным доступом

- **WHEN** чужой процесс открывает холодный плейсхолдер 16 МиБ с `FILE_FLAG_SEQUENTIAL_SCAN` и создаёт для него секцию
- **THEN** операция завершается без ошибки не дольше порога `max(10 с, размер файла / 1.6 МиБ/с)`, `OnDiskDataSize` равен размеру файла, `FETCH_WHOLE_LANE` с `store`, равным `size`
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.4 (G3) [СТЕНД-ГЕЙТ]

#### Scenario: Открытие с последовательным доступом крупного файла

- **WHEN** чужой процесс открывает холодный плейсхолдер 256 МиБ с `FILE_FLAG_SEQUENTIAL_SCAN` и создаёт для него секцию
- **THEN** операция завершается без ошибки 426 не дольше порога `max(10 с, размер файла / 1.6 МиБ/с)`, `FETCH_WHOLE_FILE` с `result=ok`, `FETCH_WHOLE_LANE` с `store`, равным `size`
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.7 (G6) [СТЕНД-ГЕЙТ]

#### Scenario: Файл крупнее потолка на стенде

- **WHEN** чужой процесс правит холодный плейсхолдер 1 ГиБ
- **THEN** `FETCH_WHOLE_LANE` с `store`, равным `2147483648 − wholeFileLaneFileCap`, и `evicted`, равным `1073741824 − wholeFileLaneFileCap`; исход операции — по гейту
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.8 (G7) [СТЕНД-ГЕЙТ]

### Requirement: Накопитель переживает отмену и удержание

Накопитель SHALL сохраняться `wholeFileLaneGrace` после ухода последней ссылки, если за его жизнь применялось удержание отмены явной джобы файла либо задание-требование отменено до ответа. В течение отсрочки задания файла SHALL читаться из накопителя; новое задание-требование того же файла SHALL открыть существующий накопитель. По истечении отсрочки накопитель SHALL быть разрушен.

#### Scenario: Повторные запросы после удержанной отмены

- **WHEN** явной джобе файла с задачей «весь файл» удержана отмена и джоба доставлена до конца, а после ответа задачи платформа повторно запрашивает часть её диапазона — ranged-заданием 8–20 МиБ с произвольного смещения либо явным заданием 4 КиБ
- **THEN** повторные задания отвечены данными байт-в-байт без чтения backend, в том числе пришедшие после записи `FETCH_WHOLE_FILE` с `result=ok`
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestFetchWholeFileRepeatRequestsFromLane [НОВЫЙ ТЕСТ]
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.6 (G5) [СТЕНД-ГЕЙТ]

#### Scenario: Повторная правка после отмены требования

- **WHEN** задание-требование отменено до ответа (задача не поставлена), и в течение `wholeFileLaneGrace` приходит новое требование того же файла
- **THEN** новое требование открывает существующий накопитель, удержанные блоки прочитаны без обращения к backend, сумма байт из backend за оба требования равна размеру файла
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestFetchWholeFileReeditAfterCancelFromLane [НОВЫЙ ТЕСТ]
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.5 (G4) [СТЕНД-ГЕЙТ]

#### Scenario: Удержанная явная джоба читает из накопителя

- **WHEN** явная порционная джоба файла с накопителем моложе предела удержания получила флаг отмены после первой порции
- **THEN** джоба доставлена до конца данными из накопителя, ответа отменой нет, запись `event=cancel-held` одна, сумма байт из backend не выросла
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestFetchWholeFileCancelHeldReadsFromLane [НОВЫЙ ТЕСТ]
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.6 (G5) [СТЕНД-ГЕЙТ]

#### Scenario: Продолжение прерванного требования

- **WHEN** задача файла завершилась ошибкой `Hydrate` по коду отмены после удержанной явной джобы (отметка «требование прервано» поставлена), и в течение отсрочки пришли неявное ranged-задание и явные задания продолжения файла
- **THEN** они отвечены из накопителя без чтения backend; задача продолжения поставлена без ссылки на накопитель
- **AND WHEN** накопитель разрушен (отсрочка истекла, файл крупнее потолка)
- **THEN** задания продолжения читают backend по действующим правилам
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestFetchWholeFileResumeContinuationFromLane [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestFetchWholeFileResumeContinuationNoLane [НОВЫЙ ТЕСТ]

#### Scenario: Нет повода для отсрочки

- **WHEN** задача завершилась читателем (`result=skip`) или успехом без единого удержания, а задание-требование не отменялось
- **THEN** накопитель разрушен при уходе последней ссылки, запись `FETCH_WHOLE_LANE` одна
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestWholeFileLaneGrace [НОВЫЙ ТЕСТ]

#### Scenario: Отсрочка истекла

- **WHEN** после ухода последней ссылки прошло `wholeFileLaneGrace` и заданий файла не было
- **THEN** накопитель разрушен, запись `FETCH_WHOLE_LANE` с исходом последней задачи одна, удержание реестра равно нулю
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestWholeFileLaneGrace [НОВЫЙ ТЕСТ]

### Requirement: Накопитель сбрасывается при изменении файла

При событии изменения содержания записи, удалении или замене файла и при постановке метки «битый» провайдер SHALL сбрасывать накопитель файла: блоки освобождаются, дальнейшие чтения заданий файла идут в backend. Сброс SHALL выполняться в тех же точках, что снятие отметки «требование прервано». Останов провайдера SHALL сбрасывать все накопители.

#### Scenario: Сброс

- **WHEN** выполнен сброс накопителя файла с опубликованными блоками
- **THEN** блоки освобождены, поиск накопителя возвращает пусто, дальнейшие публикации не принимаются, одна запись `FETCH_WHOLE_LANE` с `end=reset`
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestWholeFileLaneDrop [НОВЫЙ ТЕСТ]

#### Scenario: Останов провайдера

- **WHEN** `Stop` провайдера выполнен при живых накопителях
- **THEN** все накопители сброшены, удержание реестра равно нулю, по одной записи `FETCH_WHOLE_LANE` на накопитель с `end=stopped`
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestWholeFileLaneDrop [НОВЫЙ ТЕСТ]

#### Scenario: Точки сброса

- **WHEN** выполнены `grep -n "dropWholeFileLane" pkg/cfprovider/events_apply.go pkg/cfprovider/fetch.go`
- **THEN** в events_apply.go две строки рядом со `clearWholeFileInterrupted`, в fetch.go одна строка в `markPlaceholderBroken`
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::3.9

#### Scenario: Метка «битый»

- **WHEN** задание файла с накопителем доказало отсутствие объекта в backend
- **THEN** ответ задания — `StatusObjectNameNotFound`, накопитель сброшен записью с `end=reset`
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestLaneFileReadCauseForwarded [НОВЫЙ ТЕСТ]

### Requirement: Диагностика FETCH_WHOLE_LANE

На каждый накопитель провайдер SHALL писать ровно одну запись `FETCH_WHOLE_LANE fileID=<..> path=<..> size=<..> store=<..> lane=<..> evicted=<..> peak=<..> post=<..> end=<..>` при разрушении: уровень Info при `end=ok`, иначе Debug. `store` — байты, прочитанные из backend, `lane` — отданные из накопителя, `post` — отданные из накопителя после завершения задачи. Формат записи `FETCH_WHOLE_FILE` SHALL NOT меняться.

#### Scenario: Успешная гидратация

- **WHEN** задача гидратировала файл 1048576 байт и накопитель разрушен
- **THEN** в логе ровно одна запись уровня Info: `FETCH_WHOLE_LANE fileID=7 path=<путь> size=1048576 store=1048576 lane=1048576 evicted=0 peak=1048576 post=0 end=ok`
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestWholeFileLaneRefsAndText [НОВЫЙ ТЕСТ]

#### Scenario: Читатель посадил данные

- **WHEN** задача завершена как посаженная читателем
- **THEN** одна запись уровня Debug с `lane=0` и `end=skip`
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestWholeFileLaneRefsAndText [НОВЫЙ ТЕСТ]

#### Scenario: Требование отменено без задачи

- **WHEN** задание-требование отменено до ответа и в течение отсрочки заданий файла не было
- **THEN** одна запись уровня Debug с `end=canceled`
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestWholeFileLaneGrace [НОВЫЙ ТЕСТ]

### Requirement: Накопитель прозрачен для ответов FETCH_DATA

Для всякого задания FETCH_DATA накопитель SHALL менять только источник байт: статус, данные, число `CfExecute` и порядок ответов — те же, что без накопителя. Открытие накопителя и поиск блока SHALL NOT выполнять запросов состояния и I/O. Причина отказа внутреннего хендла (`ReadCause`) SHALL доходить до ответа. Задания файлов без накопителя SHALL обслуживаться без обёртки.

#### Scenario: Ответ без изменений

- **WHEN** требование «весь файл» с накопителем обслужено
- **THEN** ответ сформирован прежними правилами (ровно один `TransferData` либо порции), `RestartHydration` не вызывался
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestFetchWholeFileAfterAnswerSingleRead [НОВЫЙ ТЕСТ]

#### Scenario: Нет синхронного I/O

- **WHEN** задание с накопителем обслуживается
- **THEN** до возврата `serveFetchJob` счётчики `StandardInfoOf`, `StatOf` и `Hydrate` хранилища не выросли
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestFetchWholeFileLaneNoSyncIOOnAnswerPath [НОВЫЙ ТЕСТ]

#### Scenario: Причина отказа

- **WHEN** внутренний хендл сообщил причину `utils.ErrObjectNotFound`
- **THEN** задание отвечает `StatusObjectNameNotFound`, причина доходит до постановки метки «битый»
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestLaneFileReadCauseForwarded [НОВЫЙ ТЕСТ]

#### Scenario: Хвост файла и конец данных

- **WHEN** запрос читает хвостовой блок короче `fetchBlock` либо начинается за концом файла
- **THEN** хвост прочитан из backend целиком один раз; запрос за концом файла возвращает `io.EOF`
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestLaneFileTailAndEOF [НОВЫЙ ТЕСТ]

#### Scenario: Конкурентные читатели

- **WHEN** ответ требования и шесть явных заданий файла читают накопитель одновременно
- **THEN** все ответы байт-в-байт равны данным backend, сумма байт из backend не больше размера файла, после задач удержание реестра равно нулю
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestWholeFileLaneConcurrentReaders [НОВЫЙ ТЕСТ]

#### Scenario: Вне требования

- **WHEN** обслуживается ranged-джоба файла без накопителя
- **THEN** обёртка не применяется, число обращений к backend прежнее
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestFetchWholeFileRangedNoLane [НОВЫЙ ТЕСТ]
