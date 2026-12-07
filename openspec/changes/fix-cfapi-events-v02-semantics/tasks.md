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

- [ ] 1.1 `conflictName(name, mtime, taken)`: `<имя без расширения> (conflict
      YYYY-MM-DD HH-MM)[ (N)]<расширение>`, локальная зона, N — первый свободный номер.
      Тесты `TestConflictName`, `TestConflictNameCollision`.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestConflictName' -count=1`.
- [ ] 1.2 `makeConflictCopy`: `markSelfEvent` на исходный путь, `markSelfRename` на пару
      (исходный, копия), `renameFn`, затем `store.Revert` (новый метод `placeholderStore`
      поверх `cfapi.RevertPlaceholderByPath`); при отказе revert — возврат rename'ом и
      резервное копирование содержимого обычной записью файла (`copyAsPlainFile`); отказ
      обоих способов — копия не создана, вызывающий делает skip. Файлы:
      `pkg/cfprovider/events_conflict.go`, `pkg/cfprovider/placeholders.go` (интерфейс).
      Проверка: `go build ./pkg/cfprovider/...`.
- [ ] 1.3 Тест `TestEventsApplyConflictCopyFailureKeepsLocal`: обе попытки копии
      подменены на отказ → событие skip + Warn + счётчик, правленная запись не тронута.

## 2. Применение FILE_WRITTEN (pkg/cfprovider/events_apply.go)

- [ ] 2.1 Новый порядок проверок: конфликт по identity → журнал → stat (нет → как
      FILE_CREATED) → версии равны → без действий → правленная запись → конфликтная копия и
      создание записи версии события → иначе обновление; для pinned — обновление и
      `store.Hydrate`; счётчик `pinned` — обновлённые pinned-записи.
      Файлы: `pkg/cfprovider/events_apply.go`.
- [ ] 2.2 Тесты: `TestEventsApplyFileWrittenPinnedUpdatesAndHydrates`,
      `TestEventsApplyFileWrittenDirtyConflictCopy`,
      `TestEventsApplyFileWrittenOwnUploadEchoNoConflict`. Существующий
      `TestEventsApplyFileWrittenPinnedSkip` (ожидание skip) заменяется тестом
      `…PinnedUpdatesAndHydrates`; отдельного теста правленной записи для `FILE_WRITTEN` в
      Verified-by базовой спеки нет — добавляется `…DirtyConflictCopy`.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestEventsApplyFileWritten' -count=1`.

## 3. Применение FILE_CREATED, FILE_DELETED, DIR_DELETED (pkg/cfprovider/events_apply.go)

- [ ] 3.1 `applyFileCreated`: замена чистого старого (in-sync, pinned или нет); старый с
      правками → конфликтная копия, затем замена; отказ копии → конфликт без мутаций.
      Тест: `TestEventsApplyFileCreatedDirtyOldConflictCopy` (заменяет существующий
      `TestEventsApplyFileCreatedDirtyOldConflict` с ожиданием skip).
- [ ] 3.2 `applyFileDeleted`: pinned не защищает — чистый pinned удаляется; правленный —
      skip (без изменений). Тест `TestEventsApplyFileDeletedPinnedRemoves`.
- [ ] 3.3 `removeDirRecord`: pinned каталог удаляется, если пуст. Тест
      `TestEventsApplyDirDeletedPinnedRemoves`.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestEventsApplyFileCreated|TestEventsApplyFileDeleted|TestEventsApplyDirDeleted' -count=1`.

## 4. Применение FILE_RENAMED, DIR_MOVED (pkg/cfprovider/events_apply.go)

- [ ] 4.1 `applyFileRenamed`: источник pinned (чистый) переносится; источник с правками —
      skip (остаётся на старом пути); цель own с правками — конфликтная копия цели, затем
      перенос; чистая цель (pinned или нет) удаляется — как в
      fix-cfapi-events-echo-identity. Тесты: `TestEventsApplyFileRenamedPinnedSourceMoves`,
      `TestEventsApplyFileRenamedDirtyTargetConflictCopy`,
      `TestEventsApplyFileRenamedDirtySourceStays`.
- [ ] 4.2 `applyDirMoved`: в ветви «новое поддерево уже построено» убрать `hasPinnedUnder`
      из гейта (pinned внутри старого поддерева не препятствует удалению). Тест
      `TestEventsApplyDirMovedPinnedOldSubtreeRemoved`.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestEventsApplyFileRenamed|TestEventsApplyDirMoved' -count=1`.

## 5. Спайки Windows (до реализации 2.1; Windows-хост владельца)

- [ ] 5.1 Revert из процесса serve: `cfapi.RevertPlaceholderByPath` на гидратированном
      правленном плейсхолдере при живом провайдере — результат, код ошибки при отказе,
      состояние после (STANDARD: не плейсхолдер). Результат: ______. Если revert из serve
      невозможен — в 1.2 остаётся только резервное копирование (правка задачи фиксируется
      здесь).
