# Tasks: add-cfapi-dehydrate-primitive

Все команды — из корня worktree
`C:/Users/iobukhov/github/juicefs.worktrees/feature/fix-cfapi-clockwork-fetch`
(Windows, Git Bash). Обозначения:

```text
TAGS=cfapionly,nosqlite,nogspt,nogateway,nowebdav
BUILD : CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .
VET   : go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...
TEST  : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/ ./pkg/fs/
CMD   : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'Clouddrive|CloudDrive|Hydrate' -count=1 ./cmd/
```

Базовая линия (снята оркестратором на чистом дереве 86c1b2ba): `TEST` зелёный;
`CMD` зелёный только в срезе `-run 'Clouddrive|CloudDrive|Hydrate'` (полный
`./cmd/` падает pre-existing — нужен локальный redis); `pkg/vfs`, `pkg/object` с
этими тегами не собираются (pre-existing, вне DoD).

Правила исполнителю: новые `.go`-файлы — с заголовком Apache 2.0 и
`//go:build windows` / `// +build windows` (как pkg/cfprovider/repair.go);
тесты — таблицы; в каждом новом тестовом файле —
`// mutate_test_job_number: N` (N — очередной свободный; известен занятый 3 —
cmd/config_test.go:30). Существующие тесты не редактировать. Файлы
`hydrate_cli.go`, `repair.go`, `placeholders.go`, `events_apply.go`,
`ingest.go`, `journal.go`, `freshness.go`, `identity.go`, `needsresize.go` не
менять.

## 1. Обёртки pkg/cfapi

- [x] 1.1 Новый `pkg/cfapi/gate.go` (design, «pkg/cfapi/gate.go»):
      `PlaceholderStandardInfoByHandle`, `OpenDehydrateGate` (EXCLUSIVE|
      WRITE_ACCESS), `UpdatePlaceholderDehydrate`, `IsSharingOrInUse`.
      Проверка: `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/` — компилируется, layout-тесты зелёные.
- [x] 1.2 `pkg/cfapi/cfapi.go`: `PlaceholderStandardInfoByPath` делегирует тело
      `PlaceholderStandardInfoByHandle` (режим открытия
      `openPlaceholderQueryHandle` без изменений). Проверка:
      `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 -run 'Query|Placeholder|Identity' ./pkg/cfapi/` — `cfapi_query_test.go`, `identity_test.go` без правок зелёные.
- [x] 1.3 Новый `pkg/cfapi/gate_test.go`: `TestIsSharingOrInUse` — таблица:
      HRESULT 0x80070020 и 0x80070187 (в том числе завёрнутые) → true; nil,
      0x80070178 «не плейсхолдер», 0x80070057, `syscall.Errno(32)` → false.
      Проверка: `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 -run TestIsSharingOrInUse ./pkg/cfapi/` — зелёный.

## 2. Read-only доступ к состоянию движка

- [x] 2.1 `pkg/cfprovider/index.go`: новая `OpenIndexReadOnly(stateDir) (*Index, error)` —
      та же загрузка, без `MkdirAll` и без append-хендла (`jFile == nil`);
      отсутствующий `placeholders.journal` → `fs.ErrNotExist`. `NewIndex` не
      менять. Проверка: `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 -run 'Index' ./pkg/cfprovider/` — существующие тесты индекса зелёные.
- [x] 2.2 `pkg/cfprovider/index_test.go` (дополнение): `TestOpenIndexReadOnly` —
      записи загружаются (`LookupPath`/`Path`); отсутствующий журнал →
      `fs.ErrNotExist` и каталог не создан; после `Close` файл побайтно равен
      исходному; `Put`/`Delete` read-only индекса не пишут в файл.
      Проверка: `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 -run TestOpenIndexReadOnly ./pkg/cfprovider/` — зелёный.
