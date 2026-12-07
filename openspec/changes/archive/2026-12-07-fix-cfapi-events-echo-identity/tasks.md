# Tasks — fix-cfapi-events-echo-identity

Зависит от: add-cfapi-events-consumer (архивируется после него). С
fix-cfapi-events-cursor-precision и fix-cfapi-events-reconcile-schedule по требованиям не
пересекается. Должен примениться РАНЬШЁ fix-cfapi-events-v02-semantics.

## 1. Эхо в ingest (pkg/cfprovider/ingest.go)

- [x] 1.1 `notifyDeletePath`: после гвард `fsPath == ""` и `"/"` — проверка окна супрессии
      (`selfEventSuppressed(lower(fsPath))`); подавленное уведомление завершается ACK
      `StatusSuccess` без backend-вызова и без изменения индекса (Debug-строка). Проверка
      стоит до `knownPlaceholder`. Файлы: `pkg/cfprovider/ingest.go`.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestEventsFileDeletedEcho|TestEventsDirDeletedEcho|TestNotifyDelete' -count=1`.
- [x] 1.2 Реестр переносов применителя: `markSelfRename(old, new)` /
      `selfRenameSuppressed(old, new)` (ключ `lower(old)\x00lower(new)`, срок —
      `selfEventSuppressWindow`, те же часы, что `markSelfEvent`).
      `notifyRenamePaths`: ветка `if isDir` с двумя проверками окна заменяется на
      `selfRenameSuppressed(oldFsPath, newFsPath)` для файлов и каталогов. Файлы:
      `pkg/cfprovider/ingest.go` (+ поля `selfRenameMu`/`selfRenameUntil` в
      `provider.go`). Проверка:
      `go test ./pkg/cfprovider/ -run 'TestEventsFileRenamedEcho|TestEventsDirMovedEcho|TestEventsUserRename' -count=1`.
- [x] 1.3 Обязательный тест R-A «удаление → журнал пуст, backend-delete не ушёл»:
      `TestEventsFileDeletedEchoSuppressedInIngest` (`events_apply_test.go`) — применитель
      применяет `FILE_DELETED`; эхо `notifyDeletePath` подаётся инъекцией внутри `remover`
      (между удалением файла и записью индекса) и повторно после мутации;
      `backend.deletes == 0`, `j.Ops()` пуст, записи индекса нет.
- [x] 1.4 `TestEventsDirDeletedEchoSuppressedInIngest` — то же для `DIR_DELETED`
      (плюс `backend.rmdirs == 0`).
- [x] 1.5 Обязательный тест R-A «перенос → журнал пуст, backend-rename не ушёл»:
      `TestEventsFileRenamedEchoSuppressedInIngest` — эхо `notifyRenamePaths(..., isDir=false)`
      внутри `renameFn` (до переноса индекса) и после мутации; `backend.renames == 0`,
      `j.Ops()` пуст, индекс на новом пути, задание выгрузки не поставлено.
      Эхо подаётся трижды: до `os.Rename`, после него до переноса индекса (гонка
      доставки) и после полной мутации — все три с успешным ACK_RENAME.
- [x] 1.6 `TestEventsUserRenameAfterApplierRenamePropagated`: применитель перенёс `O→N`;
      `notifyRenamePaths(N→M)` в пределах окна — `backend.renames == 1` (регрессия
      «окно по пути глотает mv пользователя»).
- [x] 1.7 Существующий `TestEventsDirMovedEchoSuppressedInIngest` зелёный без правки
      ожиданий; существующие тесты распространения удаления/переименования
      (`ingest_test.go`) зелёные — вне окна всё по-прежнему уходит в backend.

## 2. Применитель: касание, окно, пара (pkg/cfprovider/events_apply.go)

- [x] 2.1 `applyWatchEvent`: `touchRecord(ev)` до `dispatchWatchEvent`; после
      `verdictApplied` — `rearmSelfEvents(ev)` и повторное `touchRecord`. В
      `applyFileRenamed` и `applyDirMoved` перед `renameFn` — `markSelfRename` для пары
      путей. Файлы: `pkg/cfprovider/events_apply.go`.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestEventsMutationsSuppressSelfEvents|TestEventsSuppressionRearmed' -count=1`.
