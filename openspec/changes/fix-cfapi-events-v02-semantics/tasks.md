# Tasks — fix-cfapi-events-v02-semantics

Зависит от: add-cfapi-events-consumer, fix-cfapi-events-reconcile-schedule,
fix-cfapi-events-echo-identity (архивируется после них; дельты написаны поверх их текстов).

**ГЕЙТЫ СНЯТЫ решениями владельца 07.12 (0.1–0.3 ниже отмечены) — apply разрешён после
применения зависимостей (add-cfapi-events-consumer заархивирован, reconcile-schedule и
echo-identity применены). Дефолт `--events-subscription` = true не меняется.**

## 0. Гейты владельца

- [x] 0.1 G1 «судьба v0.2»: **Решение владельца 07.12 — follow-up** (этот change поверх
      архивированного add-cfapi-events-consumer); B0 v0.3 не делается.
- [x] 0.2 G2 Q6 (блокер группы 6): **Решение владельца 07.12 — снят, риск принят дословно**:
      «если клиенту сузили права, то мы удаляем файлы у пользователя, даже запиненые. Да —
      клиент массово сотрёт локальные копии (в т.ч. офлайн-копии pinned-файлов)». Механизм
      отличения «записи нет» от «скрыта фильтром прав» не нужен; удаление призраков по
      листингу применяется с pinned.
- [x] 0.3 Ответы на открытые вопросы design.md (1–6) получены — все четыре трактовки
      подтверждены как предложены (см. design.md «Решённые вопросы владельца 07.12»).

## 1. Конфликтные копии (pkg/cfprovider/events_conflict.go — новый файл)

- [x] 1.1 `conflictName(name, mtime, taken)`: `<имя без расширения> (conflict
      YYYY-MM-DD HH-MM)[ (N)]<расширение>`, локальная зона, N — первый свободный номер.
      Тесты `TestConflictName`, `TestConflictNameCollision`.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestConflictName' -count=1`.
      Выполнено (первая часть apply): `pkg/cfprovider/events_conflict.go` — только
      `conflictName` + `splitNameExt` (ведущая точка «.gitignore» — расширения нет);
      `pkg/cfprovider/events_conflict_test.go` — `TestConflictName` (формат, без
      расширения, dotfile, две точки), `TestConflictNameLocalZone` (локальная зона mtime),
      `TestConflictNameCollision` (« (2)», « (3)») — зелёные. Файл создан БЕЗ
      `makeConflictCopy` — вторая часть apply (после спайков).
- [ ] 1.2 `makeConflictCopy`: `markSelfEvent` на исходный путь, `markSelfRename` на пару
      (исходный, копия), `renameFn`, затем `store.Revert` (новый метод `placeholderStore`
      поверх `cfapi.RevertPlaceholderByPath`); при отказе revert — возврат rename'ом и
      резервное копирование содержимого обычной записью файла (`copyAsPlainFile`); отказ
      обоих способов — копия не создана, вызывающий делает skip. Файлы:
      `pkg/cfprovider/events_conflict.go`, `pkg/cfprovider/placeholders.go` (интерфейс).
      Проверка: `go build ./pkg/cfprovider/...`.
      Вторая часть apply, после спайков (5.1).
- [ ] 1.3 Тест `TestEventsApplyConflictCopyFailureKeepsLocal`: обе попытки копии
      подменены на отказ → событие skip + Warn + счётчик, правленная запись не тронута.
      Вторая часть apply, после спайков (зависит от 1.2).

## 2. Применение FILE_WRITTEN (pkg/cfprovider/events_apply.go)

- [ ] 2.1 Новый порядок проверок: конфликт по identity → журнал → stat (нет → как
      FILE_CREATED) → версии равны → без действий → правленная запись → конфликтная копия и
      создание записи версии события → иначе обновление; для pinned — обновление и
      `store.Hydrate`; счётчик `pinned` — обновлённые pinned-записи.
      Файлы: `pkg/cfprovider/events_apply.go`.
      Вторая часть apply, после спайков (5.2); существующие pinned/outOfSync skip-ветки
      `applyFileWritten` в первой части не тронуты (порядок сравнения версий ДО ветки
      правок — пояснение design.md D1 — тоже вторая часть).