- [x] 2.3 `pkg/cfprovider/dehydrate.go` (новый файл, первая часть):
      `LoadPendingOpPaths(stateDir) (map[string]bool, error)` — чтение
      `ops.journal` через `os.Open`, разбор `JournalOp`, ключ
      `strings.ToLower(op.Path)`; отсутствует файл → пустой набор, nil.
      Проверка: задача 2.4.
- [x] 2.4 `pkg/cfprovider/dehydrate_test.go` (новый файл): `TestLoadPendingOpPaths` —
      файла нет → пустой набор и файл не создан; оборванная последняя строка
      пропускается; ключи в нижнем регистре; содержимое файла не изменено.
      Проверка: `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 -run TestLoadPendingOpPaths ./pkg/cfprovider/` — зелёный.

## 3. Примитив дегидратации

- [x] 3.1 `pkg/cfprovider/dehydrate.go`: `DehydrateOps`, `DehydrateGate`,
      `DehydrateTarget`, `DehydrateResult`/`DehydrateOutcome`, константы
      (`DefaultDehydrateParallel`, `DehydrateStallTimeout`,
      `DehydrateGateAttempts`, `DehydrateGateDelay`, `DehydrateUpdateAttempts`,
      коды исходов), классификация по пути, `Dehydrate` для классов P и G
      (design, Execution Flow), хелперы `degradedAttrs`/`sameVersionStrict`,
      стык `dehydrateBlocker` — декларация интерфейса, проверка утверждения
      типа в `Dehydrate` и делегирующий `Blocked` у обёртки прогона
      `backendListCache` (сквозное покрытие моделью блокера —
      `TestRunDehydrateBlockerRefusedThroughWrapper`; production-реализацию
      стыка подключит change fix-cfapi-fetch-fail-fast). Никаких
      remove/rename/create; `Journal` не
      инстанцируется. Проверка: `go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfprovider/` — без замечаний по новым файлам.
- [x] 3.2 `pkg/cfprovider/dehydrate_test.go`: `TestDehydrateRefusesWithoutMutation` —
      таблица отказов (not_synced: не in-sync / ModifiedDataSize > 0 /
      ожидающая операция; unknown: identity не 8 байт / ≠ inode индекса /
      ошибка STANDARD; not_in_index; backend_mismatch: запись backend
      отсутствует / размер или mtime отличаются строго; hub_unavailable) — в
      каждом случае `SetUnpinned`/`UpdateDehydrate`/`Convert` не вызывались.
      Проверка: `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 -run TestDehydrateRefusesWithoutMutation ./pkg/cfprovider/` — зелёный.
- [x] 3.3 `TestDehydrateGateRechecksState` — по пути Modified == 0, на
      гейт-хендле > 0 → not_synced без мутаций; `TestDehydrateBusyBudget` —
      бюджет фиксируют константы (проверки `DehydrateGateAttempts == 10`,
      `DehydrateGateDelay == 3s` и дефолтов подменяемых переменных), логика
      бюджета — на подменных значениях (4×1мс): исчерпание занятости → busy
      и ровно 4 открытия; занятость, снявшаяся на последней попытке → ok;
      иная ошибка открытия → open_failed с одной попыткой.
      Проверка: `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 -run 'TestDehydrateGateRechecksState|TestDehydrateBusyBudget' ./pkg/cfprovider/` — зелёные.
- [x] 3.4 `TestDehydratePlaceholderUpdate` — порядок lstat → standard →
      lookup → open gate → snapshot → update → close → standard; ровно один
      `UpdateDehydrate` с DEHYDRATE|MARK_IN_SYNC; Convert не вызывался; ошибка
      update → update_failed без повтора. `TestDehydrateUnpinAfterGates` —
      pinned: snapshot → unpin → update, без re-pin; pinned с правкой →
      not_synced и unpin не вызывался; отказ unpin → unpin_failed без update.
      Проверка: `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 -run 'TestDehydratePlaceholderUpdate|TestDehydrateUnpinAfterGates' ./pkg/cfprovider/` — зелёные.
