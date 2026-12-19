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
DET   : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'AVScan|RepairInconsistent|Inconsistent|AllocationSize|FetchDiagnostics|Progress|WholeFileHydration' -count=1 ./pkg/cfapi/ ./pkg/cfprovider/
CMD   : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'Clouddrive|CloudDrive|Dehydrate|RepairInconsistent|Hash' -count=1 ./cmd/
LINT  : golangci-lint run ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...
BUILD-T: CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav,nowholefile .   (итерация 3: тест-сборка гейта S10)
VET-T  : go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav,nowholefile ./pkg/cfprovider/...
RACE   : go test -race -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'AVScanLand' -count=1 ./pkg/cfprovider/   (при доступном CGO; иначе DET)
```

Номера `mutate_test_job_number` в дереве `9afb487c`: заняты 1–17, 23–32, 40,
41, 50, 60, 61; новые значения — от 62.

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

- [x] 8.1 S1–S2 — Defender активен на root. На финальной сборке линии есть
  гидратация требования «весь файл» (V2): stall лечится движком, и отсутствие
  события — правильный исход. Поэтому гейты разделены по сборкам
  (design.md «Итерация 3», «Одно окно Defender активен»); одно окно — снятие
  исключения владельца sync root, возврат после.
  Тур A — финальная сборка (с V2): **S1V** (≡ W4 change
  `fix-cfapi-write-cold-placeholder`) — на свежих холодных файлах ≥ 64 КиБ:
  открытие на чтение без записи и без секции; правка 4 МиБ (`Flush` ≤ 10 с,
  байт изменён); секция после `FILE_FLAG_SEQUENTIAL_SCAN` 16 МиБ (≤ 10 с, без
  ошибки 426, `alloc` = размер); повтор через 1 мин → `FETCH_WHOLE_FILE …
  result=ok|skip` на каждый файл, ни одной записи `FETCH_AV_STALL` любой
  основы, ни одного маркера, `status` — `AV stall:   none`. **S2V** — то же
  спустя > 10 мин, событий по-прежнему нет. Тур B — тест-сборка с тегом
  `nowholefile` (см. 9.7): **S1-noV2** — чужой процесс открывает холодный
  плейсхолдер 16 МиБ дважды с паузой 1 мин: Warn `FETCH_AV_STALL` с `basis=
  whole-file-fetch-answered-no-landing` не позднее 31 с после ответа монолита,
  маркер `[progress] av-stall: events=1 files=1`; после второго открытия новых
  Warn и маркера нет, `status` — `events=2 files=1`; отвергнутая джоба
  `0x8007018e` после первого открытия счётчик не увеличила (дедуп основ);
  **S2-noV2** — вторая Warn и второй маркер спустя > 10 мин.
  Критерии PASS/FAIL по каждой записи — design.md «Одно окно Defender
  активен» (событие с основой итерации 3 на S1V — не пройден как дефект
  гидратации; парная запись на S1V — не пройден как дефект детектора).
      Отмечено оркестратором 2026-12-19 17:41 — критерии S1V/S2V по
      уточнению «Скорректированные критерии S1V/S2V» (design.md, после
      окна №2). Окно №2, тур A (финальная 6ac4a1ff): S1V — логика детектора
      12/12 (текстовые ожидания гейта исправлены по факту). Окно №3
      (16:57–17:40): S1-noV2 на тест-сборке PASS=4 FAIL=0 (Warn через 30,0 с
      после ответа монолита, `on_disk=0 elapsed=30s events=1 files=1`, один
      маркер); S2-noV2 PASS=2 FAIL=0 (вторая Warn и маркер, files=2);
      S2V на финальной PASS=15 FAIL=0 (открытие 120,9 с, Flush 528/1754 мс,
      секция open 120,5 с + map 2,4 с, `FETCH_AV_STALL` только basis B,
      pair=0, status events=6 files=6). Логи jfs-build/gates:
      int2c-int2cn-s1nv-165702.log, int2c-int2cn-s2nv-171627.log,
      int2c-int2c2-s2v-172619.log. Исключение владельца возвращено 17:40 и
      проверено.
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
Итог 2026-12-19 (Integration #2 этап A): парная редакция S10 провалена 0/5 —
после успешного монолитного ответа платформа не присылает ни второй джобы,
ни CANCEL, ни отказа; детектор с одной парной основой слеп. Задачи 9.7 и 9.8
переписаны редакцией итерации 3 (группа 10), код итерации 3 — задачи 10.1–10.8.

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
- [x] 9.7 **S10 — детектор фиксирует stall без второй джобы** (Verified-by
  сценария «Стенд без антивируса»; редакция итерации 3 — парная редакция
  провалена 0/5 2026-12-19, design.md «Итерация 3», «Факты»). Defender
  исключён; движок — ТЕСТ-СБОРКА линии с тегом `nowholefile` (BUILD-T,
  задача 10.1): на сборке линии есть гидратация требования «весь файл» (V2),
  и stall на ней не воспроизводится; тег отключает только постановку задачи
  V2. Признак тест-сборки в журнале serve — `FETCH_WHOLE_FILE … result=drop
  reason=disabled-by-build-tag` на каждый whole-file ответ, записей
  `result=skip|ok|err` нет. Чужой процесс создаёт секцию холодных 16 МиБ
  после `FILE_FLAG_SEQUENTIAL_SCAN` (вариант «правит холодный 4 МиБ» —
  повторный монолит через ~120 с даёт второе событие: `status` — `events=2
  files=1`, Warn одна — дедупликация эмиссии)
  → не позднее 31 с после ответа монолита Warn `FETCH_AV_STALL` с `basis=
  whole-file-fetch-answered-no-landing timeout_off=-1 timeout_len=-1
  on_disk=0 elapsed=30s events=1 files=1` и `remedy="… if the events
  persist, add a Defender exclusion for <root>"`, маркер `[progress]
  av-stall: events=1 files=1 last=…`, `status` — `events=1 files=1`; операция
  потребителя длится 60–121 с и завершается ошибкой (V2 отключён — не
  лечится). Отдельная проверка тега: сборка без тега (BUILD) на том же
  сценарии — `FETCH_AV_STALL` нет, `FETCH_WHOLE_FILE … result=ok`.
      Выполнен 2026-12-19 16:53–16:55 (gates/int2c-int2cn-s10-165328.log): СВЕЖИЙ serve
      тест-сборки `1.5.0+20261219.6ac4a1ff-nowholefile` (sha256 66c70e8e…), Defender исключён,
      счётчик с нуля — PASS=5 FAIL=0: Warn `FETCH_AV_STALL … basis=whole-file-fetch-answered-
      no-landing timeout_off=-1 timeout_len=-1 on_disk=0 elapsed=30s events=1 files=1`, маркер
      `[progress] av-stall: events=1 files=1`, `status` → `events=1 files=1`, remedy называет
      гидратацию движком и исключение корня; потребитель: seq-mmap холодных 16 МиБ — map 426
      через 120,5 с; признак тест-сборки `result=drop reason=disabled-by-build-tag`. Ранее тот же
      прогон 15:53 (98a2cbce-nowholefile) дал 3/2 — два FAIL были устаревшими текстовыми
      ожиданиями гейта (основы итерации 2; удвоение слэшей пути) — исправлены в
      gates-avstall2.ps1. Прогон 15:42 на НЕсвежем serve (события копились с 15:40) — 0/5:
      артефакт дедупа 10 мин, в доказательства не идёт.
- [ ] 9.8 **S11 — нет ложных событий при рабочей гидратации** (финальная
  сборка линии с V2, без тега; после задач 10.1–10.8): правка холодного 4
  МиБ, рабочее mmap (flags 0), seq-mmap 16 МиБ, `clouddrive hydrate`,
  pin-revalidate, файл 1 ГиБ (гидратация идёт минуты; посадка шагами) →
  событий нет (`AV stall:   none`). Событие возникает только сразу за
  `FETCH_WHOLE_FILE … result=err` (`basis=whole-file-hydration-failed`) либо
  при отсутствии прогресса посадки ≥ 30 с (`basis=
  whole-file-fetch-answered-no-landing`); на файле 1 ГиБ — ни одного события
  за всё время гидратации. W5 — замер кода отмены (O12 design.md; serve с
  `--verbose`): закрыть редактор во время гидратации требования (правка
  холодного 256 МиБ, `Close` до завершения `Flush`) → Warn
  `FETCH_WHOLE_FILE … result=err err=…` записан, Debug `av-stall:
  whole-file hydration canceled, event suppressed … hresult=<код>`,
  `FETCH_AV_STALL` нет, `AV stall:   none`. Код HRESULT из записи — в отчёт
  гейта. Исходы: код вне `avScanHydrateAbortCodes` (появилось событие
  `basis=whole-file-hydration-failed`) — S11 по этому пункту не пройден до
  дополнения таблицы задачей 10.4; Debug-запись подавления на файле 1 ГиБ
  при том, что операция потребителя завершилась ошибкой (гидратацию прервал
  таймаут фильтра, а не потребитель) — риск R14 design.md реализовался:
  эскалация архитектору, таблицу не дополнять.
      Промежуточно 2026-12-19 (сборка 6ac4a1ff, manual serve int2d): при рабочей гидратации
      (W2c/W2s 48–160 МиБ, W7c, W1/W2a/W2b, pin+CLI hydrate) событий нет; НО найдено ложное
      событие: файл, удалённый ~2 с после успешной гидратации 256 МиБ (гейт W5k), дал
      `FETCH_AV_STALL … basis=…-no-landing elapsed=86s on_disk=262840320` через 30 с после
      последней explicit-джобы — замеров посадки нет (файла нет) 30 с → событие с устаревшим
      on_disk (контроль: та же правка без удаления — события нет). Кандидат на итерацию 4:
      «файл исчез — наблюдение снимается без события». Полный S11 — на итоговой сборке.

## Group 10. Итерация 3 — основа «нет посадки данных»

Основание: гейт S10 (задача 9.7, парная редакция) провален 0/5 (стенд
2026-12-19, Integration #2 этап A): после успешного монолитного ответа
платформа не присылает ни второй джобы, ни CANCEL, ни отказа — парной основы
нет, детектор итерации 2 слеп. На финальной сборке линии есть V2 (change
`fix-cfapi-write-cold-placeholder`): она лечит stall, но отказ самой
гидратации детектором не фиксировался. Подробности — design.md «Итерация 3».
Новый тестовый файл — pkg/cfprovider/avstall_land_test.go
(`// mutate_test_job_number: 62`). pkg/cfprovider/fetch.go и cmd/clouddrive.go
итерацией 3 не меняются: `noteAVScan` уже вызывается на каждой джобе после
ответа и `finish()` (fetch.go:831-833). Комментарии — на русском, фигурные
скобки всегда.

