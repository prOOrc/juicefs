# Tasks: fix-cfapi-dehydrate-lazy-open

Все команды — из корня worktree
`C:/Users/iobukhov/github/juicefs.worktrees/feature/fix-cfapi-dehydrate-lazy-open`
(Windows, Git Bash, HEAD 311d27d4 = линия движка). Обозначения:

```text
TAGS  = cfapionly,nosqlite,nogspt,nogateway,nowebdav
BUILD : CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .
VET   : go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...
TEST  : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/ ./pkg/fs/
CMD   : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'Clouddrive|CloudDrive|Hydrate' -count=1 ./cmd/
PRIM  : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 -run 'TestDehydrate|TestRunDehydrate|TestLoadPendingOpPaths|TestBrokenRegistryDehydrateBlocker' ./pkg/cfprovider/
```

Правила исполнителю: скобки всегда (`if err != nil {`); сгенерированные файлы не
трогать; `replace` в go.mod запрещён; прямого Redis клиентам нет, компакция
никогда из клиента, в backend ничего не удаляется — change эти границы не
затрагивает. Новых `.go`-файлов нет: правки и новые тесты — в существующих
файлах (`pkg/cfprovider/dehydrate.go`, `pkg/cfprovider/dehydrate_test.go`,
`pkg/cfapi/gate.go`, `cmd/clouddrive.go`, `cmd/clouddrive_dehydrate_test.go`),
поэтому новый `mutate_test_job_number` не требуется. Существующие тесты не
редактируются, кроме одного случая по спеке: в `TestDehydrateVerifiesEffect`
субтест `post_snapshot_nil_is_no_effect` заменяется субтестом
`post_snapshot_unreadable_is_verify_failed_single_update` (design.md D4).
env-переключатели рецепта в продукт не добавлять: A/B на стенде — временными
сборками экспериментальной ветки `exp/dehydrate-recipe` (решение оркестратора).

Владение файлами: `cmd/clouddrive.go` и `cmd/clouddrive_dehydrate_test.go` —
группа 1 (независима от группы 2); `pkg/cfprovider/dehydrate.go` и
`pkg/cfprovider/dehydrate_test.go` — группа 2; `pkg/cfapi/gate.go` — только
комментарии (задача 1.3).

## 0. Базовая линия (основная сессия, до выдачи групп 1–2)

- [x] 0.1 Снять базовую линию на чистом дереве 311d27d4: `BUILD`, `VET`, `TEST`,
      `CMD`, `PRIM`; результаты (зелёный/предсуществующие падения) записать
      фактом исполнения в этот файл. Предполагается как у базового change:
      `TEST` и `CMD`-срез зелёные, полный `./cmd/`, `pkg/vfs`, `pkg/object` с
      этими тегами — pre-existing, не критерий.
      Факт исполнения (19.12.2026, кодер change): `BUILD` ok; `VET` ok;
      `TEST` — первый прогон упал на `TestRepairWatchdogContext` (0.00s),
      в изоляции и при повторе полного прогона — зелёный: флейк под
      нагрузкой, pre-existing, не критерий; `CMD`-срез ok; `PRIM` ok.

## 1. Гейт: снимок запросным хендлом (design.md D1, D2)

- [x] 1.1 `cmd/clouddrive.go`: `cloudDriveDehydrateGate` получает поле
      `path string`; `cloudDriveDehydrateOps.OpenGate` передаёт путь цели;
      `Snapshot` → `cfapi.PlaceholderStandardInfoByPath(g.path, false)`;
      `SetUnpinned`, `UpdateDehydrate`, `Close` (kernel `windows.CloseHandle`) —
      без изменений. Обновить комментарии `cloudDriveDehydrateOps`,
      `OpenGate`, `cloudDriveDehydrateGate`, `Snapshot` (design.md D1/D2).
      Проверка: `BUILD`.
- [x] 1.2 `pkg/cfprovider/dehydrate.go`: комментарий контракта `DehydrateGate`
      и `Snapshot` («STANDARD-запрос состояния цели ПОД oplock гейта: отдельным
      запросным хендлом, не хендлом гейта»), комментарий `dehydrateGatePhase`
      (снимок под oplock гейта). Поведение на этом шаге не меняется.
      Проверка: `PRIM` — зелёный.