- [x] 2.2 Тест `TestEventsSuppressionRearmedAfterMutation`: инъекция часов — мутация
      завершается на 9-й секунде окна; на 15-й секунде путь всё ещё подавлен
      (и после 19-й — снято: перевставленное окно [9с; 19с]).
- [x] 2.3 Существующие тесты журнала касаний (`TestWalkTouchLogSkipsTouchedPaths`,
      `TestWalkTouchLogPrefixSkip`, `TestWalkTouchLogOverflowRestartsWalk`) зелёные без
      правки ожиданий.

## 3. Локальная часть сверки в журнале касаний (pkg/cfprovider/walk.go)

- [x] 3.1 `RunLocalScan`: `beginTouchWalk`/`endTouchWalk` и снимок `walkTouchSince` — тот же
      wrap, что `walkCore` (`walk.go:417-423`); `localScanDir`: `walkSkipTouched` перед
      постановкой выгрузки и в очереди удаления (`walk.go:690-694`). Файлы:
      `pkg/cfprovider/walk.go`. В `localScanDir` гейт стоит в начале каждой итерации по
      записям (как в `reconcileDir` — покрывает усыновление, спуск и обе постановки
      выгрузки) и в очереди удаления перед `journalAdd` — placement как у
      `reconcile.go:138`.
- [x] 3.2 Тест `TestLocalScanSkipsTouchedEntries` (`events_walk_test.go`): во время
      `RunLocalScan` применитель прошёл мутацию удаления (касание до мутации) по записи,
      чей файл уже снят, а индекс ещё нет — очередь удаления пуста.
- [x] 3.3 Существующий `TestRunLocalScanQueuesPlainAndOutOfSync` и
      `TestReconcileDeleteQueueReplayedAfterRestart` зелёные без правки ожиданий.

## 4. Identity-first в применителе (pkg/cfprovider/events_apply.go)

- [x] 4.1 `applyFileDeleted` (`:757`) и ветвь `removeDirRecord` `applyDirDeleted` (`:1035`):
      inode события ненулевой и отличен от inode записи индекса — skip, Warn, счётчик
      конфликтов. Файлы: `pkg/cfprovider/events_apply.go`.
- [x] 4.2 `applyFileRenamed` (`:820`) и `applyDirMoved` (`:1130`): по старому пути запись с
      другим inode — как при отсутствии старого (`applyFileCreated` / `applyDirCreated`);
      в ветви `oldExists && newExists` `applyDirMoved` — новое поддерево авторитетно только
      при совпадении inode записи нового пути с inode события, иначе skip, Warn, счётчик.
      Отклонение от эскиза design D5 (задокументировано): в `applyDirMoved` проверка
      «записи по O нет» сужена до `!knownOld && !oldExists` — индекс может легитимно не
      содержать запись по O, когда walk уже построил поддерево N тем же inode (Put
      перезаписывает прежний путь записи): дословный `!knownOld → DIR_CREATED` ломает
      неизменённый сценарий «Новое поддерево уже построено» и тест
      `TestEventsApplyDirMovedNewExistsCleansOld`. Несовпадение inode по O (`knownOld &&
      ev.Inode != oldIno`) → `DIR_CREATED` — как в эскизе.
- [x] 4.3 Тест `TestEventsIdentityMismatchSkips` (`events_apply_test.go`): таблица четырёх
      типов при чужом inode (мутаций нет, счётчик конфликтов +1) и при нулевом inode
      (поведение по пути).
      Проверка: `go test ./pkg/cfprovider/ -run TestEventsIdentityMismatchSkips -count=1`.

## 5. Перенос с занятым именем и in-sync (pkg/cfprovider/events_apply.go)

- [x] 5.1 `applyFileRenamed`: если новое имя занято и цель — чистый own-плейсхолдер
      (in-sync, не pinned, без операций журнала), цель удаляется (файл, затем индекс; busy —
      отложить) и перенос выполняется; прочая занятая цель (plain, foreign, с правками,
      pinned, с журналом) — skip, Warn, счётчик. Файлы: `pkg/cfprovider/events_apply.go`.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestEventsFileRenamed' -count=1`.
      Отклонение от эскиза design D6 (задокументировано): гейты источника (журнал,
      pinned/вне in-sync) выполняются ДО классификации цели — порядок «первой
      сработавшей проверки» из дельты спеки («N занято не-чистой целью, есть операция
      журнала на O, запись по O pinned или вне in-sync — skip» стоит до «N занято чистой
      целью — удалить цель»); позиция из эскиза (замена строк :834-841) удаляла бы чистую
      цель до проверки источника и оставляла её удалённой при skip по источнику.