- [ ] 2.2 Тесты: `TestEventsApplyFileWrittenPinnedUpdatesAndHydrates`,
      `TestEventsApplyFileWrittenDirtyConflictCopy`,
      `TestEventsApplyFileWrittenOwnUploadEchoNoConflict`. Существующий
      `TestEventsApplyFileWrittenPinnedSkip` (ожидание skip) заменяется тестом
      `…PinnedUpdatesAndHydrates`; отдельного теста правленной записи для `FILE_WRITTEN` в
      Verified-by базовой спеки нет — добавляется `…DirtyConflictCopy`.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestEventsApplyFileWritten' -count=1`.
      Вторая часть apply, после спайков; `TestEventsApplyFileWrittenPinnedSkip` в первой
      части остаётся зелёным (ветки не менялись).

## 3. Применение FILE_CREATED, FILE_DELETED, DIR_DELETED (pkg/cfprovider/events_apply.go)

- [ ] 3.1 `applyFileCreated`: замена чистого старого (in-sync, pinned или нет); старый с
      правками → конфликтная копия, затем замена; отказ копии → конфликт без мутаций.
      Тест: `TestEventsApplyFileCreatedDirtyOldConflictCopy` (заменяет существующий
      `TestEventsApplyFileCreatedDirtyOldConflict` с ожиданием skip).
      Вторая часть apply, после спайков (требует `makeConflictCopy` 1.2).
- [x] 3.2 `applyFileDeleted`: pinned не защищает — чистый pinned удаляется; правленный —
      skip (без изменений). Тест `TestEventsApplyFileDeletedPinnedRemoves`.
      Выполнено: из `applyFileDeleted` снята pinned-ветка (`cntPinned` там больше не
      инкрементируется); правленная (вне in-sync) — skip с `cntOutOfSync` (без изменений).
      `TestEventsApplyFileDeletedPinnedRemoves` — зелёный (файл и запись индекса удалены,
      супрессия на пути).
- [x] 3.3 `removeDirRecord`: pinned каталог удаляется, если пуст. Тест
      `TestEventsApplyDirDeletedPinnedRemoves`.
      Выполнено: из `removeDirRecord` снята pinned-ветка;
      `TestEventsApplyDirDeletedPinnedRemoves` — зелёный (пустой pinned каталог и запись
      индекса удалены).
      Проверка: `go test ./pkg/cfprovider/ -run 'TestEventsApplyFileCreated|TestEventsApplyFileDeleted|TestEventsApplyDirDeleted' -count=1` — зелёная.

## 4. Применение FILE_RENAMED, DIR_MOVED (pkg/cfprovider/events_apply.go)

- [ ] 4.1 `applyFileRenamed`: источник pinned (чистый) переносится; источник с правками —
      skip (остаётся на старом пути); цель own с правками — конфликтная копия цели, затем
      перенос; чистая цель (pinned или нет) удаляется — как в
      fix-cfapi-events-echo-identity. Тесты: `TestEventsApplyFileRenamedPinnedSourceMoves`,
      `TestEventsApplyFileRenamedDirtyTargetConflictCopy`,
      `TestEventsApplyFileRenamedDirtySourceStays`.
      ЧАСТИЧНО (первая часть apply): pinned-skip источника снят (чистый pinned источник
      переносится; правленый — skip + Warn + `cntOutOfSync`, остаётся на старом пути);
      `TestEventsApplyFileRenamedPinnedSourceMoves` (pin сохранён при переносе),
      `TestEventsApplyFileRenamedDirtySourceStays` — зелёные. Ветвь правленой цели
      (конфликтная копия → `TestEventsApplyFileRenamedDirtyTargetConflictCopy`) и снятие
      pinned из гейта чистой цели — вторая часть apply, после спайков (требует
      `makeConflictCopy` 1.2); ветвь чистой цели echo-identity (D6) не тронута.
