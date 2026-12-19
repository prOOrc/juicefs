# Tasks: fix-cfapi-av-scan-stall

Обозначения: `[НОВЫЙ]` — файл, тип или функция, которых в репозитории нет.
Порядок влития: `add-cfapi-dehydrate-primitive` →
`fix-cfapi-dehydrate-lazy-open` → этот change (задачи группы 2 адресуют гейт в
виде follow-up-1). Новые `.go`-файлы начинаются лицензионным заголовком
Apache 2.0 (как pkg/cfprovider/dehydrate.go:1-18) и строками `//go:build
windows` / `// +build windows`; в каждом новом тестовом файле — комментарий
`// mutate_test_job_number: N` (N — очередной свободный, определить grep-ом по
`mutate_test_job_number:`).

Команды проверки (общие):

```text
TAGS  = cfapionly,nosqlite,nogspt,nogateway,nowebdav
BUILD : CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .
VET   : go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...
TEST  : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/
DET   : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'AVScan|RepairInconsistent|Inconsistent|AllocationSize|FetchDiagnostics|Progress' -count=1 ./pkg/cfapi/ ./pkg/cfprovider/
CMD   : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'Clouddrive|CloudDrive|Dehydrate|RepairInconsistent|Hash' -count=1 ./cmd/
LINT  : golangci-lint run ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...
```

## Group 1. pkg/cfapi: биндинги и помощники

- [x] 1.1 Добавить `procCfCloseHandle = modcldapi.NewProc("CfCloseHandle")`
  в pkg/cfapi/cfapi.go и обёртку `CfCloseHandle(handle syscall.Handle) error`
  `[НОВЫЙ]` в pkg/cfapi/operations.go (эскиз — design.md, «Освобождение
  защищённых хендлов»). Юнит-теста нет — реальный вызов cldapi; проверка
  стендом (S6, S7). Файлы: pkg/cfapi/cfapi.go, pkg/cfapi/operations.go.
  Проверка: BUILD, VET.
- [x] 1.2 Добавить `fileStandardInformation` и `FileAllocationSize` `[НОВЫЙ]` в
  pkg/cfapi/cfapi.go (эскиз — design.md). Файлы: pkg/cfapi/cfapi.go,
  pkg/cfapi/cfapi_test.go (`TestFileAllocationSize` `[НОВЫЙ ТЕСТ]`: реальный
  файл NTFS — значение ≥ 0; несуществующий путь — ошибка). Проверка: VET, DET.

## Group 2. Гейт дегидратации закрывается `CfCloseHandle`

