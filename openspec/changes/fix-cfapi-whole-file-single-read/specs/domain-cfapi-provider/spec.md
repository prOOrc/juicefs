# Spec Delta

## MODIFIED Requirements

### Requirement: Явная гидратация по требованию весь файл ставится после ответа

После успешного ответа на требование «весь файл» размером не больше
`wholeFileLaneFileCap` (вне сессии, без метки «битый», без отмены) провайдер
SHALL поставить задачу явной гидратации неблокирующе, не более одной на
`FileID`. Требование крупнее SHALL ставить задачу при распознавании, до чтения
backend (конвейер). Очередь задач SHALL быть ограничена `wholeFileQueueCap`;
переполнение — отказ постановки.

#### Scenario: Правка холодного файла

- **WHEN** задание-требование файла F (`RequiredLength` равно `FileSize`, размер не больше `wholeFileLaneFileCap`) вне сессии и без метки «битый» обслужено успешно
- **THEN** ответ фильтру сформирован прежними правилами (ровно один `TransferData` либо порции), `RestartHydration` не вызывался
- **AND** после ответа в очередь `wholeFileCh` поступила ровно одна задача с `FileID` и путём файла
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileSchedulesExplicitHydration
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestFetchWholeFileAfterAnswerSingleRead [НОВЫЙ ТЕСТ]

#### Scenario: Крупный файл — задача при распознавании

- **WHEN** задание-требование файла F с `FileSize` больше `wholeFileLaneFileCap` принято к обслуживанию, а чтение backend ещё не начато
- **THEN** в очереди `wholeFileCh` лежит ровно одна задача файла F с признаком конвейера и ключом `FileKey`; повторной задачи после ответа нет
- **AND** при полной очереди задача после распознавания не поставлена, после успешного ответа поставлена задача порядка «после ответа»
- **Verified-by**: pkg/cfprovider/fetch_wholefile_pipeline_test.go::TestFetchWholeFilePipelineScheduledAtRecognition [НОВЫЙ ТЕСТ]

#### Scenario: Открытие с последовательным доступом

- **WHEN** чужой процесс открывает холодный плейсхолдер 16 МиБ с `FILE_FLAG_SEQUENTIAL_SCAN` и создаёт для него секцию
- **THEN** операция завершается без ошибки не дольше порога `max(10 с, размер файла / 1.6 МиБ/с)`, `OnDiskDataSize` равен размеру файла, в логе serve есть `FETCH_WHOLE_FILE` с `result=ok`
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.4 (G3) [СТЕНД-ГЕЙТ]

#### Scenario: Правка крупного холодного файла

- **WHEN** чужой процесс правит холодный плейсхолдер 256 МиБ или 1 ГиБ
- **THEN** правка сохранена: либо первая попытка завершается без ошибки в пределах порога `max(10 с, размер файла / 1.6 МиБ/с)`, либо первая попытка завершается ошибкой платформенного таймаута, файл гидратирован движком и повторная правка успешна
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.5 (G4) [СТЕНД-ГЕЙТ]
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.7 (G6) [СТЕНД-ГЕЙТ]

#### Scenario: Потоковое чтение файла целиком

- **WHEN** чужой процесс читает холодный плейсхолдер 1 МиБ целиком одним ReadFile с `FILE_FLAG_SEQUENTIAL_SCAN`
- **THEN** чтение завершается без ожидания гидратации не дольше 2 с, после ответа файл гидратирован движком (`FETCH_WHOLE_FILE` с `result=ok`)
- **Verified-by**: openspec/changes/fix-cfapi-write-cold-placeholder/tasks.md::4.8 (W8) [СТЕНД-ГЕЙТ]

#### Scenario: Дедупликация

- **WHEN** второе требование того же файла отвечено, пока задача файла находится в работе или в очереди
- **THEN** новая задача не ставится, гидратация выполнена один раз
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileSingleFlight

#### Scenario: Вне области действия

- **WHEN** требование приходит в активной сессии явной гидратации, с флагом explicit, с меткой «битый» или отменено, либо ответ на него не успешен
- **THEN** задача не ставится
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileNotScheduledOutsideScope

#### Scenario: Нет синхронного I/O на пути ответа

- **WHEN** требование обслуживается, накопитель файла открыт
- **THEN** до возврата `serveFetchJob` счётчики `StandardInfoOf`, `StatOf` и `Hydrate` хранилища не выросли
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileNoSyncIOOnAnswerPath
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestFetchWholeFileLaneNoSyncIOOnAnswerPath [НОВЫЙ ТЕСТ]

