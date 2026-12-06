# Tasks — fix-cfapi-events-echo-identity

Зависит от: add-cfapi-events-consumer (архивируется после него). С
fix-cfapi-events-cursor-precision и fix-cfapi-events-reconcile-schedule по требованиям не
пересекается. Должен примениться РАНЬШЁ fix-cfapi-events-v02-semantics.

## 1. Эхо в ingest (pkg/cfprovider/ingest.go)

- [ ] 1.1 `notifyDeletePath`: после гвард `fsPath == ""` и `"/"` — проверка окна супрессии
      (`selfEventSuppressed(lower(fsPath))`); подавленное уведомление завершается ACK
      `StatusSuccess` без backend-вызова и без изменения индекса (Debug-строка). Проверка
      стоит до `knownPlaceholder`. Файлы: `pkg/cfprovider/ingest.go`.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestEventsFileDeletedEcho|TestEventsDirDeletedEcho|TestNotifyDelete' -count=1`.
- [ ] 1.2 Реестр переносов применителя: `markSelfRename(old, new)` /
      `selfRenameSuppressed(old, new)` (ключ `lower(old)\x00lower(new)`, срок —
      `selfEventSuppressWindow`, те же часы, что у `markSelfEvent`).
      `notifyRenamePaths`: ветка `if isDir` с двумя проверками окна заменяется на
      `selfRenameSuppressed(oldFsPath, newFsPath)` для файлов и каталогов. Файлы:
      `pkg/cfprovider/ingest.go`. Проверка:
      `go test ./pkg/cfprovider/ -run 'TestEventsFileRenamedEcho|TestEventsDirMovedEcho|TestEventsUserRename' -count=1`.
- [ ] 1.3 Обязательный тест R-A «удаление → журнал пуст, backend-delete не ушёл»:
      `TestEventsFileDeletedEchoSuppressedInIngest` (`events_apply_test.go`) — применитель
      применяет `FILE_DELETED`; эхо `notifyDeletePath` подаётся инъекцией внутри `remover`
      (между удалением файла и записью индекса) и повторно после мутации;
      `backend.deletes == 0`, `j.Ops()` пуст, записи индекса нет.
- [ ] 1.4 `TestEventsDirDeletedEchoSuppressedInIngest` — то же для `DIR_DELETED`.
- [ ] 1.5 Обязательный тест R-A «перенос → журнал пуст, backend-rename не ушёл»:
      `TestEventsFileRenamedEchoSuppressedInIngest` — эхо `notifyRenamePaths(..., isDir=false)`
      внутри `renameFn` (до переноса индекса) и после мутации; `backend.renames == 0`,
      `j.Ops()` пуст, индекс на новом пути, задание выгрузки не поставлено.
- [ ] 1.6 `TestEventsUserRenameAfterApplierRenamePropagated`: применитель перенёс `O→N`;
      `notifyRenamePaths(N→M)` в пределах окна — `backend.renames == 1` (регрессия
      «окно по пути глотает mv пользователя»).
- [ ] 1.7 Существующий `TestEventsDirMovedEchoSuppressedInIngest` зелёный без правки
      ожиданий; существующие тесты распространения удаления/переименования
      (`ingest_test.go`) зелёные — вне окна всё по-прежнему уходит в backend.

## 2. Применитель: касание, окно, пара (pkg/cfprovider/events_apply.go)

- [ ] 2.1 `applyWatchEvent`: `touchRecord(ev)` до `dispatchWatchEvent`; после
      `verdictApplied` — `rearmSelfEvents(ev)` и повторное `touchRecord`. В
      `applyFileRenamed` и `applyDirMoved` перед `renameFn` — `markSelfRename` для пары
      путей. Файлы: `pkg/cfprovider/events_apply.go`.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestEventsMutationsSuppressSelfEvents|TestEventsSuppressionRearmed' -count=1`.
- [ ] 2.2 Тест `TestEventsSuppressionRearmedAfterMutation`: инъекция часов — мутация
      завершается на 9-й секунде окна; на 15-й секунде путь всё ещё подавлен.
- [ ] 2.3 Существующие тесты журнала касаний (`TestWalkTouchLogSkipsTouchedPaths`,
      `TestWalkTouchLogPrefixSkip`, `TestWalkTouchLogOverflowRestartsWalk`) зелёные без
      правки ожиданий.