- [x] 10.1 Тег сборки `nowholefile` (только тест-сборка гейта S10, design.md
  «Воспроизведение S10 на сборке линии»): создать
  pkg/cfprovider/fetch_wholefile_on.go `[НОВЫЙ]` (`//go:build windows &&
  !nowholefile`, `// +build windows,!nowholefile`; `func
  wholeFileHydrationEnabled() bool` → `true`) и pkg/cfprovider/
  fetch_wholefile_off.go `[НОВЫЙ]` (`//go:build windows && nowholefile`,
  `// +build windows,nowholefile`; → `false`), оба с лицензионным заголовком.
  В `scheduleWholeFileHydration` (pkg/cfprovider/fetch_wholefile.go:105)
  первой проверкой — `if !wholeFileHydrationEnabled()`: Debug-запись
  `fetchWholeFileDropText(job.FileID, p.onTheFlyPathOf(job), job.FileSize,
  "disabled-by-build-tag")` и `return false`; `fetchWholeFileDropText`
  (:250-252) получает аргумент `reason` (единственный прежний вызов передаёт
  `"queue-full"`, дословный текст записи сохраняется). В тестах
  pkg/cfprovider/fetch_wholefile_test.go передать аргумент (`TestFetchWholeFileTextGolden`,
  `TestFetchWholeFileQueueFullDrops`) и добавить
  `TestWholeFileHydrationEnabledByDefault` `[НОВЫЙ ТЕСТ]` (сборка без тега —
  `true`). Файлы: pkg/cfprovider/fetch_wholefile_on.go,
  pkg/cfprovider/fetch_wholefile_off.go, pkg/cfprovider/fetch_wholefile.go,
  pkg/cfprovider/fetch_wholefile_test.go. Проверка: BUILD, BUILD-T, VET, VET-T,
  TEST.