- [ ] 5.2 Pinned-обновление: `CfUpdatePlaceholder` с `VERIFY_IN_SYNC|DEHYDRATE` на
      pinned-плейсхолдере и `CfHydratePlaceholder` из процесса serve (новая связка в
      `pkg/cfapi`): допустимость, результат, данные после гидрации (STANDARD: pinned,
      in-sync, гидратирован). Результат: ______. При отказе платформы — выбрать резерв
      (unpin/update/repin/hydrate либо гидрация чтением через локальный путь) и записать
      сюда.

## 6. Обход (гейт 0.2 — только удаление)

- [ ] 6.1 Сверка свежести (`pkg/cfprovider/freshness.go`, `freshBackendNewer`): pinned —
      ревалидация с сохранением pin и гидратацией (та же логика, что 2.1; вынести общий
      хелпер `revalidatePlaceholder`); правленная запись — конфликтная копия, затем
      ревалидация; отказ копии — прежний skip. Счётчик `pinned` строки `walk fresh:` —
      обновлённые pinned. Тесты: `TestCheckFreshnessBackendNewerPinnedRevalidates`
      (заменяет `TestCheckFreshnessBackendNewerPinnedSkips`),
      `TestCheckFreshnessBackendNewerOutOfSyncConflictCopy` (заменяет
      `TestCheckFreshnessBackendNewerOutOfSyncSkips`). Не зависит от Q6: запись в листинге
      есть.
- [ ] 6.2 **Только после снятия 0.2.** `removeGhost` (`events_walk.go:264-267`): убрать
      `st.pinned` из guard. Тест `TestWalkRemovesPinnedGhost`. До снятия гейта тест
      помечен skip с причиной «Q6» и guard остаётся.

## 7. Очередь отложенных и снятие окна (pkg/cfprovider/events_defer.go, events.go, events_walk.go)

- [ ] 7.1 Очередь отложенных: пауза 1→2→4…32 с на ключ (`nextRetry`, `retryAt`), базовый
      тик 1 с, срок 60 с для busy и journal, новая постановка на ключ сбрасывает паузу.
      Поля `EventsConfig`: `DeferTick`, `DeferRetryMax` вместо `DeferredPoll`;
      `JournalDeferTTL` — 60 с. Тест `TestEventsDeferredBackoffAndDeadline`;
      `TestEventsBusyDeferralTimesOut` остаётся зелёным.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestEventsDeferred|TestEventsBusyDeferral|TestEventsApplyFileWrittenJournalDefers|TestEventsApplyFileCreatedDeferredByJournal' -count=1`.
- [ ] 7.2 Снятие окна пик-часов по design D5: константы, поля конфига, функции, ветки,
      поле `peak_deferred` строки журнала. Тесты `TestEventsPeakWindowUTC`,
      `TestEventsResyncDeferredByPeakHours`, `TestEventsStartupWalkAllowedInPeak`,
      `TestEventsReconcileDeferredByPeakHours` удаляются; новый
      `TestEventsWalkNotDeferredByFormerPeakWindow`.
      Проверка: `grep -rn 'Peak\|peak' pkg/cfprovider/events*.go` — только отсутствие
      окна в комментариях к истории не считается; совпадений в коде 0.

## 8. Существующие тесты и сборка

- [ ] 8.1 Прогон `go test ./pkg/cfprovider/ -count=1`; каждое изменённое ожидание
      существующего теста (skip у pinned/правленных) объяснено здесь: файл, тест, старое и
      новое ожидание, решение владельца (№ 1–5), которому оно соответствует.
- [ ] 8.2 Тесты идентичности и эха (fix-cfapi-events-echo-identity) зелёные без правки
      ожиданий.

## 9. Спека и валидация

- [ ] 9.1 Дельта `specs/domain-cfapi-events-consumer/spec.md`: MODIFIED «Применение
      FILE_WRITTEN», «Применение FILE_CREATED», «Применение FILE_DELETED», «Применение
      FILE_RENAMED», «Применение DIR_DELETED», «Применение DIR_MOVED», «Инварианты
      применителя», «Отложенные события», «Периодический reconciliation-walk», «Смена
      поколения полномочий»; ADDED «Конфликтные копии»; REMOVED «Окно пик-часов» с причиной.
- [ ] 9.2 Дельта `specs/domain-cfapi-provider/spec.md`: MODIFIED «Сверка при старте» —
      десять заголовков сценариев дословно, изменены «Pinned устарел», «Призрак удаляется
      полным обходом», добавлен «Правленная запись при более новой записи hub».
      Проверка: `openspec validate fix-cfapi-events-v02-semantics --strict`.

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
