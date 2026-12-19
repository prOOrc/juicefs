# Spec Delta

## MODIFIED Requirements

### Requirement: Backoff файла после abandon и отвергнутых ответов

При включённых полосах после терминала джобы файла с исходом abandon либо с ошибочным HRESULT `CfExecute`
планировщик SHALL удерживать следующие джобы этого `FileID` в полосах, не занимая воркер, по таблице пауз из
сценариев; `completed`, чтение-отказ и RESTART-ответ SHALL снимать удержание целиком.
Разблокировка SHALL происходить не позднее `PausePoll` после истечения паузы; в legacy FIFO удержание SHALL NOT
действовать. Исключение — «Отвергнутый ответ после ухода потребителя».

#### Scenario: пауза растёт
- **WHEN** файл F дал три терминала подряд с исходом abandon
- **THEN** пауза перед следующей джобой F составляет 2 с, 4 с, 8 с; джобы F в паузе воркер
  не занимает
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesBackoffHoldsAndResets [НОВЫЙ ТЕСТ]

#### Scenario: пауза эскалирует и держится на потолке
- **WHEN** файл F дал подряд 12 терминалов с исходом abandon (каждый следующий — после
  истечения паузы плюс время выполнения, как в реальном цикле)
- **THEN** паузы перед следующими джобами F — 2 с, 4 с, 8 с, 60 с, 120 с, 240 с, 480 с,
  далее 10 минут стабильно (сброса на 2 с у потолка нет); файл в паузе воркером не
  занимает
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesBackoffEscalatesAfterRepeatedAbandons [НОВЫЙ ТЕСТ]

