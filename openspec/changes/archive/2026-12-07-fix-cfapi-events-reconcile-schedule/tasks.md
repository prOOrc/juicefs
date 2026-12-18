# Tasks — fix-cfapi-events-reconcile-schedule

Зависит от: add-cfapi-events-consumer (архивируется после него). С
fix-cfapi-events-cursor-precision не пересекается по требованиям, порядок свободный.
Должен примениться РАНЬШЁ fix-cfapi-events-v02-semantics (зависимость 1↔2, см. proposal).

## 1. Запись events.cursor: отметка и признак (pkg/cfprovider/events_cursor.go)

- [x] 1.1 Поля записи `last_full_walk_at` (RFC3339 UTC, `omitempty`) и `walk_pending`
      (`omitempty`); поля структуры `fullWalkAt`, `walkPending`; `Load` разбирает отметку
      (`time.Parse(time.RFC3339)`), ошибка разбора — поле отсутствует, курсор записи действует;
      `saveLocked` маршалит оба поля в каждой записи (троттлинг и `Reset` их не теряют).
      Файлы: `pkg/cfprovider/events_cursor.go`. Проверка:
      `go test ./pkg/cfprovider/ -run 'TestEventsCursor' -count=1`.
      Примечание apply: `Load` разбирает оба поля сразу после проверки protocol_version —
      в том числе когда курсор записи оказывается пустым/0-0 (чтение «отсутствует»):
      отметка сохраняется в памяти, и троттлинг/`Reset` маршаллят её обратно; на вердикт
      старта это не влияет (без курсора полный обход идёт по no-cursor в любом случае).
- [x] 1.2 `MarkFullWalkStarted()` (признак `true`, принудительная запись применённой либо
      сохранённой позиции) и `MarkFullWalkDone(at)` (отметка `at`, признак `false`,
      принудительная запись); читатели `FullWalkAt()`, `WalkPending()`.
      Файлы: `pkg/cfprovider/events_cursor.go`.
      Примечание apply: принудительные записи идут через существующий `saveLocked` —
      нормализация 0-0 (fix-cfapi-events-cursor-precision D4) не дублируется
      (`positionOnDiskLocked` → `saveLocked`).
- [x] 1.3 Тест `TestEventsCursorRecordFields` (`events_cursor_test.go`): запись без полей
      читается как «обход не завершался, не начинался»; запись с неразбираемой отметкой —
      курсор читается, отметка отсутствует; после `MarkFullWalkStarted` файл содержит
      `"walk_pending":true`; после `MarkFullWalkDone` — `"walk_pending":false` (поле
      отсутствует) и `"last_full_walk_at"`; троттлинг-запись после отметки сохраняет её.

## 2. Причины обхода и состояния (pkg/cfprovider/events.go)

- [x] 2.1 Константы `WalkReasonReconcileStale = "reconcile-stale"`,
      `WalkReasonWalkPending = "walk-pending"`. Причины `syncing` в строках канала —
      дополнить комментариями `setState`/design D7. Файлы: `pkg/cfprovider/events.go`.
      Проверка: `go build ./pkg/cfprovider/...`.

## 3. executeWalk: отметка на старте и по завершении (pkg/cfprovider/events_walk.go)

- [x] 3.1 В `executeWalk` для `NeedFullWalk`: перед вызовом хука —
      `cursor.MarkFullWalkStarted()`; после успешного хука — `cursor.MarkFullWalkDone(now)`;
      в `switch reason` перевода `syncing→live` добавить `WalkReasonReconcileStale` и
      `WalkReasonWalkPending`. Отказ/отмена хука признак не снимает. Ошибки записи — Warn,
      работа продолжается. Файлы: `pkg/cfprovider/events_walk.go`.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestEventsFullWalkMarks|TestEventsWalk' -count=1`.
      Примечание apply: момент окончания читается в локальную переменную под замком
      (`end := e.nowFn(); e.lastFullWalkEnd = end`) и передаётся в `MarkFullWalkDone(end)` —
      вне гонки чтения поля; поведение то же, что в эскизе design D2.