- [x] 1.3 `pkg/cfapi/gate.go`: только комментарии — хендл `OpenDehydrateGate`
      предназначен для `CfSetPinState`, `CfUpdatePlaceholder` и закрытия kernel
      `CloseHandle`; info-запросы — запросным хендлом
      (`PlaceholderStandardInfoByPath`); `CfCloseHandle` не используется
      (стенд 19.12: monolith-вид 5/5). Поведение обёрток без изменений.
      Проверка: `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/` — зелёный.
- [x] 1.4 `cmd/clouddrive_dehydrate_test.go` (тот же файл, `mutate_test_job_number: 15`):
      `TestClouddriveDehydrateGateSnapshotUsesQueryHandle` — один случай:
      gate `&cloudDriveDehydrateGate{h: syscall.InvalidHandle, path:
      <обычный файл, созданный в t.TempDir()>}`; `Snapshot()` возвращает
      ошибку с `cfapi.IsNotAPlaceholder(err) == true` (ERROR_NOT_A_CLOUD_FILE —
      ответ по пути цели; запрос по недействительному хендлу гейта дал бы
      E_HANDLE). Регрессия: на прежнем коде тест красный.
      Проверка: `CMD` — зелёный (имя содержит `Clouddrive`).
- [x] 1.5 Grep-проверки (обе — пустой вывод; шаблоны — вызовы и биндинг,
      комментарии не учитываются):
      `rg -n "PlaceholderStandardInfoByHandle\(" cmd`;
      `rg -n 'NewProc\("CfCloseHandle"\)|\bCfCloseHandle\(' pkg cmd`.
      Факт исполнения: обе проверки (grep -rn по тем же шаблонам) — пустой вывод.

## 2. Пост-опрос, правило повтора и бюджет цели (design.md D3–D7)

Порядок внутри группы: тесты (2.4–2.6) пишутся до реализации (2.2–2.3) и
фиксируются красными на прежнем коде (регрессия по AGENTS.md); после
реализации — зелёные.

- [x] 2.1 `pkg/cfprovider/dehydrate.go`: константы `DehydrateVerifyAttempts = 20`,
      `DehydrateVerifyDelay = 1 * time.Second`, `DehydrateVerifySettle = 3`,
      `DehydrateTargetTimeout = 50 * time.Second`; подменяемые переменные
      `dehydrateVerifyAttempts`, `dehydrateVerifyDelay`,
      `dehydrateVerifySettle`, `dehydrateTargetTimeout` (в существующий
      `var`-блок :611-614, рядом с `dehydrateGateAttempts`/`dehydrateGateDelay`);
      комментарий `DehydrateUpdateAttempts` дополнить условием повтора
      (design.md D4). Решение оркестратора: 50 с и стартовые 20 × 1 с, settle 3
      подтверждены (калибровка — гейт S2). Проверка: `VET`.
- [x] 2.2 `pkg/cfprovider/dehydrate.go`: тип `dehydrateVerify` и функция
      `verifyDehydrated` — код целиком по design.md D3 (классификация чтений,
      settle, исчерпание, отмена ctx, логи D7). Проверка: `VET`.
- [x] 2.3 `pkg/cfprovider/dehydrate.go`: `dehydratePlaceholder` — код по
      design.md D4 (`tctx := context.WithTimeout(ctx, dehydrateTargetTimeout)`,
      опрос вместо одиночной пост-проверки, повтор только при `verify.retry` и
      `attempt < DehydrateUpdateAttempts`); `openDehydrateGateWithRetry` —
      сигнатура `(ctx, tctx context.Context, ops DehydrateOps, path string)` по
      design.md D5 (истечение tctx в занятости — `busy`, отмена ctx — `ctx.Err()`).
      Перед повтором update — проверки контекстов (итерация 2 ревью): отмена
      прогона — `unknown`, истёкший `tctx` — `verify.result` (`no_effect` доказан
      settle-чтениями); design.md D4 синхронизирован дословно (спека «Повтор
      обновления не выпускается без бюджета»).
      Обновить комментарий шапки файла («верификация эффекта по пост-опросу
      ПО ПУТИ»). `dehydrateGatePhase` — без изменений. Проверка: `PRIM` — зелёный.