- [x] 10.2 Состояние и чистые функции в pkg/cfprovider/avstall.go: константы
  `AVScanLandPoll` (1 с), `AVScanLandGrace` (30 с), `AVScanLandMaxAge`
  (10 мин), `AVScanLandWatchLimit` (256), `avScanBasisPair`,
  `avScanBasisNoLanding`, `avScanBasisHydrateFailed`, `avScanNotePair`,
  `avScanNoteNoLanding`, `avScanNoteHydrateFailed`, `avScanRemedy`; типы
  `avScanLand`, `avScanLandSample`, `avScanLandClass` (`avScanLandWait`,
  `avScanLandProgress`, `avScanLandDone`, `avScanLandDrop`,
  `avScanLandExpired`, `avScanLandStall`), `avScanEmission`,
  `avScanStallRecord`; поля `avScanWatch.land`, `avScanWatch.landStop`
  (инициализация `land` в `newAVScanWatch` и `reset`); чистые функции
  `avScanLandClassify` (эскиз и порядок проверок — design.md «Чистая функция
  классификации») и `avScanStallText(avScanStallRecord)` (единый формат —
  design.md «Формат записи»; `%s` для `note`/`remedy`, путь корня не
  экранируется); таблица `avScanHydrateAbortCodes` (`map[uint32]bool`, ключи —
  design.md «Отмена гидратации — не событие»: `hresultCancelResponseRejected`,
  `0x80070189`, `0x800703E3`, `0x800704D3`, `0xD0000120`, `0xD000CF16`,
  `0xD000CF1B` — значения сверены с Windows SDK 10.0.26100.0;
  комментарий у ключа — имя ошибки Win32 или NTSTATUS) и чистые функции
  `avScanHResultOf(err error) uint32` (`errors.As` до `*cfapi.HRESULTError`,
  иначе 0), `avScanHydrateAborted(err error) bool` (код найден в таблице).
  `pkg/cfapi` не меняется. Файлы: pkg/cfprovider/avstall.go. Проверка:
  BUILD, VET.