- [x] 4.2 `applyDirMoved`: в ветви «новое поддерево уже построено» убрать `hasPinnedUnder`
      из гейта (pinned внутри старого поддерева не препятствует удалению). Тест
      `TestEventsApplyDirMovedPinnedOldSubtreeRemoved`.
      Выполнено: гейт ветви — только `journalHoldsUnder(oldRel)`; `hasPinnedUnder` удалена
      (звонков не осталось); `TestEventsApplyDirMovedPinnedOldSubtreeRemoved` — зелёный
      (поддерево с pinned ребёнком удалено, N не изменён).
      Проверка: `go test ./pkg/cfprovider/ -run 'TestEventsApplyFileRenamed|TestEventsApplyDirMoved' -count=1` — зелёная.

## 5. Спайки Windows (до реализации 2.1; Windows-хост владельца)

- [x] 5.1 Revert из процесса serve: `cfapi.RevertPlaceholderByPath` на гидратированном
      правленном плейсхолдере при живом провайдере — результат, код ошибки при отказе,
      состояние после (STANDARD: не плейсхолдер). Результат (07.12 19:39–19:41 МСК, стенд
      95a321fd, продюсер live): **из ПОСТОРОННЕГО процесса revert ОТКЛОНЯЕТСЯ фильтром —
      HRESULT 0x8007018B («Access to the cloud file is denied»), 3/3** (in-sync hydrated,
      dirty hydrated сразу после append в окне дебаунса, повтор) — ручка открывается
      (GENERIC_READ|GENERIC_WRITE, openRevertHandle), отказ даёт сам CfRevertPlaceholder.
      Это согласуется с живым фактом репробы U-C4 (28.11, cleanup.go): revert —
      provider-mediated операция, на мёртвом провайдере фильтр отвечает 0x80070194
      («The cloud file provider exited unexpectedly» — декодировано 07.12). Из ПРОЦЕССА
      ПРОВАЙДЕРА напрямую не проверено (требует применённого 1.2 — вызов живёт в
      применителе serve-процесса; второй процесс на зарегистрированный корень не
      становится провайдером — single-instance mutex); финальное подтверждение —
      этап-3 круг (конфликтная копия на живом применителе). Дизайн НЕ меняется:
      makeConflictCopy зовёт Revert из serve-процесса (разрешённый субъект для
      provider-restricted CF-API — Update/Delete из serve работают живьём, ACK 0x0
      07.12); резерв-путь (copyAsPlainFile) в 1.2 сохраняется как защита.
      Спайк-пробник (jfs-tmp/v3-echo-stand/spike-probe, replace на форк, тег nogspt) —
      временный, удалён после записи результатов.
- [x] 5.2 Pinned-обновление: `CfUpdatePlaceholder` с `VERIFY_IN_SYNC|DEHYDRATE` на
      pinned-плейсхолдере и `CfHydratePlaceholder` из процесса serve (новая связка в
      `pkg/cfapi`): допустимость, результат, данные после гидрации (STANDARD: pinned,
      in-sync, гидратирован). Результат (07.12 19:41–19:44 МСК, консумер live):
      (1) **`Update(VIS|DEHYDRATE)` на PINNED-записи ОТКЛОНЁН платформой — HRESULT
      0x80070188 = «The operation cannot be performed on pinned cloud files»**
      (декодировано Win32 392) — связка из design D3 на pinned невозможна ПРИНЦИПИАЛЬНО,
      резерв ОБЯЗАТЕЛЕН. (2) `Update(VIS)` без DEHYDRATE на pinned — УСПЕХ (err=nil).
      (3) Сырой `CfHydratePlaceholder` из пробника — 0xC0000005 AV внутри cldapi при
      обеих попытках сигнатуры (by-value LARGE_INTEGER/указатели; обёртки в pkg/cfapi
      нет — вопрос отдельного аккуратного заворачивания, не блокер резерва). (4)
      Гидрация ЧТЕНИЕМ через локальный путь — FETCH_DATA заводится живьём (fetch.go:188,
      19:43:31); EOF-неудача конкретного чтения — артефакт пробника (Update(VIS, nil-
      метаданные) испортил размер записи — продукт передаёт makeFsMetadata(entry),
      этого дефекта не будет). **Выбранный резерв для 2.1/6.1 (pinned-ветка):
      unpin → Update(VIS|DEHYDRATE) → pin → гидрация чтением через локальный путь**
      (os.ReadFile; FETCH_DATA подтверждён живьём; pinned после re-pin сохраняется,
      содержимое — новая версия из backend). Пин до/после: SetPinStateByPath
      PinStatePinned/Unpinned — оба прошли (err=nil, 19:41:55/проверка 19:42+).
      Спайк-пробник удалён.

