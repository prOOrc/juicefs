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
- [x] 1.2 `makeConflictCopy`: `markSelfEvent` на исходный путь, `markSelfRename` на пару
      (исходный, копия), `renameFn`, затем `store.Revert` (новый метод `placeholderStore`
      поверх `cfapi.RevertPlaceholderByPath`); при отказе revert — возврат rename'ом и
      резервное копирование содержимого обычной записью файла (`copyAsPlainFile`); отказ
      обоих способов — копия не создана, вызывающий делает skip. Файлы:
      `pkg/cfprovider/events_conflict.go`, `pkg/cfprovider/placeholders.go` (интерфейс).
      Проверка: `go build ./pkg/cfprovider/...`.
      Выполнено (вторая часть apply): `makeConflictCopy` — markSelfEvent на исходный
      путь и markSelfRename на пару ДО rename (эхо переноса не уходит в backend);
      renameFn → `store.Revert` (новые методы `placeholderStore`: Revert —
      `cfapi.RevertPlaceholderByPath(path, RevertFlagNone)`; вызов из serve-процесса —
      субъект спайка 5.1, финальное подтверждение — этап-3 круг). Отказ revert —
      markSelfRename обратной парой (эхо возврата), rename назад и резерв
      `copyAsPlainFile`: содержимое читается/пишется как plain (os.ReadFile/
      os.WriteFile), исходная запись удаляется ПОСЛЕ записанной копии (remover),
      отказ удаления — откат копии и ok=false. Отказ обоих способов — ok=false,
      вызывающий делает skip. Конфликтный путь окном супрессии не закрывается (D2).
      Также в `placeholderStore`: SetPinState (cfapi.SetPinStateByPath) и Hydrate —
      гидрация ЧТЕНИЕМ (отклонение от design D3 — см. 2.1 и §5). Build зелёный.
- [x] 1.3 Тест `TestEventsApplyConflictCopyFailureKeepsLocal`: обе попытки копии
      подменены на отказ → событие skip + Warn + счётчик, правленная запись не тронута.
      Вторая часть apply, после спайков (зависит от 1.2).
      Выполнено: попытка 1 — Revert копии подменён инъекцией `revertErrs`
      (fakeStore); попытка 2 — резерв copyAsPlainFile срывается занятостью remover на
      исходную запись (busyRemover), копия откатывается. Итог: skip,
      `cntConflict`=1, содержимое/модель фильтра/индекс не тронуты, конверсий и
      операций журнала 0. Зелёный.

## 2. Применение FILE_WRITTEN (pkg/cfprovider/events_apply.go)

- [x] 2.1 Новый порядок проверок: конфликт по identity → журнал → stat (нет → как
      FILE_CREATED) → версии равны → без действий → правленная запись → конфликтная копия и
      создание записи версии события → иначе обновление; для pinned — обновление и
      `store.Hydrate`; счётчик `pinned` — обновлённые pinned-записи.
      Файлы: `pkg/cfprovider/events_apply.go`.
      Выполнено (вторая часть apply): порядок — identity → журнал → stat (нет → как
      FILE_CREATED) → версии равны (ДО ветки правок — пояснение D1) → правленная запись:
      `makeConflictCopy` (pin уходит с копией — решение № 6) → `idx.Delete` старой записи
      → `createRecord` (запись версии события; отказ копии — skip + Warn + `cntOutOfSync`)
      → иначе обновление. ПРИМЕНЁННЫЙ РЕЗЕРВ спайка §5.2 (Update(VIS|DEHYDRATE) на pinned
      платформа отклоняет — 0x80070188): общий хелпер
      `Provider.revalidatePlaceholder(entry, rel, local, pinned)` (вынесен для 6.1) —
      markSelfEvent → [unpin] → `Update(makeFsMetadata(entry), VIS|DEHYDRATE)` →
      [re-pin → Hydrate]; сбой unpin — отказ без мутаций (ошибка возвратом); сбой Update —
      восстановление pin и отказ; сбои re-pin/гидрации — Warn без отмены обновления.
      ОТКЛОНЕНИЕ от design.md D3, зафиксировано: `store.Hydrate` НЕ оборачивает
      CfHydratePlaceholder — сырой вызов падает AV внутри cldapi (спайк 5.2(3), §5),
      отдельное заворачивание — вне этого change; гидрация выполняется ЧТЕНИЕМ
      (os.ReadFile, данные отбрасываются — FETCH_DATA заводится живьём, спайк 5.2(4), §5).
      Счётчик `pinned` инкрементируется после успешной ревалидации pinned-записи;
      InvalidateAttr/notifyShellUpdate/латентность — как прежде.