## 3. Локальная часть сверки в журнале касаний (pkg/cfprovider/walk.go)

- [ ] 3.1 `RunLocalScan`: `beginTouchWalk`/`endTouchWalk` и снимок `walkTouchSince` — тот же
      wrap, что `walkCore` (`walk.go:417-423`); `localScanDir`: `walkSkipTouched` перед
      постановкой выгрузки и в очереди удаления (`walk.go:690-694`). Файлы:
      `pkg/cfprovider/walk.go`.
- [ ] 3.2 Тест `TestLocalScanSkipsTouchedEntries` (`events_walk_test.go`): во время
      `RunLocalScan` применитель прошёл мутацию удаления (касание до мутации) по записи,
      чей файл уже снят, а индекс ещё нет — очередь удаления пуста.
- [ ] 3.3 Существующий `TestRunLocalScanQueuesPlainAndOutOfSync` и
      `TestReconcileDeleteQueueReplayedAfterRestart` зелёные без правки ожиданий.

## 4. Identity-first в применителе (pkg/cfprovider/events_apply.go)

- [ ] 4.1 `applyFileDeleted` (`:757`) и ветвь `removeDirRecord` `applyDirDeleted` (`:1035`):
      inode события ненулевой и отличен от inode записи индекса — skip, Warn, счётчик
      конфликтов. Файлы: `pkg/cfprovider/events_apply.go`.
- [ ] 4.2 `applyFileRenamed` (`:820`) и `applyDirMoved` (`:1130`): по старому пути запись с
      другим inode — как при отсутствии старого (`applyFileCreated` / `applyDirCreated`);
      в ветви `oldExists && newExists` `applyDirMoved` — новое поддерево авторитетно только
      при совпадении inode записи нового пути с inode события, иначе skip, Warn, счётчик.
- [ ] 4.3 Тест `TestEventsIdentityMismatchSkips` (`events_apply_test.go`): таблица четырёх
      типов при чужом inode (мутаций нет, счётчик конфликтов +1) и при нулевом inode
      (поведение по пути).
      Проверка: `go test ./pkg/cfprovider/ -run TestEventsIdentityMismatchSkips -count=1`.

## 5. Перенос с занятым именем и in-sync (pkg/cfprovider/events_apply.go)

- [ ] 5.1 `applyFileRenamed`: если новое имя занято и цель — чистый own-плейсхолдер
      (in-sync, не pinned, без операций журнала), цель удаляется (файл, затем индекс; busy —
      отложить) и перенос выполняется; прочая занятая цель (plain, foreign, с правками,
      pinned, с журналом) — skip, Warn, счётчик. Файлы: `pkg/cfprovider/events_apply.go`.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestEventsFileRenamed' -count=1`.
- [ ] 5.2 Тест `TestEventsFileRenamedOverCleanGhost`: цель — чистый плейсхолдер (inode 700)
      → цель удалена, источник перенесён, индекс: inode источника на новом пути, записи 700
      нет. Существующий `TestEventsApplyFileRenamedTargetBusyOrJournaledSkip` остаётся
      зелёным для правленной/pinned/журналированной цели.
- [ ] 5.3 После успешного `renameFn`: `localPlaceholderState(newLocal, oldIno)` показывает
      own вне in-sync — `store.SetInSync(newLocal)`; ошибка — Warn. Файлы:
      `pkg/cfprovider/events_apply.go`.
- [ ] 5.4 Тест `TestEventsFileRenamedKeepsInSync`: подмена хранилища возвращает «не in-sync»
      после `renameFn` — `SetInSync` вызван ровно один раз по новому пути.

## 6. Повтор удаления журнала (pkg/cfprovider/journal.go)

- [ ] 6.1 `executeDeleteOp`: при `op.Ino != 0` — `ibackend.Stat` по пути; запись backend с
      иным inode — операция снимается как исполненная (permanent), устаревшая запись индекса
      удаляется, Warn. Файлы: `pkg/cfprovider/journal.go`.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestJournalDeleteVerifiesInode|TestReconcileDeleteQueue' -count=1`.