- [x] 2.4 `pkg/cfprovider/dehydrate_test.go` — фейк и `TestDehydrateVerifiesEffect`.
      Фейк: в `fakeDehydrateFile` поля `postUnreadableReads int` (столько
      by-path STANDARD-чтений после успешного update возвращают ошибку
      нечитаемости), `postUnreadableForever bool`, `postUnreadableAfterUpdates int`
      (номер update, начиная с которого чтения нечитаемы; 0 — выключено,
      1 — с первого),
      `postNotInSync bool` (после update запись дегидрирована, но не in sync),
      `postDirty bool` (после update запись гидратирована с ModifiedDataSize > 0),
      `postNotPlaceholder bool` (после update by-path чтение отвечает
      «не плейсхолдер»); `onPostRead func()` (хук by-path чтения после успешного
      update; по умолчанию nil, ставится только в двух субтестах 2.6 — отмена
      прогона/истечение бюджета к моменту повтора);
      ошибка нечитаемости — `&cfapi.HRESULTError{Call: "CfGetPlaceholderInfo",
      Code: cfapi.HRESULT(int32(uint32(0x8007017C)))}` (приём `fakeSharingHR`);
      `StandardInfo` применяет ручки после успешного `UpdateDehydrate`.
      Хелпер теста: подменный бюджет опроса (например 4 чтения × 1 мс,
      settle 2) с восстановлением. Субтесты:
      `ok_after_post_snapshot` (существующий, без изменений);
      `post_snapshot_unreadable_is_verify_failed_single_update` (замена
      `post_snapshot_nil_is_no_effect`: `postUpdateNil` → `verify_failed`,
      `update` == 1, `open_gate` == 1, ровно 4 чтения `standard_info` после
      `close`);
      `unreadable_then_dehydrated_is_ok` (`postUnreadableReads = 3` → `ok`,
      `update` == 1, `open_gate` == 1);
      `unreadable_forever_is_verify_failed_single_update`
      (`postUnreadableForever` → `verify_failed`, `update` == 1, `open_gate` == 1);
      `dehydrated_not_in_sync_is_verify_failed_single_update` (`postNotInSync` →
      `verify_failed`, `update` == 1, `open_gate` == 1);
      `not_placeholder_after_update_is_verify_failed_single_update`
      (`postNotPlaceholder` → `verify_failed`, `update` == 1, `open_gate` == 1);
      `dirty_after_update_is_not_synced_without_retry` (`postDirty` →
      `not_synced`, `update` == 1, `open_gate` == 1);
      `no_effect_after_two_updates` (существующий: `noEffect` → `no_effect`,
      `update` == 2 на двух разных хендлах, `open_gate` == 2; между вторым
      `open_gate` и вторым `update` в журнале есть `snapshot` — гейты пройдены
      повторно).
      Проверка: `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 -run 'TestDehydrateVerifiesEffect' ./pkg/cfprovider/`.
- [x] 2.5 `pkg/cfprovider/dehydrate_test.go`: `TestDehydratePostVerifyBudget` —
      константы (`DehydrateVerifyAttempts == 20`, `DehydrateVerifyDelay == 1 s`,
      `DehydrateVerifySettle == 3`, `DehydrateTargetTimeout == 50 s`; дефолты
      подменяемых переменных равны константам); арифметика design.md D5
      (`DehydrateTargetTimeout < DehydrateStallTimeout` и
      `DehydrateTargetTimeout > (DehydrateGateAttempts-1)*DehydrateGateDelay +
      (DehydrateVerifyAttempts-1)*DehydrateVerifyDelay`); на подменном бюджете
      (4 × 1 мс): нечитаемо навсегда → ровно 4 чтения после `close`,
      `update` == 1; `noEffect` с settle 2 → повтор после ровно двух чтений
      «чистого» состояния (порядок журнала: `update, close, standard_info,
      standard_info, open_gate`).
      Проверка: `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 -run 'TestDehydratePostVerifyBudget' ./pkg/cfprovider/`.
