# Tasks — fix-cfapi-events-reconcile-schedule

Зависит от: add-cfapi-events-consumer (архивируется после него). С
fix-cfapi-events-cursor-precision не пересекается по требованиям, порядок свободный.
Должен примениться РАНЬШЁ fix-cfapi-events-v02-semantics (зависимость 1↔2, см. proposal).

## 1. Запись events.cursor: отметка и признак (pkg/cfprovider/events_cursor.go)

- [ ] 1.1 Поля записи `last_full_walk_at` (RFC3339 UTC, `omitempty`) и `walk_pending`
      (`omitempty`); поля структуры `fullWalkAt`, `walkPending`; `Load` разбирает отметку
      (`time.Parse(time.RFC3339)`), ошибка разбора — поле отсутствует, курсор записи действует;
      `saveLocked` маршалит оба поля в каждой записи (троттлинг и `Reset` их не теряют).
      Файлы: `pkg/cfprovider/events_cursor.go`. Проверка:
      `go test ./pkg/cfprovider/ -run 'TestEventsCursor' -count=1`.
- [ ] 1.2 `MarkFullWalkStarted()` (признак `true`, принудительная запись применённой либо
      сохранённой позиции) и `MarkFullWalkDone(at)` (отметка `at`, признак `false`,
      принудительная запись); читатели `FullWalkAt()`, `WalkPending()`.
      Файлы: `pkg/cfprovider/events_cursor.go`.
- [ ] 1.3 Тест `TestEventsCursorRecordFields` (`events_cursor_test.go`): запись без полей
      читается как «обход не завершался, не начинался»; запись с неразбираемой отметкой —
      курсор читается, отметка отсутствует; после `MarkFullWalkStarted` файл содержит
      `"walk_pending":true`; после `MarkFullWalkDone` — `"walk_pending":false` (поле
      отсутствует) и `"last_full_walk_at"`; троттлинг-запись после отметки сохраняет её.

## 2. Причины обхода и состояния (pkg/cfprovider/events.go)

- [ ] 2.1 Константы `WalkReasonReconcileStale = "reconcile-stale"`,
      `WalkReasonWalkPending = "walk-pending"`. Причины `syncing` в строках канала —
      дополнить комментариями `setState`/design D7. Файлы: `pkg/cfprovider/events.go`.
      Проверка: `go build ./pkg/cfprovider/...`.

## 3. executeWalk: отметка на старте и по завершении (pkg/cfprovider/events_walk.go)

- [ ] 3.1 В `executeWalk` для `NeedFullWalk`: перед вызовом хука —
      `cursor.MarkFullWalkStarted()`; после успешного хука — `cursor.MarkFullWalkDone(now)`;
      в `switch reason` перевода `syncing→live` добавить `WalkReasonReconcileStale` и
      `WalkReasonWalkPending`. Отказ/отмена хука признак не снимает. Ошибки записи — Warn,
      работа продолжается. Файлы: `pkg/cfprovider/events_walk.go`.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestEventsFullWalkMarks|TestEventsWalk' -count=1`.
- [ ] 3.2 Тест `TestEventsFullWalkMarksPendingAndDone` (`events_walk_test.go`): старт
      полного обхода → `WalkPending() == true`; успешное завершение → `false`,
      `FullWalkAt()` равен часам подписчика; отменённый обход (ctx) оставляет признак.

## 4. Планирование от отметки (pkg/cfprovider/events_walk.go)

- [ ] 4.1 `scheduleReconcileAt(ctx, base)`; `scheduleReconcile` — частный случай
      (`base = now`); `armReconcileFromMark(ctx)` — `base = cursor.FullWalkAt()`; строка
      журнала `[events] reconcile scheduled_at=<RFC3339 UTC>`. Файлы:
      `pkg/cfprovider/events_walk.go`.
