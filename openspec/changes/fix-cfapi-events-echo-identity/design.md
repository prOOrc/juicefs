# Design: fix-cfapi-events-echo-identity

## Context

Стороны проблемы — применитель (`events_apply.go`) и ingest (`ingest.go`), соединённые
двумя механизмами защиты от эха:

- окно супрессии `selfEventUntil` (`ingest.go:568-598`, 10 с, ключ — lower fs-путь):
  `markSelfEvent` ставится применителем до каждой мутации; читают `classifyNotifyClose`
  (только `fromWatcher`, `:707-712`), `handleLocalRemoved` (`:357`), `notifyRenamePaths`
  (только каталоги, `:1039-1048`); `notifyDeletePath` (`:882`) не читает;
- журнал касаний (`events_walk.go:51-214`): применитель пишет путь после исполненной мутации
  (`events_apply.go:204-215`), обход гейтит мутации через `walkSkipTouched` (`walk.go:269`);
  активен только в `walkCore` (`walk.go:417`); `RunLocalScan` (`walk.go:588`) не участвует.

Очереди удаления сверки читают «запись индекса без локального файла»:
`reconcileDir` (`reconcile.go:129-146`, гейт касания есть) и `localScanDir`
(`walk.go:680-695`, гейта нет). Повтор журнала `executeDeleteOp` (`journal.go:723-758`)
удаляет по пути, inode операции использует только для чистки индекса.

Identity-first в применителе: `FILE_WRITTEN` (`events_apply.go:578`) и `FILE_CREATED`
(`:675-699`) сравнивают inode; `FILE_DELETED` (`:757`), `FILE_RENAMED` (`:820`),
`DIR_DELETED` (`:1035`), `DIR_MOVED` (`:1130`) ищут запись только по пути.

Примитивы: `markSelfEvent`, `selfEventSuppressed`, `localPlaceholderState`
(`localstate.go:51`), `idx.LookupPath`, `remover.Remove`, `renameFn`, `store.SetInSync`
(`placeholders.go:392`), `ibackend.Stat`.

## Goals / Non-Goals

**Goals:** ни одна мутация применителя не порождает операции журнала или обращения к backend;
разрушающие и перемещающие события не применяются к чужой по identity записи; очередь удаления
сверки не реагирует на промежуточные состояния мутаций применителя; чистая цель перестаёт быть
вечным конфликтом.

**Non-Goals:** конфликтные копии, правила pinned, окно 10 с, семантика ACK, исправление живых
дефектов с неизвестной причиной.

## Decisions

### D1. Эхо удаления — окно супрессии пути

```go
// pkg/cfprovider/ingest.go — notifyDeletePath, после гвард fsPath == "" и "/"
if suppressed, _ := p.selfEventSuppressed(strings.ToLower(fsPath)); suppressed {
    // Эхо мутации применителя: записи в backend уже нет, индекс убран (или убирается)
    // самой мутацией. ACK успехом, без обращения к backend и без изменения индекса.
    logger.Debugf("delete %s: self event suppressed (applier mutation window)", fsPath)
    return
}
```

Проверка стоит до `knownPlaceholder`. Безопасность окна по пути для удалений: удалить по тому
же пути пользователь может только файл, созданный заново после мутации применителя (событие
создания перевстанавливает окно — D3); пропущенное удаление восполняет очередь удаления сверки
(«запись индекса без локального файла»).

### D2. Эхо переноса — пара путей, а не окно пути

```go
// pkg/cfprovider/ingest.go — рядом с markSelfEvent
// selfRenames — переносы, выполненные применителем: ключ "lower(old)\x00lower(new)",
// срок — тот же selfEventSuppressWindow. Применитель записывает пару ДО os.Rename.
func (p *Provider) markSelfRename(oldFsPath, newFsPath string)
func (p *Provider) selfRenameSuppressed(oldFsPath, newFsPath string) bool

// notifyRenamePaths — вместо ветки if isDir { две проверки окна }:
if p.selfRenameSuppressed(oldFsPath, newFsPath) {
    logger.Debugf("rename %s -> %s: self event suppressed (applier rename)", oldFsPath, newFsPath)
    return
}
```

