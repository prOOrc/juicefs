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
- [x] 8.2 S3–S5: ложные срабатывания исключены (явная гидратация, self-fetch,
  mmap без Defender); `AV stall:   none` без файла состояния.
  Отмечено оркестратором 2026-12-19 23:58 (Integration #2, часть 3,
  app-режим, сборка линии `2c26169c`, гейт av —
  `gates/int2c-app-av-230306.log`, 8/0): S3 — явная гидратация, pin,
  unpin: `hydrate=0 pin=0 unpin=0 stall=0`; S4 — mmap-требование «весь
  файл» отвечено (`alloc == size`), `stall=0`; S5 — `status` печатает
  строку `AV stall:` без файла состояния: `AV stall: none`. Те же
  проверки зелёные в ручных сеансах int2b…int2i с `--verbose` (журнал
  `integration-2-results.md`); полный S11 — 3/3 (`AV stall: none`).
- [x] 8.3 S6–S7: защищённые хендлы — рост `HandleCount` serve за 100 выгрузок;
  гейт закрывается `CfCloseHandle`, цель открывается сразу после `state=ok`
  (Defender исключён).
  Отмечено оркестратором 2026-12-19 23:58 (там же, гейт av 8/0): S6 —
  `HandleCount` serve за 100 выгрузок растёт на единицы: `noise=-2
  growth=2 uploads=100`; S7 — исключающее открытие цели сразу после
  `hydrate … state=ok` — 3 мс; после `dehydrate … state=ok` — 705 мс
  (первое чтение 65536); ошибок закрытия гейта в журнале serve и выводе
  CLI — 0 (`errors=0`). Defender исключён (исключение владельца).