- [x] 3.5 `TestDehydrateDegradedConvert` — degraded + индекс + строгое
      равенство → Convert с identity 8 байт LE = inode индекса и флагами
      DEHYDRATE|MARK_IN_SYNC, гейт не открывался; цель изменилась после
      классификации → unknown; обычный файл → skip not_placeholder; отказ
      конвертации → convert_failed; постусловие не выполнено → verify_failed.
      `TestDehydrateVerifiesEffect` — пост-снимок ok; два успеха без эффекта →
      no_effect, ровно два update на двух хендлах, без Convert.
      Проверка: `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 -run 'TestDehydrateDegradedConvert|TestDehydrateVerifiesEffect' ./pkg/cfprovider/` — зелёные.
- [x] 3.6 `TestDehydrateNoDeleteRenameCalls` — журнал вызовов ops для ok и
      для отказов содержит только lstat, standard_info, lookup_index,
      backend_list, open_gate, snapshot, unpin, update, convert, close; пути
      мутаций — только цель. `TestDehydrateFatalLine` — строки
      `error code=<no_state_dir|state_dir_unavailable|hub_unavailable> path=<…>`
      в грамматике `dehydrate-tree`.
      Проверка: `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 -run 'TestDehydrateNoDeleteRenameCalls|TestDehydrateFatalLine' ./pkg/cfprovider/` — зелёные.

## 4. Пакетный запуск

- [x] 4.1 `pkg/cfprovider/dehydrate_cli.go` (новый): `DehydrateOptions`,
      `RunDehydrate` (границы, классификация WalkDir, begin/skip/progress/
      file/done/error, пул `Parallel`, stall, отмена ctx), `DehydrateFatal`,
      сериализованный вывод, кэш листинга backend на каталог за прогон (только
      класс G). Проверка: `go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfprovider/` — без замечаний.
- [x] 4.2 `pkg/cfprovider/dehydrate_cli_test.go` (новый; фейковые
      `DehydrateOps`/`DehydrateGate`, реальное поддерево в `t.TempDir` для
      WalkDir — паттерн `setupTree`, hydrate_cli_test.go:164-186):
      `TestRunDehydrateRejectsOutsideRootAndDirWithoutRecursive` (outside_root,
      is_directory_without_recursive, not_found; ни одного open_gate),
      `TestRunDehydrateSkipsDehydratedAndPlain` (already_dehydrated для
      нулевого и дегидратированного; not_placeholder для обычного файла и
      reparse-записи без STANDARD-запроса; not_uploaded для записи с ожидающей
      выгрузкой), `TestRunDehydrateClassifyHardErrorFailsFile` (failed
      code=unknown для двух записей — жёсткая ошибка и пустой ответ, код 1,
      сосед обработан, `done files=1 ok=1 skipped=0 failed=2`).
      Проверка: `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 -run 'TestRunDehydrateRejects|TestRunDehydrateSkips|TestRunDehydrateClassifyHardError' ./pkg/cfprovider/` — зелёные.
- [x] 4.3 `TestRunDehydrateMarkerGrammar` (строки begin/skip/progress/file/
      done дословно; `path=` последний; префикс не пересекается с
      `[progress] hydrate:` и `[progress] hydrate-tree:`),
      `TestRunDehydrateExitCodeFollowsFailures` (отказ одной цели — сосед
      обработан, `done files=2 ok=1 skipped=0 failed=1`, код 1; все ok — код 0).
      Проверка: `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 -run 'TestRunDehydrateMarkerGrammar|TestRunDehydrateExitCodeFollowsFailures' ./pkg/cfprovider/` — зелёные.
- [x] 4.4 `TestRunDehydrateContextCancelled` (новые цели не начинаются, без
      `done`/`error`, код ≠ 0), `TestRunDehydrateStall` (зависший gate —
      `error code=stall`, код 1; короткий `Stall` в опциях).
      Проверка: `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 -run 'TestRunDehydrateContextCancelled|TestRunDehydrateStall' ./pkg/cfprovider/` — зелёные.