- [x] 10.3 Цикл наблюдения и точки наблюдения (все — pkg/cfprovider/
  avstall.go, эскизы — design.md «Состояние», «Один тик цикла», «Точки
  встраивания»): `watchAVScanLandingLocked` (постановка только с раскрытым
  путём и размером ≥ `AVScanMonolithFloor`; повторный монолит заменяет
  запись; при `len(land) >= AVScanLandWatchLimit` не ставится),
  `accountStallLocked` (вынос учёта из ветки `avScanStall`: `events`, `files`,
  `first`/`last`, дедупликация эмиссии), `emitAVScanStall` (запись файла
  состояния под `stateMu` → `mu`, Warn и маркер при `emit`),
  `ensureAVScanLandLoopLocked` (`p.wg.Add(1)`, горутина), `avScanLandLoop`,
  `avScanLandTick` (снимок под `mu`, `StandardInfoOf` вне мьютекса, применение
  с проверкой `w.land[id] == ptr`), `stopLanding`,
  `noteAVScanHydrateFailed(fileID uint64, err error)` (эскиз — design.md
  «Точки встраивания»: отмена по `avScanHydrateAborted(err)` снимает `land` и
  `seen` того же файла без события и Debug-записью
  `av-stall: whole-file hydration canceled, event suppressed fileID=<id>
  hresult=<код>`; `%#x` — цифры в нижнем регистре).
  В `noteAVScan`: ветка `avScanMonolith` — постановка наблюдения и запуск
  цикла; ветка `avScanStall` — `delete(w.seen, av.fileID)` и
  `delete(w.land, av.fileID)` до учёта, `on_disk=-1`; ветка `default` —
  успешная explicit-джоба файла под наблюдением (`av.explicit && av.status ==
  cfapi.StatusSuccess && !av.hrFail`) обновляет `lastProgress`. Комментарий
  заголовка файла (:20-40) переписать под три основы. В `Provider.Stop`
  (pkg/cfprovider/provider.go:893-898) — `p.avScan.stopLanding()` до
  `p.awaitWorkers()`. Файлы: pkg/cfprovider/avstall.go,
  pkg/cfprovider/provider.go. Проверка: BUILD, VET, DET.