#### Scenario: Очередь полна

- **WHEN** канал `wholeFileCh` содержит `wholeFileQueueCap` задач и приходит новое требование
- **THEN** задача не ставится, ответ задания возвращён без блокировки, задача файла не числится в работе
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileQueueFullDrops

### Requirement: Задача весь файл ждёт посадки данных читателем

Задача SHALL замерять `OnDiskDataSize` каждые `wholeFileSettlePoll` (250 мс),
до пяти раз — не дольше 1,25 с (`wholeFileSettleMax`). Посадка
(`OnDiskDataSize` не меньше `FileSize` либо рост между замерами) завершает
задачу без гидратации; `wholeFileSettleMax` без посадки и отказ
STANDARD-запроса — с гидратацией. В конвейере наблюдение начинается с
готовности первой порции ответа. Замеры SHALL выполняться только в
горутине-исполнителе.

#### Scenario: Читатель посадил данные

- **WHEN** первый замер через `wholeFileSettlePoll` дал `OnDiskDataSize` 1048576 при `FileSize` 1048576
- **THEN** задача завершена без вызова гидратации, в логе `FETCH_WHOLE_FILE` с `result=skip`
- **AND** повторных замеров не было
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileSettleReaderLanded

#### Scenario: Посадка идёт

- **WHEN** замеры через 250 мс и 500 мс дали `OnDiskDataSize` 2097152 и 4194304 при `FileSize` 16777216
- **THEN** задача завершена без вызова гидратации
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileSettleReaderLanding

#### Scenario: Посадки нет

- **WHEN** все замеры наблюдения дали `OnDiskDataSize` 0 при `FileSize` 4194304
- **THEN** до пятого замера (накопленное ожидание не достигло `wholeFileSettleMax`) гидратация не начата
- **AND** на пятом замере гидратация начата ровно один раз
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileSettleNoLanding

#### Scenario: Файл был частично гидратирован

- **WHEN** все замеры наблюдения дали `OnDiskDataSize` 262144 при `FileSize` 4194304
- **THEN** задача не завершена как посаженная, на пятом замере гидратация начата
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileSettleNoLanding

#### Scenario: Отказ STANDARD-запроса

- **WHEN** замер `StandardInfoOf` вернул ошибку
- **THEN** ожидание прекращено и гидратация начата
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileSettleNoLanding

#### Scenario: Остановка во время наблюдения

- **WHEN** контекст отменён или канал остановки закрыт, пока задача наблюдает посадку
- **THEN** гидратация не начата, задача снята с учёта
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileSettleStop
- **Verified-by**: pkg/cfprovider/fetch_wholefile_pipeline_test.go::TestFetchWholeFilePipelineStop [НОВЫЙ ТЕСТ]

#### Scenario: Файл уже гидратирован

- **WHEN** к моменту начала гидратации `OnDiskDataSize` плейсхолдера не меньше размера файла
- **THEN** `CfHydratePlaceholder` не вызывается, задача завершена с `result=ok`
- **Verified-by**: pkg/cfprovider/hydrate_explicit_test.go::TestHydrateExplicitAlreadyHydrated

#### Scenario: Читатель в конвейере

- **WHEN** задача конвейера дождалась первой порции ответа, и первый замер показал посадку данных
- **THEN** гидратация не начата, запись `FETCH_WHOLE_FILE` с `result=skip`
- **Verified-by**: pkg/cfprovider/fetch_wholefile_pipeline_test.go::TestFetchWholeFilePipelineReaderLanded [НОВЫЙ ТЕСТ]

#### Scenario: Посадки нет в конвейере

- **WHEN** задача конвейера дождалась первой порции ответа, и все замеры показали отсутствие посадки
- **THEN** гидратация начата не раньше пятого замера
- **Verified-by**: pkg/cfprovider/fetch_wholefile_pipeline_test.go::TestFetchWholeFilePipelineFollowsAnswer [НОВЫЙ ТЕСТ]

### Requirement: Отмена и отказы задачи весь файл

Отмена CANCEL_FETCH_DATA явных заданий и ошибки backend SHALL завершать
задачу ошибкой гидратации: одна Warn-запись `FETCH_WHOLE_FILE` `result=err`,
задача снята с учёта, следующее требование ставится заново. Задача SHALL NOT
менять ответ требования, плейсхолдер и записи backend; метка «битый» —
действующим правилом. В конвейере отказ задания-требования SHALL NOT
останавливать задачу: недостающие блоки читаются из backend.