- [ ] 6.2 Тест `TestJournalDeleteVerifiesInode` (`journal_test.go`): по пути в backend inode
      42, операция несёт 41 — `Delete` не вызван, операция снята, записи 41 в индексе нет;
      совпадающий inode и `Ino == 0` — прежнее поведение.

## 7. Факты Windows и живые находки 11.1 (Windows-хост владельца; результаты — сюда, честно)

- [ ] 7.1 Факты уведомлений: (а) приходят ли `NOTIFY_FILE_DELETED`/`NOTIFY_FILE_RENAMED`
      на удаление/перенос плейсхолдера процессом провайдера (`os.Remove`/`os.Rename`);
      (б) для какого класса уведомлений `AnswerRename`/`AnswerDelete` даёт `0x80070057`
      (informational-уведомление или ошибка ключей); (в) одним уведомлением или несколькими
      приходит эхо переноса. Метод: два `clouddrive serve` против stage по схеме 11.1, журнал
      `notify delete|rename ... handled; ACK_... status=` до/после мутации применителя.
      Результат: ______.
- [ ] 7.2 In-sync после переноса: STANDARD-состояние записи до и после переноса применителем
      (`clouddrive status <путь>`); повторяется ли «грязное» состояние с правкой 5.3; эхо
      `FILE_WRITTEN` после переноса в outbox отсутствует. Результат: ______.
- [ ] 7.3 Живой дефект «пространство имён продюсера остаётся на старом имени после
      успешного rename»: воспроизвести (продюсер без флага + потребитель), снять журнал
      `ACK_RENAME` по каждому уведомлению, состояние индекса (`clouddrive status`, `ls`) до и
      после рестарта и обхода; установить причину. Результат: ______. Исправление — отдельное
      решение владельца (не проектируется здесь).
- [ ] 7.4 Живая находка «`mv` плейсхолдера через 0,7 с после записи — тихий сбой, событие не
      приходит»: воспроизвести; определить держателя дескриптора в момент `mv` (провайдер —
      выгрузка/конверсия — или сторонний процесс) и код ошибки `mv`; классифицировать как
      дефект провайдера либо ограничение платформы. Результат: ______. Исправление —
      отдельное решение владельца.

## 8. Спека и валидация

- [ ] 8.1 Дельта `specs/domain-cfapi-events-consumer/spec.md`: MODIFIED «Применение
      FILE_DELETED», «Применение FILE_RENAMED», «Применение DIR_DELETED», «Применение
      DIR_MOVED», «Инварианты применителя» — существующие заголовки сценариев дословно,
      добавлены сценарии идентичности, чистой цели, in-sync, эха и окна.
- [ ] 8.2 Дельта `specs/domain-cfapi-provider/spec.md`: MODIFIED «Распространение удалений,
      переименований и создания каталогов» (5 заголовков дословно, добавлены 4 сценария эха),
      MODIFIED «Согласование обхода с применителем» (3 заголовка дословно, добавлены 2),
      ADDED «Идентичность при повторе удаления». Verified-by на тесты 1.3–1.6, 2.2, 3.2,
      4.3, 5.2, 5.4, 6.2.
      Проверка: `openspec validate fix-cfapi-events-echo-identity --strict`.

## Definition of Done

- `go build ./...` зелёный; сборка выпускным рецептом
  `CGO_ENABLED=0 go build -tags "cfapionly,nosqlite,nogspt,nogateway,nowebdav" ./cmd` — exit 0.
- `go vet ./pkg/cfprovider/...` (те же теги) чисто.
- `go test ./pkg/cfprovider/... -count=1` зелёный; правки ожиданий существующих тестов
  объяснены в этом файле.
- Обязательные тесты R-A 1.3, 1.4, 1.5 существуют и зелёные.
- Grep: `grep -n 'selfEventSuppressed' pkg/cfprovider/ingest.go` — вызовы есть в
  `notifyDeletePath`, `classifyNotifyClose`, `handleLocalRemoved`;
  `grep -n 'selfRenameSuppressed' pkg/cfprovider/ingest.go` — вызов в `notifyRenamePaths`;
  в `notifyRenamePaths` нет ветки `if isDir` с проверкой окна.
- Задачи 7.1–7.4 выполнены на Windows-хосте, результаты записаны (факт или «не
  воспроизведено» с условиями).
- `openspec validate fix-cfapi-events-echo-identity --strict` — без ошибок и предупреждений.