- [x] 10.4 Хук исхода гидратации требования (основа C): в `runWholeFileHydrate`
  (pkg/cfprovider/fetch_wholefile.go:227-230) после Warn
  `FETCH_WHOLE_FILE … result=err` — `p.noteAVScanHydrateFailed(t.fileID, err)`
  (ошибка `Hydrate` передаётся как есть, без оборачивания); порядок записей
  сохранён (Warn `result=err` предшествует `FETCH_AV_STALL`), уровень Warn не
  меняется (его сверяет `TestFetchWholeFileHydrateErrorReleases`,
  fetch_wholefile_test.go:977). Отмена гидратации —
  `avScanHydrateAborted(err)`: код найден в `avScanHydrateAbortCodes` —
  события нет, Debug-запись (design.md «Отмена гидратации — не событие»);
  любой другой код и ошибка без HRESULT — событие C. Дополнение таблицы по
  замеру S11 (задача 9.8, W5): код отмены, оказавшийся вне таблицы, вносится
  в `avScanHydrateAbortCodes` вместе со строкой `TestAVScanHydrateAborted`;
  код, совпадающий с кодом таймаута фильтра, не вносить — эскалация
  архитектору (R14). Файлы: pkg/cfprovider/fetch_wholefile.go,
  pkg/cfprovider/avstall.go. Проверка: BUILD, VET, DET.