- [x] 2.2 Тесты: `TestEventsApplyFileWrittenPinnedUpdatesAndHydrates`,
      `TestEventsApplyFileWrittenDirtyConflictCopy`,
      `TestEventsApplyFileWrittenOwnUploadEchoNoConflict`. Существующий
      `TestEventsApplyFileWrittenPinnedSkip` (ожидание skip) заменяется тестом
      `…PinnedUpdatesAndHydrates`; отдельного теста правленной записи для `FILE_WRITTEN` в
      Verified-by базовой спеки нет — добавляется `…DirtyConflictCopy`.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestEventsApplyFileWritten' -count=1`.
      Выполнено (вторая часть apply): `…PinnedUpdatesAndHydrates` — упорядоченный oplog
      подменного store фиксирует unpin → update(VIS|DEHYDRATE, size события) → re-pin →
      hydrate, PinState модели остаётся Pinned, `cntPinned`=1, InvalidateAttr вызван;
      `…DirtyConflictCopy` — копия обычным файлом с содержимым правленной записи под
      именем conflictName(mtime записи), createEntry версии события
      (MARK_IN_SYNC|DEHYDRATE), пара (исходный, копия) в реестре переносов, журнал пуст;
      `…OwnUploadEchoNoConflict` — правленная запись, версии равны в допуске → noop ДО
      ветки правок, копии нет, счётчики conflict/out-of-sync 0. Замена `…PinnedSkip`
      зафиксирована в 8.1 (решение № 2). Проверка — зелёная.

## 3. Применение FILE_CREATED, FILE_DELETED, DIR_DELETED (pkg/cfprovider/events_apply.go)

- [x] 3.1 `applyFileCreated`: замена чистого старого (in-sync, pinned или нет); старый с
      правками → конфликтная копия, затем замена; отказ копии → конфликт без мутаций.
      Тест: `TestEventsApplyFileCreatedDirtyOldConflictCopy` (заменяет существующий
      `TestEventsApplyFileCreatedDirtyOldConflict` с ожиданием skip).
      Выполнено (вторая часть apply, требует `makeConflictCopy` 1.2): pinned-гейт
      замены снят (чистый старый заменяется независимо от pin — решение № 1); старый с
      правками → `makeConflictCopy` (mtime копии — локальный StatOf записи), затем
      `idx.Delete` старого inode → `createRecord` (identity-first замена); отказ копии —
      конфликт без мутаций (skip + Warn + `cntConflict`, правленная запись не тронута).
      `TestEventsApplyFileCreatedDirtyOldConflictCopy` — копия старой обычным файлом +
      замена на inode события (417), запись 416 снята с индекса; замена теста — в 8.1
      (решение № 5). Зелёный.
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