- [x] 5.2 Тест `TestEventsFileRenamedOverCleanGhost`: цель — чистый плейсхолдер (inode 700)
      → цель удалена, источник перенесён, индекс: inode источника на новом пути, записи 700
      нет. Существующий `TestEventsApplyFileRenamedTargetBusyOrJournaledSkip` остаётся
      зелёным для правленной/pinned/журналированной цели.
      Правка ожидания существующего теста (обоснование): цель `/dst.txt` в
      `TestEventsApplyFileRenamedTargetBusyOrJournaledSkip` была чистой own-целью — по D6
      такая цель теперь удаляется и перенос выполняется (тест проходил через частичную
      мутацию: цель удалена, skip по «остаточной» проверке StateOf). Цель переключена на
      правленную (inSync=false) — «занятая НЕ-чистая цель → skip» проверяется честно,
      ассерты не менялись; чистая цель покрыта `TestEventsFileRenamedOverCleanGhost`.
- [x] 5.3 После успешного `renameFn`: `localPlaceholderState(newLocal, oldIno)` показывает
      own вне in-sync — `store.SetInSync(newLocal)`; ошибка — Warn. Файлы:
      `pkg/cfprovider/events_apply.go`. Примечание: `SetInSync` вызывается через
      `p.istore` (тот же примитив, которым финализация выгрузки помечает запись —
      `finalizeIngest` → `istore.SetInSync`; у интерфейса `placeholderStore` метода
      `SetInSync` нет).
- [x] 5.4 Тест `TestEventsFileRenamedKeepsInSync`: подмена хранилища возвращает «не in-sync»
      после `renameFn` — `SetInSync` вызван ровно один раз по новому пути.

## 6. Повтор удаления журнала (pkg/cfprovider/journal.go)

- [x] 6.1 `executeDeleteOp`: при `op.Ino != 0` — `ibackend.Stat` по пути; запись backend с
      иным inode — операция снимается как исполненная (permanent), устаревшая запись индекса
      удаляется, Warn. Файлы: `pkg/cfprovider/journal.go`.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestJournalDeleteVerifiesInode|TestReconcileDeleteQueue' -count=1`.
- [x] 6.2 Тест `TestJournalDeleteVerifiesInode` (`journal_test.go`): по пути в backend inode
      42, операция несёт 41 — `Delete` не вызван, операция снята, записи 41 в индексе нет;
      совпадающий inode и `Ino == 0` — прежнее поведение.

## 7. Факты Windows и живые находки 11.1 (Windows-хост владельца; результаты — сюда, честно)