## 6. Обход (гейт 0.2 — только удаление)

- [ ] 6.1 Сверка свежести (`pkg/cfprovider/freshness.go`, `freshBackendNewer`): pinned —
      ревалидация с сохранением pin и гидратацией (та же логика, что 2.1; вынести общий
      хелпер `revalidatePlaceholder`); правленная запись — конфликтная копия, затем
      ревалидация; отказ копии — прежний skip. Счётчик `pinned` строки `walk fresh:` —
      обновлённые pinned. Тесты: `TestCheckFreshnessBackendNewerPinnedRevalidates`
      (заменяет `TestCheckFreshnessBackendNewerPinnedSkips`),
      `TestCheckFreshnessBackendNewerOutOfSyncConflictCopy` (заменяет
      `TestCheckFreshnessBackendNewerOutOfSyncSkips`). Не зависит от Q6: запись в листинге
      есть. Вторая часть apply, после спайков (требует `makeConflictCopy` 1.2 и хелпер
      2.1/5.2); `freshness.go` в первой части не тронут.
- [x] 6.2 **Только после снятия 0.2.** `removeGhost` (`events_walk.go:264-267`): убрать
      `st.pinned` из guard. Тест `TestWalkRemovesPinnedGhost`. До снятия гейта тест
      помечен skip с причиной «Q6» и guard остаётся.
      Выполнено (первая часть apply): гейт Q6 снят владельцем 07.12 дословно: «если
      клиенту сузили права, то мы удаляем файлы у пользователя, даже запиненые. Да —
      клиент массово сотрёт локальные копии (в т.ч. офлайн-копии pinned-файлов)».
      `removeGhost`: guard — `identity != identityOwn || !st.inSync` (pinned больше не
      защищает призрак). `TestWalkRemovesPinnedGhost` — зелёный; `TestWalkRemovesGhostPlaceholders`
      обновлён (см. 8.1).

## 7. Очередь отложенных и снятие окна (pkg/cfprovider/events_defer.go, events.go, events_walk.go)

- [x] 7.1 Очередь отложенных: пауза 1→2→4…32 с на ключ (`nextRetry`, `retryAt`), базовый
      тик 1 с, срок 60 с для busy и journal, новая постановка на ключ сбрасывает паузу.
      Поля `EventsConfig`: `DeferTick`, `DeferRetryMax` вместо `DeferredPoll`;
      `JournalDeferTTL` — 60 с. Тест `TestEventsDeferredBackoffAndDeadline`;
      `TestEventsBusyDeferralTimesOut` остаётся зелёным.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestEventsDeferred|TestEventsBusyDeferral|TestEventsApplyFileWrittenJournalDefers|TestEventsApplyFileCreatedDeferredByJournal' -count=1` — зелёная.
      Выполнено: `deferredEvent` несёт `nextRetry`/`retryAt`; `put` различает повтор ТОЙ ЖЕ
      записи (тот же uuid + причина — пауза удваивается до `DeferRetryMax`, дедлайн
      сохраняется) и новое событие (другой uuid или причина — пауза DeferTick, дедлайн
      заново); `retryDeferred` ждёт `retryAt` и берёт часы подписчика (`nowFn`);
      `startApplier` тикает `DeferTick` (1с); дефолты: `DeferTick`=1с,
      `DeferRetryMax`=32с, `JournalDeferTTL`=60с (busy и journal — 60с).
      `TestEventsDeferredBackoffAndDeadline` (часы инъектируются): 10→20→40→40 (потолок),
      сброс паузы новым событием, истечение по busy и по journal — зелёный;
      `TestEventsBusyDeferralTimesOut` — зелёный без правки ожиданий (механика:
      `releaseDeferredPauses` перед немедленным `retryDeferred` в шести тестах — см. 8.1).