- [x] 4.1 `applyFileRenamed`: источник pinned (чистый) переносится; источник с правками —
      skip (остаётся на старом пути); цель own с правками — конфликтная копия цели, затем
      перенос; чистая цель (pinned или нет) удаляется — как в
      fix-cfapi-events-echo-identity. Тесты: `TestEventsApplyFileRenamedPinnedSourceMoves`,
      `TestEventsApplyFileRenamedDirtyTargetConflictCopy`,
      `TestEventsApplyFileRenamedDirtySourceStays`.
      Выполнено (двумя частями apply + fix по ревью). Первая часть: pinned-skip источника
      снят (чистый pinned источник переносится; правленый — skip + Warn + `cntOutOfSync`,
      остаётся на старом пути); `TestEventsApplyFileRenamedPinnedSourceMoves` (pin
      сохранён при переносе), `TestEventsApplyFileRenamedDirtySourceStays` — зелёные.
      Вторая часть (требует `makeConflictCopy` 1.2): правленая own-цель (вне in-sync;
      PINNED или нет — БЕЗ исключения для pinned: rename переносит pin вместе с файлом
      в копию, отказ Revert — резерв copyAsPlainFile; решения владельцев № 5 и № 6,
      сценарий «Правленная цель» дельты и design.md D1 исключений не делают) —
      `makeConflictCopy` цели (mtime копии — StatOf цели; пара (цель, копия) в реестре
      переносов; отказ копии или недоступный StatOf цели — конфликт без мутаций, skip +
      Warn + `cntConflict`), затем `idx.Delete(tIno)` и перенос источника; pinned снят
      из гейта чистой цели (чистая own-цель, pinned или нет — решение владельца № 1 —
      удаляется как прежде); прежний skip сохранён ТОЛЬКО для plain/foreign/журнальной
      цели.
      `TestEventsApplyFileRenamedDirtyTargetConflictCopy` — копия цели обычным файлом
      (модель следует за переносом), источник на N (identity 534), записи 535 нет,
      конверсий 0 (перенос), Revert 1, обе пары переносов в реестре, журнал пуст;
      `TestEventsApplyFileRenamedDirtyPinnedTargetConflictCopy` — правленая PINNED-цель:
      копия — plain без STANDARD-ответа (pin ушёл с копией), источник на N (identity
      538), записи 539 нет; `TestEventsApplyFileRenamedDirtyTargetCopyFailureSkips`
      (отказ копии) — skip без мутаций, `cntConflict`=1.
      `TestEventsApplyFileRenamedTargetBusyOrJournaledSkip` переведён на foreign-цель —
      сценарий «Новое имя занято» дельты (plain/foreign) при новой семантике правленой
      цели (см. 8.1). Зелёные.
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