- [x] 3.2 Тест `TestEventsFullWalkMarksPendingAndDone` (`events_walk_test.go`): старт
      полного обхода → `WalkPending() == true`; успешное завершение → `false`,
      `FullWalkAt()` равен часам подписчика; отменённый обход (ctx) оставляет признак.

## 4. Планирование от отметки (pkg/cfprovider/events_walk.go)

- [x] 4.1 `scheduleReconcileAt(ctx, base)`; `scheduleReconcile` — частный случай
      (`base = now`); `armReconcileFromMark(ctx)` — `base = cursor.FullWalkAt()`; строка
      журнала `[events] reconcile scheduled_at=<RFC3339 UTC>`. Файлы:
      `pkg/cfprovider/events_walk.go`.
- [x] 4.2 Тест `TestEventsStartupFreshMarkArmsReconcileFromMark` (`events_stream_test.go`):
      курсор принят, отметка 2 часа назад → состояние `live` (`cursor-accepted`), `RunWalk` не
      вызван, `RunLocalScan` вызван один раз, отложен обход `scheduled-24h` на момент
      «отметка + 24 ч + джиттер», строка `reconcile scheduled_at=` записана.

## 5. Стартовый вердикт (pkg/cfprovider/events_stream.go)

- [x] 5.1 `startupWalkOwed()` (приоритет `walk-pending` над `reconcile-stale`) и ветка в
      `handleStarted`: при долге — `syncing(<причина>)` и `requestWalk(NeedFullWalk, <причина>)`
      вместо немедленного `live`; без долга — `armReconcileFromMark` на первом вердикте.
      Причина первого вердикта запоминается в `eventsWalkState.startupReason` до успешного
      завершения обхода. Файлы: `pkg/cfprovider/events_stream.go`,
      `pkg/cfprovider/events_walk.go`.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestEventsStartup|TestEventsRun' -count=1`.
      Примечания apply (два отклонения от эскиза D3, оба зафиксированы):
      (1) ветка долга и `armReconcileFromMark` гейтятся на `e.hooks.Walk != nil`: без хука
      обходов долг нечем погасить — канал навсегда остался бы в `syncing` (прецедент
      семантики «nil-хук = машины обходов нет»: `requestWalk`/`executeWalk` возвращаются
      сразу; тест `TestEventsRequestWalkNilHook` сохраняет смысл);
      (2) `startupReason` снимается при ЛЮБОМ успешном полном обходе
      (`wsClearStartupReason` в `executeWalk`), а не только обхода долга: иначе устаревшая
      фиксация напечатала бы чужую причину при следующем долге после закрытия его
      периодическим/authz-обходом.
- [x] 5.2 Тест `TestEventsStartupStaleMarkRunsFullWalk` (`events_stream_test.go`): курсор
      принят, отметки нет → `syncing(reconcile-stale)` → хук `NeedFullWalk`/`reconcile-stale`
      → `live(walk-done)`; `RunLocalScan` не вызван; события, пришедшие во время обхода,
      применены.
- [x] 5.3 Тест `TestEventsStartupStaleMarkOlderThanInterval`: отметка 25 часов назад — тот
      же исход, что 5.2.
- [x] 5.4 Тест `TestEventsWalkPendingRepeatsWalkOnRestart` (`events_stream_test.go`): файл с
      курсором C и `walk_pending: true` → `OpenWatchEvents` вызван с `cursor = C`, состояние
      `syncing(walk-pending)`, `RunWalk` один раз, затем `live(walk-done)`; в файле
      `walk_pending: false` и свежая отметка.
- [x] 5.5 Тест `TestEventsStartupWalkFailureRetriedOnNextWatchStarted`: хук вернул ошибку →
      состояние остаётся `syncing`, `live` не установлен; следующий `WatchStarted` повторяет
      обход с той же парой state+reason.