- [x] 7.2 Снятие окна пик-часов по design D5: константы, поля конфига, функции, ветки,
      поле `peak_deferred` строки журнала. Тесты `TestEventsPeakWindowUTC`,
      `TestEventsResyncDeferredByPeakHours`, `TestEventsStartupWalkAllowedInPeak`,
      `TestEventsReconcileDeferredByPeakHours` удаляются; новый
      `TestEventsWalkNotDeferredByFormerPeakWindow`.
      Проверка: `grep -rn 'Peak\|peak' pkg/cfprovider/events*.go` — только отсутствие
      окна в комментариях к истории не считается; совпадений в коде 0.
      Выполнено: удалены `peakStartUTC`/`peakEndUTC`, поля `PeakStartUTC`/`PeakEndUTC`,
      функции `inPeakWindow`/`nextOutsidePeak`/`peakEndOfDay`/`peakBounds`, поле
      `walkRequest.peak`, peak-ветки `requestWalk` и `scheduleReconcileAt`; строка
      `[events] resync …` потеряла `peak_deferred`; `pendingWalk`/`walkLogLine` без
      peak-параметра. Удалены четыре теста окна; новый
      `TestEventsWalkNotDeferredByFormerPeakWindow` (reconcile от четверга 09:30 UTC —
      пятница 09:30–10:00 UTC, без переноса; ErrWalkRunning → +1ч — покрытие перенесено
      из удалённого теста). Grep: `peakStartUTC|peakEndUTC|inPeakWindow|peak_deferred` в
      `pkg/cfprovider/events*.go` и `freshness.go` — 0 совпадений; слово «peak» в коде
      осталось только как имя локальной переменной высоководной отметки буфера
      (переименована в `highWater`) и в комментариях к истории.

## 8. Существующие тесты и сборка

- [x] 8.1 Прогон `go test ./pkg/cfprovider/ -count=1`; каждое изменённое ожидание
      существующего теста (skip у pinned/правленных) объяснено здесь: файл, тест, старое и
      новое ожидание, решение владельца (№ 1–5), которому оно соответствует.
      Прогон (tagged-рецепт): `go test -tags "cfapionly,nosqlite,nogspt,nogateway,nowebdav"
      ./pkg/cfprovider/ -count=1` — 294 PASS / 0 FAIL (три прогона, флейков нет).
      Изменённые ожидания существующих тестов (первая часть apply):
      1. `events_walk_test.go::TestWalkRemovesGhostPlaceholders` — старое: pinned-призрак
         «не трогается» (кейс в списке незатронутых); новое: кейс pinned исключён из
         списка незатронутых (призрак без pinned остаётся покрыт здесь, pinned —
         отдельным `TestWalkRemovesPinnedGhost`). Решение владельца № 3 + снятие гейта Q6
         (0.2, дословная цитата в 6.2).
      2. `events_test.go::TestEventsDefaultConfigValues` — старое: `DeferredPoll`=2с,
         `JournalDeferTTL`=600с, `PeakStartUTC`=6·3600, `PeakEndUTC`=10·3600; новое:
         `DeferTick`=1с, `DeferRetryMax`=32с, `JournalDeferTTL`=60с, peak-строк нет.
         Решения владельцев № 4 и № 8.
      3. `events_walk_test.go::TestEventsAuthzGenerationChangeResubscribes` и
         `events_stream_test.go::TestEventsStartupFreshMarkArmsReconcileFromMark` —
         механика без смены ожидания: `pendingWalk` вернул 3 значения (peak-признак
         удалён), peak-ассерт нет; решение № 8.
      4. Механика (ожидания не менялись) — `releaseDeferredPauses` перед немедленным
         `retryDeferred`: `TestEventsApplyFileWrittenJournalDefers`,
         `TestEventsApplyFileCreatedDeferredByJournal`, `TestEventsApplyFileDeletedBusyDefers`,
         `TestEventsApplyDirDeletedDefersBehindBusyChildren` (+ сид `defq.put` новой
         сигнатуры), `TestEventsApplyDirMovedBusyDefers`,
         `TestEventsDeferredRereadsFromMeta`; решение № 4 (нарастающая пауза — повтор
         отложенного ждёт `retryAt`, в проде его отсчитывает тик 1с).
      5. `events_test.go::TestEventsBufferMemoryBudget` — механика: локальная переменная
         `peak` переименована в `highWater` (критерий grep 7.2), ожидания прежние.
