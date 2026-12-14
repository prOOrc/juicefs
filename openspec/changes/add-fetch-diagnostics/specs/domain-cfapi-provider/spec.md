## ADDED Requirements

### Requirement: fetch-job-diagnostics

Движок SHALL эмитить диагностику FETCH_DATA-джоб однострочными `key=value`-записями с префиксом `FETCH_JOB`: при старте джобы, после каждой завершённой порции multi-piece джобы и терминальную после отправки ответа. Записи SHALL нести `fileID`, `xfer`, `off`, `len`, `initiator`, `inflight`, `phase`, `bytes`, `pieces`, `elapsed`; терминальная — на Warn при прерывании/ошибке/неудачном HRESULT `CfExecute`, иначе Debug.

#### Scenario: старт джобы
- **WHEN** движок начинает обслуживать FETCH_DATA-джобу
- **THEN** запись `FETCH_JOB` с `phase=started` пишется на уровне Debug
- **AND** `off` и `len` — запрошенные offset и length джобы
- **AND** `initiator` — одно из `self`, `foreign`, `unknown`
- **AND** `inflight` считает fetch-джобы, начатые и не завершённые
- **Verified-by**: pkg/cfprovider/fetch_diagnostics_test.go::TestFetchJobStartedRecord [НОВЫЙ ТЕСТ]

#### Scenario: прогресс multi-piece джобы
- **WHEN** джоба с `len` больше размера порции чтения завершает порцию
- **THEN** запись `FETCH_JOB` с `phase=piece` пишется на Debug с накопленными `bytes`/`pieces` и `pieceMs` равным длительности порции
- **AND** джоба с `len` не больше порции не пишет `phase=piece` записей
- **Verified-by**: pkg/cfprovider/fetch_diagnostics_test.go::TestFetchJobPieceRecords [НОВЫЙ ТЕСТ]

#### Scenario: джоба завершена
- **WHEN** чтение джобы завершилось и `CfExecute` вернул успешный HRESULT
- **THEN** терминальная запись `FETCH_JOB` с `phase=completed` содержит итоговые `bytes`, `pieces`, `elapsed`, `hresult`
- **Verified-by**: pkg/cfprovider/fetch_diagnostics_test.go::TestFetchJobCompletedRecord [НОВЫЙ ТЕСТ]

#### Scenario: джоба прервана отменой
- **WHEN** чтение джобы прервано отменой — до начала или между порциями
- **THEN** терминальная запись `FETCH_JOB` с `phase=canceled` пишется на Warn
- **AND** несёт `cause` (одно из `filter-cancel`, `deadline`, `watchdog`, `shutdown`, `other`), `bytes`/`pieces` на момент прерывания, `hresult` от `CfExecute`, `status` (отправленный CompletionStatus) и `respLen` (отправленный Length)
- **Verified-by**: pkg/cfprovider/fetch_diagnostics_test.go::TestFetchJobCanceledRecord [НОВЫЙ ТЕСТ]

#### Scenario: джоба упала
- **WHEN** чтение джобы закончилось ошибкой, отличной от отмены
- **THEN** терминальная запись `FETCH_JOB` с `phase=failed` на Warn несёт `err`, `bytes`, `pieces`, `elapsed`, `hresult`, `status`, `respLen`
- **Verified-by**: pkg/cfprovider/fetch_diagnostics_test.go::TestFetchJobFailedRecord [НОВЫЙ ТЕСТ]

#### Scenario: CfExecute отвергает ответ со статусом отмены
- **WHEN** `CfExecute` возвращает `0x8007018e` на ответ джобы, чтение которой было прервано отменой
- **THEN** дополнительная Warn-запись с `class=cancel-response-rejected` несёт `fileID`, `xfer`, `off`, `len`, `cause`, `status`, `respLen`, `hresult`
- **Verified-by**: pkg/cfprovider/fetch_diagnostics_test.go::TestCancelResponseRejectedRecord [НОВЫЙ ТЕСТ]

#### Scenario: получен CANCEL-колбэк
- **WHEN** движок получает CANCEL_FETCH_DATA-колбэк для fetch-джобы
- **THEN** запись `FETCH_CANCEL` с `fileID`, `xfer` и NTSTATUS колбэка (если колбэк его несёт) пишется на Debug до отмены джобы
- **Verified-by**: pkg/cfprovider/fetch_diagnostics_test.go::TestFetchCancelRecord [НОВЫЙ ТЕСТ]

### Requirement: pin-revalidate-гидрация диагностике подлежит

Шаги гидрации пути PIN-revalidate (`revalidatePlaceholder` → `store.Hydrate`) SHALL диагностироваться записями `REVALIDATE` (`step`, `fileID`, размер, дедлайн, `read`/`elapsed`/`err`), позволяющими по порядку относительно `FETCH_CANCEL`/`FETCH_JOB` определить драйвера ретрай-цикла гидрации (движок или фильтр).

#### Scenario: begin/end шаги гидрации revalidate
- **WHEN** PIN-revalidate инициирует гидрацию плейсхолдера через `store.Hydrate`
- **THEN** запись `REVALIDATE` с `step=hydrate-begin` (размер, остаток дедлайна) предшествует записи `step=hydrate-end` (прочитано, elapsed, err)
- **Verified-by**: pkg/cfprovider/fetch_diagnostics_test.go::TestRevalidateHydrateRecords [НОВЫЙ ТЕСТ]