- [x] 5.6 Существующий `TestEventsRunLiveSkipsHubWalk`: в фикстуру добавлена свежая отметка
      (`last_full_walk_at` = сейчас − 1 час) — смысл теста сохранён («свежая отметка: листинг
      hub не запрашивается»). Изменение фиксируется здесь: фикстура была «курсор без
      отметки», теперь без отметки старт проходит полный обход (спека «Отметка полного
      обхода»).
- [x] 5.7 `TestEventsStateMachineTransitions` дополнить парами `syncing/reconcile-stale`,
      `syncing/walk-pending`; `TestEventsLogLinesHaveNoFatalAndNoPaths` — прогнать.
      Примечание apply: прежний сценарий теста стал «эпизодом 1» (хук пуст — обходы no-op),
      долги добавлены эпизодами 2 и 3 (по одному Events на эпизод, строки — в общий журнал;
      исходная последовательность восьми строк НЕ изменилась — с пустым хуком лимит 10 минут
      не срабатывает и переходы live(walk-done) остаются на прежних местах); прогон
      `TestEventsLogLinesHaveNoFatalAndNoPaths` — PASS без правок.

## 6. Спека и валидация

- [x] 6.1 Дельта `specs/domain-cfapi-events-consumer/spec.md`: MODIFIED «Курсор на диске»
      (сценарии «Атомарная запись», «Троттлинг», «Повтор после рестарта», «Битый файл» —
      заголовки дословно, добавлен «Обратная совместимость полей»); MODIFIED «Состояния канала
      и строки журнала» (сценарии «Переходы по таблице», «Деградация не роняет процесс», «Нет
      слова FATAL и нет путей» — дословно, добавлен «Старт с долгом обхода»); ADDED «Отметка
      полного обхода»; ADDED «Незавершённый обход». Verified-by на тесты 1.3, 3.2, 4.2, 5.2–5.5.
      Примечание apply: дельта написана на propose и применением НЕ правилась; заголовки
      сценариев и перечень Verified-by сверены с реализацией — все названные тесты существуют
      и зелёные.
- [x] 6.2 Дельта `specs/domain-cfapi-provider/spec.md`: MODIFIED «Сверка при старте» — девять
      заголовков сценариев дословно, абзац выбора режима дополнен отметкой и признаком,
      добавлен сценарий «Старт с подтверждённым курсором и устаревшей отметкой».
      Проверка: `openspec validate fix-cfapi-events-reconcile-schedule --strict`.
      Примечание apply: дельта применением не правилась; девять прежних заголовков и новый
      сценарий сверены.

## Definition of Done

- `go build ./...` зелёный; сборка выпускным рецептом
  `CGO_ENABLED=0 go build -tags "cfapionly,nosqlite,nogspt,nogateway,nowebdav" ./cmd` — exit 0.
- `go vet ./pkg/cfprovider/...` (те же теги) чисто.
- `go test ./pkg/cfprovider/... -count=1` зелёный; правки ожиданий существующих тестов —
  только 5.6 и перечисленные в 5.7.
- Тесты 1.3, 3.2, 4.2, 5.2–5.5 существуют и зелёные.
- Grep: `grep -n 'WalkReasonReconcileStale\|WalkReasonWalkPending' pkg/cfprovider/events.go`
      — обе константы; `grep -n 'scheduleReconcile(' pkg/cfprovider/events_walk.go` — вызов
      остаётся только из `executeWalk` (планирование на старте идёт через
      `armReconcileFromMark`).
- `openspec validate fix-cfapi-events-reconcile-schedule --strict` — без ошибок и
  предупреждений.

## Правки ожиданий существующих тестов сверх 5.6/5.7 (apply 07.12, необходимость, эскалация владельцу)