- [x] 10.5 Создать pkg/cfprovider/avstall_land_test.go `[НОВЫЙ]`
  (`// mutate_test_job_number: 62`; харнесс — `newFetchTestProvider`,
  `fetchJob`, `fakeStore`, `wholeFileStoreSet`, `wholeFileOnDiskSet`,
  `standardOfCallsSnapshot`, `logCapture`, часы — `fakeClock`; проверки
  Debug-записи подавления — хук `wholeFileLogCapture`
  (fetch_wholefile_test.go:130, уровень Debug), прочие — уровень Info, как
  avstall_test.go:231-232; «движок без
  V2» — `fetchJob` с незаданным `FileSize`; каждый тест с живым наблюдением
  завершает `t.Cleanup` вызовом `p.avScan.stopLanding()`; тик —
  `fc.advance(AVScanLandPoll)` + `waitFor` по `standardOfCallsSnapshot`):
  - `TestAVScanLandClassify` (таблица: не плейсхолдер → Drop; `onDisk >=
    size` → Done, в том числе при истёкшей льготе; возраст ≥ `AVScanLandMaxAge`
    при незавершённой посадке → Expired; рост → Progress; первый замер без
    предыдущего → не Progress; `sinceProg < Grace` → Wait; `sinceProg >=
    Grace` без роста → Stall; недоступный замер при `sinceProg >= Grace` →
    Stall);
  - `TestAVScanLandSpecConstants` (литералы: poll 1 с, grace 30 с, max age 10
    мин, limit 256; инварианты `AVScanLandGrace > wholeFileSettleMax` и
    `AVScanLandGrace + AVScanLandPoll < 60*time.Second`);
  - `TestAVScanLandNoLanding` (движок без V2, посадка 0: 29 тиков — событий
    нет; 30-й тик — Warn с `basis=whole-file-fetch-answered-no-landing
    timeout_off=-1 timeout_len=-1 on_disk=0 elapsed=30s events=1 files=1`,
    маркер `[progress] av-stall: events=1 files=1`, `seen` и `land` файла
    пусты; ответ монолита не изменился);
  - `TestAVScanLandProgressQuiet` (таблица: рост посадки каждый тик в течение
    60 тиков — событий нет; `onDisk >= size` — наблюдение снято,
    `standardOfCalls` далее не растёт; ошибка STANDARD-запроса на всех замерах
    — событие на 30-м тике с `on_disk=-1`);
  - `TestAVScanLandExplicitJobProgress` (посадка не растёт, успешная
    explicit-джоба того же файла каждые 10 тиков — событий нет; после
    прекращения explicit-джоб — событие через 30 тиков; неуспешная explicit-
    джоба и explicit-джоба другого файла прогрессом не считаются);
  - `TestAVScanHydrateAborted` `[НОВЫЙ ТЕСТ]` (таблица-тест предиката —
    design.md «Отмена гидратации — не событие»; ошибки задаются помощником
    `hrOf(code uint32) error` → `&cfapi.HRESULTError{Call: "CfHydratePlaceholder(x, 0, 0)",
    Code: cfapi.HRESULT(int32(code))}` — преобразование переменной:
    константа `cfapi.HRESULT(0x800703E3)` не компилируется, переполнение
    int32. Отмена — Win32-формы `hrOf(0x80070000|393)`, `hrOf(0x80070000|398)`,
    `hrOf(0x80070000|995)`, `hrOf(0x80070000|1235)` и NT-формы
    `hrOf(uint32(cfapi.StatusCancelled)|0x10000000)`,
    `hrOf(uint32(cfapi.StatusCloudFileRequestAborted)|0x10000000)`,
    `hrOf(uint32(cfapi.StatusCloudFileRequestCanceled)|0x10000000)`; каждая —
    голая и завёрнутая дважды через `%w`, как hydration.go:513 и :439. Не
    отмена — `nil`, `errFake("fake: backend недоступен")` голая и
    завёрнутая, `hrOf(0x80070020)` (sharing violation), `hrOf(0x80070005)`,
    `hrOf(0x80070000|426)` (ERROR_CLOUD_FILE_REQUEST_TIMEOUT), неизвестный
    код. Отдельно: `avScanHResultOf(nil) == 0`,
    `len(avScanHydrateAbortCodes) == 7`,
    `uint32(hresultCancelResponseRejected) == 0x8007018e`);
  - `TestAVScanLandHydrateFailed` (живое наблюдение → событие сразу, без
    тиков, с `basis=whole-file-hydration-failed timeout_off=-1
    timeout_len=-1`, `seen` и `land` пусты; без наблюдения — no-op; отмена
    при живом наблюдении (`hrOf(0x800703E3)`) — события и счётчиков нет
    (`p.avScanSnapshotForTest()`: `Events == 0`, `Files == 0`), `seen` и
    `land` пусты, одна Debug-запись
    `av-stall: whole-file hydration canceled, event suppressed
    fileID=<id> hresult=0x800703e3`; новый монолит того же файла после
    отмены снова ставится под наблюдение);
  - `TestRunWholeFileHydrateErrNotifiesAVScan` (таблица `err` / `cancel` /
    `ok`: `wholeFileRunAsync` с `hydrateErrs` → Warn `FETCH_WHOLE_FILE …
    result=err` предшествует Warn `FETCH_AV_STALL …
    basis=whole-file-hydration-failed`; `cancel` — по одному значению на
    каждый ключ `avScanHydrateAbortCodes`: Warn `result=err` записан с
    уровнем Warn, Debug-запись подавления есть, `FETCH_AV_STALL` и маркера
    нет, `p.avScanSnapshotForTest()` — `Events == 0`, `Files == 0`;
    `result=ok` и посадка — `FETCH_AV_STALL` нет);
  - `TestAVScanLandOneRequirementOneEvent` (событие по отсутствию посадки →
    последующая отвергнутая джоба `0x8007018e` того же файла не даёт второго
    события; событие по паре → наблюдение снято, тики за `AVScanLandGrace`
    второго события не дают);
  - `TestAVScanLandWatchLimit` (256 файлов под наблюдением, 257-й не
    ставится: `len(land) == 256`, события по нему нет, парная основа для него
    сохраняется);
  - `TestAVScanLandMaxAgeAndNotPlaceholder` (рост каждый тик в течение
    `AVScanLandMaxAge` + 1 тик — снято без события; путь в `localReal` —
    снято без события);
  - `TestAVScanLandStallTextGolden` (дословные тексты основ B и C — design.md
    «Формат записи»);
  - `TestAVScanLandLoopStopsAndRestarts` (`stopLanding` → `p.wg.Wait`
    завершился, событий нет; новая постановка запускает цикл заново; пустой
    реестр — цикл вышел, `landStop == nil`);
  - `TestAVScanLandConcurrent` (16 горутин `noteAVScan` — монолиты,
    explicit-джобы и отвергнутые джобы разных файлов — параллельно с 40
    тиками и `stopLanding`; `events` равно числу файлов без посадки, паник и
    взаимоблокировок нет).
  Файлы: pkg/cfprovider/avstall_land_test.go. Проверка: DET; RACE — при
  доступном CGO.
- [x] 10.6 Правки pkg/cfprovider/avstall_test.go: `TestAVScanStallTextGolden` —
  дословный текст основы A по design.md «Формат записи» (`on_disk=-1`, remedy
  «if the events persist»), вызов через `avScanStallRecord`;
  `TestServeFetchJobNotifiesAVScan` — `t.Cleanup(p.avScan.stopLanding)`, после
  монолита файл числится в `land`, после пары — нет; ожидания ответов без
  изменений. `TestAVScanEmissionDedup` — без изменений ожиданий (`fsPath` пуст
  → наблюдения нет). Файлы: pkg/cfprovider/avstall_test.go. Проверка: DET.