#### Scenario: успех снимает паузу
- **WHEN** файл F в паузе завершил джобу с `completed`
- **THEN** следующая джоба F берётся без паузы
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesBackoffHoldsAndResets [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesBackoffEscalatesAfterRepeatedAbandons [НОВЫЙ ТЕСТ]

#### Scenario: отказ чтения не начинает паузу
- **WHEN** терминал джобы файла F — ошибка чтения backend
- **THEN** пауза для F не начинается
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesBackoffNoHoldOnReadError [НОВЫЙ ТЕСТ]

#### Scenario: TTL от конца паузы
- **WHEN** запись файла с паузой 10 минут обрабатывается TTL-чисткой при `now < until +
  IdleTTL`
- **THEN** запись не удаляется; при тишине дольше `until + IdleTTL` запись вычищается,
  следующий abandon файла начинает новую серию с базы (attempts=1, пауза 2 с)
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesBackoffLongCapBeatsIdleTTL [НОВЫЙ ТЕСТ]

#### Scenario: отвергнутый ответ без отметки начинает паузу
- **WHEN** файл F без отметки «потребитель ушёл» дал пять терминалов подряд, каждый —
  `CfExecute` вернул `0x8007018e` (в том числе на ответ-отмена)
- **THEN** паузы перед следующими джобами F — 2 с, 4 с, 8 с, 60 с, 120 с; джобы F в паузе
  воркер не занимает
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesRejectedSeriesWithoutMarkControl [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_run_test.go::TestFetchOutcomeOf

#### Scenario: RESTART-ответ снимает удержание
- **WHEN** терминал джобы файла F — принятый ответ `RESTART_HYDRATION` (без ошибочного
  HRESULT `CfExecute`)
- **THEN** пауза F не начинается, существующая запись паузы снята
- **Verified-by**: pkg/cfprovider/fetch_run_test.go::TestFetchOutcomeOf
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesBackoffHoldsAndResets [НОВЫЙ ТЕСТ]

#### Scenario: серия продолжается исходами рядом с паузой
- **WHEN** исход файла F приходит не позже IdleTTL после конца последней паузы серии
- **THEN** следующий исход серии даёт следующую строку таблицы пауз (кап не сбрасывается
  собственным потолком), а не начинает серию с базы
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesBackoffEscalatesAfterRepeatedAbandons [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesBackoffLongCapBeatsIdleTTL [НОВЫЙ ТЕСТ]

## ADDED Requirements

### Requirement: Отвергнутый ответ после ухода потребителя

Отметка «потребитель ушёл» SHALL ставиться файлу, когда CANCEL_FETCH_DATA относится к активному заданию файла возрастом меньше 45 секунд
(адресовано либо диапазон отмены вложен в его диапазон) и без флага IO timeout.
Пока отметка жива (2 минуты), отвергнутый `CfExecute` исход задания файла, поставленного в очередь не позже отметки, SHALL быть нейтральным:
серия паузы не начинается, не удлиняется и не снимается. Постановка отметки и нейтральный исход SHALL давать Debug-запись `FETCH_BACKOFF`.

#### Scenario: Отметка по отмене молодого задания
- **WHEN** задание файла F поставлено в очередь 3,4 секунды назад и CANCEL_FETCH_DATA адресовано ему (равный диапазон либо RequestKey) с флагами `0x0` либо `0x2` (IO aborted)
- **THEN** отметка файла F поставлена, в логе одна Debug-запись `FETCH_BACKOFF fileID=<F>: consumer gone mark set (cancel age=<…>ms flags=<…>)`
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestConsumerGoneCancel [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesConsumerGoneObserver [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesConsumerGoneRegisteredAtStart [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchBackoffRecordTexts [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfapi/dispatcher_cancel_test.go::TestDispatcherFetchCancelObserver [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesConsumerGoneMarkRefresh [НОВЫЙ ТЕСТ]

#### Scenario: Остаток порционной доставки
- **WHEN** платформа отменяет недоставленный остаток порционного задания: CANCEL_FETCH_DATA несёт диапазон, вложенный в диапазон активного задания файла F, поставленного в очередь 11,4 секунды назад, с флагами `0x0`
- **THEN** флаг отмены заданию не ставится (диапазоны не равны), отметка файла F поставлена
- **Verified-by**: pkg/cfapi/dispatcher_cancel_test.go::TestContainFetchCancel [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfapi/dispatcher_cancel_test.go::TestDispatcherFetchCancelObserver [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesConsumerGoneRegisteredAtStart [НОВЫЙ ТЕСТ]

#### Scenario: Отметка не ставится по таймауту фильтра
- **WHEN** отмена относится к заданию возрастом 60 секунд с флагами `0x0` либо `0x1` (IO timeout), либо к заданию любого возраста с флагом `0x1`
- **THEN** отметка файла не поставлена, записи `FETCH_BACKOFF` нет
- **AND WHEN** затем файл дал пять терминалов подряд с ошибочным HRESULT `CfExecute`
- **THEN** паузы перед следующими джобами файла — 2 с, 4 с, 8 с, 60 с, 120 с
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestConsumerGoneCancel [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesTimeoutCancelDoesNotMark [НОВЫЙ ТЕСТ]

#### Scenario: Отмена без задания отметки не даёт
- **WHEN** CANCEL_FETCH_DATA не относится ни к одному активному заданию: у передачи нет активных заданий, отмена без диапазона, диапазон не вложен ни в один диапазон активных заданий, отмена — эхо отвеченного задания
- **THEN** отметка ни одного файла не поставлена, записи `FETCH_BACKOFF` нет
- **Verified-by**: pkg/cfapi/dispatcher_cancel_test.go::TestDispatcherFetchCancelObserver [НОВЫЙ ТЕСТ]

#### Scenario: Серия отвергнутых ответов после ухода потребителя
- **WHEN** у файла F стоит отметка и он дал пять терминалов подряд с ошибочным HRESULT `CfExecute`, каждое задание поставлено в очередь до отметки
- **THEN** записи паузы файла F нет; следующая джоба F в полосе LOW и следующая явная джоба F в полосе HIGH берутся без паузы
- **AND** каждый из пяти исходов дал одну Debug-запись `FETCH_BACKOFF fileID=<F>: rejected outcome neutralized (consumer gone mark set <…> ago)`
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesConsumerGoneNeutralizesRejectedSeries [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesHighLaneNotHeldAfterMark [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchRejectedTerminalNeutralizedAfterConsumerGone [НОВЫЙ ТЕСТ]
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchBackoffRecordTexts [НОВЫЙ ТЕСТ]

#### Scenario: Нейтральный исход не меняет существующую серию
- **WHEN** у файла F есть запись паузы (серия abandon) и поставлена отметка, и задание файла F, поставленное в очередь до отметки, завершилось отвергнутым `CfExecute` исходом
- **THEN** запись паузы F не изменена: попытки и конец паузы прежние; джобы файла F в полосе LOW удержаны до конца паузы
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesNeutralOutcomeKeepsExistingPause [НОВЫЙ ТЕСТ]

#### Scenario: Отметка действует только на задания до неё

- **WHEN** отвергнутый терминал принадлежит заданию, поставленному в очередь позже отметки, либо момент постановки которого неизвестен
- **THEN** исход учитывается в серии: при отсутствии записи паузы она начинается с 2 секунд
- **AND WHEN** задание поставлено в очередь в момент отметки
- **THEN** исход нейтрален
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesConsumerGoneOnlyBeforeMark [НОВЫЙ ТЕСТ]

#### Scenario: Отметка не меняет серию abandon
- **WHEN** файл F с отметкой дал пять терминалов подряд с исходом abandon
- **THEN** паузы перед следующими джобами F — 2 с, 4 с, 8 с, 60 с, 120 с
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesAbandonedSeriesUnchangedByMark [НОВЫЙ ТЕСТ]

#### Scenario: Успех снимает паузу и сохраняет отметку
- **WHEN** файл F с паузой и отметкой завершил джобу с `completed`
- **THEN** запись паузы F удалена, отметка F сохранена
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesOKClearsPauseUnderMark [НОВЫЙ ТЕСТ]

#### Scenario: Срок отметки
- **WHEN** с момента отметки файла F прошло больше 2 минут
- **THEN** запись отметки удалена; отвергнутый исход задания F, поставленного в очередь до отметки, учитывается в серии с 2 секунд
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesConsumerGoneMarkTTL [НОВЫЙ ТЕСТ]

#### Scenario: Legacy FIFO
- **WHEN** полосы выключены
- **THEN** планировщик полос не создан, отметка не ставится
- **Verified-by**: pkg/cfprovider/fetch_lanes_test.go::TestFetchLanesLegacyMode
- **Verified-by**: pkg/cfprovider/fetch_lanes_antihang_test.go::TestFetchLanesConsumerGoneRegisteredAtStart [НОВЫЙ ТЕСТ]