- [x] 2.1 `cloudDriveDehydrateGate.Close` (cmd/clouddrive.go): вместо
  `windows.CloseHandle(g.h)` — `cfapi.CfCloseHandle(g.h)`; отказ — Warn с
  путём цели (`g.path` в follow-up-1), исход цели не меняет. Переписать
  комментарий `OpenDehydrateGate` (pkg/cfapi/gate.go): запрет `CfCloseHandle`
  снят (premis'а follow-up-1 опровергнута F22/F26). Файлы: cmd/clouddrive.go,
  pkg/cfapi/gate.go. Проверка: CMD.
- [x] 2.2 Тест `TestClouddriveDehydrateGateClosedWithCfCloseHandle` `[НОВЫЙ
  ТЕСТ]` (сценарий «Закрытие гейта»): хендл закрывается `CfCloseHandle` ровно
  один раз, `windows.CloseHandle` к значению гейта не применяется; отказ
  `CfCloseHandle` — Warn с путём, исход цели не меняется. Файлы:
  cmd/clouddrive_dehydrate_test.go. Проверка: CMD.

## Group 3. Прочие защищённые хендлы (отделимая группа — Open Questions O4 design.md)

- [x] 3.1 Заменить закрытие значения `CfOpenFileWithOplock` на `CfCloseHandle` в
  `SetInSyncStateByPath` (pkg/cfapi/operations.go:427-429),
  `SetPinStateByPath` (:462-464), `HydrateRangeByPath` (:483-485),
  `defaultHydrateRange` (pkg/cfprovider/hydration.go:509-511). Обновить
  комментарии («→ закрытие хендла»). Файлы: pkg/cfapi/operations.go,
  pkg/cfprovider/hydration.go. Проверка: BUILD, VET, TEST.
- [x] 3.2 Хендлы `windows.CreateFile` (`openPlaceholderHandle`,
  `openPlaceholderQueryHandle`, `openRevertHandle`) не менять. Проверка:
  `grep -n "CfOpenFileWithOplock" -A 8 pkg/cfapi/operations.go pkg/cfprovider/hydration.go`
  — в каждом блоке закрытие через `CfCloseHandle`.

## Group 4. Детектор AV-stall

- [x] 4.1 Создать pkg/cfprovider/avstall.go `[НОВЫЙ]`: константы
  `AVScanMonolithFloor`, `AVScanPairWindow`, `AVScanWarnInterval`,
  `AVScanWatchLimit`, `AVScanStateName`; типы `avScanCandidate`, `avScanClass`,
  `avScanState`, `avScanWatch`; функции `avScanClassify`, `avScanStallText`,
  `formatAVScanMarker`, `AVScanStateText`, `ParseAVScanState`,
  `AVScanStatusLine`; методы `Provider.WithAVScanStateFile`,
  `Provider.avScanCandidateOf`, `Provider.noteAVScan` (эскиз — design.md,
  «Детектор AV-stall», «Эмиссия»). Часы — `p.clock` (injectable, как
  `markSelfEvent`). Файлы: pkg/cfprovider/avstall.go,
  pkg/cfprovider/provider.go (поле `avScan`, запись нулевого состояния в
  `Start`). Проверка: BUILD, VET.
- [x] 4.2 Встроить детектор в `serveFetchJob` (pkg/cfprovider/fetch.go): кандидат
  — после lookup сеанса (:567); `noteAVScan` — после построения `term`
  (:729-750), рядом с `logFetchJob` (:754); на возвращаемое значение и статус
  ответа не влияет. Файлы: pkg/cfprovider/fetch.go. Проверка: TEST.
- [x] 4.3 Создать pkg/cfprovider/avstall_test.go `[НОВЫЙ]`:
  `TestAVScanClassify` (таблица: пара в окне → stall; монолит чужой
  неexplicit вне сеанса → monolith; explicit, initiator=self, сеансная — none;
  монолит не отвечен успехом — none; отказ с предшествовавшим CANCEL — none;
  окно истекло — none; `RequiredOffset != 0`, `RequiredLength != FileSize`,
  размер ниже порога, размер неизвестен — none),
  `TestAVScanStallTextGolden` (дословный текст с `remedy="real-time antivirus
  scan of the sync root: add a Defender exclusion for <root>"`),
  `TestFormatAVScanMarkerGolden` (дословная строка
  `[progress] av-stall: events=1 files=1 last=<unix>`), `TestAVScanEmissionDedup` (второе событие в пределах 10 мин —
  без Warn/маркера, `events=2`; после 10 мин — Warn и маркер),
  `TestAVScanStateRoundTrip` (`AVScanStateText`/`ParseAVScanState`),
  `TestAVScanStatusLine` (пустой stateDir / нет файла / events=0 / события),
  `TestServeFetchJobNotifiesAVScan` (хук вызывает `noteAVScan` один раз на
  джобу с фактами `term`). Проверка: DET.
- [x] 4.4 cmd: передать `cfprovider.WithAVScanStateFile(filepath.Join(stateDir,
  cfprovider.AVScanStateName))` в цепочке сборки провайдера
  (`cloudDriveServe`, рядом с `WithNeedsResizeFile`). Файлы: cmd/clouddrive.go.
  Проверка: CMD.

## Group 5. `clouddrive status`

- [x] 5.1 `cloudDriveStatus` (cmd/clouddrive.go:684-751): разрешить каталог
  состояния (`--state-dir`, дефолт по `--volume-name` — как в
  `cloudDriveStatusPath`) и печатать последней строкой `AV stall:   <value>`
  (`cfprovider.AVScanStatusLine`). Файлы: cmd/clouddrive.go,
  cmd/clouddrive_status_test.go (`TestClouddriveStatusAVStallLine` `[НОВЫЙ
  ТЕСТ]`: строка последняя, прежние строки без изменений). Проверка: CMD.

## Group 6. Runbook и требование конфигурации

- [x] 6.1 Создать docs/en/deployment/agio-drive-antivirus-exclusion.md `[НОВЫЙ]`
  (симптом, матрица F22, обязательное исключение sync root, команда
  `Add-MpPreference -ExclusionPath`, проверка через `clouddrive status` и
  `FETCH_AV_STALL`, отвергнутые альтернативы по F23/F24, ограничения — только
  Defender и path-исключение проверены). Проверка: `grep -n "add a Defender
  exclusion" docs/en/deployment/agio-drive-antivirus-exclusion.md` непусто.

## Group 7. `clouddrive repair-inconsistent`

- [x] 7.1 Создать pkg/cfprovider/inconsistent_cli.go `[НОВЫЙ]`: `InconsistentAllocFloor`,
  `IsInconsistentPlaceholder`, `InconsistentOps`, `InconsistentRequest`,
  `InconsistentResult`, `RepairInconsistent`, `InconsistentResult.Line` (порядок
  шагов и коды — design.md, «Команда `clouddrive repair-inconsistent`»). Файлы:
  pkg/cfprovider/inconsistent_cli.go. Проверка: BUILD, VET.
- [x] 7.2 Создать pkg/cfprovider/inconsistent_cli_test.go `[НОВЫЙ]`:
  `TestIsInconsistentPlaceholder`, `TestRepairInconsistentReport` (без `--apply`
  — `report`, ни одной мутации), `TestRepairInconsistentApply` (порядок:
  гидратация диапазонами `HydrateChunk` → сверка `OnDiskDataSize` → равенство
  SHA-256 → `Dehydrate` → пост-состояние alloc 0), `TestRepairInconsistentKeepHydrated`,
  `TestRepairInconsistentRefuses` (таблица кодов: `outside_root`, `not_found`,
  `is_directory`, `not_placeholder`, `not_in_index`, `not_synced`,
  `backend_mismatch`, `hub_unavailable`; `hash_mismatch` и `dehydrate_failed`
  оставляют файл гидратированным; `skipped reason=consistent` для здорового),
  `TestRepairInconsistentLine` (грамматика четырёх строк). Проверка: DET.
- [x] 7.3 cmd: вынести `cloudDriveBackendSHA256` `[НОВЫЙ]` из `cloudDriveHash`
  (вывод `hash` побайтно прежний); `cloudDriveInconsistentOps` `[НОВЫЙ]`;
  подкоманда `repair-inconsistent` (ArgsUsage `META-URL PATH [--apply]
  [--keep-hydrated]`, `setup(c, 2)`, строка-итог в stdout, коды выхода 0/1).
  Файлы: cmd/clouddrive.go, cmd/clouddrive_repair_inconsistent_test.go `[НОВЫЙ]`
  (`TestClouddriveRepairInconsistentRegistered`,
  `TestClouddriveRepairInconsistentLine` `[НОВЫЙ ТЕСТ]`). Проверка: CMD.

## Group 8. Стенд (Windows 26300) — гейты приёмки

Замена бинарника и рестарт движка на стенде — только по объявлению.

- [ ] 8.1 S1–S2: Defender активен на root — `FETCH_AV_STALL`, маркер, `status`;
  дедупликация 1/10 мин; повторная эмиссия после 10 мин.
- [ ] 8.2 S3–S5: ложные срабатывания исключены (явная гидратация, self-fetch,
  mmap без Defender); `AV stall:   none` без файла состояния.
- [ ] 8.3 S6–S7: защищённые хендлы — рост `HandleCount` serve за 100 выгрузок;
  гейт закрывается `CfCloseHandle`, цель открывается сразу после `state=ok`
  (Defender исключён).
- [ ] 8.4 S8–S9: `repair-inconsistent` — отчёт по 7 «зомби» и здоровому; ремонт
  `--apply` со сверкой SHA-256 против `clouddrive hash`.

## Group 9. Итерация 2 — гвард инициатора и честность текстов

Основание (стенд 2026-12-19, Defender исключён, integration-движок линии с
итерацией 1): правка холодного файла и создание секции после
`FILE_FLAG_SEQUENTIAL_SCAN` висят 60–121 с без всякого антивируса, а
`initiator=self` во всех строках трассы — все колбэки приходят на подключение
движка (`ownConnKey`, pkg/cfprovider/provider.go:805). Детектор с гвардом
`initiator != "self"` в проде инертен, тексты записи и runbook называют
единственной причиной Defender. Подробности — design.md «Итерация 2».
Порядок: 9.1–9.6 и стенд-гейт S10 (9.7) выполняются ДО влития
`fix-cfapi-write-cold-placeholder` (сборка с этого коммита до влития содержит
в текстах записи ссылку на ещё несуществующий `FETCH_WHOLE_FILE` — известное
временное расхождение); S11 (9.8) — после влития.
Новых тестовых файлов нет: правки в pkg/cfprovider/avstall_test.go
(`// mutate_test_job_number: 28`).

- [x] 9.1 Снять гвард инициатора, pkg/cfprovider/avstall.go: в `avScanClassify`
  (:119-121) убрать операнд `c.initiator != "self"`; в `avScanProbeSize`
  (:202-205) убрать ранний выход `av.initiator == "self"` — иначе для
  monolith-кандидата не читаются путь и размер и первая половина пары не
  классифицируется. Поле `initiator` структуры `avScanCandidate` (:77) и его
  заполнение в `avScanCandidateOf` (:186) удалить как неиспользуемые. Обновить
  комментарии :29, :105, :109-113, :196-199 («успешный whole-file запрос, не
  explicit, вне сеанса»). Файлы: pkg/cfprovider/avstall.go. Проверка: BUILD,
  VET, DET.
- [x] 9.2 Тексты записи `FETCH_AV_STALL` — `avScanStallText` (avstall.go:347-349):
  `basis=` без изменений, `note=` и `remedy=` дословно по design.md «Итерация
  2», «Тексты записи»; `remedy` содержит путь корня. Файлы:
  pkg/cfprovider/avstall.go. Проверка: DET (`TestAVScanStallTextGolden`).
- [x] 9.3 Тесты pkg/cfprovider/avstall_test.go (правка таблиц итерации 1 того же
  change):
  - `TestAVScanClassify`: строку `self_excluded` (:104-106) заменить на
    `self_monolith` — кандидат с признаками `monolith` классифицируется
    `avScanMonolith`; строку `monolith_unknown_initiator` (:94-96) и заполнение
    `initiator` (:53, :66) удалить вместе с полем;
  - `TestAVScanStallTextGolden` (:169-172): дословный ожидаемый текст с новыми
    `note=` и `remedy=`;
  - `TestServeFetchJobNotifiesAVScan` (:383): дополнить случаем «джоба "весь
    файл" с `ConnectionKey`, равным `ownConnKey` провайдера → хук `noteAVScan`
    вызван с классом monolith»;
  - `TestAVScanProbeSizeReadsPathAndSize` `[НОВЫЙ ТЕСТ]`: кандидату формы
    «весь файл» читаются путь из индекса и размер (`sizeKnown = true`).
  Проверка: DET.
- [x] 9.4 Дельта спеки (правка собственных ADDED-требований — change не
  архивирован): «Детектор AV-stall распознаёт паттерн по данным фильтра»
  (классификация не зависит от инициатора; сценарий «Self-fetch» заменён
  сценарием «Инициатор не влияет»), «Запись FETCH_AV_STALL и дедупликация»
  (тексты), «Ленивая гидратация требует исключения sync root из real-time
  антивируса» → «Исключение sync root из real-time антивируса рекомендуется»;
  добавляется требование «Stall требования весь файл не зависит от
  антивируса». Тексты уже записаны в specs/domain-cfapi-provider/spec.md этого
  change; после 9.1–9.3 сверить с кодом. Проверка: `openspec validate
  fix-cfapi-av-scan-stall --strict`.
- [x] 9.5 Runbook docs/en/deployment/agio-drive-antivirus-exclusion.md:
  переписать вводный абзац, Symptom, Root cause, «Required configuration» →
  «Recommended configuration», How to verify, What does not help, Limits по
  тексту design.md «Итерация 2», «Runbook». Проверка: `grep -n "does not depend
  on the antivirus" docs/en/deployment/agio-drive-antivirus-exclusion.md` —
  непусто.
- [x] 9.6 Сверить design.md с кодом итерации 2: Architectural Context (строки
  avstall.go), Component Map, Stand Gates S1 (новое `remedy=`). Проверка:
  чтение.
- [ ] 9.7 **S10 — детектор работает с инициатором `self`** (Verified-by
  сценария «Стенд без антивируса»): Defender исключён, движок линии без
  гидратации требования «весь файл»; чужой процесс открывает холодный 16 МиБ с
  `FILE_FLAG_SEQUENTIAL_SCAN` и создаёт секцию (либо правит холодный 4 МиБ) →
  Warn `FETCH_AV_STALL` с новыми `note=`/`remedy=`, маркер `[progress] av-stall:`,
  `status` показывает `events=1`.
- [ ] 9.8 **S11 — нет ложных событий при рабочей гидратации** (после влития
  `fix-cfapi-write-cold-placeholder`): правка холодного файла, рабочее mmap
  (flags 0), `clouddrive hydrate`, pin-revalidate → событий нет (`AV stall:
  none`); событие возникает только при неудачной гидратации требования
  (`FETCH_WHOLE_FILE … result=err`) или на движке без неё.

## Definition of Done

- [ ] `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .` — успех.
- [ ] `go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...` — без замечаний.
- [ ] `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/` — зелёные.
- [ ] `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'Clouddrive|CloudDrive|Dehydrate|RepairInconsistent|Hash' -count=1 ./cmd/` — зелёные.
- [ ] `go build ./... && go vet ./... && go test ./...` — по затронутым пакетам зелёные (полный прогон — на усмотрение основной сессии: репозиторий собирается тегами).
- [ ] `golangci-lint run ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...` — без замечаний.
- [ ] `grep -rn "CfOpenFileWithOplock" -A 8 pkg/cfapi/operations.go pkg/cfprovider/hydration.go` — в каждом блоке значение закрывается `CfCloseHandle`; в cmd/clouddrive.go `cloudDriveDehydrateGate.Close` вызывает `cfapi.CfCloseHandle`.
- [ ] Вывод `FETCH_JOB`, `FETCH_CANCEL_REJECTED` и ответы FETCH_DATA без изменений (существующие тесты fetch-диагностики зелёные без правки ожиданий).
- [ ] Новые файлы содержат лицензионный заголовок и `//go:build windows`; новые тесты — `// mutate_test_job_number: N`.
- [ ] Стенд-гейты S1–S9 пройдены; для группы 3 — замер `HandleCount` приложен к отчёту.
- [ ] Итерация 2 (группа 9): `grep -n 'initiator != "self"\|initiator == "self"' pkg/cfprovider/avstall.go` — пусто; `TestAVScanStallTextGolden` сверяет новые тексты; стенд-гейты S10–S11 пройдены.
- [ ] `openspec validate fix-cfapi-av-scan-stall --strict` — без ошибок (с учётом порядка влития: follow-up-1 архивирован раньше).
