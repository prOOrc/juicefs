# Spec Delta

## MODIFIED Requirements

### Requirement: Требование весь файл не меняет прочие пути FETCH

Задания, не являющиеся требованием «весь файл», SHALL обслуживаться без постановки задачи явной гидратации: ranged-джобы чтения, задания активных сессий явной гидратации, pin-гидрация, агрегация, полосы, backoff и мгновенный отказ по метке «битый» — по действующим требованиям. Исключение — только файл с отметкой «требование прервано» («Продолжение прерванного требования весь файл»). Ответ требования «весь файл» SHALL формироваться теми же правилами, что и до требования.

#### Scenario: Ленивое чтение
- **WHEN** задание имеет `RequiredOffset` 0, `RequiredLength` 65536, `FileSize` 1073741824 и обслуживается успешно
- **THEN** задание отвечено данными, `Hydrate` не вызывался, в `wholeFileCh` ничего не поступало
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileRangedReadUnchanged
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeNotTriggered [НОВЫЙ ТЕСТ]

#### Scenario: Чтение хвоста файла
- **WHEN** задание имеет `RequiredOffset` 65536 и `RequiredLength`, равную остатку файла до конца
- **THEN** задание отвечено данными, `Hydrate` не вызывался
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileRangedReadUnchanged

#### Scenario: Последовательное чтение без отображения
- **WHEN** чужой процесс открывает холодный плейсхолдер с `FILE_FLAG_SEQUENTIAL_SCAN` и читает 64 КиБ через ReadFile
- **THEN** чтение завершается не дольше 1 с, задание «весь файл» не возникает, `OnDiskDataSize` остаётся 0
- **Verified-by**: openspec/changes/fix-cfapi-write-cold-placeholder/tasks.md::4.8 (W8) [СТЕНД-ГЕЙТ]

#### Scenario: Рабочее отображение без ложной гидратации
- **WHEN** чужой процесс отображает холодные плейсхолдеры 16 МиБ и 256 МиБ секцией с обычными флагами
- **THEN** операция завершается без ошибки не дольше базы с запасом 1 с, в логе нет записей `FETCH_WHOLE_FILE` с `result=ok` или `result=err`
- **Verified-by**: openspec/changes/fix-cfapi-write-cold-placeholder/tasks.md::4.9 (W9) [СТЕНД-ГЕЙТ]
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-resume/tasks.md::5.3 (G-R3) [СТЕНД-ГЕЙТ]

#### Scenario: Исключение — файл с отметкой
- **WHEN** у файла F стоит живая отметка «требование прервано» и неявное ranged-задание F вне сессии отвечено успешно
- **THEN** поставлена задача «весь файл» по требованию «Продолжение прерванного требования весь файл»
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeTriggeredByRangedAnswer [НОВЫЙ ТЕСТ]

#### Scenario: Существующие тесты без правок
- **WHEN** выполнены `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/`
- **THEN** тесты монолитного, порционного, сессионного и диагностического путей зелёные
- **AND** ожидания существующих тестов не меняются (новые тесты добавляются в существующие тестовые файлы)

## ADDED Requirements

### Requirement: Продолжение прерванного требования весь файл

Задача «весь файл» с отказом `Hydrate` по коду отмены SHALL ставить файлу отметку «требование прервано»: размер, база `OnDiskDataSize` после отказа, момент. Пока отметка жива, успешный неявный ranged-ответ SHALL ставить задачу продолжения: посадка — отличие первого замера от базы; задача без `Hydrate` SHALL переназначить базу, момент не меняя. Отметку SHALL снимать успех задачи без `event=partial`, отказ без кода отмены, отказ замера, удаление или замена файла, `Stop` и срок 10 минут.