- [x] 8.2 Тесты идентичности и эха (fix-cfapi-events-echo-identity) зелёные без правки
      ожиданий.

## 9. Спека и валидация

- [x] 9.1 Дельта `specs/domain-cfapi-events-consumer/spec.md`: MODIFIED «Применение
      FILE_WRITTEN», «Применение FILE_CREATED», «Применение FILE_DELETED», «Применение
      FILE_RENAMED», «Применение DIR_DELETED», «Применение DIR_MOVED», «Инварианты
      применителя», «Отложенные события», «Периодический reconciliation-walk», «Смена
      поколения полномочий»; ADDED «Конфликтные копии»; REMOVED «Окно пик-часов» с причиной.
      Проверена apply-частью: дельты не правились (написаны в propose); Verified-by новых
      тестов первой части — реализованы: `TestConflictName`, `TestConflictNameCollision`,
      `TestEventsApplyFileDeletedPinnedRemoves`, `TestEventsApplyFileRenamedPinnedSourceMoves`,
      `TestEventsApplyFileRenamedDirtySourceStays`, `TestEventsApplyDirDeletedPinnedRemoves`,
      `TestEventsApplyDirMovedPinnedOldSubtreeRemoved`, `TestEventsDeferredBackoffAndDeadline`,
      `TestEventsWalkNotDeferredByFormerPeakWindow`, `TestWalkRemovesPinnedGhost`.
- [x] 9.2 Дельта `specs/domain-cfapi-provider/spec.md`: MODIFIED «Сверка при старте» —
      десять заголовков сценариев дословно, изменены «Pinned устарел», «Призрак удаляется
      полным обходом», добавлен «Правленная запись при более новой записи hub».
      Проверка: `openspec validate fix-cfapi-events-v02-semantics --strict` — 0 ошибок;
      9 WARNING «Requirement text is very long (>500 characters)» — пре-существующий
      класс (та же эскалация владельцу, что в propose/предыдущих apply: 5 WARNING в
      reconcile-schedule, 6 в echo-identity), вне диффа apply — не чинить.

## Definition of Done

- Гейты 0.1–0.3 сняты владельцем; для группы 6 — также 0.2.
- `go build ./...` зелёный; сборка выпускным рецептом
  `CGO_ENABLED=0 go build -tags "cfapionly,nosqlite,nogspt,nogateway,nowebdav" ./cmd` — exit 0.
- `go vet ./pkg/cfprovider/...` (те же теги) чисто.
- `go test ./pkg/cfprovider/... -count=1` зелёный; изменённые ожидания — только
  перечисленные в 8.1.
- Спайки 5.1, 5.2 выполнены, результаты записаны.
- Grep: в `pkg/cfprovider/events*.go` и `freshness.go` нет `peakStartUTC`, `peakEndUTC`,
  `inPeakWindow`, `peak_deferred`.
- `openspec validate fix-cfapi-events-v02-semantics --strict` — без ошибок и предупреждений.
- Флаг `--events-subscription` по умолчанию `false` (спека «Флаг подписки на события» не
  менялась).