- [ ] 4.2 Тест `TestEventsStartupFreshMarkArmsReconcileFromMark` (`events_stream_test.go`):
      курсор принят, отметка 2 часа назад → состояние `live` (`cursor-accepted`), `RunWalk` не
      вызван, `RunLocalScan` вызван один раз, отложен обход `scheduled-24h` на момент
      «отметка + 24 ч + джиттер», строка `reconcile scheduled_at=` записана.

## 5. Стартовый вердикт (pkg/cfprovider/events_stream.go)

- [ ] 5.1 `startupWalkOwed()` (приоритет `walk-pending` над `reconcile-stale`) и ветка в
      `handleStarted`: при долге — `syncing(<причина>)` и `requestWalk(NeedFullWalk, <причина>)`
      вместо немедленного `live`; без долга — `armReconcileFromMark` на первом вердикте.
      Причина первого вердикта запоминается в `eventsWalkState.startupReason` до успешного
      завершения обхода. Файлы: `pkg/cfprovider/events_stream.go`,
      `pkg/cfprovider/events_walk.go`.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestEventsStartup|TestEventsRun' -count=1`.
- [ ] 5.2 Тест `TestEventsStartupStaleMarkRunsFullWalk` (`events_stream_test.go`): курсор
      принят, отметки нет → `syncing(reconcile-stale)` → хук `NeedFullWalk`/`reconcile-stale`
      → `live(walk-done)`; `RunLocalScan` не вызван; события, пришедшие во время обхода,
      применены.
- [ ] 5.3 Тест `TestEventsStartupStaleMarkOlderThanInterval`: отметка 25 часов назад — тот
      же исход, что 5.2.
- [ ] 5.4 Тест `TestEventsWalkPendingRepeatsWalkOnRestart` (`events_stream_test.go`): файл с
      курсором C и `walk_pending: true` → `OpenWatchEvents` вызван с `cursor = C`, состояние
      `syncing(walk-pending)`, `RunWalk` один раз, затем `live(walk-done)`; в файле
      `walk_pending: false` и свежая отметка.
- [ ] 5.5 Тест `TestEventsStartupWalkFailureRetriedOnNextWatchStarted`: хук вернул ошибку →
      состояние остаётся `syncing`, `live` не установлен; следующий `WatchStarted` повторяет
      обход с той же парой state+reason.
- [ ] 5.6 Существующий `TestEventsRunLiveSkipsHubWalk`: в фикстуру добавлена свежая отметка
      (`last_full_walk_at` = сейчас − 1 час) — смысл теста сохранён («свежая отметка: листинг
      hub не запрашивается»). Изменение фиксируется здесь: фикстура была «курсор без
      отметки», теперь без отметки старт проходит полный обход (спека «Отметка полного
      обхода»).
- [ ] 5.7 `TestEventsStateMachineTransitions` дополнить парами `syncing/reconcile-stale`,
      `syncing/walk-pending`; `TestEventsLogLinesHaveNoFatalAndNoPaths` — прогнать.

## 6. Спека и валидация

- [ ] 6.1 Дельта `specs/domain-cfapi-events-consumer/spec.md`: MODIFIED «Курсор на диске»
      (сценарии «Атомарная запись», «Троттлинг», «Повтор после рестарта», «Битый файл» —
      заголовки дословно, добавлен «Обратная совместимость полей»); MODIFIED «Состояния канала
      и строки журнала» (сценарии «Переходы по таблице», «Деградация не роняет процесс», «Нет
      слова FATAL и нет путей» — дословно, добавлен «Старт с долгом обхода»); ADDED «Отметка
      полного обхода»; ADDED «Незавершённый обход». Verified-by на тесты 1.3, 3.2, 4.2, 5.2–5.5.
- [ ] 6.2 Дельта `specs/domain-cfapi-provider/spec.md`: MODIFIED «Сверка при старте» — девять
      заголовков сценариев дословно, абзац выбора режима дополнен отметкой и признаком,
      добавлен сценарий «Старт с подтверждённым курсором и устаревшей отметкой».
      Проверка: `openspec validate fix-cfapi-events-reconcile-schedule --strict`.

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