- [x] 2.6 `pkg/cfprovider/dehydrate_test.go`: `TestDehydrateTargetDeadline` —
      `busy_on_retry_when_budget_expires` (`noEffect`; занятость со второго
      открытия: хук `onSnapshot` выставляет `busyLeft`; `dehydrateTargetTimeout`
      = 30 мс; бюджеты гейта/опроса — миллисекунды → `busy`, `update` == 1,
      `open_gate` ≥ 2, время теста < 2 с);
      `verify_failed_when_budget_expires_in_retry_poll` (после первого update
      состояние гидратировано без правок, после второго — нечитаемо:
      `noEffect` + `postUnreadableAfterUpdates = 2`; бюджет опроса 1000 × 1 мс;
      `dehydrateTargetTimeout` = 30 мс → `verify_failed`, `update` == 2);
      `run_cancel_in_poll_is_unknown` (`postUnreadableForever`; ctx прогона
      `context.WithTimeout(10 мс)`; бюджет опроса 1000 × 1 мс → `unknown`,
      `update` == 1);
      `run_cancel_between_poll_and_retry_is_unknown` (итерация 2 ревью: хук
      `onPostRead` отменяет ctx прогона на третьем settle-чтении → `unknown`,
      `update` == 1, без повторного открытия гейта);
      `budget_expired_between_poll_and_retry_returns_no_effect` (итерация 2:
      settle-чтение растянуто хуком за бюджет цели 30 мс → `no_effect`,
      `update` == 1).
      Проверка: `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 -run 'TestDehydrateTargetDeadline' ./pkg/cfprovider/`.
      Факт исполнения (19.12.2026, кодер change): тесты 2.4–2.6 написаны и
      прогнаны ДО правок 2.2–2.3 — красные на прежнем коде: 10 красных
      субтестов по строкам `--- FAIL` прогона (6 в `TestDehydrateVerifiesEffect`,
      2 в `TestDehydratePostVerifyBudget`, 2 в `TestDehydrateTargetDeadline` —
      `verify_failed_when_budget_expires_in_retry_poll` и
      `run_cancel_in_poll_is_unknown`); DoD-регрессия
      `post_snapshot_unreadable_is_verify_failed_single_update` — красная.
      Исключения на прежнем коде: `busy_on_retry_when_budget_expires` —
      зелёный (старый цикл тоже завершался `busy`, но по исчерпанию
      busy-бюджета гейта (~1 с), а не бюджета цели; новая семантика —
      бюджет цели 30 мс, время < 2 с); `no_effect_after_two_updates` —
      зелёный (одиночная пост-проверка старого кода тоже давала ровно
      два update). После правок 2.2–2.3 — все зелёные; `PRIM` зелёный.
      Итерация 2 ревью: оба новых субтеста красные без проверок контекстов
      (build-overlay: `dehydrate.go` без блока проверок) — «обновлений = 2,
      ожидается 1» и `verify_failed` вместо `no_effect`; с проверками — зелёные.

## 3. Пакетная верификация (unit, без стенда)

- [x] 3.1 `BUILD` — зелёный.
- [x] 3.2 `VET` — зелёный.
- [x] 3.3 `TEST` — зелёный (полные `./pkg/cfapi/`, `./pkg/cfprovider/`, `./pkg/fs/`).
- [x] 3.4 `CMD` — зелёный срез.
- [x] 3.5 `gofmt -l pkg/cfapi pkg/cfprovider cmd` — пусто для изменённых файлов
      (в чекауте с `core.autocrlf=true` проверять gofmt-эквивалентом —
      `gofmt <файл> | diff` с вычётом CR, как в базовом change);
      `golangci-lint run --build-tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...` —
      без новых замечаний (если установлен).
      Факт исполнения (19.12.2026, кодер change): gofmt-эквивалент
      (sha256-сверка `gofmt` с вычётом CR) — все 5 изменённых `.go`-файлов
      чисто; golangci-lint недоступен в PATH (как в базовом change).
- [x] 3.6 `git diff --stat`: изменены только `pkg/cfprovider/dehydrate.go`,
      `pkg/cfprovider/dehydrate_test.go`, `pkg/cfapi/gate.go` (комментарии),
      `cmd/clouddrive.go`, `cmd/clouddrive_dehydrate_test.go` и артефакты change.
      Файлы `pkg/cfprovider/dehydrate_cli.go`, `placeholders.go`, `ingest.go`,
      `events_apply.go`, `journal.go`, `pkg/cfapi/cfapi.go`,
      `pkg/cfapi/identity.go` не тронуты.
      Факт исполнения: `git diff --stat` — ровно 5 файлов из перечня;
      untracked — только каталог артефактов change; diff `gate.go` —
      только строки комментариев.
- [x] 3.7 `openspec validate fix-cfapi-dehydrate-lazy-open --strict` (основная
      сессия): тексты трёх требований delta-спеки сокращены до менее 500
      символов (примеры и краевые случаи — в scenarios), WARNING по длине
      снят. INFO «Archive would refuse this delta: MODIFIED … not found in main
      spec» ожидаем до архивации `add-cfapi-dehydrate-primitive` и не
      трогается; полностью зелёный `--strict` (без INFO) ожидается только
      после его архивации. Результат записать фактом исполнения.
      Факт исполнения (19.12.2026, кодер change): «Change
      'fix-cfapi-dehydrate-lazy-open' is valid», rc=0; WARNING нет; один
      ожидаемый INFO «Archive would refuse this delta: domain-cfapi-provider
      MODIFIED failed … not found» (базовый change не архивирован).