- [x] 7.1 Факты уведомлений: (а) приходят ли `NOTIFY_FILE_DELETED`/`NOTIFY_FILE_RENAMED`
      на удаление/перенос плейсхолдера процессом провайдера (`os.Remove`/`os.Rename`);
      (б) для какого класса уведомлений `AnswerRename`/`AnswerDelete` даёт `0x80070057`
      (informational-уведомление или ошибка ключей); (в) одним уведомлением или несколькими
      приходит эхо переноса. Метод: два `clouddrive serve` против stage по схеме 11.1, журнал
      `notify delete|rename ... handled; ACK_... status=` до/после мутации применителя.
      Результат (07.12, 19:09–19:35 МСК, два serve 1.5.0+2026-12-07.95a321fd против
      vector-stage, chroot companies/home-john-doe, оба --debug, подписка live; проба
      probe-echo):
      (а) **эхо мутаций применителя платформой НЕ доставляется — 0 уведомлений.** На
      применённый консумером FILE_DELETED (remover внутри apply) — ни одного `NOTIFY_*`
      колбэка в окне (awk-срез окна 19:11:36–19:11:59: 0); на применённый FILE_RENAMED
      (`os.Rename` внутри apply) — `NOTIFY_RENAME` не приходит, приходят только
      `NOTIFY_FILE_CLOSE_COMPLETION` по затронутым путям (3–5 шт: наблюдены
      «watcher close …: self event suppressed (recreate window)» 19:12:56–57, 19:23:58–
      19:24:01) — все подавлены окном классификатора. D1/D2/D3-механики —
      belt-and-suspenders на этой платформе: живьём работают (подавление видно в логе),
      но эхо-уведомлений для подавления не поступает.
      (б) Успешный пользовательский delete ПОСЛЕ финализации выгрузки: `notify delete
      "…d-echo.txt": handled; ACK_DELETE status=0x0` (19:20:51). `0x80070057` не
      встретился ни разу во всех успешных сценариях (появление класса — перенесено в
      7.3/7.4: не воспроизведено). НОВЫЙ факт: `CfGetPlaceholderInfo: HRESULT
      0x80070178` на переименованном плейсхолдере сразу после mv (record недоступен —
      провайдер классифицирует «uploading as new file», 19:33:54, 19:34:28).
      (в) Эхо переноса не приходит ни одним уведомлением (см. (а)) — сопоставление пары
      (D2) на этой платформе не задействуется; пара-эджкейс из ревью (пользовательский
      mv той же парой в 10с-окно был бы подавлен) остаётся теоретическим для этой
      сборки фильтра.
      **НОВЫЙ ЖИВОЙ ДЕФЕКТ (вне гейтов, класс 11.1-находок): потеря удаления
      незаконченного плейсхолдера.** Удаление плейсхолдера, чья выгрузка ещё не
      финализирована (rm через 0.5–4с после создания; 2/2 воспроизведения: f-echo
      19:11:36, x1/x2 19:22:45), НЕ доставляет `NOTIFY_DELETE` — платформа присылает
      только `NOTIFY_FILE_CLOSE_COMPLETION flags=0x1` (DELETE_PENDING; 19:20:51.69
      видно рядом с успешным случаем), классификатор (record уже без плейсхолдера)
      ставит зомби-задание выгрузки («no placeholder record → plain file → upload» →
      runIngest «cannot find; skipped»); индексная запись остаётся, backend хранит
      файл (гидрация-чтение призрака на консумере возвращает контент), серверное
      FileDeleted не создаётся. Потеря восполняется reconcile: при рестарте
      «reconcile /probe-echo/f-echo.txt: index entry missing on disk; delete queued» →
      «journal delete: executed» (19:14:54) → серверное удаление → консумер применил.
      Гейт восстановления — локальная часть сверки на старте и полный обход
      (24ч-расписание fix-cfapi-events-reconcile-schedule). Исправление (трактовка
      flags=0x1 в classifyNotifyClose как удаления при известной записи) — отдельное
      решение владельца, здесь не проектируется.
- [x] 7.2 In-sync после переноса: STANDARD-состояние записи до и после переноса применителем
      (`clouddrive status <путь>`); повторяется ли «грязное» состояние с правкой 5.3; эхо
      `FILE_WRITTEN` после переноса в outbox отсутствует. Результат: **«грязное» состояние
      НЕ воспроизвелось — правка 5.3 работает живьём.** s-echo.txt создан продюсером
      (uploaded 19:23:55), консумер получил плейсхолдер; продюсерский mv в s-echo-r.txt;
      консумер применил FILE_RENAMED молча (без строк выгрузки в логе — повторной
      выгрузки нет), `clouddrive status` по новому пути: **«placeholder, dehydrated
      (in-sync) (0x00000000)»** (19:24:08). FileWritten-эхо отсутствует: в логе консумера
      нет `ingest /probe-echo/s-echo-r.txt: uploaded` (на линии 02aa0792 02.12 дефект
      воспроизводился 5/5 — rename-apply → грязный плейсхолдер → ре-выгрузка → эхо ×2).
      Outbox напрямую не скрейпился (kubectl port-forward не поднимался) — доказательство
      отсутствия эха через поведение: нет выгрузки → нет повтора → нет эха.