Окно по пути подавляет и перенос пользователя тех же путей (proposal, п. 6). Пара путей
опознаёт только то уведомление, которое в точности повторяет перенос применителя; уведомление
с иной парой обрабатывается как обычно. Запись пары до `os.Rename` закрывает гонку «эхо раньше
переноса индекса» (прежняя роль окна). Даже без совпадения пары повторный перенос
безвреден: `ENOENT` при существующей цели переносит индекс (fix-1.8, `ingest.go:1060-1067`).
Ветвь `DIR_MOVED` «новое поддерево уже построено» выполняет удаление, а не перенос — её эхо
(удаление старого поддерева) подавляется правилом D1.

### D3. Касание до мутации и перевстановка окна после неё

```go
// pkg/cfprovider/events_apply.go
func (e *Events) applyWatchEvent(ctx context.Context, ev *pb.WatchEvent) applyVerdict {
    start := e.nowFn()
    e.touchRecord(ev) // касание ДО мутации: сверка, увидевшая промежуточное состояние, пропустит путь
    verdict := e.dispatchWatchEvent(ctx, ev)
    eventsApplySeconds.Observe(e.nowFn().Sub(start).Seconds())
    eventsAppliedTotal.WithLabelValues(eventTypeToken(ev.GetType()), verdictToken(verdict)).Inc()
    if verdict == verdictApplied {
        e.rearmSelfEvents(ev) // окно супрессии — от ЗАВЕРШЕНИЯ мутации
        e.touchRecord(ev)
    }
    return verdict
}

// rearmSelfEvents — перевставить окно супрессии на все затронутые мутацией пути.
func (e *Events) rearmSelfEvents(ev *pb.WatchEvent) {
    if rel, ok := eventPathOf(ev.GetPath()); ok {
        e.p.markSelfEvent(strings.ToLower(rel))
    }
    if old := ev.GetOldPath(); old != "" {
        if oldRel, ok := eventPathOf(old); ok {
            e.p.markSelfEvent(strings.ToLower(oldRel))
        }
    }
}
```

Касание до мутации для события, окончившегося skip/noop, записывает путь, который обход
пропустит в текущем проходе, — безопасно (запись не изменилась, следующий обход её рассмотрит).

В `applyFileRenamed` и `applyDirMoved` перед `renameFn` дополнительно
`e.p.markSelfRename(lower(oldRel), lower(newRel))`.

### D4. Локальная часть сверки — полноправный участник журнала касаний

```go
// pkg/cfprovider/walk.go — RunLocalScan: тот же wrap, что в walkCore (walk.go:417-423)
p.walkMu.Lock()
p.walkTouchSince = ev.beginTouchWalk()
p.walkMu.Unlock()
defer func() {
    ev.endTouchWalk()
    p.walkMu.Lock()
    p.walkTouchSince = walkTouchDisabled
    p.walkMu.Unlock()
}()
```

`localScanDir` (`walk.go:619`): `if p.walkSkipTouched(rel) { continue }` — перед постановками
выгрузки и в очереди удаления (перед `journalAdd(JournalOp{Type: OpDelete, ...})`,
`walk.go:690-694`). Правило переполнения — из требования «Согласование обхода с
применителем», без изменений.

### D5. Identity-first в разрушающих и перемещающих событиях

```go
// applyFileDeleted (events_apply.go:757) и removeDirRecord-ветвь applyDirDeleted (:1035)
ino, known := e.p.idx.LookupPath(rel)
if !known {
    e.incCounter(cntNoop)
    return verdictNoop
}
if ev.GetInode() != 0 && ev.GetInode() != ino {
    // По пути находится другой файл: событие относится к записи, которой здесь нет.
    e.incCounter(cntConflict)
    logger.Warnf("events apply %s: path holds another identity; skipped (inode %d)", typ, ev.GetInode())
    return verdictSkipped
}
```