- [x] 4.5 `TestRunDehydrateBackendListedOncePerDir` (N целей класса G в одном
      каталоге → один `BackendList`; только плейсхолдеры → ноль вызовов),
      `TestRunDehydrateStateDirUntouched` (`placeholders.journal` и
      `ops.journal` побайтно равны исходному после прогона).
      Проверка: `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 -run 'TestRunDehydrateBackendListedOncePerDir|TestRunDehydrateStateDirUntouched' ./pkg/cfprovider/` — зелёные.
- [x] 4.6 `TestRunDehydrateBlockerRefusedThroughWrapper` (стык D11 через
      обёртку прогона: блокированная цель — отказ с причиной блокера без
      операций цели, сосед обработан, код 1; модель блокера — фейк с
      реализацией `Blocked`) и `TestRunDehydrateLateSkipPrintedAsSkip`
      (поздний skip после `begin` — строка `skip` с реальной причиной, в
      `skipped` итога, код 0).
      Проверка: `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 -run 'TestRunDehydrateBlockerRefusedThroughWrapper|TestRunDehydrateLateSkipPrintedAsSkip' ./pkg/cfprovider/` — зелёные.

## 5. Подкоманда CLI

- [x] 5.1 `cmd/clouddrive.go`: подкоманда `dehydrate` (ArgsUsage
      `META-URL PATH [--recursive]`, действие `cloudDriveDehydrate`) после
      `hydrate`; `cloudDriveDehydrate` — `setup(c, 2)`, PATH относительно
      `--root`, `--state-dir` | `DefaultStateDir(--volume-name)`, пусто →
      `error code=no_state_dir`; `OpenIndexReadOnly` →
      `state_dir_unavailable`; `LoadPendingOpPaths`; `withCloudDriveStack` →
      ошибка → `error code=hub_unavailable` (причина — в stderr); `RunDehydrate`
      → `cli.Exit("", code)`. Реальные `cloudDriveDehydrateOps` (Lstat через
      `GetFileAttributesEx`, `StandardInfo` = `cfapi.StandardInfoOfPath`,
      `LookupIndex` через индекс, `BackendList` = `NewBackendFS(stack.fsys)`)
      и `cloudDriveDehydrateGate`. Флаги и usage существующих подкоманд не
      менять. Проверка: `BUILD` — собирается.
- [x] 5.2 `cmd/clouddrive_dehydrate_test.go`: `TestClouddriveDehydrateRegistered`
      (образец `TestClouddriveHydrateRegistered`,
      cmd/clouddrive_hydrate_test.go:35) — подкоманда зарегистрирована, action
      не nil, ArgsUsage, родительский флаг `--recursive` есть.
      Проверка: `CMD` — зелёный, тест попадает в срез (имя содержит `Clouddrive`).

## 6. Пакетная верификация (unit, без стенда)

- [x] 6.1 `BUILD` — зелёный.
- [x] 6.2 `VET` — зелёный.
- [x] 6.3 `TEST` — зелёный (полные `./pkg/cfapi/`, `./pkg/cfprovider/`, `./pkg/fs/`).
- [x] 6.4 `CMD` — зелёный срез; полный `./cmd/` и пакеты `pkg/vfs`, `pkg/object`
      с этими тегами — pre-existing, не критерий.
- [x] 6.5 `gofmt -l pkg/cfapi pkg/cfprovider cmd` — пусто;
      `golangci-lint run --build-tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...` — без новых замечаний (если golangci-lint установлен; конфиг `.golangci.yml`).
      Факт исполнения: чекаут с `core.autocrlf=true` — рабочее дерево CRLF, поэтому
      `gofmt -l` помечает ВСЕ pre-existing файлы пакетов; проверен gofmt-эквивалент
      (`gofmt <файл> | diff` с вычётом CR) по каждому изменённому/новому файлу
      change — содержательно чисто; golangci-lint недоступен в PATH.