Ветка долга в `handleStarted` выполняет полный обход на ПЕРВОМ WatchStarted с принятым
курсором (спека «Отметка полного обхода»). Три теста с фикстурой «курсор без отметки» и
последующим reject попадают под этот обход: он становится первым полным обходом процесса,
заполняет `lastFullWalkEnd` (лимит 10 минут) и добавляет вызов `NeedFullWalk`, которого
прежние утверждения не ожидают. Фикстурам добавлена свежая отметка (`MarkFullWalkDone`
сейчас − 1 час) — смысл каждого теста сохранён, ожидания НЕ менялись:

- `TestEventsCursorRejectedStartsTailSubscription` (`events_stream_test.go`) — смысл
  «reject → хвост → обход cursor-expired → live»;
- `TestEventsResyncDeferredByPeakHours` (`events_walk_test.go`) — смысл «resync отложен
  окном пик-часов» (внутри окна, +10:00–10:30 того же дня);
- `TestEventsSyncingAppliesWhileWalkPending` (`events_walk_test.go`) — смысл «resync
  отложен лимитом ровно на +1 минута от предыдущего обхода».

Альтернатива («не проверять долг на первом вердикте») ломает спеку «Отметка полного
обхода» (старт с отсутствующей отметкой обязан пройти полный обход до live). Пункт DoD
«правки ожиданий — только 5.6 и 5.7» здесь расширен fixture-правками без смены ожиданий;
решение о приёме — за владельцем. Дополнительно в `TestEventsStateMachineTransitions`
(задача 5.7) список ожидаемых строк дополнен четырьмя строками долговых эпизодов; прежние
восемь не менялись.

## Примечание к гейтам (apply 07.12, Windows-машина владельца)

Как и в fix-upload-key-collision/fix-cfapi-events-cursor-precision, полный
`go build ./...`/`go vet`/`go test ./pkg/cfprovider/` без тегов на этой машине падают
пре-существенно (`winfsp/cgofuse`, `go-fuse`); гейты закрыты tagged-прогонами:

- `CGO_ENABLED=0 go build -tags "cfapionly,nosqlite,nogspt,nogateway,nowebdav" ./cmd` — exit 0.
- `go vet -tags "…" ./pkg/cfprovider/...` — чисто.
- `go test -tags "…" ./pkg/cfprovider/ -count=1` — `ok … 3.217s`; по -v: 277 PASS / 0 FAIL
  (+1 SKIP `TestM3GCMetrics` — env-гейт `CLAUDDrive_M3`, пре-существующий).
- Точечные прогоны задач 1.1/3.1/5.1 — PASS: `-run 'TestEventsCursorRecordFields'`,
  `-run 'TestEventsFullWalkMarks|TestEventsWalk'`, `-run 'TestEventsStartup|TestEventsRun'`.
- Grep: `grep -n 'WalkReasonReconcileStale\|WalkReasonWalkPending' pkg/cfprovider/events.go`
  — обе константы (строки 70–71); `grep -n 'scheduleReconcile(' pkg/cfprovider/events_walk.go`
  — определение и единственный вызов из `executeWalk` (строка 449); планирование на старте —
  `armReconcileFromMark` (`events_stream.go`, `handleStarted`).
- gofmt: содержимое изменённых файлов чисто (checkout-wide CRLF — пре-существенно, не
  считать; прецедент — ревью fix-upload-key-collision).
- `openspec validate fix-cfapi-events-reconcile-schedule --strict` — ОШИБОК нет; пять
  ПРЕДУПРЕЖДЕНИЙ пре-существующего класса «Requirement text is very long (>500 characters)»
  на дельтах (ADDED «Отметка полного обхода», ADDED «Незавершённый обход», MODIFIED «Курсор
  на диске», MODIFIED «Состояния канала и строки журнала», MODIFIED «Сверка при старте»).
  Дельты применением не правились — класс зафиксирован (handoff §4.3, прецедент
  fix-cfapi-events-cursor-precision 5.1): устранение требует разбивки требований в дельтах —
  вынесено на решение владельца. Пункт DoD «без предупреждений» недостижим без правки
  propose-дельт.