## 4. Стенд-гейты (Windows 26300, живой serve) — блокируют приёмку

**Стенд заблокирован до интерактивного входа владельца (известная
блокировка).** Задачи группы выполняются основной сессией/владельцем после
входа, на отладочном корне (serve запущен с теми же `--root`/`--state-dir`/
`META-URL`, что передаются в `dehydrate`; включена трасса FETCH с pid/image
инициатора). Результаты — таблицей в design.md (раздел «Стенд-гейты»). До
выполнения групп 4–5 change не архивируется.

- [ ] 4.1 **S1 Эффективность** [БЛОКИРОВАНО: стенд требует интерактивного входа
      владельца]. Гидратированный in-sync плейсхолдер (`clouddrive status`:
      hydrated, in-sync) → `juicefs clouddrive dehydrate META-URL <file> --root … --state-dir … --verbose`
      → `file index=0 state=ok`; `clouddrive status <file>` — «placeholder,
      dehydrated (in-sync)»; через 30 с после выхода CLI статус прежний.
      ≥ 10 запусков на разных файлах; в CF-трассе нет FETCH_DATA с
      инициатором pid CLI-процесса (самовызов отсутствует).
- [ ] 4.2 **S2 Калибровка опроса** [БЛОКИРОВАНО: то же]. Прогон с `--verbose`
      (строки опроса — Debug, уровень CLI по умолчанию Info — без него данные
      не собираются): по stderr-логу
      (`state readable after N unreadable read(s)`, `effect unproven after …`)
      — распределение N и время CLI на файл. Ожидание: N ≤ 19 у всех ok, типично
      < 5 с на файл. При N = 19 или доле `verify_failed` — задача калибровки
      `DehydrateVerifyAttempts`/`DehydrateVerifyDelay` в пределах
      `DehydrateTargetTimeout` с обновлением design.md D6.
- [ ] 4.3 **S3 Вид файла — точка решения B** [БЛОКИРОВАНО: то же]. Прогон с
      `--verbose` (сопоставление времени файла со строками опроса в stderr).
      ≥ 5 файлов,
      дегидрированных исправленным CLI: первый data-open читающим процессом
      (не CLI) завершается ≤ 2 с; в CF-трассе ranged FETCH (len 65536/4096),
      нет FETCH с len = размер файла, нет stall 120 с; `clouddrive hash`
      совпадает с SHA-256 исходника. 5/5 «ленивый вид» → вердикт B(2)
      подтверждён. Иначе — эскалация оркестратору: открывается follow-up
      (design.md, «Контуры follow-up»), app-интеграция не включается.
- [ ] 4.4 **S4 Один update** [БЛОКИРОВАНО: то же]. Прогон с `--verbose`
      (сопоставление трассы с чтениями опроса в stderr). CF-трасса на цель:
      ровно один
      `CfUpdatePlaceholder`, ровно один `CfOpenFileWithOplock` до него и ни
      одного после; `CfGetPlaceholderInfo` — только на запросных хендлах,
      открытых и закрытых между `CfOpenFileWithOplock` и `CfUpdatePlaceholder`.
- [ ] 4.5 **S5 Гейты G1–G6 базового change** [БЛОКИРОВАНО: то же]. Прогон с
      `--verbose` (диагностика отказов — строки опроса в stderr). Прогон по
      критериям tasks.md `add-cfapi-dehydrate-primitive` (группа 7): exclusive
      после by-path, реальный отброс, отказы без мутаций (`not_synced`,
      `busy` ≈ 27 с, `not_placeholder`), рекурсия, деградировавшая запись, нет
      побочных эффектов в логе serve и в каталоге состояния. Результаты
      внести и в tasks.md базового change. Исход G5 — точка решения O4
      (опрос для класса G): при нечитаемой пост-проверке конвертации —
      отдельная задача.
- [ ] 4.6 **S6 Defender** [БЛОКИРОВАНО: то же]. С работающим Defender повторить
      S3 (с `--verbose`, как S3) для ≥ 5 файлов: ranged-fetch'ы `MsMpEng.exe`
      (head/tail 64 КиБ), первый open ≤ ~2 с, monolith FETCH отсутствует.

## 5. Эксперименты стенда для вердикта B — та же блокировка