- [x] 7.3 Живой дефект «пространство имён продюсера остаётся на старом имени после
      успешного rename»: воспроизвести (продюсер без флага + потребитель), снять журнал
      `ACK_RENAME` по каждому уведомлению, состояние индекса (`clouddrive status`, `ls`) до и
      после рестарта и обхода; установить причину. Результат: **НЕ ВОСПРОИЗВЕДЕНО.**
      ns-echo.txt создан+выгружен (19:24:45), mv в ns-echo-r.txt (exit 0): `NOTIFY_RENAME`
      провайдеру не доставлен (строк `notify rename … ACK_RENAME` нет вовсе), классификатор
      обработал close-completion нового пути как «placeholder modified → upload» — контент
      ПОЛНОСТЬЮ пере-выгружен под новым именем (`ingest done ns-echo-r.txt bytes=11`).
      Старый серверный путь исчез: консумер показывает только ns-echo-r (FileRenamed
      или FileCreated+FileDeleted-картина — применитель консумера молча сошёлся); продюсер:
      `clouddrive status`: «placeholder, hydrated (in-sync)» на НОВОМ пути (19:25:04).
      После рестарта продюсера + полного обхода (19:26:35→19:27:00+) namespace
      корректен (ns-echo-r.txt; старое имя не воскресло, призраков нет; конечный ls
      probe-echo: ns-echo-r, r-echo2, s-echo-r). Условия 02.12 (дефект «namespace на
      старом имени даже после рестарта+rewalk», линия 02aa0792) не воспроизведены на
      линии 95a321fd; причина их случая не установлена (наблюдения ниже в 7.4 —
      rename теперь идёт через пере-выгрузку, журнал ACK_RENAME не задействуется).
      Механика очистки старого серверного пути при отсутствии NOTIFY_DELETE/ACK_RENAME
      в журнале — не установлена (отдельное наблюдение владельцу: возможно
      фильтр-сторона rename-через-delete+create; серверная семантика сходится).
- [x] 7.4 Живая находка «`mv` плейсхолдера через 0,7 с после записи — тихий сбой, событие не
      приходит»: воспроизвести; определить держателя дескриптора в момент `mv` (провайдер —
      выгрузка/конверсия — или сторонний процесс) и код ошибки `mv`; классифицировать как
      дефект провайдера либо ограничение платформы. Результат: **НЕ ВОСПРОИЗВЕДЕНО — оба
      прогона успешны.** (1) 2МБ-файл, mv через 0.7с после закрытия записи (19:33:52):
      `mv` exit 0; старый путь — зомби-upload «cannot find; skipped» (шум, безвреден),
      новый путь — CfGetPlaceholderInfo 0x80070178 → «uploading as new file» →
      `uploaded 2097152 bytes, in sync` (687мс). (2) 20МБ-файл, mv в середине активной
      выгрузки (19:34:26): exit 0; `uploaded 20971520 bytes` (1.9с). Консумер сошёлся в
      обоих случаях (только новые имена в листинге). Держатель дескриптора не
      потребовался (конфликта не возникло). Тихий отказ bash mv из находки 02.12
      (линия 02aa0792: mv через 0.7с после записи — отказ без события) на линии
      95a321fd (с echo-identity: пара-реестр переносов + перевставка окна) не
      воспроизводится; классификация: не воспроизведено, условия зафиксированы
      (mv после ЗАКРЫТИЯ записи; в их случае mv шёл при живой конверсии/выгрузке —
      точный тайминг их гонки неизвестен, повтор на текущей линии не удался).

## 8. Спека и валидация

- [x] 8.1 Дельта `specs/domain-cfapi-events-consumer/spec.md`: MODIFIED «Применение
      FILE_DELETED», «Применение FILE_RENAMED», «Применение DIR_DELETED», «Применение
      DIR_MOVED», «Инварианты применителя» — существующие заголовки сценариев дословно,
      добавлены сценарии идентичности, чистой цели, in-sync, эха и окна.
- [x] 8.2 Дельта `specs/domain-cfapi-provider/spec.md`: MODIFIED «Распространение удалений,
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

## Отчёт apply (кодовые задачи 1.1–6.2, 8.1–8.2; 07.12)