#### Scenario: Отмена или отказ во время гидратации

- **WHEN** гидратация файла вернула ошибку
- **THEN** в логе ровно одна Warn-запись `FETCH_WHOLE_FILE` с `result=err` и текстом ошибки
- **AND** задача снята с учёта
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileHydrateErrorReleases
- **Verified-by**: pkg/cfprovider/fetch_wholefile_pipeline_test.go::TestFetchWholeFilePipelineRangeError [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_wholefile_pipeline_test.go::TestFetchWholeFilePipelineOpenFailure [НОВЫЙ ТЕСТ]

#### Scenario: Повторная постановка

- **WHEN** после ошибки гидратации приходит новое требование того же файла
- **THEN** задача поставлена, гидратация начата повторно
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileHydrateErrorReleases

#### Scenario: Ответ требования не задет

- **WHEN** гидратация завершилась ошибкой
- **THEN** `TransferData` требования и счётчики `progress.hydrateDone`, `progress.hydrateFailed` равны значениям без задачи
- **AND** `SetInSyncState` и постановка метки «битый» не вызывались
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileHydrateErrorReleases

#### Scenario: Отказ задания-требования в конвейере

- **WHEN** задание-требование отменено или завершено отказом после готовности первой порции, а задача конвейера уже гидратирует файл
- **THEN** задача продолжает диапазоны; явные задания читают недостающие блоки из backend; сумма прочитанных из backend байт равна размеру файла
- **Verified-by**: pkg/cfprovider/fetch_wholefile_pipeline_test.go::TestFetchWholeFilePipelineProducerCanceled [НОВЫЙ ТЕСТ]

### Requirement: Явная гидратация веером по смежным поддиапазонам

Движок SHALL разбивать гидратируемый диапазон не более чем на F смежных
поддиапазонов, гидратируемых параллельно, где F = max(1, workers/2). Длины
поддиапазонов SHALL отличаться не более чем на 1 байт, их объединение SHALL
точно равняться гидратируемому диапазону. Исключение — конвейер требования
«весь файл»: последовательные диапазоны по P на одном хендле.

#### Scenario: Крупный файл

- **WHEN** placeholderSize > W и F >= 2
- **THEN** F поддиапазонов гидратируется параллельными `CfHydratePlaceholder`-вызовами
- **Verified-by**: pkg/cfprovider/hydrate_explicit_test.go::TestHydrationRangeSplit

#### Scenario: Малый файл

- **WHEN** placeholderSize <= W
- **THEN** единственный `CfHydratePlaceholder`-вызов покрывает `[0, placeholderSize)`
- **Verified-by**: pkg/cfprovider/hydrate_explicit_test.go::TestHydrationRangeSplitSmall

#### Scenario: Поток конвейера

- **WHEN** задача конвейера гидратирует файл размером больше `wholeFileLaneFileCap`
- **THEN** диапазоны выполняются строго последовательно в порядке смещений, каждый не длиннее P, на одном хендле файла
- **Verified-by**: pkg/cfprovider/fetch_wholefile_pipeline_test.go::TestFetchWholeFilePipelineFollowsAnswer [НОВЫЙ ТЕСТ]

## ADDED Requirements

### Requirement: Накопитель требования весь файл

Для требования «весь файл» вне сессии, без метки «битый» и отмены провайдер
SHALL открыть накопитель файла (`FileID`, `FileSize`) и читать backend
заданий файла через обёртку: блок `fetchBlock`, прочитанный из backend,
публикуется копией, повторное чтение блока SHALL отвечаться из накопителя.
Удержание — только память: до `wholeFileLaneFileCap` на файл и
`wholeFileLaneBudget` на всех; сверх — вытеснение старейших.

#### Scenario: Второе чтение блока — из накопителя

- **WHEN** блок файла прочитан из backend заданием с накопителем, затем задание того же файла читает тот же блок
- **THEN** ответ второго задания байт-в-байт равен данным backend, счётчик байт, прочитанных из backend, не вырос
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestLaneFileServesCopyWithoutStore [НОВЫЙ ТЕСТ]

#### Scenario: Невыровненный запрос

- **WHEN** задание читает диапазон, начало или конец которого не совпадает с границей блока
- **THEN** backend прочитан ровно по числу пересекаемых блоков, каждый запрос — ровно блок, ответ байт-в-байт равен данным backend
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

- **WHEN** приходят ranged-джоба или задание без `FileSize`
- **THEN** накопитель не открывается, обёртка не применяется
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestFetchWholeFileRangedNoLane [НОВЫЙ ТЕСТ]

### Requirement: Одно чтение backend на байт после ответа

Для требования «весь файл» размером не больше `wholeFileLaneFileCap`,
завершившегося гидратацией движком, сумма байт, прочитанных из backend
заданиями файла через накопитель, SHALL равняться `FileSize`: ответ читает
backend, явные задания гидратации отвечаются из накопителя. Промах по блоку
SHALL читаться из backend.

#### Scenario: Файл в пределах потолка

- **WHEN** требование файла размером не больше `wholeFileLaneFileCap` отвечено, посадки нет, задача гидратировала файл
- **THEN** явные задания гидратации отвечены из накопителя, сумма байт из backend равна размеру файла
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestFetchWholeFileAfterAnswerSingleRead [НОВЫЙ ТЕСТ]

#### Scenario: Правка холодного 4 МиБ

- **WHEN** чужой процесс правит холодный плейсхолдер 4 МиБ на прод-сборке
- **THEN** правка сохранена, в логе serve `FETCH_WHOLE_LANE` с `store=4194304` и `end=ok`
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.2 (G1) [СТЕНД-ГЕЙТ]

#### Scenario: Правка холодных 16 и 64 МиБ

- **WHEN** чужой процесс правит холодный плейсхолдер 16 МиБ или 64 МиБ
- **THEN** правка сохранена без ошибки, `FETCH_WHOLE_LANE` с `store`, равным размеру файла, и `evicted=0`
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.3 (G2) [СТЕНД-ГЕЙТ]

### Requirement: Конвейер задачи весь файл вслед за ответом

Для требования «весь файл» крупнее `wholeFileLaneFileCap` исполнитель SHALL
гидратировать файл последовательными диапазонами по `hydrationPortion` на
одном защищённом хендле (`openHydrateFile`): диапазон SHALL начинаться после
готовности его блоков в накопителе, блоки посаженного диапазона SHALL
освобождаться. На время потока SHALL быть открыта сессия [0, FileSize) с
блоком `hydrationPortion`.

#### Scenario: Диапазон после готовности

- **WHEN** ответ требования читается медленно и блоки диапазона ещё не прочитаны
- **THEN** `Range` диапазона не вызывается до готовности его блоков; после готовности диапазон гидратирован данными из накопителя, сумма байт из backend равна размеру файла
- **Verified-by**: pkg/cfprovider/fetch_wholefile_pipeline_test.go::TestFetchWholeFilePipelineFollowsAnswer [НОВЫЙ ТЕСТ]

#### Scenario: Ожидание готовности префикса

- **WHEN** блоки файла отмечены прочитанными вразброс (блок 2 раньше блока 1)
- **THEN** готовым считается только непрерывный префикс; после терминала задания-требования ожидание любого диапазона завершается
- **AND** отмена контекста и закрытие канала остановки завершают ожидание без готовности
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestWholeFileLaneAwaitFetched [НОВЫЙ ТЕСТ]

#### Scenario: Сессия конвейера

- **WHEN** в сессии конвейера приходит явное задание длиной `hydrationPortion`
- **THEN** оно обслуживается без RESTART_HYDRATION; задание короче `hydrationPortion` расширяется RESTART'ом не дальше `hydrationPortion`; на требование «весь файл» RESTART не выпускается
- **Verified-by**: pkg/cfprovider/fetch_wholefile_pipeline_test.go::TestFetchWholeFilePipelineSessionBlock [НОВЫЙ ТЕСТ]

#### Scenario: Конкурентные читатели

- **WHEN** ответ требования и шесть явных заданий файла читают накопитель одновременно
- **THEN** все ответы байт-в-байт равны данным backend, сумма байт из backend не больше размера файла, после задач удержание реестра равно нулю
- **Verified-by**: pkg/cfprovider/fetch_wholefile_pipeline_test.go::TestWholeFileLaneConcurrentReaders [НОВЫЙ ТЕСТ]

#### Scenario: Правка холодного 256 МиБ

- **WHEN** чужой процесс правит холодный плейсхолдер 256 МиБ
- **THEN** `FETCH_WHOLE_LANE` с `mode=pipeline` и `store=268435456`
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.5 (G4) [СТЕНД-ГЕЙТ]

#### Scenario: Открытие с последовательным доступом крупного файла

- **WHEN** чужой процесс открывает холодный плейсхолдер 256 МиБ с `FILE_FLAG_SEQUENTIAL_SCAN` и создаёт секцию
- **THEN** операция завершается без ошибки 426 не дольше порога `max(10 с, размер файла / 1.6 МиБ/с)`, `FETCH_WHOLE_FILE` с `result=ok`, `FETCH_WHOLE_LANE` с `mode=pipeline` и `store=268435456`
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::4.6 (G5) [СТЕНД-ГЕЙТ]

### Requirement: Накопитель сбрасывается при изменении файла

При событии изменения содержания записи, удалении или замене файла и при
постановке метки «битый» провайдер SHALL сбрасывать накопитель файла: блоки
освобождаются, дальнейшие чтения заданий файла идут в backend. Сброс SHALL
выполняться в тех же точках, что сброс окон агрегации (`resetByIno`).
Останов провайдера SHALL сбрасывать все накопители.

#### Scenario: Сброс

- **WHEN** выполнен сброс накопителя файла с опубликованными блоками
- **THEN** блоки освобождены, поиск накопителя возвращает пусто, дальнейшие публикации не принимаются, одна запись `FETCH_WHOLE_LANE` с `end=reset`
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestWholeFileLaneDrop [НОВЫЙ ТЕСТ]

#### Scenario: Останов провайдера

- **WHEN** `Stop` провайдера выполнен при живых накопителях
- **THEN** все накопители сброшены, удержание реестра равно нулю, по одной записи `FETCH_WHOLE_LANE` на накопитель
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestWholeFileLaneDrop [НОВЫЙ ТЕСТ]

#### Scenario: Точки сброса

- **WHEN** выполнены `grep -n "dropWholeFileLane" pkg/cfprovider/events_apply.go pkg/cfprovider/fetch.go`
- **THEN** в events_apply.go две строки рядом с `resetByIno`, в fetch.go одна строка в `markPlaceholderBroken`
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-single-read/tasks.md::3.9

### Requirement: Диагностика FETCH_WHOLE_LANE

На каждый накопитель провайдер SHALL писать ровно одну запись
`FETCH_WHOLE_LANE fileID=<..> path=<..> size=<..> mode=<after-answer|pipeline|none> store=<..> lane=<..> evicted=<..> peak=<..> end=<..>`
при уходе последней ссылки: уровень Info при `end=ok`, иначе Debug.
`store` — байты, прочитанные из backend, `lane` — отданные из накопителя.
Формат записи `FETCH_WHOLE_FILE` SHALL NOT меняться.

#### Scenario: Успешная гидратация

- **WHEN** задача «после ответа» гидратировала файл 1048576 байт и накопитель разрушен
- **THEN** в логе ровно одна запись уровня Info: `FETCH_WHOLE_LANE fileID=7 path=<путь> size=1048576 mode=after-answer store=1048576 lane=1048576 evicted=0 peak=1048576 end=ok`
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestWholeFileLaneRefsAndText [НОВЫЙ ТЕСТ]

#### Scenario: Читатель посадил данные

- **WHEN** задача завершена как посаженная читателем
- **THEN** одна запись уровня Debug с `lane=0` и `end=skip`
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestWholeFileLaneRefsAndText [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_wholefile_pipeline_test.go::TestFetchWholeFilePipelineReaderLanded [НОВЫЙ ТЕСТ]

#### Scenario: Конвейер

- **WHEN** задача конвейера гидратировала файл
- **THEN** запись с `mode=pipeline` и `end=ok` уровня Info, одна на накопитель
- **Verified-by**: pkg/cfprovider/fetch_wholefile_pipeline_test.go::TestFetchWholeFilePipelineFollowsAnswer [НОВЫЙ ТЕСТ]

### Requirement: Накопитель прозрачен для ответов FETCH_DATA

Для всякого задания FETCH_DATA накопитель SHALL менять только источник байт:
статус, данные, число `CfExecute` и порядок ответов — те же, что без
накопителя. Открытие накопителя и поиск блока SHALL NOT выполнять запросов
состояния и I/O. Причина отказа внутреннего хендла (`ReadCause`) SHALL
доходить до ответа. Задания вне требования «весь файл» SHALL обслуживаться
без накопителя.

#### Scenario: Ответ без изменений

- **WHEN** требование «весь файл» с накопителем обслужено
- **THEN** ответ сформирован прежними правилами, `RestartHydration` не вызывался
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

#### Scenario: Вне требования

- **WHEN** обслуживается ranged-джоба
- **THEN** обёртка не применяется, число обращений к backend прежнее
- **Verified-by**: pkg/cfprovider/fetch_lane_test.go::TestFetchWholeFileRangedNoLane [НОВЫЙ ТЕСТ]