Выполняются после S1–S6 (или параллельно с ними) — .NET-харнессом и сборками
движка; в продукт ничего из перечисленного не попадает. Описания — design.md,
«Эксперименты стенда».

- [ ] 5.1 **E4** Вид плейсхолдеров после serve-путей update-дегидратации
      (`ensureDehydrated`, `commitHydrationAfterClose`, fallback `createEntry`).
      Определяет объём follow-up. [БЛОКИРОВАНО: стенд требует интерактивного
      входа владельца]
- [ ] 5.2 **E5** Бисекция .NET-харнессом расхождения Go/.NET (добавление
      by-path чтений и снимка под oplock; `ALLOW_PARTIAL` отдельным update).
      [БЛОКИРОВАНО: то же]
- [ ] 5.3 **E6** Подтверждение H2: повторное `CfOpenFileWithOplock(0x3)` по
      дегидрированному файлу — monolith recall от pid харнесса. [БЛОКИРОВАНО:
      то же]
- [ ] 5.4 **E7** Анатомия stall 120 с: поля monolith FETCH, инициатор, форма
      ответа движка, момент CANCEL_FETCH_DATA. [БЛОКИРОВАНО: то же]
- [ ] 5.5 **E8** Нечитаемое окно после update: длительность `0x8007017C` у
      by-path `CfGetPlaceholderInfo`, блокировка attribute-only открытия в
      окне «in use ~14 с». [БЛОКИРОВАНО: то же]
- [ ] 5.6 По результатам S3/E4–E8 основная сессия фиксирует вердикт B в
      design.md (таблица решения) и, при провале S3, делает dispatch explorer →
      architect на follow-up (пересоздание в serve).

## Definition of Done

- `BUILD`, `VET`, `TEST` — зелёные; `CMD` — зелёный срез; `gofmt` без
  замечаний по изменённым файлам; `golangci-lint` без новых замечаний.
- Все тесты, на которые ссылаются `Verified-by` delta-спеки, существуют с теми
  же именами и зелёные: `pkg/cfprovider/dehydrate_test.go` —
  `TestDehydrateGateRechecksState`, `TestDehydrateBusyBudget`,
  `TestDehydrateVerifiesEffect`, `TestDehydrateDegradedConvert`,
  `TestDehydratePostVerifyBudget`, `TestDehydrateTargetDeadline`;
  `pkg/cfapi/gate_test.go` — `TestIsSharingOrInUse`;
  `cmd/clouddrive_dehydrate_test.go` —
  `TestClouddriveDehydrateGateSnapshotUsesQueryHandle`.
  Регрессии красные на коде до исправления и зелёные после:
  `post_snapshot_unreadable_is_verify_failed_single_update`,
  `TestClouddriveDehydrateGateSnapshotUsesQueryHandle`,
  `run_cancel_between_poll_and_retry_is_unknown`,
  `budget_expired_between_poll_and_retry_returns_no_effect`.
- Grep-проверки задачи 1.5 — пустой вывод.
- Стенд-гейты S1–S6 выполнены, результаты внесены в design.md; вердикт B
  зафиксирован по таблице решения (S3 — обязательный гейт; при его провале
  change не принимается до решения о follow-up).
- Существующие тесты не изменены, кроме заменённого субтеста 2.4 (`git diff`).
- `openspec validate fix-cfapi-dehydrate-lazy-open --strict` — зелёный после
  архивации `add-cfapi-dehydrate-primitive` (запускает оркестратор).
- Pre-existing (не критерий): полный `./cmd/` без среза; `pkg/vfs`, `pkg/object`
  с тегами.

## Workflow follow-up

- Порядок архивации: сначала `add-cfapi-dehydrate-primitive` (его гейты G1–G6
  проходятся вместе с S1–S6 этого change — задача 4.5), затем этот change:
  дельта `## MODIFIED Requirements` адресует требования базового change.
- При провале S3 — отдельный change «дегидрация пересозданием в serve»
  (design.md, «Контуры follow-up», «Критерии входа»); до его приёмки
  app-интеграция `clouddrive dehydrate` не включается. Канал запуска (в том
  числе serve-side IPC) допустим — решается в том change: запрет «без IPC» —
  локальный non-goal базового change, не правило владельца.
- Отдельный change в репозитории приложения: переход `PlaceholderService.Dehydrate`
  на `clouddrive dehydrate` (Integration Points design.md базового change;
  дополнение смысла кодов — в Integration Points этого design.md).