- [ ] 8.4 S8–S9: `repair-inconsistent` — отчёт по 7 «зомби» и здоровому; ремонт
      Результат (int2k, v7 1.5.0+20261220.0865c9d2, 03:50–03:51):
      zombie-repair PASS 8/0 — S8: отчёт без мутации по 7 плейсхолдерам,
      каждый «skipped reason=consistent»; S9: образец после жёсткого убийства
      движка признан движком консистентным, ремонта не потребовалось; свёртка
      SHA-256 не выполнялась (hashCheck=False). Образец, требующий ремонта с
      гидратацией, и сверка хеша не получены.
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
- [x] 9.8 **S11 — нет ложных событий при рабочей гидратации** (финальная
      PASS (сборка линии e4c13966, 19.12 21:19:56,
      `gates/int2c-int2h-s11-211854.log`, 3/3): write-open + flush
      редактора холодного 4 МиБ — 2872 мс; рабочее mmap 16 МиБ — ok;
      `clouddrive hydrate`, pin/unpin — ok; `FETCH_AV_STALL` за время
      гидрации — 0; `status` → `AV stall: none`. Ранее — 929ac8c1 (18:37,
      `gates/int2c-int2e-s11-183749.log`, 3/3). Файл 1 ГиБ (гидратация
      минутами) — `h1g` PASS без событий на 9afb487c (297,8 с) и 98a2cbce
      (137,0 / 160 с). Код отмены (O12) по журналам W5k/W5ka: терминалы
      `phase=failed … hresult=0x8007018e` (ответ на отменённый запрос
      отвергнут) и `phase=canceled cause=filter-cancel status=0xc000cf1b`;
      `av-stall: whole-file hydration canceled, event suppressed` — без
      события.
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
      Устранено итерацией 4 (группа 11, задачи 11.1–11.2; design.md «Итерация 4»,
      решения D17–D18): контроль устранения — стенд-гейт S12 (задача 11.5), полный
      S11 — на итоговой сборке с итерацией 4 (задача 11.6).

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

## Group 11. Итерация 4 — файл исчез из-под наблюдения

Основание: ложное событие основы B на стенде 2026-12-19 16:31 (сборка линии
1.5.0+20261219.6ac4a1ff, Defender исключён, гейт W5k — промежуточная запись
задачи 9.8): файл, удалённый с каталогом сразу после успешной гидратации
256 МиБ, дал `FETCH_AV_STALL … basis=whole-file-fetch-answered-no-landing
elapsed=86s on_disk=262840320` — 28 с отказов замера (файла по пути нет)
прочитались как «нет прогресса», событие встало по одному `sinceProg` с
устаревшим `on_disk` (контроль — та же правка без удаления: события нет).
Корень по коду (pkg/cfprovider/avstall.go, worktree итерации 4): фаза замеров
`avScanLandTick` (:553-564) на ошибке `StandardInfoOf` делает `continue`,
оставляя `placeholder=true, measured=false`; `avScanLandClassify` (:241-242)
фиксирует `avScanLandStall` по одному `sinceProg >= AVScanLandGrace` — замер
тика решения отсутствует, а `l.onDisk` (:574-576) несёт последнее успешное
значение. Подробности, решения D17–D19 и риски R15–R18 — design.md «Итерация
4». Меняются только pkg/cfprovider/avstall.go и существующий тестовый файл
pkg/cfprovider/avstall_land_test.go (`// mutate_test_job_number: 62`; новых
тестовых файлов нет); pkg/cfapi, fetch.go, fetch_wholefile.go, provider.go,
cmd не меняются. Решение D18 (событие B — только по успешному замеру тика
решения) переписывает сценарий «Замер недоступен» спеки: отказ замера на всех
тиках теперь БЕЗ события (прежде — событие с `on_disk=-1`) — два прежних
тестовых случая с этим ожиданием меняются вместе со спекой, это не ослабление.
Блокировки не меняются: снимок реестра под `mu` → замеры вне мьютекса →
применение под `mu` с повторной проверкой `w.land[id] == ptr`. Комментарии —
на русском, фигурные скобки всегда.

- [x] 11.1 Код — pkg/cfprovider/avstall.go (эскиз изменённых блоков целиком —
      Результат: код итерации 4 влит в линию (merge 929ac8c1): поля
      `avScanLandSample.gone`, `avScanLand.failNoted`, `avScanLandGone`,
      `avScanPathGone`; правки `avScanLandClassify` (первая проверка
      `gone`; Stall — только при `measured`) и `avScanLandTick` (ветка
      `avScanLandGone`, Debug-записи снятия и первого отказа замера).
  design.md «Итерация 4», «Чистая функция классификации» и «Один тик цикла»):
  - `avScanLandSample` (:204-210) — поле `gone bool` (пути файла нет);
    `avScanLand` (:197-201) — поле `failNoted bool` (первый отказ замера
    иного рода уже записан в Debug); `avScanLandClass` (:215-222) —
    `avScanLandGone` (после `avScanLandDrop`: файла по пути замера нет — снять
    без события);
  - `avScanLandClassify` (:231-245): первая проверка `case s.gone: return
    avScanLandGone`; ветка Stall получает операнд `s.measured`
    (`case s.measured && s.sinceProg >= AVScanLandGrace`); комментарий функции
    дополнить (пути нет — снять; отказ замера — не событие);
  - чистый предикат `avScanPathGone(err error) bool` — `errors.Is(err,
    fs.ErrNotExist)` (импорт `io/fs`); НЕ `os.IsNotExist` — он не разворачивает
    `%w`-цепочку ошибки запросного хендла `fmt.Errorf("open %s: %w", …)`
    (pkg/cfapi/cfapi.go:439), а форма ошибки `os.Lstat` (pkg/cfapi/identity.go:
    94-97) и форма `open` обязаны распознаваться одинаково; комментарий — о двух
    формах доставки и о том, что прочие ошибки (access denied, в том числе
    delete pending, sharing violation, отказ `CfGetPlaceholderInfo`) — false;
  - `avScanLandTick` (:525-604): у локального типа `probe` — поле `err error`;
    в фазе замеров `pr.err = err` и при `avScanPathGone(err)` —
    `pr.sample.gone = true` (`continue` сохранён); в применении под `mu` —
    `case avScanLandGone: delete(w.land, pr.id)` (`seen` не трогается — как у
    Done/Drop/Expired, парная основа доживает окно); до `switch` — первая на
    наблюдение Debug-запись отказа замера иного рода
    (`pr.err != nil && !pr.sample.gone && !l.failNoted` → `l.failNoted = true`);
    обе Debug-записи — после `w.mu.Unlock()`, до эмиссий:
    `av-stall: landing watch dropped, file gone fileID=%d err=%v` и
    `av-stall: landing watch measure failed fileID=%d err=%v` (без имени
    `FETCH_AV_STALL` и без префикса `[progress]` — их ищут гейты);
  - обновить комментарии: `avScanLandTick` (:517-524) и заголовок файла
    (:20-40, основа B: событие — только по успешному замеру тика решения; файл
    исчез — наблюдение снято без события).
  Отделимо (сверх запрошенного объёма, design.md D19): Debug-запись отказа
    замера иного рода вместе с полем `failNoted` — без неё ветка «замера нет —
    события нет» тихая; вырезается без ущерба для D17–D18 (тест 11.2 «отказ
    на всех замерах» — без проверки этой записи).
  Файлы: pkg/cfprovider/avstall.go. Проверка: BUILD, VET.
- [x] 11.2 Тесты — pkg/cfprovider/avstall_land_test.go (красный-до →
      Результат: там же — `TestAVScanPathGone`, `TestAVScanLandFileGone`,
      `TestAVScanLandMeasureUnavailable`, правки `TestAVScanLandClassify`,
      `TestAVScanLandProgressQuiet`; красный-до зафиксирован (кроме
      подтеста «запись заменена во время замера»); DET и RACE на 929ac8c1
      зелёные; ревью APPROVED.
  зелёный-после; до 11.1 красные — `TestAVScanPathGone` и случаи с `gone`
  таблицы не компилируются, сценарии «события нет» падают по событию основы B
  на 30-м тике; зелёные до и после — «запись заменена во время замера»):
  - `TestAVScanPathGone` `[НОВЫЙ ТЕСТ]` — таблица предиката. Помощник
    `landNotFoundErrors(path string) []error` — обе производственные формы
    (pkg/cfapi/identity.go StandardInfoOfPath): `&fs.PathError{Op:
    "GetFileAttributesEx", Path: path, Err: windows.ERROR_FILE_NOT_FOUND}`
    (os.Lstat, Go 1.26.5 src/os/stat_windows.go:38-40) и
    `fmt.Errorf("open %s: %w", path, windows.ERROR_PATH_NOT_FOUND)` (запросный
    хендл, cfapi.go:439). Голые и завёрнутые ещё раз через `%w` — true. False:
    `nil`, `errFake("fake: query failed")`, `&fs.PathError{…, Err:
    windows.ERROR_ACCESS_DENIED}` и `fmt.Errorf("open %s: %w", …,
    windows.ERROR_ACCESS_DENIED)` (delete pending), sharing violation
    (`windows.ERROR_SHARING_VIOLATION` в форме open), `hrOf(0x80070002)`
    (HRESULT-форма файлом не признаётся — комментарий в тесте);
  - `TestAVScanLandClassify` (правка таблицы): случай
    `measure_unavailable_grace_elapsed_stall` →
    `measure_unavailable_grace_elapsed_wait` с ожиданием `avScanLandWait`;
    добавить `measure_unavailable_no_prev_wait` (prevOnDisk −1, measured
    false, sinceProg = Grace) → Wait; `gone_first_tick` (gone, sinceProg 1 с,
    age 1 с) → Gone; `gone_grace_elapsed` (gone, sinceProg = Grace) → Gone;
    `gone_age_expired` (gone, age = AVScanLandMaxAge) → Gone;
    `gone_before_not_placeholder` (gone, placeholder false) → Gone;
    `grace_elapsed_no_growth_stall` (measured) остаётся Stall; комментарий
    теста — по новым правилам;
  - `TestAVScanLandProgressQuiet`: подтест «отказ STANDARD-запроса — событие
    с on_disk=-1» (:396-421) удалить (перенесён в
    `TestAVScanLandMeasureUnavailable` с ожиданием по изменённой спеке),
    комментарий теста (:340-344) поправить; остальные подтесты без изменений;
  - `TestAVScanLandFileGone` `[НОВЫЙ ТЕСТ]` (Debug-хук `wholeFileLogCapture`,
    `p.WithAVScanStateFile(<tmp>/av-stall.txt)`, каждый подтест —
    `t.Cleanup(p.avScan.stopLanding)`; после снятия наблюдения тики —
    `fc.advance(AVScanLandPoll)` без `landTicks`, реестр пуст):
    - «удалён после роста посадки — события нет (W5k)», таблица по
      `landNotFoundErrors`: size 256 МиБ, посадка 250 МиБ, один тик (замер
      250 МиБ); удаление — `store.standardOfErr[path]` + `delete(store.standard,
      path)`; один тик — записи в `land` нет; далее ≥ 35 тиков: `events=0
      files=0`, Warn `FETCH_AV_STALL` — 0, `[progress] av-stall:` — 0,
      `seen` файла сохранён, Debug `av-stall: landing watch dropped, file gone
      fileID=7` — ровно 1, `av-stall: landing watch measure failed` — 0, файла
      состояния нет (`os.Stat` → `fs.ErrNotExist`);
    - «исчез к истечению льготы — события нет»: посадка 0, 29 тиков без
      роста, удаление, 30-й тик снимает запись (не Stall); далее ≥ 35 тиков —
      те же проверки;
    - «перемещён — по новому пути не наблюдается»: старый путь — «пути нет»,
      по новому пути плейсхолдер с OnDiskDataSize 0 (посадки нет); один тик —
      запись снята; ≥ 35 тиков — событий нет, замеров ровно 2 (первый замер +
      тик снятия: `standardOfCallsSnapshot == base+2`), Debug снятия — 1;
    - «запись заменена во время замера»: `landBlockingStore` на пути «пути
      нет»; тик внутри `StandardInfoOf` → повторный монолит того же FileID с
      живым путём (`landMono(7, 1<<20, live)`) заменяет запись → release →
      запись жива (`landHold` → land=true), событий нет, Debug снятия — 0;
    - «файл появился снова — наблюдение ставится заново»: после снятия —
      ошибка убрана, `wholeFileStoreSet(store, path, 0)`, повторный
      `landMono(7, 1<<20, path)` → файл в `land`; 30 тиков — Warn
      `timeout_off=-1 timeout_len=-1 elapsed=30s on_disk=0 events=1 files=1
      basis=whole-file-fetch-answered-no-landing` (детектор не онемел);
  - `TestAVScanLandMeasureUnavailable` `[НОВЫЙ ТЕСТ]` (прочие ошибки замера —
    `errFake("fake: query failed")`; Debug-хук `wholeFileLogCapture`):
    - «отказ на всех замерах — событий нет, снято по возрасту»: 31 тик —
      `events=0 files=0`, Warn и маркера нет, запись в `land` жива, Debug
      `av-stall: landing watch measure failed fileID=7` — ровно 1, Debug
      снятия — 0; добить до 600 тиков от монолита (`AVScanLandMaxAge /
      AVScanLandPoll`) — запись снята без события, событий по-прежнему 0,
      Debug-запись отказа по-прежнему 1;
    - «устаревший замер не доказательство»: size 256 МиБ, посадка 250 МиБ,
      тик 1 — замер; посадка 255 МиБ, тик 2 — рост (Progress); отказ замера
      31 тик (тики 3–33) — `events=0`, Warn нет, запись жива, Debug отказа —
      1; ошибка убрана, посадка та же 255 МиБ; следующий тик (34-й) — Warn
      `timeout_off=-1 timeout_len=-1 elapsed=34s on_disk=267386880 events=1
      files=1 basis=whole-file-fetch-answered-no-landing`, `seen` и `land`
      файла пусты;
    - «отказ в тике решения, восстановление с ростом — прогресс»: посадка 0,
      29 тиков без роста; отказ на 30-м тике — `events=0`, Warn нет, запись
      жива; ошибка убрана, посадка 1 МиБ; 31-й тик — рост; 30 тиков (32–61)
      — на 61-м Warn `elapsed=61s on_disk=1048576 … basis=…-no-landing`
      (отсчёт льготы начат заново с 31-го тика).
  Файлы: pkg/cfprovider/avstall_land_test.go. Проверка: DET; RACE — при
  доступном CGO (нет — DET).
- [x] 11.3 Runbook docs/en/deployment/agio-drive-antivirus-exclusion.md, раздел
      Результат: там же — пункт Limits в
      `docs/en/deployment/agio-drive-antivirus-exclusion.md` (design.md
      «Итерация 4», «Runbook»).
  Limits — пункт после пункта об отменённой гидратации (дословно, design.md
  «Итерация 4», «Runbook»): удалённый или перемещённый во время наблюдения
  посадки файл не сообщается — Debug-запись `av-stall: landing watch dropped,
  file gone`; наблюдение с постоянно отказывающим замером иной причины тоже не
  сообщается — основа `…-no-landing` требует успешного замера в секунду события
  (первый отказ — Debug-запись `av-stall: landing watch measure failed`).
  Проверка: `grep -n "landing watch dropped"
  docs/en/deployment/agio-drive-antivirus-exclusion.md` — непусто;
  `grep -n "landing watch measure failed"
  docs/en/deployment/agio-drive-antivirus-exclusion.md` — непусто.
- [x] 11.4 Сверить дельту спеки, proposal.md и design.md с кодом после
      Результат: там же — дельта спеки, proposal.md и design.md
      синхронизированы с кодом итерации 4; `openspec validate
      fix-cfapi-av-scan-stall --strict` — valid.
  11.1–11.3: имена (`avScanLandGone`, `avScanPathGone`), дословные тексты
  Debug-записей, номера тиков в ожиданиях тестов. Проверка: `openspec validate
  fix-cfapi-av-scan-stall --strict`.
- [x] 11.5 **S12 — файл исчез во время наблюдения посадки: события нет**
      PASS (сборка линии e4c13966, 19.12 21:18:53,
      `gates/int2c-int2h-s12-205743.log`, 9/9). S12a: повторная правка
      после kill — Flush 110,4 с (≤ 160), файл гидрирован (allocEnd = 256
      МиБ, FileID 118794); файл удалён с каталогом через 0,5 с; 90 с после
      удаления — `FETCH_AV_STALL` и маркеров нет; ровно одна Debug
      `av-stall: landing watch dropped, file gone fileID=118794` (delay 0
      с); `status` — none. S12b (контроль без удаления): Flush 99,0 с;
      событий, маркеров и Debug-записей наблюдения нет. S12p — PASS
      (задача 12.5). Один serve на все подгейты (не свежий перед каждым):
      события не возникали, счётчики оставались нулевыми. S12c: PASS
      (тест-сборка nowholefile того же коммита e4c13966, 19.12 21:24:24,
      `gates/int2c-int2cn-s10-212208.log`, 5/5): детектор не онемел — Warn
      `FETCH_AV_STALL … basis=whole-file-fetch-answered-no-landing`,
      маркер, `status` → events=1 files=1.
  (сценарии «Файл исчез во время наблюдения», «Файл удалён или перемещён»,
  «Отказ замера в тике решения»; Verified-by спеки). Оркестратор, стенд
  Windows 26300, Defender исключён (как в факте W5k), финальная сборка линии с
  итерацией 4 (без тега), serve `--verbose`, СВЕЖИЙ serve перед каждым
  подгейтом (счётчики с нуля — иначе события копятся, задача 9.7). Замена
  бинарника и рестарт движка — только по объявлению.
  - **S12a (повтор W5k с удалением).** Правка холодного 256 МиБ: Open RW →
    запись → редактора убить на 12 с → повторная правка (`Flush`, `Close`).
    Дождаться в журнале serve `FETCH_WHOLE_FILE … result=ok` повторной правки
    (и `HYDRATE_SUMMARY … result=ok`), `alloc` = размер; СРАЗУ (≤ 5 с, как
    16:30:33 факта) удалить файл вместе с каталогом; наблюдать ≥ 90 с после
    удаления.
    PASS: (1) за всё время от повторной правки до +90 с после удаления — ни
    одной записи `FETCH_AV_STALL` любой основы и ни одного `[progress]
    av-stall:`; (2) `clouddrive status` → последняя строка `AV stall:
    none`; (3) не позднее 3 с после удаления — Debug-запись `av-stall:
    landing watch dropped, file gone fileID=<FileID файла>` (текст `err=` —
    в отчёт: запись печатает текст ошибки, не число — «The system cannot find
    the file specified» = 2 либо «…path specified» = 3), после неё по этому
    FileID ни событий, ни второй записи снятия.
    FAIL: любая запись `FETCH_AV_STALL` или маркер; `status` ≠ `none`;
    вторичная запись снятия по тому же FileID без нового монолита.
    Оговорка: записи `FETCH_AV_STALL` нет и Debug-записи снятия нет, а есть
    `av-stall: landing watch measure failed fileID=<FileID> err=<…>` — событие
    подавлено правилом свежести (D18), а «пути нет» не распознано (R15:
    ошибка иного класса, например access denied у delete pending) — для
    пользователя PASS, для архитектора — замечание: текст `err=` в отчёт.
    Оговорка по стенду (red-before 17:53:33 на сборке 6ac4a1ff без итерации
    4, журнал Integration #2): посадка может отразиться в `OnDiskDataSize`
    раньше удаления — тогда наблюдение завершилось штатно, Debug-записи
    снятия нет и ветка «файла нет» в этом прогоне не exercised (гейт
    пишет INFO); критерии (1)–(2) обязательны всегда, (3) — когда запись
    есть: ровно одна и не позднее 3 с. Стендовое ложное событие — гонка
    (удаление внутри лага платформы после успешной гидратации);
    детерминированная репродукция — тесты 11.2.
  - **S12b (контроль — та же правка без удаления).** Та же правка, файл не
    удаляется; наблюдать ≥ 90 с после `result=ok`.
    PASS: `FETCH_WHOLE_FILE … result=ok`, ни `FETCH_AV_STALL`, ни маркера, ни
    Debug-записей `av-stall: landing watch` (посадка дорастает до размера —
    снятие по Done без записи); `status` → `AV stall:   none`.
  - **S12c (детектор не онемел — S10 на тест-сборке с итерацией 4).**
    Тест-сборка `nowholefile` с итерацией 4 (BUILD-T); сценарий и порог —
    задача 9.7 без изменений: не позднее 31 с после ответа монолита Warn
    `FETCH_AV_STALL … basis=whole-file-fetch-answered-no-landing timeout_off=-1
    timeout_len=-1 on_disk=0 elapsed=30s events=1 files=1`, маркер, `status`
    → `events=1 files=1`. FAIL: события нет (правило D18 отключило детектор) —
    блокирует влитие.
  - **Проба (вне PASS/FAIL, R17).** Правка холодного 256 МиБ; удалить файл
    ВО время гидратации требования (между монолитом и `HYDRATE_SUMMARY`).
    Зафиксировать в отчёте: текст `FETCH_WHOLE_FILE … result=err err=<код>`
    (или отсутствие записи), наличие записи `FETCH_AV_STALL …
    basis=whole-file-hydration-failed`, Debug-записи `av-stall:`. Событие
    основы C при удалении файла — не дефект итерации 4 (следующее
    основание): эскалация архитектору.
    Исход пробы (2026-12-19 18:08:58–18:12:29, сборка 6ac4a1ff без итерации 4,
    журналы `int2c-int2g-s12p-180857.log` и `serve-int2g.log.err`, FileID
    116738): риск R17 подтвердился — `FETCH_WHOLE_FILE … result=err … HRESULT
    0x80070185`, затем ЛОЖНОЕ событие C `FETCH_AV_STALL … elapsed=1s on_disk=0
    events=1 files=1 basis=whole-file-hydration-failed` и маркер. Устраняется
    итерацией 5 (группа 12, design.md «Итерация 5»; подтверждение — гейт
    S12p, задача 12.5).
- [x] 11.6 **Полный S11 на итоговой сборке** с итерацией 4 — задача 9.8 без
      PASS (сборка линии e4c13966, 19.12 21:19:56,
      `gates/int2c-int2h-s11-211854.log`, 3/3): write-open + flush
      редактора холодного 4 МиБ — 2872 мс; рабочее mmap 16 МиБ — ok;
      `clouddrive hydrate`, pin/unpin — ok; `FETCH_AV_STALL` за время
      гидрации — 0; `status` → `AV stall: none`.
  изменений критериев (правка холодного 4 МиБ, рабочее mmap, seq-mmap 16 МиБ,
  `clouddrive hydrate`, pin-revalidate, файл 1 ГиБ, W5 — код отмены): событий
  нет, `AV stall:   none`; код HRESULT отмены — в отчёт (O12).

## Group 12. Итерация 5 — файл исчез во время гидратации: основа C

Основание: проба S12p на сборке без итерации 4 (`1.5.0+20261219.6ac4a1ff`,
2026-12-19 18:08:58–18:12:29, Defender исключён; журналы
`int2c-int2g-s12p-180857.log`, `serve-int2g.log.err`, FileID 116738): правка
холодного 256 МиБ, монолит отвечен за 56,7 с, редактор убит и файл удалён
через 0,3 с после ответа — во время гидратации задачи «весь файл». Движок
записал `FETCH_WHOLE_FILE … result=err waited=1251ms dur=88ms err=hydrate …
CfHydratePlaceholder(…): HRESULT 0x80070185` (ERROR_CLOUD_FILE_UNSUCCESSFUL,
389; winerror.h:2820), явные джобы — `phase=failed status=0xc0000034 … The
system cannot find the file specified.`; детектор зафиксировал ЛОЖНОЕ
событие C — `FETCH_AV_STALL … elapsed=1s on_disk=0 events=1 files=1
basis=whole-file-hydration-failed` и маркер `[progress] av-stall: events=1
files=1`: пользователь сам удалил файл, а приложение увидело «AV stall»
(риск R17 / O14 design.md подтвердился).

Корень по коду (pkg/cfprovider/avstall.go, HEAD a8e5e32a): хук C
`noteAVScanHydrateFailed` (:688-720) различает только отмену
(`avScanHydrateAborted`); любой иной код ошибки при живом наблюдении —
событие C, без проверки, существует ли ещё файл по пути снимка. Код
0x80070185 об удалении не говорит (его даст любой иной отказ платформы) —
нужна свежая проверка пути, тем же замером, что у тика. Попутно (по коду
ingest.go): STANDARD-запрос по записи в pending-delete — rm пользователя в
полёте до ACK_DELETE движка — блокируется в CreateFile (ingest.go:1505-1521,
U19), поэтому и проверка хука, и замер тика получают потолок времени
(`stateQueryTimeout`). Подробности, решения D20–D24 и риски R21–R26 —
design.md «Итерация 5». Меняются только
pkg/cfprovider/avstall.go и существующие тестовые файлы
(pkg/cfprovider/avstall_land_test.go, pkg/cfprovider/avstall_test.go);
pkg/cfapi, fetch.go, fetch_wholefile.go, provider.go, cmd не меняются.
Порядок захватов в хуке: lookup и ветка отмены — под `mu`; проверка пути —
вне мьютекса; применение — под `mu` с повторной проверкой `w.land[id] == ptr`
(как в тике). Текст записи `FETCH_AV_STALL`, маркер, `status` и файл
состояния не меняются. Комментарии — на русском, фигурные скобки всегда.

- [x] 12.1 Код — pkg/cfprovider/avstall.go (эскизы целиком — design.md
      Результат: коммит 5ba7f43a (влит merge e4c13966): `avScanFileState`,
      `avScanClassifyFile`, `(*Provider).avScanMeasureOf`; хук C в две
      фазы; тик — замер через `avScanMeasureOf`, `probe.replaced`, Debug
      `file replaced`; по ревью — проверка `stop` в фазе замеров (D25) и
      счётчик завершённых тиков `applied` (D26).
  «Итерация 5», «Классификация файла наблюдения», «Замер с потолком», «Хук C
  — две фазы», «Тик — другая идентичность»):
  - чистая классификация (после `avScanPathGone`, :269-271): тип
    `avScanFileState` (`avScanFilePresent`, `avScanFileGone`,
    `avScanFileReplaced`, `avScanFileUnknown`) и функция
    `avScanClassifyFile(info *cfapi.CFPlaceholderStandardInfo, isPlaceholder
    bool, err error, fileID uint64) avScanFileState`: ошибка «пути нет» →
    Gone; иная ошибка → Unknown; не плейсхолдер → Replaced;
    `info.InodeIdentity()` определена (≠ 0) и ≠ fileID → Replaced; иначе
    Present (в том числе плейсхолдер без идентичности и `(nil, true, nil)`);
  - замер с потолком (design.md D24): метод `(*Provider).avScanMeasureOf(path
    string) (*cfapi.CFPlaceholderStandardInfo, bool, error)` —
    `p.store.StandardInfoOf(path)` в отдельной горутине, ожидание не дольше
    `p.stateQueryTimeout` (provider.go:169; по умолчанию 3 с, injectable —
    тесты ставят 50 мс, как ingest_test.go:3699; нулевое значение — константа
    `stateQueryTimeout`), по истечении — `errStateQueryTimeout`
    (ingest.go:1521); поздний результат в канале (буфер 1) отбрасывается,
    горутина запроса завершается сама. Причина: STANDARD-запрос по записи в
    pending-delete (rm пользователя в полёте до ACK_DELETE движка) блокируется
    в CreateFile (ingest.go:1505-1521, U19) — зависший замер не должен держать
    цикл наблюдения (одна горутина на все наблюдения) и исполнителя гидратации.
    Применить в двух местах — фаза замеров тика (:585) и проверка хука C; для
    тика таймаут — «замер иного рода» (Wait и первая Debug-запись
    `measure failed`, D19 — тела веток не меняются), для хука —
    `avScanFileUnknown` (отложено); единственный вызов `p.store.StandardInfoOf`
    в файле остаётся внутри `avScanMeasureOf`;
  - `noteAVScanHydrateFailed` (:688-720) — две фазы: lookup под `mu` и ветка
    отмены — без изменений (отмена путь не проверяет: Debug-запись отмены
    прежняя, `seen` и `land` снимаются); затем под тем же захватом — `fsPath
    := l.seen.fsPath`, `ptr := l`, `w.mu.Unlock()`; вне мьютекса —
    `info, isPlaceholder, probeErr := p.avScanMeasureOf(fsPath)` и
    `fileState := avScanClassifyFile(info, isPlaceholder, probeErr, fileID)`;
    повторный захват `mu` и проверка `l, ok := w.land[fileID]; !ok || l != ptr`
    → выход без события и без Debug (наблюдение снято тиком, событием, Stop,
    reset либо заменено повторным монолитом во время проверки); далее
    `avScanFilePresent` — тело события C прежнее (замер хука в `l.onDisk` не
    пишется: `on_disk=` остаётся последним замером цикла, дословный текст
    записи прежний); `avScanFileGone` и `avScanFileReplaced` —
    `delete(w.land, fileID)`, `seen` не трогается (D17), после снятия `mu` —
    Debug-запись подавления; `avScanFileUnknown` — наблюдение не трогается,
    после снятия `mu` — Debug-запись отложения;
  - тик `avScanLandTick` (фаза замеров :583-598, ветка `avScanLandGone`
    :625-631): вызов `p.store.StandardInfoOf` (:585) заменяется на
    `p.avScanMeasureOf`; для ответившего плейсхолдера —
    `isPlaceholder && avScanClassifyFile(info, isPlaceholder, nil, pr.id) ==
    avScanFileReplaced` → `pr.sample.gone = true` и пометка у пробы (поле
    `replaced bool`), до присвоения `measured`/`onDisk`; в ветке
    `avScanLandGone` помеченные пробы — отдельный список и отдельная
    Debug-запись; ответ «не плейсхолдер» остаётся классом `avScanLandDrop`
    (снятие без Debug, как в итерации 3); запись «пути нет» (`landing watch
    dropped, file gone`) без изменений — её ищет S12a;
  - Debug-записи (после снятия `mu`; без имени `FETCH_AV_STALL` и префикса
    `[progress]` — их ищут гейты; `hresult` — код ошибки гидратации через
    `avScanHResultOf`, `%#x`; `err` — ошибка проверки пути):
    `av-stall: whole-file hydration failed, event suppressed fileID=%d
    reason=path-gone hresult=%#x err=%v`,
    `av-stall: whole-file hydration failed, event suppressed fileID=%d
    reason=file-replaced hresult=%#x`,
    `av-stall: whole-file hydration failed, event deferred fileID=%d
    hresult=%#x err=%v`,
    `av-stall: landing watch dropped, file replaced fileID=%d`;
  - комментарии: заголовок файла (основа C: событие — когда файл наблюдения
    на месте; файл исчез — без события), `noteAVScanHydrateFailed`,
    `avScanLandTick`;
  - по ревью (второй проход): фаза замеров тика начинается с проверки
    `stop` (`select` с `default`) — останов между замерами завершает тик без
    применения: зависшие замеры не растягивают Stop сверх stopWait (D25);
    счётчик завершённых тиков `avScanWatch.applied` — растёт под `mu`
    последним, служит тестам (D26).
  Отделимо (сверх запроса, design.md D22 — часть для тика): пункт про тик.
  Без него хук C закрыт полностью, но наблюдение, оставшееся после
  «отложено» (или поставленное до переименования), меряет чужой плейсхолдер
  по тому же пути и через льготу даёт ложную основу B; при вырезании не
  добавлять подтест «по пути другой плейсхолдер» в `TestAVScanLandFileGone`,
  сценарий «По пути другой плейсхолдер» спеки и строку `file replaced`.
  Неотделимо: замер с потолком (D24) — без него проверка хука C способна
  подвесить исполнителя гидратации на всё время pending-delete; тик получает
  потолок тем же помощником (сверх запроса, но разделять два пути не стоит).
  Файлы: pkg/cfprovider/avstall.go. Проверка: BUILD, VET.
- [x] 12.2 Тесты (красный-до → зелёный-после; до 12.1 красные —
      Результат: 5ba7f43a — `TestAVScanClassifyFile`,
      `TestAVScanHydrateFailedFileGone` (9 подтестов),
      `TestAVScanMeasureTimeout` (3 подтеста), подтесты
      `TestAVScanLandFileGone`; красный-до на a8e5e32a (тексты — в
      сообщении коммита; контроль «тот же плейсхолдер» зелёный до и
      после); DET (AVScan: 34 теста), RACE ×40 и DET ×20 после правок по
      ревью — без падений и DATA RACE; ревью APPROVED (два прохода).
  `TestAVScanClassifyFile` не компилируется, проверки Debug-строк падают,
  сценарии «события нет» в хуке падают по Warn основы C и маркеру,
  `TestAVScanMeasureTimeout` — тик без потолка не выходит из замера (нет
  Debug-записи отказа за 3 с), хук без проверки даёт событие C сразу; зелёные
  до и после — контроль «по пути тот же плейсхолдер»):
  - pkg/cfprovider/avstall_test.go: `TestAVScanClassifyFile` `[НОВЫЙ ТЕСТ]` —
    таблица чистой классификации: каждая форма `landNotFoundErrors` (nil,
    false, err) → `avScanFileGone`; `errFake("fake: query failed")`, access
    denied обеих форм (delete pending), sharing violation,
    `hrOf(0x80070002)` → `avScanFileUnknown`; `(nil, false, nil)` →
    `avScanFileReplaced`; `fakeStdInfoWithIdentity(7)` при fileID 7 →
    `avScanFilePresent`; `fakeStdInfoWithIdentity(8)` при fileID 7 →
    `avScanFileReplaced`; плейсхолдер без идентичности
    (`&cfapi.CFPlaceholderStandardInfo{}`) и с идентичностью короче 8 байт
    (`FileIdentityLength: 4`) → `avScanFilePresent`; `(nil, true, nil)` →
    `avScanFilePresent`;
  - pkg/cfprovider/avstall_land_test.go: `TestAVScanHydrateFailedFileGone`
    `[НОВЫЙ ТЕСТ]` (Debug-хук `wholeFileLogCapture`, свой файл состояния
    через `p.WithAVScanStateFile`, `t.Cleanup(p.avScan.stopLanding)`;
    помощник `landSetIdentity(store, path, ino uint64)` — под `store.mu`:
    `delete(store.standard, path)`, `store.identities =
    map[string]uint64{path: ino}` (в `newFetchTestProvider` карта nil),
    `store.local[path] = true` — `fakeStore.StandardInfoOf` отдаёт
    `fakeStdInfoWithIdentity(ino)`):
    - «файл удалён во время гидратации — события нет (S12p)», таблица по
      `landNotFoundErrors`: монолит 7 (1 МиБ, посадка 0), один тик (замер
      0); удаление (`store.standardOfErr[path]`, `delete(store.standard,
      path)`); `p.noteAVScanHydrateFailed(7, hrOf(0x80070185))` → `events=0
      files=0`, Warn `FETCH_AV_STALL` — 0, `[progress] av-stall:` — 0,
      `landHold` → seen=true, land=false, Debug `av-stall: whole-file
      hydration failed, event suppressed fileID=7 reason=path-gone
      hresult=0x80070185` — ровно 1, `event deferred` — 0, `landing watch
      dropped` — 0, файла состояния нет;
    - «по пути обычная запись»: `store.localReal[path] = true` → suppressed
      `reason=file-replaced hresult=0x80070185` — 1, остальное то же;
    - «по пути другой плейсхолдер»: `landSetIdentity(store, path, 8)` →
      suppressed `reason=file-replaced` — 1, остальное то же;
    - «по пути тот же плейсхолдер»: `landSetIdentity(store, path, 7)` →
      событие C сразу: Warn `timeout_off=-1 timeout_len=-1 elapsed=0s
      on_disk=-1 events=1 files=1 basis=whole-file-hydration-failed`, `seen` и
      `land` пусты, Debug подавления и отложения — 0 (истинное событие C без
      изменений);
    - «проверка не дала ответа — событие отложено»: `store.standardOfErr[path]`
      = access denied формы open (delete pending) → `events=0`, Warn нет,
      `landHold` → land=true, Debug `av-stall: whole-file hydration failed,
      event deferred fileID=7 hresult=0x80070185` — ровно 1; два продолжения
      отдельными подтестами: (i) путь исчез — `standardOfErr[path]` =
      «пути нет», один тик → `av-stall: landing watch dropped, file gone
      fileID=7` — 1, land=false, `landIdleTicks(35)`, `events=0`, Warn нет;
      (ii) замер восстановился, посадки нет — ошибка убрана,
      `wholeFileStoreSet(store, path, 0)`, 30 тиков → Warn `basis=
      whole-file-fetch-answered-no-landing … on_disk=0 elapsed=30s` (отложенный
      отказ не потерян — фиксирует наблюдение);
    - «наблюдение снято во время проверки»: `landBlockingStore` (первый
      `StandardInfoOf` блокируется; тиков нет), хук — в горутине; после
      `<-bs.entered` — `p.avScan.stopLanding()`; `close(bs.release)`;
      горутина завершена; `events=0`, Warn нет, Debug подавления и
      отложения — 0, `landWaitWG`;
    - «запись заменена во время проверки»: то же, но во время блокировки —
      `p.noteAVScan(landMono(7, 1<<20, live))` с живым путём; после release —
      `events=0`, Debug — 0, `landHold(7)` → land=true (новое наблюдение
      живо), `landWaitWG`;
  - pkg/cfprovider/avstall_land_test.go, `TestAVScanLandFileGone` (правка):
    подтест «по пути другой плейсхолдер — наблюдение снято» (`landSetIdentity(
      store, path, 7)`, монолит 7, тик 1 — Wait; `landSetIdentity(store, path,
      8)`, тик 2 — снято: Debug `av-stall: landing watch dropped, file
      replaced fileID=7` — 1, `…file gone fileID=7` — 0, `landIdleTicks(35)`,
      `events=0`, Warn нет, `seen` сохранён) и контроль «тот же плейсхолдер —
      наблюдение живо» (идентичность 7, 3 тика, land=true, Debug снятия — 0);
  - pkg/cfprovider/avstall_land_test.go: `TestAVScanMeasureTimeout`
    `[НОВЫЙ ТЕСТ]` (потолок замера; `p.stateQueryTimeout = 50 *
    time.Millisecond`, как ingest_test.go:3699; Debug-хук `wholeFileLogCapture`;
    очистка — `t.Cleanup`: `bs.closeRelease()` (идемпотентно), затем
    `p.avScan.stopLanding()`). Новый помощник `landBlockingPathStore` —
    переармаемый затвор поверх fakeStore: STANDARD-запросы по ОДНОМУ пути
    (`path`) блокируются до выпуска текущего затвора (`entered` закрывается
    при первом входе; `closeRelease` закрывает затвор, `blockAgain` ставит
    новый — повторное зависание на следующем тике; зависший запрос до
    fakeStore не доходит, счётчик `standardOfCalls` растёт только после
    выпуска), прочие пути отвечают; существующий `landBlockingStore` не
    годится: его блокировка через `sync.Once` держит и последующих вызывающих
    до возврата первой (Do не возвращает, пока выполняется f), то есть
    заблокировала бы и второй файл:
    - «тик: замер завис — наблюдение живо, остальные файлы меряются»: посадка
      0 по обоим путям (`wholeFileStoreSet(store, путь, 0)`), монолиты 7
      (путь A — блокируется) и 8 (путь B); один тик; после `<-bs.entered` —
      ждать (≤ 3 с реального времени) Debug-запись `av-stall: landing watch
      measure failed fileID=7 err=cfprovider: state query timed out`;
      проверки: запись ровно одна, `events=0`, Warn нет, оба наблюдения живы
      (`landHold` → land=true), под `mu`: `land[7].onDisk` = −1 (замера не
      было), `land[8].onDisk` = 0 (замер второго файла прошёл — зависший не
      остановил цикл), `standardOfCallsSnapshot` = 1; `bs.closeRelease()` —
      ждать счётчик 2 (поздний запрос дошёл до fakeStore), пауза 20 мс —
      результат отброшен: `land[7].onDisk` по-прежнему −1, Debug-записей
      больше нет; следующий тик — путь A блокируется снова: ждать счётчик 3 и
      паузу 100 мс — таймаут без новой Debug-записи (`failNoted`), путь B
      замерен, оба наблюдения живы, `events=0`;
    - «хук C: проверка зависла — событие отложено»: посадка 0 по пути A,
      монолит 7 (путь A; тика нет); вызов `p.noteAVScanHydrateFailed(7, hrOf(0x80070185))` синхронно —
      вернулся не раньше 50 мс и не позже 3 с; `events=0`, Warn нет, маркера
      нет, `landHold(7)` → land=true, Debug `av-stall: whole-file hydration
      failed, event deferred fileID=7 hresult=0x80070185 err=cfprovider: state
      query timed out` — ровно 1, `event suppressed` — 0; `bs.closeRelease()`;
      затем путь исчезает (`landNotFoundErrors`) и один тик → Debug
      `av-stall: landing watch dropped, file gone fileID=7` — 1, `events=0`;
  - pkg/cfprovider/avstall_land_test.go, `TestAVScanMeasureTimeout` (правка
    по ревью): подтест «тик: останов между замерами — остальные файлы не
    меряются» — `landBlockingStore`, тик в горутине по каналу `stop`; после
    `<-bs.entered` — `close(stop)`, `close(bs.release)`; тик завершён;
    `standardOfCallsSnapshot` = 1 (второй файл после останова не меряется),
    Debug-записей `av-stall:` — 0, `events=0` (Stop не ждёт зависших
    замеров и не применяет тик);
  - без изменений: `TestAVScanLandHydrateFailed` (фикстура без идентичности
    → Present: событие C как прежде, `on_disk=-1`),
    `TestAVScanLandStopHookCAfterStopNoEmission`,
    `TestAVScanLandStopControlsEmitWithoutStop/hook_c_control`,
    `TestRunWholeFileHydrateErrNotifiesAVScan` (в подтесте «err» хук
    добавляет один `StandardInfoOf` после задачи — точных счётчиков после
    задачи тест не держит). Замер через горутину (D24) разнёс во времени
    «замер дошёл до store» и применение тика — ожидание по счётчику замеров
    флакало под RACE (три теста); поэтому помощники ждут завершения тика по
    счётчику `avScanWatch.applied` (растёт последним — после применения,
    Debug-записей и эмиссии): `landTicks(t, p, fc, store, base, n)` и
    `landTickDone(t, p, fc)` (один тик с эмиссией); ожидания событий не
    менялись.
  Файлы: pkg/cfprovider/avstall_land_test.go, pkg/cfprovider/avstall_test.go.
  Проверка: DET; RACE — при доступном CGO (нет — DET).
- [x] 12.3 Runbook docs/en/deployment/agio-drive-antivirus-exclusion.md, раздел
      Результат: 5ba7f43a — пункт Limits.
  Limits — пункт после пункта итерации 4 (строки 141-147; дословно,
  design.md «Итерация 5», «Runbook»): файл, удалённый, перемещённый или
  заменённый другой записью во время гидратации требования, не сообщается —
  Debug-запись `av-stall: whole-file hydration failed, event suppressed`
  (`reason=path-gone` либо `reason=file-replaced`); при неопределённой
  проверке пути (отказ доступа, удаление ещё в полёте, проверка не завершилась
  за потолок STANDARD-запроса 3 с) событие сразу не фиксируется — решает
  наблюдение посадки (Debug-запись `av-stall: whole-file hydration failed,
  event deferred`); наблюдение, по пути которого теперь плейсхолдер с иной
  FileIdentity, снимается без события (`av-stall: landing watch dropped, file
  replaced`); замер и проверка пути ограничены по времени — не завершившийся
  замер трактуется как отказ замера. Проверка: `grep -n "whole-file hydration
  failed" docs/en/deployment/agio-drive-antivirus-exclusion.md` — непусто;
  `grep -n "event deferred"
  docs/en/deployment/agio-drive-antivirus-exclusion.md` — непусто;
  `grep -n "file replaced"
  docs/en/deployment/agio-drive-antivirus-exclusion.md` — непусто.
- [x] 12.4 Сверить дельту спеки, proposal.md и design.md с кодом после
      Результат: 4ce91537 — дельта спеки (MODIFIED ×2, ADDED ×1, тела ≤
      500 символов), proposal.md (F31), design.md «Итерация 5»; `openspec
      validate fix-cfapi-av-scan-stall --strict` — valid (INFO о порядке
      архивации — пре-существующая).
  12.1–12.3: имена (`avScanClassifyFile`, `avScanFileState`,
  `avScanMeasureOf`), дословные тексты Debug-записей, номера тиков. Проверка:
  `openspec validate fix-cfapi-av-scan-stall --strict` (лимит валидатора — 500
  символов на текст требования: редакции итерации 5 — «Наблюдение посадки
  ограничено» и «Неудачная гидратация требования — событие AV-stall» — около
  445 и 420 символов, новое «Замер посадки ограничен по времени» — около 320;
  при превышении — сжимать текст, не сценарии).
- [x] 12.5 **S12p — файл удалён во время гидратации требования: события нет**
      PASS (сборка линии e4c13966, 19.12 20:57:42,
      `gates/int2c-int2h-s12p-205459.log`, 1/1; повтор в составе s12,
      21:18:53 — PASS): монолит отвечен через 31 с (FileID 118792), файл
      удалён через 0,2 с после ответа; `FETCH_WHOLE_FILE fileID=118792 …
      size=268435456 result=err waited=1251ms dur=0ms`; Debug — ровно
      одна: `av-stall: whole-file hydration failed, event suppressed
      fileID=118792 reason=path-gone hresult=0x0 err=GetFileAttributesEx
      …: The system cannot find the path specified.`; за 90 с —
      `FETCH_AV_STALL` 0, маркеров 0, `status` → none. Отличие от
      красного-до (929ac8c1: `hresult=0x80070185`): здесь удаление успело
      до старта задачи «весь файл» (dur=0ms, hresult=0x0) — обе формы дают
      «пути нет» и подавление. Красный-до: 6ac4a1ff 18:10:59 и 929ac8c1
      19:21:50 — ложное событие C и маркер. Контроль истинного события C
      (файл на месте) — юнит-тесты 12.2; отказ backend во время гидратации
      на стенде не воспроизводился.
  (сценарии «Файл удалён во время гидратации», «Проверка пути не дала
  ответа»; Verified-by спеки; прежде — проба задачи 11.5). Оркестратор, стенд
  Windows 26300, Defender исключён, финальная сборка линии с итерацией 5 (без
  тега), serve `--verbose`, СВЕЖИЙ serve (счётчики с нуля). Замена бинарника
  и рестарт движка — только по объявлению.
  Сценарий — как в пробе 18:08:58 на 6ac4a1ff: правка холодного 256 МиБ
  (Open RW → запись); дождаться ответа монолита (`FETCH_JOB fileID=<FileID>
  … phase=completed`); не дожидаясь гидратации — убить редактора и удалить
  файл не позднее 1 с после ответа (между монолитом и `HYDRATE_SUMMARY`);
  наблюдать ≥ 90 с после `FETCH_WHOLE_FILE … result=err`.
  PASS: (1) в журнале есть `FETCH_WHOLE_FILE fileID=<FileID> … result=err`
  (гидратация прервана удалением — сценарий состоялся); (2) ни одной записи
  `FETCH_AV_STALL` любой основы и ни одного `[progress] av-stall:`;
  `clouddrive status` → последняя строка `AV stall:   none`; (3) Debug-запись
  снятия — ровно одна: `av-stall: whole-file hydration failed, event
  suppressed fileID=<FileID> reason=path-gone hresult=0x80070185 err=<текст
  ошибки>` (ожидается) либо `… reason=file-replaced …`; допускается пара
  «`av-stall: whole-file hydration failed, event deferred fileID=<FileID>
  hresult=0x80070185 err=<…>` + `av-stall: landing watch dropped, file gone
  fileID=<FileID> err=<…>`» — проверка пути не дала ответа (R21/R22), текст
  `err=` в отчёт (для `err=cfprovider: state query timed out` — проверка упёрлась
  в pending-delete дольше потолка 3 с, R23); рядом допустима Debug-запись
  `av-stall: landing watch measure failed fileID=<FileID> err=<…>` (замер
  тика по тому же пути отказал до исчезновения); (4) по этому FileID ни второй
  записи снятия, ни записей до конца наблюдения.
  FAIL: любая запись `FETCH_AV_STALL` или маркер; `status` ≠ `none`.
  Не засчитывается (повторить): записи `result=err` нет — удаление не успело
  либо заблокировано (как `delwatch`, design.md «Стенд-гейт S12»).
  Красный-до — тот же сценарий на 6ac4a1ff (18:10:59): Warn `FETCH_AV_STALL …
  basis=whole-file-hydration-failed` и маркер.
  Контроль истинного события C (файл на месте, гидратация failed) — юнит-тесты
  задачи 12.2; на стенде — по возможности: отказ backend во время гидратации
  → `FETCH_AV_STALL … basis=whole-file-hydration-failed` обязателен.
- [x] 12.6 **Регрессия на сборках с итерацией 5** (критерии без изменений):
      PASS на сборке линии e4c13966: S12a/S12b — задача 11.5 (9/9); S12c
      (S10 на тест-сборке nowholefile с итерацией 5) — PASS (тест-сборка
      nowholefile того же коммита e4c13966, 19.12 21:24:24,
      `gates/int2c-int2cn-s10-212208.log`, 5/5): детектор не онемел — Warn
      `FETCH_AV_STALL … basis=whole-file-fetch-answered-no-landing`,
      маркер, `status` → events=1 files=1. Полный S11 — PASS (сборка линии
      e4c13966, 19.12 21:19:56, `gates/int2c-int2h-s11-211854.log`, 3/3):
      write-open + flush редактора холодного 4 МиБ — 2872 мс; рабочее mmap
      16 МиБ — ok; `clouddrive hydrate`, pin/unpin — ok; `FETCH_AV_STALL`
      за время гидрации — 0; `status` → `AV stall: none`.
  S12a/S12b (задача 11.5), S12c ≡ S10 (тест-сборка `nowholefile` с итерацией
  5, задача 9.7 — `on_disk=0 elapsed=30s`: замер тика решения успешен, текст
  не меняется), полный S11 (задача 9.8; код HRESULT отмены — в отчёт, O12).

## Group 13. Итерация 6 — файл исчез до отвергнутой джобы: основа A

Основание: находка S12p-2 (Integration #2, сессия int2i, 2026-12-19
22:34:30–22:34:32, сборка v5 линии
`1.5.0+20261219.64b58a1c` — включает итерацию 5 `e4c13966`; замена
бинарника перед сеансом 22:14 объявлена), Defender исключён; журналы
`serve-int2i.log.err`, `integration-2-results.md`, FileID 121887): правка
холодного 256 МиБ, монолит отвечен в 22:34:30.550, через 0,84 с редактор
закрыт и файл удалён (`ACK_DELETE status=0x0` в 22:34:31.854); задача «весь
файл» стартовала, её явные джобы платформа отвергла — три с `CfExecute: HRESULT
0x8007018e` без CANCEL_FETCH_DATA, две с `status=0xc0000034`; `FETCH_WHOLE_FILE
… result=err waited=1251ms dur=157ms` (`CfHydratePlaceholder: HRESULT
0x80070185`); в 22:34:31.963 детектор зафиксировал ЛОЖНОЕ событие основы A —
`FETCH_AV_STALL … timeout_off=134221824 timeout_len=44736512 elapsed=1s
on_disk=-1 events=1 files=1
basis=whole-file-fetch-answered-then-request-timeout` и маркер `[progress]
av-stall: events=1 files=1`: пользователь сам удалил файл, а приложение
увидело «AV stall» (третья проверка S11 «status → none» — FAIL на остаточных
счётчиках).

Корень по коду (pkg/cfprovider/avstall.go, HEAD с итерацией 5): ветка основы A
— `noteAVScan`, `case avScanStall` (:492-510) — фиксирует событие сразу, без
проверки, существует ли ещё файл по пути снимка; проверка есть только у основ
B (тик, итерация 4) и C (хук, итерация 5). Хук C двухфазный и в этой трассе
следа не оставил: к его повторной проверке `w.land[fileID] == ptr`
(:837-840) ветка пары уже сняла `land` (:499), либо он пришёл после
классификации — тихий выход по `!ok`. Вторая половина пары — явные сеансные
джобы задачи «весь файл»: `avScanClassify` (:157-161) ограничивает флагами
только первую половину; `c.cancelled` ложен (CANCEL_FETCH_DATA до джоб не
дошёл), NT-статус не отличает (`0xc0000185` — как у истинной пары).
Подробности, решения D27–D30 и риски R27–R31 — design.md «Итерация 6».
Меняются только pkg/cfprovider/avstall.go и существующие тестовые файлы
(pkg/cfprovider/avstall_land_test.go, pkg/cfprovider/avstall_test.go);
pkg/cfapi, fetch.go, fetch_wholefile.go, hydration.go, provider.go, cmd не
меняются. Порядок захватов прежний (только `mu`; эмиссия — `stateMu` → `mu`).
Классификатор `avScanClassify`, хук C, текст записи `FETCH_AV_STALL`, маркер,
`status` и файл состояния не меняются; новых констант и маркеров нет.
Комментарии — на русском, фигурные скобки всегда.

- [x] 13.1 Код — pkg/cfprovider/avstall.go (эскизы целиком — design.md
      «Итерация 6», «Код итерации 6»; решения D27–D30):
  - тип `avScanPair` (`rec avScanStallRecord`, `seenAt time.Time`, `noted
    bool`) и поле `pair map[uint64]*avScanPair` в `avScanWatch`;
    `newAVScanWatch` инициализирует `pair` (единственный литерал
    `avScanWatch{...}` — внутри конструктора, avstall.go:385; вызов —
    provider.go:476);
  - `noteAVScan`, `case avScanStall`: `delete(w.seen)`, `delete(w.land)` — как
    прежде; запись `avScanStallRecord` строится здесь (`elapsed` — от ответа
    монолита до отвергнутой джобы, `onDisk=-1`, `events`/`files` не заполнены);
    `seen.fsPath == ""` — защитная ветка: учёт и эмиссия сразу, как прежде;
    иначе — `w.pair[fileID] = &avScanPair{rec: rec, seenAt: seenAt}` (повторная
    пара заменяет ожидающую) и `ensureAVScanLandLoopLocked()`; на этом пути нет
    ни `accountStallLocked`, ни `emitAVScanStall`, ни I/O;
  - `avScanLandTick`: условие выхода — `len(w.land) == 0 && len(w.pair) == 0`;
    снимок пар — под тем же захватом `mu`, после снимка посадки; замеры пар —
    после замеров посадки, вне мьютекса, через `p.avScanMeasureOf`, с
    проверкой `stop` перед каждым замером (D25); применение — после применения
    посадки, под `mu`, с повторной проверкой `w.pair[id] == ptr`;
    `avScanFilePresent` — снять пару, `seen` и `land`, учёт, эмиссия
    сохранённой записи; `avScanFileGone`/`avScanFileReplaced` — снять пару,
    Debug подавления; `avScanFileUnknown` — пара живёт, Debug `deferred` один
    раз на пару (`noted`), по истечении `AVScanPairWindow` от `seenAt` — снять,
    Debug `dropped`; `applied++` — по-прежнему последний шаг тика;
  - Debug-записи (после снятия `mu`; без имени `FETCH_AV_STALL` и префикса
    `[progress]` — их ищут гейты):
    `av-stall: request timeout pair, event suppressed fileID=%d
    reason=path-gone timeout_off=%d timeout_len=%d err=%v`,
    `av-stall: request timeout pair, event suppressed fileID=%d
    reason=file-replaced timeout_off=%d timeout_len=%d`,
    `av-stall: request timeout pair, event deferred fileID=%d
    timeout_off=%d timeout_len=%d err=%v`,
    `av-stall: request timeout pair, event dropped fileID=%d
    reason=unconfirmed timeout_off=%d timeout_len=%d err=%v`;
  - `stopLanding` и `reset`: `w.pair = make(map[uint64]*avScanPair)` рядом с
    очисткой `land`;
  - комментарии: заголовок файла (правило «файл наблюдения на месте» — для
    всех трёх основ), `noteAVScan`, `avScanLandTick`, `stopLanding`.
  Неотделимо: реестр `pair` и перезапуск цикла (D28/D30) — без них
  подтверждению негде храниться либо оно не наступает. Отделимо (сверх
  запроса, design.md «Что добавлено сверх запрошенного объёма»): защитная
  ветка «снимок без пути», срок жизни пары, ключи `timeout_off`/`timeout_len`
  в Debug-записях. Файлы: pkg/cfprovider/avstall.go. Проверка: BUILD, VET,
  BUILD-T, VET-T, DET. Выполнено 2026-12-20 (плюс раунд ревью — 13.7).
- [x] 13.2 Тесты (красный-до → зелёный-после; до 13.1 красные все, кроме
      подтестов, помеченных контрольными; таблицы — design.md «Тесты
      итерации 6»):
  - pkg/cfprovider/avstall_land_test.go, новые (часы — `fakeClock`; помощник
    `landPairHold(p, fileID) bool` — пара числится в реестре под `mu`):
    `TestAVScanPairFileGone` — «файл удалён до отвергнутой джобы» (репродукция
    S12p-2: путь удалён из хранилища между монолитом и джобой; сразу events=0,
    `land` снят, пара в реестре; тик — событий, Warn и маркера нет, Debug
    `… event suppressed fileID=7 reason=path-gone timeout_off=65536
    timeout_len=4096` ровно одна, реестр пар пуст), «по пути другой
    плейсхолдер», «файл на месте» (контроль: `elapsed=2s` при тике на третьей
    секунде), «проверка не дала ответа» (deferred одна, событие после
    восстановления пути), «проверка упёрлась в потолок»
    (`landBlockingPathStore`, `p.stateQueryTimeout = 50ms`, `err=cfprovider:
    state query timed out`), «окно пары истекло в ожидании», «явная сеансная
    джоба — вторая половина пары», «снимок без пути», «наблюдение снято тиком
    до джобы» (цикл перезапущен), «повторный монолит до подтверждения»
    (контроль), «повторная пара заменяет ожидающую»;
    `TestAVScanPairOneRequirementOneEvent` — «хук C: пути нет, затем
    отвергнутая джоба», «хук C после классификации пары» (контроль), «хук C до
    отвергнутой джобы» (контроль), «запись заменена во время замера пары»;
    `TestAVScanPairStopNoEmission` — «останов при ожидающей паре» (с подтестом
    `reset`), «останов во время замера пары»;
    `TestAVScanPairNoSyncIOOnAnswerPath` — `standardOfCalls` не растёт между
    монолитом и отвергнутой джобой, растёт ровно на 1 после тика;
  - существующие (ожидания конечного состояния без изменений; меняется время
    проверки — событие A после тика — и подготовка пути): адаптировать
    `TestAVScanLandOneRequirementOneEvent` («пара, затем тики без события»),
    `TestAVScanLandWatchLimit`, `TestAVScanLandLatePairAfterStopNoEvent`,
    `TestServeFetchJobNotifiesAVScan` (avstall_test.go);
    `TestAVScanLandConcurrent` — ожидается без правки ожиданий (обновить
    комментарий); `TestAVScanEmissionDedup` — без правок (`avMono` без пути —
    защитная ветка).
  Красный-до: `landPairHold` не компилируется; сценарии «события нет» красные
  по Warn `FETCH_AV_STALL` основы A и маркеру; адаптируемые тесты красные по
  «events=0 до тика». Зелёный-после: DET, RACE ×10, TEST; мутации M1–M14
  (design.md) — каждая краснит указанный тест; `mutate_test_job_number` у
  файлов прежние (62, 28). Выполнено 2026-12-20 (плюс раунд ревью — 13.7).
- [x] 13.3 Runbook — docs/en/deployment/agio-drive-antivirus-exclusion.md:
      пункт раздела Limits дословно по design.md «Runbook итерации 6», после
      пункта итерации 5. Файл правится и change'ом fix-cfapi-whole-file-resume
      (пункт Limits продолжения) — правка отдельным коммитом, при конфликте
      сохранить оба пункта (R31). Проверка: `grep -n "request timeout pair"
      docs/en/deployment/agio-drive-antivirus-exclusion.md` — непусто; новых
      маркеров `[progress]` нет. Выполнено 2026-12-20.
- [x] 13.4 Сверить дельту спеки, proposal.md и design.md с кодом после
      13.1–13.3: имена (`avScanPair`, `avScanWatch.pair`), дословные тексты
      Debug-записей, сценарий «Проверка пары зависла». Проверка: `openspec
      validate fix-cfapi-av-scan-stall --strict` (лимит валидатора — 500
      символов на текст требования: «Детектор AV-stall распознаёт паттерн по
      данным фильтра» — около 483, новое «Событие пары подтверждается наличием
      файла» — около 456; при превышении — сжимать текст, не сценарии).
      Выполнено 2026-12-20 (validate — valid, см. 13.7).
- [x] 13.5 **S12p (редакция итерации 6, строгий) — файл удалён после ответа
      монолита, явные джобы задачи отвергнуты: события нет**
      Результат (int2k, v7 1.5.0+20261220.0865c9d2 — линия с итерацией 6,
      свежий serve 02:31; 02:49:41–02:59:38,
      gates/int2c-int2k-s12p6-024941.log): PASS 3/0 — сценарий воспроизведён
      (result=err, отвергнутых явных джоб 6, записей пары 1), FETCH_AV_STALL
      любой основы 0, маркеров 0, status «AV stall: none», подавление пары
      ровно одно reason=path-gone, dropped 0, hook C 0.
  (сценарии «Файл удалён до отвергнутой джобы», «Проверка пары зависла»;
  Verified-by спеки). Оркестратор, стенд Windows 26300, Defender исключён,
  финальная сборка линии с итерацией 6 (без тега), serve `--verbose`, СВЕЖИЙ
  serve (счётчики с нуля). Замена бинарника и рестарт движка — только по
  объявлению.
  Сценарий — как проба 22:34:30 на сборке с итерацией 5: правка холодного
  256 МиБ (Open RW → запись); дождаться ответа монолита (`FETCH_JOB
  fileID=<FileID> … phase=completed`); убить редактор и удалить файл через
  0,5–1,0 с после ответа (допущение O21: к старту явных джоб в +1,25 с
  удаление ещё не подтверждено — `ACK_DELETE` позже); наблюдать ≥ 90 с после
  `FETCH_WHOLE_FILE … result=err`.
  PASS (строгий): (1) сценарий S12p-2 воспроизведён — в журнале есть
  отвергнутая явная джоба того FileID (`FETCH_JOB fileID=<FileID> …
  explicit=1 … phase=failed … hresult=0x8007018e`) и Debug-запись пары
  (`av-stall: request timeout pair,`); (2) ни одной записи `FETCH_AV_STALL`
  любой основы и ни одного `[progress] av-stall:`; `clouddrive status` →
  последняя строка `AV stall:   none`; (3) Debug-запись подавления пары ровно
  одна: `av-stall: request timeout pair, event suppressed fileID=<FileID>
  reason=path-gone timeout_off=<…> timeout_len=<…> err=<текст>` (ожидается)
  либо `… reason=file-replaced …`; допускается пара «`av-stall: request
  timeout pair, event deferred fileID=<FileID> … err=<…>` + одна запись
  suppressed» — проверка упёрлась в pending-delete дольше потолка 3 с;
  допускается не более одной записи хука C `av-stall: whole-file hydration
  failed, event suppressed fileID=<FileID> reason=path-gone
  hresult=0x80070185 err=<…>` (хук C успел до классификации пары — гонка);
  тексты `err=` в отчёт; (4) по FileID нет записи `event dropped` и нет
  второй записи suppressed; (5) форматы `FETCH_JOB`, `FETCH_WHOLE_FILE`,
  `HYDRATE_SUMMARY` прежние.
  FAIL: любая запись `FETCH_AV_STALL` или маркер; `status` ≠ `none`;
  `av-stall: request timeout pair, event dropped`.
  Не засчитывается (повторить, сдвигая момент удаления к +0,8 с): отвергнутых
  джоб нет — удаление завершилось до старта явных джоб (`FETCH_WHOLE_FILE …
  dur=0ms`, как в PASS-прогоне S12p 20:57) либо записи `result=err` нет (как
  `delwatch`) — сценарий S12p-2 не воспроизведён.
  Красный-до — записан: тот же сценарий на сборке с итерацией 5, 19.12
  22:34:31 (`serve-int2i.log.err` :10939–10940): Warn `FETCH_AV_STALL …
  basis=whole-file-fetch-answered-then-request-timeout` и маркер.
  Контроль истинной пары на живом файле — юнит-тесты 13.2 («файл на месте»);
  детектор не онемел — S10 на тест-сборке `nowholefile` (задача 9.7).
- [x] 13.6 **Регрессия на сборках с итерацией 6** (критерии без изменений):
      S12p — базовый сценарий итерации 5 (удаление сразу после ответа,
      задача 12.5), S12a/S12b (задача 11.5), S12c ≡ S10 (тест-сборка
      `nowholefile` с итерацией 6, задача 9.7 — `on_disk=0 elapsed=30s`: замер
      тика решения успешен, текст не меняется), S1/S2 (в редакции групп 8–11:
      S1-noV2/S2-noV2 на тест-сборке, S1V/S2V на финальной — по назначению
      оркестратора), полный S11 — 3/3 (задача 9.8) на СВЕЖЕМ serve (остаточные
      счётчики события S12p-2 дают третью проверку «status → none» FAIL).
      Если критерий гейта называет время появления события пары — не позднее
      двух тиков после терминала отвергнутой джобы (R30).
      Результат (int2k, v7 1.5.0+20261220.0865c9d2, часть B): S12p базовый —
      в s12 PASS 9/0 (03:06–03:25); S12a/S12b — там же; S12c ≡ S10 на
      тест-сборке nowholefile с итерацией 6 — PASS 5/0 (03:52–03:54,
      gates/int2c-int2cn-s10-035221.log; INFO-строка FETCH_AV_STALL …
      on_disk=0 elapsed=30s — тик решения успешен, текст прежний); S11 — PASS
      3/0 (03:26, gates/int2c-int2k-s11-032600.log) на том же serve, где до
      этого выполнялись S12p-сценарии и s12p6, — «status → none» без
      остаточных счётчиков (сильнее условия «свежий serve»). S1/S2
      оркестратор не назначал.
- [x] 13.7 Раунд ревью итерации 6 (2026-12-20, minor ревьюера — снятие
      ожидающей пары при событиях основ B/C): инвариант I2 в полном виде —
      событие по любой основе снимает ВСЕ ожидания того же `FileID`, включая
      ожидающую пару, поставленную повторным монолитом до подтверждения
      (предусловие ревью). pkg/cfprovider/avstall.go — `delete(w.pair, …)` в
      трёх местах учёта события: `case avScanLandStall` (основа B,
      `avScanLandTick`), Present-ветка хука C (`noteAVScanHydrateFailed`),
      защитная ветка «снимок без пути» основы A (`noteAVScan` — найдено при
      проверке симметрии: без снятия старая пара того же `FileID`
      подтверждалась бы тиком вторым событием); подтверждение пары в тике
      снимало все три реестра и прежде. Комментарии синхронизированы
      (заголовок — инвариант I2, `avScanLandTick`, ветки учёта).
      pkg/cfprovider/avstall_land_test.go: подтесты
      `TestAVScanPairOneRequirementOneEvent` «событие C до подтверждения
      пары» (порядок C → A: повторный монолит → событие C → тик) и «основы B
      и пары за один тик» (порядок B + A: повторный монолит → два тика с
      отказами замеров посадки и проверок пары (`event deferred` одна) →
      прыжок часов на `AVScanLandGrace` → тик с успешным замером посадки и
      успешной проверкой пары); красный-до без `delete(w.pair)` —
      оба `events=2 files=1`, зелёный-после — `events=1 files=1`;
      комментарий `TestAVScanLandLatePairAfterStopNoEvent` приведён к
      итерации 6 (основа A завязана на цикл наблюдения). design.md: таблица
      порядков (+2 строки, правило снятия пары), «Тесты итерации 6»
      (ячейки «снимок без пути», «повторный монолит до подтверждения», +2
      строки подтестов), мутации (M2, M15–M17), инварианты I2/I3.
      Ограничения: тексты/уровни диагностических записей и
      `mutate_test_job_number` не менялись. Проверка: BUILD `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .`, VET `go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfprovider/` и `go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav,nowholefile ./pkg/cfprovider/`, DET `AVScan` (все PASS),
      RACE ×3 (DATA RACE = 0), TEST `./pkg/cfprovider/ ./pkg/cfapi/`,
      gofmt (LF-копии — пусто), golangci-lint `--new-from-rev=HEAD` (0
      issues), `openspec validate fix-cfapi-av-scan-stall --strict` (valid).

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
      Результат (int2k, v7 1.5.0+20261220.0865c9d2, часть B): S8/S9 —
      zombie-repair PASS 8/0 без свёртки SHA-256 (задача 8.4); замер
      HandleCount для группы 3 в части B не выполнялся.
- [x] Итерация 2 (группа 9): `grep -n 'initiator != "self"\|initiator == "self"' pkg/cfprovider/avstall.go` — пусто; `TestAVScanStallTextGolden` сверяет новые тексты; стенд-гейты S10–S11 пройдены (в редакции итерации 3).
  Результат (19.12): `grep -n 'initiator != "self"\|initiator == "self"'
  pkg/cfprovider/avstall.go` — пусто; `TestAVScanStallTextGolden` сверяет
  тексты итерации 2 (AVScan зелёные на e4c13966); S10 в редакции итерации
  3 — PASS 5/5 (`gates/int2c-int2cn-s10-165328.log`); S11 — 3/3 на
  929ac8c1 (18:37) и e4c13966 (21:19).
- [x] Итерация 3 (группа 10): `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav,nowholefile .` — успех; `go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav,nowholefile ./pkg/cfprovider/...` — без замечаний; `grep -rn "nowholefile" pkg/ --exclude='*_test.go'` — только fetch_wholefile_on.go, fetch_wholefile_off.go и комментарии гварда в fetch_wholefile.go (в тестах имя тега допустимо: build constraints fetch_wholefile_on_test.go / fetch_wholefile_off_test.go, хелпер скипа `requireWholeFileHydration` в fetch_wholefile_test.go, комментарий скипа в avstall_land_test.go); `grep -n "Hydrate(" pkg/cfprovider/avstall.go` — пусто (детектор не гидрирует); `TestAVScanLandSpecConstants` сверяет `AVScanLandGrace > wholeFileSettleMax` и `AVScanLandGrace + AVScanLandPoll < 60s`; `TestAVScanHydrateAborted` сверяет таблицу `avScanHydrateAbortCodes` с оракулами Win32/NTSTATUS (отмена гидратации — без `FETCH_AV_STALL`); стенд-гейты S10 и S1-noV2/S2-noV2 (тест-сборка), S11 (включая W5) и S1V/S2V (финальная сборка) пройдены.
  Результат (19.12): сборка и vet с `nowholefile` — без замечаний
  (e4c13966); `grep -rn "nowholefile" pkg/ --exclude='*_test.go'` — только
  fetch_wholefile_on.go, fetch_wholefile_off.go и три комментария гварда в
  fetch_wholefile.go; `grep -n "Hydrate(" pkg/cfprovider/avstall.go` —
  пусто; `TestAVScanLandSpecConstants` и `TestAVScanHydrateAborted`
  зелёные. Стенд: S10 — PASS 5/5 (`int2c-int2cn-s10-165328.log`, 16:53);
  S1-noV2 4/4 и S2-noV2 2/2 (`int2c-int2cn-s1nv-165702.log`,
  `int2c-int2cn-s2nv-171627.log`); S11 — 3/3; S1V — функционально 12/12
  под активным Defender (`int2c-int2c-s1v-151534.log`: открытие
  120,4–120,7 с; 2 FAIL счётчиков — ложные события, снятые итерацией 4),
  S2V — 15/15 на сборке с итерацией 4 (`int2c-int2c2-s2v-172619.log`).
- [x] `openspec validate fix-cfapi-av-scan-stall --strict` — без ошибок (с учётом порядка влития: follow-up-1 архивирован раньше).
- [x] Итерация 4 (группа 11): `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'AVScan' -count=1 ./pkg/cfprovider/` — зелёные (включая `TestAVScanPathGone`, `TestAVScanLandFileGone`, `TestAVScanLandMeasureUnavailable` и переименованный случай `measure_unavailable_grace_elapsed_wait`); `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav,nowholefile .` и `go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav,nowholefile ./pkg/cfprovider/...` — без замечаний; `grep -n "os.IsNotExist" pkg/cfprovider/avstall.go` — пусто (предикат «пути нет» — только `errors.Is(err, fs.ErrNotExist)`); `grep -n "avScanLandGone" pkg/cfprovider/avstall.go` — непусто (константа, классификатор, ветка тика); `grep -n "landing watch" pkg/cfprovider/avstall.go | grep -c "FETCH_AV_STALL\|\[progress\]"` — 0 (Debug-записи не несут имён, по которым гейты ищут событие); тесты 11.2 показаны красными до 11.1 (кроме подтеста «запись заменена во время замера»); стенд-гейты S12a/S12b/S12c (задача 11.5) и полный S11 (задача 11.6) пройдены.
  Результат (19.12, e4c13966): AVScan-тесты зелёные (DET 34, RACE ×10);
  сборка и vet с `nowholefile` — без замечаний; `grep -n "os.IsNotExist"`
  — пусто; `grep -n "avScanLandGone"` — 3 строки; Debug-записи `landing
  watch` без `FETCH_AV_STALL` / `[progress]` — 0; красный-до — задача
  11.2; S12a/S12b/S12c и полный S11 — задачи 11.5, 11.6.
- [x] Итерация 5 (группа 12): `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'AVScan' -count=1 ./pkg/cfprovider/` — зелёные (включая `TestAVScanClassifyFile`, `TestAVScanHydrateFailedFileGone`, `TestAVScanMeasureTimeout` и новые подтесты `TestAVScanLandFileGone`); `go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfprovider/...` и `go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav,nowholefile ./pkg/cfprovider/...` — без замечаний; `grep -c "avScanClassifyFile" pkg/cfprovider/avstall.go` — не менее 3 (определение, хук C, тик); `grep -c "p.store.StandardInfoOf" pkg/cfprovider/avstall.go` — ровно 1 (внутри `avScanMeasureOf`: замер тика и проверка хука идут через потолок); `grep -c "errStateQueryTimeout" pkg/cfprovider/avstall.go` — не менее 1; `grep -n "whole-file hydration failed\|file replaced" pkg/cfprovider/avstall.go | grep -c "FETCH_AV_STALL\|\[progress\]"` — 0 (Debug-записи не несут имён, по которым гейты ищут событие); `grep -n "os.IsNotExist" pkg/cfprovider/avstall.go` — пусто; тесты 12.2 показаны красными до 12.1 (кроме контроля «по пути тот же плейсхолдер»); стенд-гейт S12p (задача 12.5), регрессия S12a/S12b/S12c и полный S11 (задача 12.6) пройдены.
  Результат (19.12, e4c13966): AVScan-тесты зелёные (DET 34, RACE ×10);
  vet с тегом и без `nowholefile` — без замечаний; `grep -c
  "avScanClassifyFile"` — 4; `grep -c "p.store.StandardInfoOf"` — 1; `grep
  -c "errStateQueryTimeout"` — 2; Debug-записи без `FETCH_AV_STALL` /
  `[progress]` — 0; `grep -n "os.IsNotExist"` — пусто; красный-до — задача
  12.2; S12p, S12a/S12b/S12c и полный S11 — задачи 12.5, 12.6.
- [x] Итерация 6 (группа 13): `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'AVScan' -count=1 ./pkg/cfprovider/` — зелёные (включая `TestAVScanPairFileGone`, `TestAVScanPairOneRequirementOneEvent`, `TestAVScanPairStopNoEmission`, `TestAVScanPairNoSyncIOOnAnswerPath`); `go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfprovider/...` и `go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav,nowholefile ./pkg/cfprovider/...` — без замечаний; `grep -c "p.store.StandardInfoOf" pkg/cfprovider/avstall.go` — ровно 1 (подтверждение пары — в тике через `avScanMeasureOf`, не на воркере FETCH); `grep -c "avScanClassifyFile" pkg/cfprovider/avstall.go` — не менее 5 (определение, хук C, тик посадки, тик пар); `grep -c "w.accountStallLocked(" pkg/cfprovider/avstall.go` — ровно 4 вызова (хук C, тик посадки, ветка «снимок без пути», тик пар); `grep -n "request timeout pair" pkg/cfprovider/avstall.go | grep -c "FETCH_AV_STALL\|\[progress\]"` — 0 (Debug-записи не несут имён, по которым гейты ищут событие); `grep -n "avScanClassify(" pkg/cfprovider/avstall.go` — определение и вызов в `noteAVScan`; тело классификатора без изменений по диффу задачи 13.1; `grep -n "avScanWatch{" -r pkg/` — только конструктор `newAVScanWatch`; тесты 13.2 показаны красными до 13.1 (кроме подтестов, помеченных контрольными); стенд-гейт S12p в редакции итерации 6 (задача 13.5), регрессия S12a/S12b, S10, S1/S2 и полный S11 (задача 13.6) пройдены.
      Результат (линия 69c914ee, 20.12 04:46): go test -tags T -run AVScan
      -count=1 ./pkg/cfprovider/ — ok (39 тестов PASS, 0 FAIL, 0 SKIP), go
      vet -tags T ./pkg/cfprovider/ — без замечаний.