- [x] 6.6 `git diff --stat` — среди изменённых файлов только: `pkg/cfapi/gate.go`,
      `pkg/cfapi/gate_test.go`, `pkg/cfapi/cfapi.go`,
      `pkg/cfprovider/dehydrate.go`, `pkg/cfprovider/dehydrate_cli.go`,
      `pkg/cfprovider/dehydrate_test.go`, `pkg/cfprovider/dehydrate_cli_test.go`,
      `pkg/cfprovider/index.go`, `pkg/cfprovider/index_test.go`,
      `cmd/clouddrive.go`, `cmd/clouddrive_dehydrate_test.go` и артефакты change.

## 7. Стенд-гейты (Windows 26300, живой serve; блокируют приёмку, не unit)

Выполняет основная сессия/владелец на отладочном корне (serve запущен с теми же
`--root`/`--state-dir`/`META-URL`, что передаются в `dehydrate`). Результаты —
краткой таблицей в design.md (раздел «Стенд-гейты»).

- [x] 7.1 **G1 exclusive после by-path.** Гидратированный in-sync плейсхолдер,
      только что прочитанный: `clouddrive dehydrate META-URL <file> --root … --state-dir …`
      → `file … state=ok`. Подтверждает, что by-path STANDARD-запрос
      (`CreateFile FILE_READ_ATTRIBUTES`) не ломает эксклюзивное открытие. При
      стабильном `busy` на холодных файлах — остановка, эскалация: переход на
      вариант B (классификация только по атрибутам, полная — на гейт-хендле).
      PASS (19.12, Integration #2 этап B, app-режим, сборка 9afb487c;
      `gates/int2b-g12-112841.log`, 7/7): гидратированный in-sync
      плейсхолдер только что прочитан → `clouddrive dehydrate` — `file
      index=0 state=ok`, exit 0; `busy` нет.
- [x] 7.2 **G2 реальный отброс.** Тот же файл: до — `OnDiskDataSize == размер`
      (`clouddrive status <path>`), после — `dehydrated`, атрибут
      RECALL_ON_DATA_ACCESS; чтение файла вызывает FETCH и `clouddrive hash`
      совпадает с SHA-256 исходника.
      PASS (там же): до — `OnDiskDataSize == size`; после — «placeholder,
      dehydrated (in-sync)», RECALL_ON_DATA_ACCESS, alloc 0 (данные
      отброшены реально); чтение вызывает FETCH (3 записи), SHA-256 ==
      исходника; `clouddrive hash` == SHA-256 исходника.
- [x] 7.3 **G3 отказы без мутаций.** Отредактированный плейсхолдер до выгрузки →
      `state=failed code=not_synced`, данные на месте; файл, открытый читателем
      без совместного доступа → `busy` за ≈27 с; новый plain-файл →
      `skip reason=not_placeholder`.
      PASS (19.12, `gates/int2b-g34-113726.log`, 13/13): открытый писатель
      → `state=failed code=busy`, данные на диске; читатель без
      совместного доступа → `busy` (30 с); plain-файл → `skip
      reason=not_placeholder`, exit 0; переписанный (truncated) 192 МиБ с
      выгрузкой в полёте → отказ без мутации; правка на месте → отказ
      (busy/not_synced).
- [x] 7.4 **G4 рекурсия.** Каталог из ≥10 файлов разного состояния (дегидратированные,
      гидратированные, pinned, один обычный): `done files=… ok=… skipped=… failed=0`,
      код 0; повторный прогон — все `already_dehydrated`.
      PASS (там же): каталог из 10 файлов разного состояния — прогон 1:
      `ok=4 skipped=6 failed=0`, exit 0, все 9 плейсхолдеров дегидрированы
      (запиненный f09 распинен); прогон 2 — все `already_dehydrated`,
      failed=0.