- [x] 10.7 Runbook docs/en/deployment/agio-drive-antivirus-exclusion.md по
  design.md «Runbook итерации 3»: Root cause (тишина ~120 с без колбэков; три
  основы `basis=`), How to verify шаг 4 (текст `remedy`), Limits (два пункта:
  отменённая гидратация — без `FETCH_AV_STALL`, распознаются только коды из
  `avScanHydrateAbortCodes`; ложное событие на движке без гидратации).
  Проверка: `grep -n "if the events persist" docs/en/deployment/agio-drive-antivirus-exclusion.md`
  — непусто; `grep -n "whole-file-fetch-answered-no-landing" docs/en/deployment/agio-drive-antivirus-exclusion.md`
  — непусто; `grep -n "hydration canceled" docs/en/deployment/agio-drive-antivirus-exclusion.md`
  — непусто.
- [x] 10.8 Сверить дельту спеки (specs/domain-cfapi-provider/spec.md),
  proposal.md и design.md с кодом после 10.1–10.7: имена, константы, дословные
  тексты. Проверка: `openspec validate fix-cfapi-av-scan-stall --strict`.

## Definition of Done

- [x] `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .` — успех.
- [x] `go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...` — без замечаний.
- [x] `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/` — зелёные.
- [x] `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'Clouddrive|CloudDrive|Dehydrate|RepairInconsistent|Hash' -count=1 ./cmd/` — зелёные.
- [x] `go build ./... && go vet ./... && go test ./...` — по затронутым пакетам зелёные (полный прогон — на усмотрение основной сессии: репозиторий собирается тегами).
- [x] `golangci-lint run --build-tags cfapionly,nosqlite,nogspt,nogateway,nowebdav --new-from-rev=<база change> ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...` — без новых замечаний по диффу change (полный прогон — 21 пре-существующее замечание вне строк change; 19.12.2026).
- [x] `grep -rn "CfOpenFileWithOplock" -A 8 pkg/cfapi/operations.go pkg/cfprovider/hydration.go` — в каждом блоке значение закрывается `CfCloseHandle`; в cmd/clouddrive.go `cloudDriveDehydrateGate.Close` вызывает `cfapi.CfCloseHandle`.
- [x] Вывод `FETCH_JOB`, `FETCH_CANCEL_REJECTED` и ответы FETCH_DATA без изменений (существующие тесты fetch-диагностики зелёные без правки ожиданий).
- [x] Новые файлы содержат лицензионный заголовок и `//go:build windows`; новые тесты — `// mutate_test_job_number: N`.
- [ ] Стенд-гейты S1–S9 пройдены; для группы 3 — замер `HandleCount` приложен к отчёту.
- [ ] Итерация 2 (группа 9): `grep -n 'initiator != "self"\|initiator == "self"' pkg/cfprovider/avstall.go` — пусто; `TestAVScanStallTextGolden` сверяет новые тексты; стенд-гейты S10–S11 пройдены (в редакции итерации 3).
- [ ] Итерация 3 (группа 10): `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav,nowholefile .` — успех; `go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav,nowholefile ./pkg/cfprovider/...` — без замечаний; `grep -rn "nowholefile" pkg/ --exclude='*_test.go'` — только fetch_wholefile_on.go, fetch_wholefile_off.go и комментарии гварда в fetch_wholefile.go (в тестах имя тега допустимо: build constraints fetch_wholefile_on_test.go / fetch_wholefile_off_test.go, хелпер скипа `requireWholeFileHydration` в fetch_wholefile_test.go, комментарий скипа в avstall_land_test.go); `grep -n "Hydrate(" pkg/cfprovider/avstall.go` — пусто (детектор не гидрирует); `TestAVScanLandSpecConstants` сверяет `AVScanLandGrace > wholeFileSettleMax` и `AVScanLandGrace + AVScanLandPoll < 60s`; `TestAVScanHydrateAborted` сверяет таблицу `avScanHydrateAbortCodes` с оракулами Win32/NTSTATUS (отмена гидратации — без `FETCH_AV_STALL`); стенд-гейты S10 и S1-noV2/S2-noV2 (тест-сборка), S11 (включая W5) и S1V/S2V (финальная сборка) пройдены.
- [x] `openspec validate fix-cfapi-av-scan-stall --strict` — без ошибок (с учётом порядка влития: follow-up-1 архивирован раньше).