Изменённые файлы: `pkg/cfprovider/provider.go` (поля selfRenameMu/selfRenameUntil +
инициализация), `pkg/cfprovider/ingest.go` (D1: гвард окна в notifyDeletePath; D2:
selfRenameKey/markSelfRename/selfRenameSuppressed + замена ветки `if isDir` на проверку
пары в notifyRenamePaths), `pkg/cfprovider/events_apply.go` (D3: touchRecord до dispatch +
rearmSelfEvents, markSelfRename в applyFileRenamed/applyDirMoved; D5: identity-first в
applyFileDeleted/removeDirRecord/applyFileRenamed/applyDirMoved; D6: чистая цель-призрак;
D7: SetInSync после renameFn), `pkg/cfprovider/walk.go` (D4: wrap журнала касаний в
RunLocalScan + walkSkipTouched в localScanDir), `pkg/cfprovider/journal.go` (D8: Stat
сверяет inode в executeDeleteOp); тесты `events_apply_test.go` (10 новых тестов/фикстур
newEchoEvents, echoRemover, modelRemovingRemover), `events_walk_test.go`
(TestLocalScanSkipsTouchedEntries, hookLocalLister), `journal_test.go`
(TestJournalDeleteVerifiesInode); правка цели в
`TestEventsApplyFileRenamedTargetBusyOrJournaledSkip` (обоснование — задача 5.2 выше).

Гейты (дословно):
- `CGO_ENABLED=0 go build -tags "cfapionly,nosqlite,nogspt,nogateway,nowebdav" ./cmd` — exit 0.
- `CGO_ENABLED=0 go vet -tags "cfapionly,nosqlite,nogspt,nogateway,nowebdav" ./pkg/cfprovider/...` — чисто.
- Полный сьют `go test -tags "…" ./pkg/cfprovider/ -count=1` — 287 PASS / 0 FAIL
  (277 до change + 10 новых тестов); флейка t.TempDir на этом прогоне не было.
- `go test -tags "…" ./pkg/meta/` — FAIL «Invalid meta driver: sqlite3» —
  ПРЕ-СУЩЕСТВУЮЩЕЕ: воспроизводится на чистой базе 6d57612a (тег nosqlite), вне гейтов
  change (DoD — pkg/cfprovider), не регрессия.
- gofmt по содержимому (checkout CRLF не считать) — все 8 изменённых файлов чисты.
- `openspec validate fix-cfapi-events-echo-identity --strict` — 0 ошибок; 6 WARNING
  «Requirement text is very long (>500 characters)» на дельтах этого change
  (events-consumer: FILE_DELETED, FILE_RENAMED, DIR_MOVED, Инварианты применителя;
  provider: «Распространение удалений…», «Согласование обхода…»). ЭСКАЛАЦИЯ владельцу:
  тот же пре-существующий класс >500-символьных propose-дельт, что и в
  add-cfapi-events-consumer/fix-events-bridge-reader-live-tail (handoff §4.3); дельты
  финальные — не чинились.

Grep DoD (факт):
- `grep -n 'selfEventSuppressed' pkg/cfprovider/ingest.go` — вызовы в handleLocalRemoved
  (:357), classifyNotifyClose (:953), notifyDeletePath (:743).
- `grep -n 'selfRenameSuppressed' pkg/cfprovider/ingest.go` — вызов в notifyRenamePaths
  (:1083).
- `if isDir` в notifyRenamePaths: остался один — чистка префикса индекса в ENOENT-ветке
  (DeletePrefix); ветки `if isDir` с проверкой окна нет.

Отклонения от design (с обоснованием):
1. 4.2/applyDirMoved: `!knownOld && !oldExists` вместо дословного `!knownOld` —
   «Новое поддерево уже построено» (неизменённый сценарий дельты и тест
   TestEventsApplyDirMovedNewExistsCleansOld) легитимно не имеет записи индекса по O;
   несовпадение inode по O при известной записи — как в эскизе.
2. 5.1/applyFileRenamed: гейты источника (журнал, pinned/вне in-sync) перенесены ДО
   классификации занятой цели — порядок «первой сработавшей проверки» из дельты спеки;
   иначе чистая цель удалялась бы до skip по источнику (частичная мутация).
3. 5.3: SetInSync через p.istore — у placeholderStore метода нет; istore — тот же
   примитив финализации выгрузки (finalizeIngest), как и оговорено в design D7.

Правки ожиданий существующих тестов: ровно одна —
TestEventsApplyFileRenamedTargetBusyOrJournaledSkip, цель /dst.txt: inSync true→false
(обоснование в 5.2); ассерты не менялись. Прочие существующие тесты зелёные без правок.

Задачи 7.1–7.4 (живые Windows-диагностики против stage) — НЕ исполнялись этим apply,
исполняет основная сессия на живом стенде.