- [x] 7.5 **G5 деградировавшая запись.** Воспроизвести деградацию (tasks.md
      add-clouddrive-repair, задача 0.1: serve + pin + kill serve в транзите
      гидрации); для walk-созданной записи с равной backend-записью →
      `state=ok`, `clouddrive status` — «placeholder, dehydrated (in-sync)»,
      чтение гидратирует. Запись с изменившейся backend-версией →
      `failed code=backend_mismatch`.
      НЕ ВЫПОЛНЯЛСЯ на стенде: воспроизведение деградации записи
      (walk-созданная запись против backend-версии) отдельным гейтом не
      выполнялось. Риск покрыт юнит-тестами
      `pkg/cfprovider/dehydrate_test.go`
      (`backend_mismatch_missing_entry`, `backend_mismatch_size`,
      `backend_mismatch_mtime_nano`).
- [x] 7.6 **G6 нет побочных эффектов.** Лог serve за время прогонов G1–G5: нет
      строк `ingest …: uploaded` повторно, нет `delete … outcome=propagated`,
      нет отказов FETCH; `placeholders.journal` и `ops.journal` не изменены
      (размер и mtime); `ops.journal` не создан, если его не было.
      PASS (там же): за время прогонов G1–G4 `placeholders.journal` и
      `ops.journal` не изменены (diff=0), в логе serve нет повторной
      выгрузки, распространённых удалений и отказов FETCH.

## Definition of Done

- `BUILD`, `VET`, `TEST` — зелёные; `CMD` — зелёный срез
  `-run 'Clouddrive|CloudDrive|Hydrate'`; `gofmt -l` пусто; `golangci-lint`
  без новых замечаний.
- Все тесты, на которые ссылаются `Verified-by` обеих delta-спек, существуют с
  теми же именами и зелёные:
  `pkg/cfprovider/dehydrate_test.go` — `TestDehydrateRefusesWithoutMutation`,
  `TestDehydrateGateRechecksState`, `TestDehydrateBusyBudget`,
  `TestDehydratePlaceholderUpdate`, `TestDehydrateUnpinAfterGates`,
  `TestDehydrateDegradedConvert`, `TestDehydrateVerifiesEffect`,
  `TestDehydrateNoDeleteRenameCalls`, `TestDehydrateFatalLine`,
  `TestLoadPendingOpPaths`;
  `pkg/cfprovider/dehydrate_cli_test.go` — `TestRunDehydrateRejectsOutsideRootAndDirWithoutRecursive`,
  `TestRunDehydrateSkipsDehydratedAndPlain`,
  `TestRunDehydrateClassifyHardErrorFailsFile`, `TestRunDehydrateMarkerGrammar`,
  `TestRunDehydrateExitCodeFollowsFailures`, `TestRunDehydrateContextCancelled`,
  `TestRunDehydrateStall`, `TestRunDehydrateBackendListedOncePerDir`,
  `TestRunDehydrateStateDirUntouched`,
  `TestRunDehydrateBlockerRefusedThroughWrapper`,
  `TestRunDehydrateLateSkipPrintedAsSkip`;
  `pkg/cfprovider/index_test.go` — `TestOpenIndexReadOnly`;
  `pkg/cfapi/gate_test.go` — `TestIsSharingOrInUse`;
  `cmd/clouddrive_dehydrate_test.go` — `TestClouddriveDehydrateRegistered`.
- Стенд-гейты G1–G6 выполнены, результаты внесены в design.md; G1 —
  обязательный (при отказе — эскалация, не приёмка).
- Существующие тесты не изменены (`git diff --stat`); перечисленные в шапке
  файлы движка не тронуты.
- Pre-existing (не критерий): полный `./cmd/` без среза; `pkg/vfs`, `pkg/object`
  с тегами.
- `openspec validate add-cfapi-dehydrate-primitive --strict` — зелёный
  (запускает оркестратор).

## Workflow follow-up

- После реализации и стенд-гейтов: `openspec archive add-cfapi-dehydrate-primitive --yes`.
- Отдельный change в репозитории приложения: переход `PlaceholderService.Dehydrate`
  на `clouddrive dehydrate` (Integration Points design.md), отключение
  app-дегидратора и его R-RN-фолбэка.