```go
// applyFileRenamed (:820) и applyDirMoved (:1130): по старому пути другой файл —
// перенести нечего, как если бы старого не было
oldIno, known := e.p.idx.LookupPath(oldRel)
if !known || (ev.GetInode() != 0 && ev.GetInode() != oldIno) {
    return e.applyFileCreated(ctx, ev) // и applyDirCreated соответственно
}
```

```go
// applyDirMoved, ветвь oldExists && newExists: новое поддерево авторитетно,
// только если это тот же каталог
nIno, nKnown := e.p.idx.LookupPath(newRel)
if !nKnown || (ev.GetInode() != 0 && ev.GetInode() != nIno) {
    e.incCounter(cntConflict)
    logger.Warnf("events apply DIR_MOVED: target holds another directory; skipped (inode %d)", ev.GetInode())
    return verdictSkipped
}
```

Нулевой inode события (синтетика границы) оставляет прежнее поведение по пути. Несовпадение
учитывается счётчиком конфликтов (`conflict=` в строке stats).

### D6. Перенос с занятым именем: чистая цель удаляется

```go
// applyFileRenamed — вместо безусловного skip по занятому имени (events_apply.go:834-841)
if tIno, occupied := e.p.idx.LookupPath(newRel); occupied {
    st := e.p.localPlaceholderState(newLocal, tIno)
    if st.identity != identityOwn || st.pinned || !st.inSync || e.journalHolds(newRel) {
        logger.Warnf("events apply FILE_RENAMED: target occupied; skipped (inode %d)", ev.GetInode())
        return verdictSkipped
    }
    // Чистый плейсхолдер-призрак: записи с этим именем на сервере больше нет.
    e.p.markSelfEvent(strings.ToLower(newRel))
    if err := e.p.remover.Remove(newLocal); err != nil && !os.IsNotExist(err) {
        if isSharingViolation(err) {
            return e.deferEvent(ev, deferReasonBusy)
        }
        logger.Warnf("events apply FILE_RENAMED: target removal failed; skipped (inode %d)", ev.GetInode())
        return verdictSkipped
    }
    if err := e.p.idx.Delete(tIno); err != nil {
        logger.Warnf("events apply FILE_RENAMED: target index delete failed: %v", err)
    }
}
if exists, _, err := e.p.store.StateOf(newLocal); err == nil && exists {
    logger.Warnf("events apply FILE_RENAMED: target occupied; skipped (inode %d)", ev.GetInode())
    return verdictSkipped // осталась запись без индекса: plain-файл и пр.
}
```

Порядок «файл → индекс» и busy-отложение — как у остальных удалений применителя. Pinned,
правленную, журналированную, plain- и foreign-цель не трогает — конфликтная копия для неё
вводится change `fix-cfapi-events-v02-semantics`.

### D7. In-sync сохраняется после переноса (живая находка «эхо FILE_WRITTEN»)

```go
// applyFileRenamed — после успешного renameFn, до reindexAfterRename
if st := e.p.localPlaceholderState(newLocal, oldIno); st.identity == identityOwn && !st.inSync {
    // Перенос содержимого не меняет: запись, бывшая in-sync до переноса, остаётся in-sync.
    // Иначе закрытие по новому пути классифицируется как правка и уходит в выгрузку
    // (живой круг 11.1: повторная выгрузка → эхо FILE_WRITTEN).
    if err := e.p.store.SetInSync(newLocal); err != nil {
        logger.Warnf("events apply FILE_RENAMED: re-assert in-sync failed: %v", err)
    }
}
```

`SetInSync` — тот же примитив, которым финализация выгрузки помечает запись
(`placeholders.go:385-394`). Гипотеза о причине «грязного» состояния (сброс in-sync платформой
при переименовании процессом провайдера) проверяется живьём (задача 7.2); правило корректно
независимо от причины: содержимое записи после переноса байт-в-байт совпадает с backend.
Каталоги правилом не затронуты — они выгрузке не подлежат.

### D8. Повтор удаления журнала сверяет inode