#### Scenario: Отметка по прерванной гидратации
- **WHEN** задача «весь файл» файла F завершила `Hydrate` ошибкой, код которой входит в таблицу кодов отмены (`0x8007018e` либо другой код `avScanHydrateAbortCodes`), и замер `OnDiskDataSize` после отказа успешен
- **THEN** задача снята с учёта, файлу F поставлена отметка с размером файла задачи и базовым замером, равным этому замеру
- **AND** в логе одна Debug-запись `FETCH_WHOLE_RESUME fileID=<F> size=<размер> onDisk=<замер> event=armed` после записей `FETCH_WHOLE_FILE … result=err` и `av-stall: whole-file hydration canceled, event suppressed`
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileInterruptedMarkArmed [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeSpecConstants [НОВЫЙ ТЕСТ]

#### Scenario: Успех задачи снимает отметку
- **WHEN** задача «весь файл» файла F без продолжения (новое требование платформы при живой отметке) завершила `Hydrate` успешно
- **THEN** отметка F снята без замера посадки, записи `event=partial` нет — при полной посадке и при частичной
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileV2SuccessClearsInterruptedMark [НОВЫЙ ТЕСТ]

#### Scenario: Отметка не ставится
- **WHEN** `Hydrate` задачи вернул ошибку без кода отмены, либо вернул код отмены, но замер `OnDiskDataSize` после отказа не удался
- **THEN** отметки нет, в том числе поставленной раньше; во втором случае в логе одна Debug-запись `FETCH_WHOLE_RESUME fileID=<F> size=<размер> onDisk=0 event=unarmed reason=measure-failed`, в первом — записей `FETCH_WHOLE_RESUME` нет
- **AND WHEN** serve остановлен во время наблюдения посадки задачи
- **THEN** `Hydrate` не вызван, задача отметки не поставила
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileInterruptedNotArmed [НОВЫЙ ТЕСТ]

#### Scenario: Продолжение по успешному ranged-ответу
- **WHEN** у файла F стоит живая отметка, неявное ranged-задание F (ненулевой `RequiredOffset` либо `RequiredLength` меньше `FileSize`, `FileSize` равен размеру отметки) вне сессии, без метки «битый» и без отмены отвечено успешно без ошибочного HRESULT `CfExecute`
- **THEN** ответ задания сформирован прежними правилами, после ответа в `wholeFileCh` поступила ровно одна задача с `FileID` F и базовым замером отметки
- **AND** в логе одна Debug-запись `FETCH_WHOLE_RESUME fileID=<F> size=<размер> onDisk=<замер> event=trigger`
- **AND WHEN** в стенд-сценарии W5ka редактор убит через 4 секунды после ответа монолита холодного плейсхолдера 256 МиБ, а повторная правка начинается через 20 секунд после убийства
- **THEN** обе проверки W5ka выполнены: задача первого эпизода завершилась `result=err` без `FETCH_AV_STALL`; Flush повторной правки — не дольше 160 секунд без ошибки, `allocEnd` равен 256 МиБ
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeTriggeredByRangedAnswer [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestWholeFileResumeJob [НОВЫЙ ТЕСТ]
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-resume/tasks.md::5.1 (G-R1) [СТЕНД-ГЕЙТ]

#### Scenario: Читатель уже посадил данные
- **WHEN** первый замер задачи продолжения файла F дал `OnDiskDataSize` больше базового
- **THEN** задача завершена на первом замере без вызова `Hydrate`, в логе одна Debug-запись `FETCH_WHOLE_FILE` с `result=skip` и `waited=250ms`
- **AND** отметка F сохранена, её базовый замер равен этому замеру, момент постановки прежний
- **AND WHEN** затем файл F дал ещё один успешный ranged-ответ, и посадки между задачами не было
- **THEN** поставленная им задача продолжения дошла до `Hydrate`
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeReaderLandedSkip [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeRebasedThenHydrate [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestWholeFileResumeLanded [НОВЫЙ ТЕСТ]
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-resume/tasks.md::5.6 (G-R6) [СТЕНД-ГЕЙТ]
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-resume/tasks.md::5.7 (G-R7) [СТЕНД-ГЕЙТ]

#### Scenario: Рост между замерами
- **WHEN** первый замер задачи продолжения файла F равен базовому, а второй дал `OnDiskDataSize` больше первого
- **THEN** задача завершена на втором замере без вызова `Hydrate`, в логе одна Debug-запись `FETCH_WHOLE_FILE` с `result=skip`; базовый замер отметки F равен второму замеру
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeGrowthSkip [НОВЫЙ ТЕСТ]

#### Scenario: Файл дегидрирован
- **WHEN** первый замер задачи продолжения файла F дал `OnDiskDataSize` меньше базового
- **THEN** задача завершена на первом замере без вызова `Hydrate`; базовый замер отметки F равен этому замеру
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeDehydratedSkip [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestWholeFileResumeLanded [НОВЫЙ ТЕСТ]

#### Scenario: Посадки нет
- **WHEN** все пять замеров наблюдения задачи продолжения файла F дали `OnDiskDataSize`, равный базовому, и базовый меньше размера файла
- **THEN** до пятого замера гидратация хранилища не вызвана, на пятом замере вызвана ровно один раз
- **AND** в логе одна запись `FETCH_WHOLE_FILE` с `result=ok` и `waited=1000ms` и одна `HYDRATE_SUMMARY` с `result=ok`
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeTriggeredByRangedAnswer [НОВЫЙ ТЕСТ]

#### Scenario: Чтение без посадки
- **WHEN** чужой процесс открыл файл F с живой отметкой с `FILE_FLAG_SEQUENTIAL_SCAN` и читает 64 КиБ через ReadFile
- **THEN** чтение завершается не дольше 2 секунд без ошибки; задача продолжения вызвала `Hydrate` ровно один раз, в логе одна запись `FETCH_WHOLE_FILE` с `result=ok` и нет записей с `result=err`; отметка F снята, после повторной правки новых записей `event=trigger` по файлу нет
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-resume/tasks.md::5.12 (G-R10) [СТЕНД-ГЕЙТ]

#### Scenario: Исход продолжения
- **WHEN** задача продолжения файла F завершила гидратацию успешно и замер `OnDiskDataSize` не меньше размера файла
- **THEN** отметка F снята
- **AND WHEN** задача продолжения завершила `Hydrate` ошибкой с кодом отмены
- **THEN** отметка F поставлена заново с новым базовым замером, в логе ещё одна Debug-запись `event=armed`
- **AND WHEN** задача продолжения завершила `Hydrate` ошибкой без кода отмены
- **THEN** в логе одна Warn-запись `FETCH_WHOLE_FILE … result=err`, отметка F снята, новых записей `event=armed` нет
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeOutcomeRearmed [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeTriggeredByRangedAnswer [НОВЫЙ ТЕСТ]

#### Scenario: Дедупликация продолжения
- **WHEN** задача продолжения файла F находится в работе либо в очереди, и файл F дал ещё три успешных ranged-ответа
- **THEN** новых задач нет, записей `event=trigger` по-прежнему одна
- **AND WHEN** задача продолжения завершилась `result=skip`
- **THEN** следующий успешный ranged-ответ F ставит новую задачу с базовым замером отметки
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeSingleFlight [НОВЫЙ ТЕСТ]

#### Scenario: Продолжение не строится
- **WHEN** у файла F стоит живая отметка и задание F отвечает хотя бы одному условию: флаг `CallbackFetchDataFlagExplicitHydration` установлен, задание принадлежит сессии, ответ не успешен либо `CfExecute` вернул ошибочный HRESULT, задание отменено, у файла стоит метка «битый», очередь задач полна
- **THEN** задача продолжения не поставлена, записи `event=trigger` нет; при полной очереди в логе одна Debug-запись `FETCH_WHOLE_FILE … result=drop reason=queue-full`, задача файла не числится в работе
- **AND WHEN** задание F — требование «весь файл»
- **THEN** поставлена одна задача по действующему правилу, без базового замера
- **AND WHEN** у файла F нет отметки
- **THEN** успешный ranged-ответ F задачи не ставит
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeNotTriggered [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestWholeFileResumeJob [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileRangedReadUnchanged

#### Scenario: Размер файла изменился
- **WHEN** задание файла F с отметкой несёт `FileSize`, не равный размеру отметки
- **THEN** задача продолжения не поставлена, отметка F снята
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeNotTriggered [НОВЫЙ ТЕСТ]

#### Scenario: Срок отметки
- **WHEN** с момента постановки отметки файла F прошло меньше 10 минут
- **THEN** отметка действует
- **AND WHEN** прошло 10 минут и более
- **THEN** запись отметки удалена, успешный ranged-ответ F задачи не ставит
- **AND WHEN** задача продолжения F переназначила базу отметки
- **THEN** момент постановки отметки прежний
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeMarkTTL [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestWholeFileResumeSpecConstants [НОВЫЙ ТЕСТ]

#### Scenario: Пересчёт базы
- **WHEN** задача продолжения файла F завершилась без вызова `Hydrate` и отметка F стоит с размером, равным размеру задачи
- **THEN** база отметки F равна последнему замеру задачи, момент постановки прежний
- **AND WHEN** отметки F нет либо её размер отличен от размера задачи
- **THEN** запись отметки не создана и не изменена
- **AND WHEN** задача без базы (требование «весь файл») завершилась без вызова `Hydrate` при стоящей отметке F
- **THEN** база отметки F прежняя
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeRebaseGuards [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeRebasedThenHydrate [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeGrowthSkip [НОВЫЙ ТЕСТ]

#### Scenario: Удаление и замена файла
- **WHEN** к файлу F с отметкой применено событие замены содержания записи либо удаления или замены файла
- **THEN** отметка F снята
- **AND WHEN** событие по пути файла F относится к другому inode
- **THEN** отметка F сохранена
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeForgetOnEvent [НОВЫЙ ТЕСТ]
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-resume/tasks.md::3.3 (grep точек вызова)

#### Scenario: Остановка serve
- **WHEN** `Stop` провайдера выполнен при стоящих отметках
- **THEN** отметок нет; исполнитель, находящийся в `Hydrate`, не удерживает `Stop` дольше `stopWait`
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileStopClearsResumeMarks [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileStopDrainsQueue

#### Scenario: Пауза файла не обходится
- **WHEN** у файла F с отметкой есть запись паузы backoff и неявное ranged-задание F отвечено успешно
- **THEN** терминал `completed` снял паузу F по действующему требованию до постановки задачи продолжения; постановка задачи продолжения запись паузы не изменяет
- **AND WHEN** после постановки задачи продолжения у файла F возникла запись паузы backoff
- **THEN** явные джобы F удерживаются в полосе до конца паузы по действующему требованию
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeKeepsLaneBackoff [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesBackoffHoldsAndResets

#### Scenario: Нет события AV-stall по продолжению
- **WHEN** задача продолжения файла F завершила `Hydrate` ошибкой — с кодом отмены либо без него
- **THEN** записей `FETCH_AV_STALL` по файлу F нет, счётчик событий детектора не вырос
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeNoAVScanEvent [НОВЫЙ ТЕСТ]
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-resume/tasks.md::5.4 (G-R4) [СТЕНД-ГЕЙТ]

#### Scenario: Диагностика FETCH_WHOLE_RESUME
- **WHEN** отметка файла F поставлена либо не поставлена из-за отказа замера либо задача продолжения F поставлена
- **THEN** в логе по одной Debug-записи `FETCH_WHOLE_RESUME` на событие: `event=<armed|unarmed|trigger|partial>` — с `fileID=<F> size=<размер> onDisk=<замер>`, `event=cancel-held` — с `fileID=<F> size=<размер> off=<off> len=<len> delivered=<d>`; для `unarmed` — с `reason=measure-failed`
- **AND WHEN** задача продолжения F переназначила базу отметки
- **THEN** отдельных записей нет; новая база видна в `onDisk=` следующей записи `event=trigger`
- **AND** запись `FETCH_WHOLE_FILE` задачи продолжения имеет прежний формат и уровни; новых маркеров `[progress]` нет; форматы `FETCH_WHOLE_FILE`, `HYDRATE_SUMMARY`, `FETCH_JOB`, `CANCEL_FETCH_DATA`, `FETCH_BACKOFF` не изменились
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestWholeFileResumeSpecConstants [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileInterruptedMarkArmed [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileInterruptedNotArmed [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeTriggeredByRangedAnswer [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeRebasedThenHydrate [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileTextGolden

#### Scenario: Нет синхронного I/O на пути ответа
- **WHEN** ranged-задание файла F с отметкой обслуживается и ставит задачу продолжения
- **THEN** до возврата `serveFetchJob` счётчики `StandardInfoOf`, `StatOf` и `Hydrate` хранилища не выросли
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeTriggeredByRangedAnswer [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileNoSyncIOOnAnswerPath

#### Scenario: Сборка без гидратации требования
- **WHEN** задача продолжения ставится в сборке с тегом `nowholefile` — прямым вызовом постановки либо по успешному ranged-ответу файла с живой отметкой
- **THEN** задача не поставлена, в логе одна Debug-запись `FETCH_WHOLE_FILE … result=drop reason=disabled-by-build-tag`, записи `event=trigger` нет
- **Verified-by**: pkg/cfprovider/fetch_wholefile_off_test.go::TestFetchWholeFileResumeDisabledByBuildTag [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_wholefile_off_test.go::TestFetchWholeFileResumeRangedAnswerDroppedByBuildTag [НОВЫЙ ТЕСТ]

### Requirement: Уход потребителя не прерывает явную гидратацию требования

Явная джоба файла с задачей «весь файл» в работе и возрастом меньше предела удержания SHALL доставляться до конца несмотря на отмену: ответа отменой между порциями нет, терминал — как у неотменённой джобы, Debug-запись `event=cancel-held` одна на джобу. По достижении предела, без задачи файла, для неявной джобы и в сборке `nowholefile` отмена SHALL отвечаться немедленно по действующему правилу.

#### Scenario: Отмена удержана
- **WHEN** у файла F в работе задача «весь файл», явной джобе F возраста 3 секунды выставлен флаг отмены после доставки 8 МиБ из 44,7 МиБ
- **THEN** на следующей границе порций джоба продолжает чтение и доставку до полного покрытия и завершается успешно без ответа отмены; в логе одна Debug-запись `FETCH_WHOLE_RESUME fileID=<F> size=<размер> event=cancel-held off=<off> len=<len> delivered=8388608`, записи `FETCH_CANCEL` по джобе нет
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileCancelHeldForWholeFileTask [НОВЫЙ ТЕСТ]

#### Scenario: Предел возраста
- **WHEN** возраст отменённой явной джобы файла F с задачей «весь файл» достиг предела удержания (50 секунд — таймаут фильтра минус запас)
- **THEN** джоба ответлена `StatusCloudFileRequestCanceled` на остаток по действующему правилу, записи `event=cancel-held` нет
- **AND WHEN** отмена пришла джобе возраста не меньше 60 секунд (таймаут фильтра)
- **THEN** удержания нет
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileCancelHeldDeadline [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestWholeFileCancelHold [НОВЫЙ ТЕСТ]

#### Scenario: Отмена не удерживается
- **WHEN** флаг отмены выставлен явной джобе файла F без задачи «весь файл», либо неявной джобе файла с задачей «весь файл», либо джобе с нулевым `FileID` или нулевым моментом постановки
- **THEN** отмена отвечена `StatusCloudFileRequestCanceled` немедленно, записей `event=cancel-held` нет
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileCancelNotHeldWithoutTask [НОВЫЙ ТЕСТ]

#### Scenario: Сборка без гидратации требования
- **WHEN** в сборке с тегом `nowholefile` явной джобе выставлен флаг отмены
- **THEN** отмена отвечена немедленно, записей `event=cancel-held` и `FETCH_WHOLE_RESUME` нет
- **Verified-by**: pkg/cfprovider/fetch_wholefile_off_test.go::TestFetchWholeFileCancelNotHeldByBuildTag [НОВЫЙ ТЕСТ]

#### Scenario: Прерванная правка холодного плейсхолдера
- **WHEN** в стенд-сценарии W5ka редактор убит через 4 секунды после ответа монолита холодного плейсхолдера 256 МиБ, а повторная правка начинается через 20 секунд после убийства
- **THEN** записи `event=cancel-held` не меньше одной, все явные джобы первого эпизода завершены успешно, в первом эпизоде одна запись `FETCH_WHOLE_FILE` с `result=ok`, записей `event=armed` и `FETCH_AV_STALL` нет; Flush повторной правки — не дольше 160 секунд без ошибки, `allocEnd` равен 256 МиБ
- **Verified-by**: openspec/changes/fix-cfapi-whole-file-resume/tasks.md::10.1 (G-R1) [СТЕНД-ГЕЙТ]

### Requirement: Задача продолжения гидрирует диапазоны продолжения

Задача продолжения, дошедшая до гидратации, SHALL гидрировать явной гидратацией только записанные диапазоны продолжения — диапазоны неявных ranged-заданий файла с живой отметкой, записываемые на старте задания, не более 16 со слиянием пересекающихся, — а не весь файл; `HYDRATE_SUMMARY` сохраняет формат. После успеха при `OnDiskDataSize` меньше размера файла отметка SHALL остаться с переназначенной базой и записью `event=partial`, иначе — снята.

#### Scenario: Диапазон записывается на старте задания
- **WHEN** неявное ranged-задание файла F с живой отметкой (не требование «весь файл», тот же размер, без флага explicit) взято в работу
- **THEN** диапазон задания записан в отметку до ответа задания; счётчики `StandardInfoOf`, `StatOf` и `Hydrate` хранилища не выросли
- **AND WHEN** отметки нет, срок истёк либо размер файла отличен от размера отметки
- **THEN** диапазон не записан
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeRangeRecordedAtJobStart [НОВЫЙ ТЕСТ]

#### Scenario: Слияние и ёмкость
- **WHEN** в отметку записываются пересекающиеся, смежные и далёкие диапазоны, а затем семнадцатый далёкий диапазон
- **THEN** пересекающиеся и смежные слиты в один, порядок по началу, семнадцатый не записан
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestWholeFileResumeRanges [НОВЫЙ ТЕСТ]

#### Scenario: Гидратация только диапазонов продолжения
- **WHEN** задача продолжения файла F с записанными диапазонами дошла до гидратации
- **THEN** хранилище с `HydrateRanges` получило ровно записанные диапазоны, гидратация всего файла не вызвана, `HYDRATE_SUMMARY` несёт `ranges=` равным числу диапазонов
- **AND WHEN** хранилище не имеет `HydrateRanges`
- **THEN** вызвана прежняя гидратация всего файла
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeHydratesContinuationRangesOnly [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/hydrate_explicit_test.go::TestOsStoreHydrateRanges [НОВЫЙ ТЕСТ]

#### Scenario: Частичная посадка
- **WHEN** гидратация задачи продолжения файла F успешна и замер `OnDiskDataSize` меньше размера файла
- **THEN** отметка F сохранена с базой, равной замеру, и прежним моментом; в логе одна Debug-запись `FETCH_WHOLE_RESUME fileID=<F> size=<размер> onDisk=<замер> event=partial`, затем `FETCH_WHOLE_FILE` с `result=ok`
- **AND WHEN** замер не меньше размера файла
- **THEN** отметка F снята, записи `event=partial` нет
- **AND WHEN** замер `OnDiskDataSize` после успеха не удался
- **THEN** отметка F снята, записи `event=partial` нет
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumePartialKeepsMark [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_wholefile_test.go::TestFetchWholeFileResumeSuccessMeasureFailedClearsMark [НОВЫЙ ТЕСТ]