- [x] 6.1 Сверка свежести (`pkg/cfprovider/freshness.go`, `freshBackendNewer`): pinned —
      ревалидация с сохранением pin и гидратацией (та же логика, что 2.1; вынести общий
      хелпер `revalidatePlaceholder`); правленная запись — конфликтная копия, затем
      ревалидация; отказ копии — прежний skip. Счётчик `pinned` строки `walk fresh:` —
      обновлённые pinned. Тесты: `TestCheckFreshnessBackendNewerPinnedRevalidates`
      (заменяет `TestCheckFreshnessBackendNewerPinnedSkips`),
      `TestCheckFreshnessBackendNewerOutOfSyncConflictCopy` (заменяет
      `TestCheckFreshnessBackendNewerOutOfSyncSkips`). Не зависит от Q6: запись в листинге
      есть.
      Выполнено (вторая часть apply, требует `makeConflictCopy` 1.2 и хелпер 2.1/§5.2):
      правленная запись (вне in-sync) — `p.events.makeConflictCopy` (mtime копии —
      StatOf записи; `freshAssess` расширен size/mtime), затем ревалидация РЕКРЕАЦИЕЙ
      createEntry (запись снята с пути rename'ом — плейсхолдера нет; identity inode
      неизменен, запись индекса валидна — сверка в индекс не пишет; отказ рекреации —
      `idx.Delete`, рекреация следующим walk — имя свободно, inode вне индекса →
      to-create) → счётчик `revalidated`; при `p.events == nil` (подписка выключена) —
      прежний skip + Warn (копию создать нечем); отказ копии — прежний skip + Warn
      (`outOfSync`). Pinned — ревалидация `revalidatePlaceholder` с сохранением pin и
      гидрацией чтением (ПРИМЕНЁННЫЙ РЕЗЕРВ §5.2: unpin → Update(VIS|DEHYDRATE) →
      re-pin → гидрация чтением) → счётчик `pinned` (обновлённые pinned). Замены
      `…PinnedSkips`/`…OutOfSyncSkips` — в 8.1 (решения № 2/№ 5). Зелёные.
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
      Прогон (вторая часть apply, 07.12): `go test -tags "cfapionly,nosqlite,nogspt,
      nogateway,nowebdav" ./pkg/cfprovider/ -count=1` — зелёный (несколько прогонов;
      точечные прогоны новых тестов — зелёные).
      Изменённые ожидания существующих тестов (вторая часть apply):
      6. `events_apply_test.go::TestEventsApplyFileWrittenPinnedSkip` → ЗАМЕНЁН
         `TestEventsApplyFileWrittenPinnedUpdatesAndHydrates`: старое — pinned → skip
         (Update 0, счётчик pinned, Warn); новое — pinned обновляется: unpin →
         Update(VIS|DEHYDRATE, size события) → re-pin → гидрация чтением, запись
         остаётся pinned, `cntPinned`=1. Решение владельца № 2 + ОБЯЗАТЕЛЬНЫЙ резерв
         спайка 5.2 (§5: Update с DEHYDRATE на pinned отклонён 0x80070188).
      7. `events_apply_test.go::TestEventsApplyFileCreatedDirtyOldConflict` → ЗАМЕНЁН
         `…DirtyOldConflictCopy`: старое — правленый старый → skip (мутаций нет);
         новое — конфликтная копия старой записи обычным файлом + identity-first
         замена на inode события. Решение владельца № 5.
      8. `freshness_test.go::TestCheckFreshnessBackendNewerPinnedSkips` → ЗАМЕНЁН
         `…PinnedRevalidates`: старое — pinned → skip + Warn «pinned stale»; новое —
         ревалидация с сохранением pin и гидрацией (unpin → Update → re-pin → hydrate,
         последовательность в oplog), счётчик pinned=1. Решение № 2 + резерв §5.2.
      9. `freshness_test.go::TestCheckFreshnessBackendNewerOutOfSyncSkips` → ЗАМЕНЁН
         `…OutOfSyncConflictCopy`: старое — вне in-sync → skip; новое — конфликтная
         копия + рекреация createEntry версии hub (Update 0, конверсия
         MARK_IN_SYNC|DEHYDRATE 1, сверка в индекс не пишет), `revalidated`=1.
         Решение № 5.
      10. `events_apply_test.go::TestEventsIdentityMismatchSkips` — смена ФИКСТУРЫ без
          смены ассертов: цель FILE_RENAMED `/id-n.txt` была правленной own-записью
          (inode 615, вне in-sync) — при новом FILE_CREATED (решение № 5)
          mismatch-перенос «как FILE_CREATED с путём N» заменил бы её с конфликтной
          копией, и сценарий «Сверка идентичности» дельты (конфликты +4, записи не
          тронуты) не выполнялся; STANDARD-ответ цели переклассифицирован в foreign
          (identity 999 ≠ 615) — конфликт без мутаций, все ассерты прежние. Решение
          № 5 (смена продиктована сохранением сценария дельты).
      11. `events_apply_test.go::TestEventsApplyFileRenamedTargetBusyOrJournaledSkip` —
          смена ФИКСТУРЫ, ассерты расширены (4.1, вторая часть): цель `/dst.txt` была
          правленой own-записью (inode 443, вне in-sync, не pinned) — при ветви
          правленой цели (решение № 5) перенос больше не skip (конфликтная копия +
          перенос), и прежний ассерт «verdict = skipped» держался бы только на
          побочном гейте устаревшей модели подменного store; цель
          переклассифицирована в foreign (identity 999 ≠ 443) — тест проверяет СВОЙ
          сценарий дельты «Новое имя занято» (plain/foreign) честно: skip +
          `cntConflict`, цель и источник не тронуты; под-кейс журнала на N без
          изменений. Решение № 5.
      12. Флейки вне диффа (фиксация гейта части 2, не правились):
          `TestEventsRunDegradedRunsFullWalk` — гонка теста: чтение `walks.all()`
          сразу после наблюдения `degraded`, а walk-хук вызывается на ~4 мс позже
          (запись MarkFullWalkStarted в cursor-файл); на HEAD 84ea8364 БЕЗ диффа
          изолированно 10/10 отказов при медленном файловом I/O, в других прогонах
          зелёный — пре-существующая, вопрос владельцу/основной сессии (не входит в
          этот change); `TestEventsSlowConsumerResumesWithCursor` и
          `TestEventsWakeFromSleepReconnects` — разовые тайминг-флейки полного
          сьюта, изолированно зелёные (5/5 и 3/3).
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
      Re-проверка (apply-часть 2, 07.12): те же 9 WARNING, 0 ошибок — класс не
      изменился (exit-код 1 от WARNING при --strict — так же на HEAD без диффа).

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