```go
// pkg/cfprovider/journal.go — executeDeleteOp, перед ibackend.Delete
if op.Ino != 0 {
    if bino, _, serr := p.ibackend.Stat(mctx, op.Path); serr == 0 && bino != 0 && bino != op.Ino {
        // По пути уже другой файл (создан другим клиентом или событием после локального
        // удаления): удалять нельзя. Операция снимается, устаревшая запись индекса — тоже.
        logger.Warnf("journal delete %s: backend entry is inode %d, not %d; dropped", op.Path, bino, op.Ino)
        if err := p.idx.Delete(op.Ino); err != nil {
            logger.Warnf("journal delete %s: index: %v", op.Path, err)
        }
        return permanentOpErrorf("backend entry %s holds another identity", op.Path)
    }
}
```

`JournalOp.Ino` заполняется обеими очередями удаления сверки (`reconcile.go:145`,
`walk.go:694`). `Ino == 0` или недоступный Stat — прежнее поведение по пути.

### D9. Тесты (стенд `newApplyEvents`, `events_apply_test.go:1317-1409`)

| Тест | Что фиксирует |
|---|---|
| `TestEventsFileDeletedEchoSuppressedInIngest` | **обязательный R-A**: эхо удаления файла в середине мутации (инъекция в `remover`) и после неё — `backend.deletes == 0`, журнал пуст, записи индекса нет |
| `TestEventsDirDeletedEchoSuppressedInIngest` | то же для каталога |
| `TestEventsFileRenamedEchoSuppressedInIngest` | **обязательный R-A**: эхо переноса файла до и после переноса индекса — `backend.renames == 0`, журнал пуст, индекс на новом пути |
| `TestEventsUserRenameAfterApplierRenamePropagated` | применитель перенёс O→N; перенос пользователя N→M в пределах окна уходит в backend |
| `TestEventsSuppressionRearmedAfterMutation` | мутация завершилась на 9-й секунде окна — на 15-й путь всё ещё подавлен |
| `TestEventsIdentityMismatchSkips` | таблица: `FILE_DELETED`, `DIR_DELETED`, `FILE_RENAMED`, `DIR_MOVED` при чужом inode; нулевой inode — по пути |
| `TestEventsFileRenamedOverCleanGhost` | чистая цель удалена, перенос выполнен |
| `TestEventsFileRenamedKeepsInSync` | после `renameFn` запись «не in-sync» → `SetInSync` вызван один раз |
| `TestLocalScanSkipsTouchedEntries` | мутация применителя во время `RunLocalScan` — очередь удаления пуста |
| `TestJournalDeleteVerifiesInode` | в backend по пути другой inode — операция снята, `Delete` не вызван |

Существующий `TestEventsDirMovedEchoSuppressedInIngest` остаётся зелёным (пара путей
записывается и для каталогов).

## Risks / Trade-offs

- [Эхо переноса приходит не одним уведомлением, а несколькими с иными путями] → тогда
  сопоставление пары не сработает; повторный перенос безвреден (fix-1.8), журнал не пишется.
  Факт проверяется задачей 7.1.
- [`mv` пользователя в гонке с переносом индекса применителя (микросекунды)] → прежний риск,
  не новый: уведомление по ещё не проиндексированному пути игнорируется, расхождение
  восполняется сверкой.
- [Касание до мутации лишает обход одного прохода по записи] → запись не изменилась;
  следующий обход или событие её рассмотрят.
- [Локальная часть сверки стала чуть длиннее (журнал касаний + проверки)] → 32768-записный
  map, проверка — walk-up по родителям; на старте с принятым курсором это единственная сверка.
- [`SetInSync` после переноса маскирует реальную причину «грязного» состояния] → причина
  фиксируется задачей 7.2 отдельно; правило остаётся верным при любой причине.
- [`executeDeleteOp` добавляет Stat перед Delete] → один meta-запрос на повтор удаления;
  только когда `op.Ino != 0`.

## Migration Plan

Отдельного нет: изменения в памяти процесса и в журнале не сохраняются. Откат — реверс.

## Open Questions

Факты Windows (proposal, «Открытые вопросы» 1–4) и два живых дефекта с неизвестной причиной
(задачи 7.3, 7.4) — результаты записываются в tasks.md; если причина потребует изменения
правил этого change, решение выносится владельцу отдельным change.
