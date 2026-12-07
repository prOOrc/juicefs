# Design: fix-cfapi-events-v02-semantics

## Context

Применитель и обход различают локальное состояние записи одним запросом
(`localPlaceholderState`, `localstate.go:51`): `identity` (own/plain/foreign/unknown),
`pinned`, `inSync`. Сегодня `pinned` и `!inSync` везде означают skip:

```go
// pkg/cfprovider/events_apply.go
// applyFileWritten
if st.pinned { e.incCounter(cntPinned); ...; return verdictSkipped }          // :590-594
if !st.inSync { e.incCounter(cntOutOfSync); ...; return verdictSkipped }      // :595-599
// applyFileCreated: замена допустима только у чистого старого (in-sync, не pinned)     // :694-699
// applyFileRenamed: источник pinned или вне in-sync → skip                              // :851-854
// applyFileDeleted / removeDirRecord: pinned → skip                                     // :771-774, :1088-1092
// applyDirMoved: hasPinnedUnder(oldRel) → skip                                          // :1150-1153

// pkg/cfprovider/freshness.go:189-213 — walk fresh, ветвь freshBackendNewer
if assess.pinned { fc.counts.pinned++; ...skipped; return fc }
if !assess.inSync { fc.counts.outOfSync++; ...skipped; return fc }

// pkg/cfprovider/events_walk.go:264-267 — removeGhost
if st.identity != identityOwn || st.pinned || !st.inSync { return }
```

Очередь отложенных (`events_defer.go`): опрос раз в `DeferredPoll` (2 с), сроки busy 60 с /
journal 600 с (`events.go:155-158`). Окно пик-часов: константы `peakStartUTC`/`peakEndUTC`
(`events_walk.go:290-293`), поля конфига `PeakStartUTC`/`PeakEndUTC` (`events.go:126-127`,
`:182-183`), функции `inPeakWindow`/`nextOutsidePeak`/`peakEndOfDay`/`peakBounds`
(`events_walk.go:630-671`), использования в `requestWalk` (`:364-387`) и `scheduleReconcile`
(`:456-458`).

Примитивы для новых веток: `cfapi.RevertPlaceholderByPath` (`pkg/cfapi/operations.go:286`),
`store.Update`, `store.SetInSync`, `os.Rename`, обычные файловые операции.

## Goals / Non-Goals

**Goals:** код и спеки потребителя соответствуют решениям владельца B0 v0.2 № 1–5 и № 8;
правки пользователя не теряются; pinned следует за сервером.

**Non-Goals:** умолчание флага; права потока; spike переноса плейсхолдеров; серверная часть.

## Decisions

### D1. Таблица маппинга v0.2 (после fix-cfapi-events-echo-identity)

| Событие | Чистая запись (in-sync), pinned или нет | Правленная запись (вне in-sync) |
|---|---|---|
| `FILE_WRITTEN` | обновление до версии события; pinned — обновление + гидрация | конфликтная копия, затем создание записи версии события |
| `FILE_CREATED`, другой inode | identity-first замена | конфликтная копия старой, затем замена |
| `FILE_DELETED` | удаление | skip: запись остаётся, правки выгружаются по своему пути |
| `FILE_RENAMED` | перенос; чистая цель удаляется | правленый источник — skip (остаётся на старом пути); правленая цель — конфликтная копия цели, затем перенос |
| `DIR_DELETED` | удаление (pinned каталог — тоже) | без изменений (содержит локальное — skip) |
| `DIR_MOVED` | перенос; чистая цель и старое поддерево с pinned не препятствуют | без изменений |

Пояснения к трактовкам, не расписанным в решениях владельца дословно (вынесены в открытые
вопросы):

- `FILE_DELETED` правленной записи остаётся skip: правки не теряются (запись выгружается по
  своему пути), конфликтная копия не нужна.
- Правленный источник `FILE_RENAMED` остаётся на старом пути: правки выгружаются по нему,
  серверная версия появится на новом имени; конфликтная копия избыточна.
- Порядок проверок `FILE_WRITTEN`: сравнение версий (size равен, |Δmtime| ≤ 2 с — без
  действий) выполняется ДО ветки правок — иначе эхо собственной выгрузки создавало бы
  конфликтную копию самого себя.

### D2. Конфликтная копия — перенос под конфликтное имя с обращением в обычный файл

```go
// pkg/cfprovider/events_conflict.go (новый файл)

// conflictName — "<имя без расширения> (conflict YYYY-MM-DD HH-MM)[ (N)]<расширение>".
// Дата-время — локальное mtime правленной записи, локальная зона; N — первый свободный
// номер при занятом имени.
func conflictName(name string, mtime time.Time, taken func(string) bool) string

// makeConflictCopy — перенести правленную запись rel каталога parentRel под конфликтное
// имя как обычный файл. Возвращает относительный путь копии.
func (e *Events) makeConflictCopy(parentRel, rel, local string, mtime time.Time) (string, bool) {
    cn := conflictName(baseName(rel), mtime, func(n string) bool { /* StateOf */ })
    conflictRel := fsJoin(parentRel, cn)
    conflictLocal := localJoin(e.p.root, conflictRel)
    e.p.markSelfEvent(strings.ToLower(rel))                         // эхо удаления/замены исходной записи
    e.p.markSelfRename(strings.ToLower(rel), strings.ToLower(conflictRel)) // эхо переноса не уходит в backend
    if err := e.renameFn(local, conflictLocal); err != nil {
        return "", false
    }
    // Обычный файл: выгрузка — существующим механизмом (событие закрытия / сверка),
    // применитель в очередь выгрузки не ставит.
    if err := e.p.store.Revert(conflictLocal); err != nil {
        // резерв: вернуть запись на место и снять копию чтением-записью
        _ = e.renameFn(conflictLocal, local)
        return e.copyAsPlainFile(parentRel, rel, local, mtime)
    }
    return conflictRel, true
}
```

- `markSelfRename` (реестр из fix-cfapi-events-echo-identity) обязателен: без него эхо
  переноса `rel→conflict` ушло бы в backend как `Rename`, а по серверному пути должна
  остаться запись события.
- Конфликтный путь окном супрессии НЕ закрывается: классификация закрытия обязана увидеть
  новый обычный файл и поставить его в выгрузку.
- `Revert` — новый метод `placeholderStore` поверх существующего
  `cfapi.RevertPlaceholderByPath`. Revert выполняется из процесса serve (живой провайдер);
  проверка на Windows — задача-спайк 5.1. Отказ revert — резервное копирование содержимого
  обычной записью файла.
- `--read-only`: классификация закрытия и сверки выгрузку не ставят — копия остаётся
  локальной, как всякая правка в этом режиме.

### D3. Pinned обновляется и остаётся гидратированной

```go
// applyFileWritten — после сравнения версий и ветки правок (D1)
e.p.markSelfEvent(strings.ToLower(rel))
if err := e.p.store.Update(local, makeFsMetadata(entry), cfapi.UpdateFlagVerifyInSync|cfapi.UpdateFlagDehydrate); err != nil {
    logger.Warnf("events apply FILE_WRITTEN: update failed; skipped (inode %d)", ev.GetInode())
    return verdictSkipped
}
if st.pinned {
    // Решение № 2: копия остаётся актуальной и доступной офлайн.
    e.incCounter(cntPinned) // счётчик pinned строки stats: обновлённые pinned-записи
    if err := e.p.store.Hydrate(local); err != nil {
        // обновление состоялось; офлайн-данные появятся при следующем обращении
        logger.Warnf("events apply FILE_WRITTEN: pinned re-hydration failed: %v", err)
    }
}
```

`Hydrate` — новый метод `placeholderStore` (связка `CfHydratePlaceholder` в `pkg/cfapi`,
сейчас её нет). Гидрация инициируется из процесса serve: платформа выдаёт FETCH_DATA пулу
гидратации провайдера. Вызов идёт из горутины применителя, не из воркера гидратации —
изоляция пулов (спека «Изоляция пула гидрации») не затронута. Допустимость и поведение на
Windows — спайк 5.2; если `CfHydratePlaceholder` из процесса провайдера невозможен, резерв —
гидрация чтением через локальный путь (обращение к данным дегидратированного плейсхолдера
вызывает FETCH_DATA). Требование сформулировано по результату (pinned + данные новой версии
локально), способ — реализация.

Счётчик `pinned` строки stats теперь считает обновлённые pinned-записи (прежде — skip).

### D4. Очередь отложенных (решение № 4)

```go
// pkg/cfprovider/events_defer.go
type deferredEvent struct {
    // ... прежние поля ...
    nextRetry time.Duration // пауза до следующей попытки: 1с, 2с, 4с … 32с
    retryAt   time.Time     // момент следующей попытки
}
```

- базовый тик применителя — 1 с; событие повторяется, когда `now ≥ retryAt`;
- после неудачной попытки (снова busy / журнал держит) пауза удваивается до 32 с;
- новое событие с тем же ключом заменяет отложенное и сбрасывает паузу в 1 с;
- срок — 60 с для busy и для journal (`JournalDeferTTL` по умолчанию 60 с); очередь только
  в памяти (как сейчас).

Поля `EventsConfig`: `DeferredPoll` заменяется на `DeferTick` (1 с), `DeferRetryMax` (32 с);
`JournalDeferTTL` — 60 с.

### D5. Снятие окна пик-часов (решение № 8)

Удаляются: константы `peakStartUTC`/`peakEndUTC`, поля `PeakStartUTC`/`PeakEndUTC`, функции
`inPeakWindow`/`nextOutsidePeak`/`peakEndOfDay`/`peakBounds`, поле `walkRequest.peak`,
ветки `peak` в `requestWalk` и переносы в `scheduleReconcileAt`. Строка
`[events] resync reason=… scheduled_at=…` теряет поле `peak_deferred`. Тесты
`TestEventsPeakWindowUTC`, `TestEventsResyncDeferredByPeakHours`,
`TestEventsStartupWalkAllowedInPeak`, `TestEventsReconcileDeferredByPeakHours` удаляются;
вместо них — `TestEventsWalkNotDeferredByFormerPeakWindow` (момент в бывшем окне не
переносится).

### D6. Обход (гейт Q6 — только удаление)

Не зависит от Q6 (запись в листинге есть, неоднозначности «нет / скрыта» нет):

```go
// pkg/cfprovider/freshness.go — freshBackendNewer
switch {
case !assess.inSync:
    // обе стороны правили: правки — в конфликтную копию, запись — к версии hub
    if _, ok := p.events.makeConflictCopy(...); !ok { fc.counts.outOfSync++; return fc }
    // → ревалидация
case assess.pinned:
    // решение № 2 в сверке: ревалидация + гидрация, pin сохраняется
}
```

Зависит от Q6 (блокер, задачи группы 6 не исполняются до снятия):

```go
// pkg/cfprovider/events_walk.go — removeGhost
if st.identity != identityOwn || !st.inSync { return } // pinned больше не защищает призрак
```

### D7. Тесты

| Тест | Что фиксирует |
|---|---|
| `TestEventsApplyFileWrittenPinnedUpdatesAndHydrates` | `Update` + `Hydrate`, pin сохранён |
| `TestEventsApplyFileWrittenDirtyConflictCopy` | правленная запись → копия `… (conflict …).ext` обычным файлом, на месте — запись версии события |
| `TestEventsApplyFileWrittenOwnUploadEchoNoConflict` | правленная запись, версии равны — без действий, копии нет |
| `TestEventsApplyFileCreatedDirtyOldConflictCopy` | копия старой + identity-first замена |
| `TestEventsApplyFileDeletedPinnedRemoves` | чистый pinned удалён |
| `TestEventsApplyFileRenamedPinnedSourceMoves`, `…DirtyTargetConflictCopy`, `…DirtySourceStays` | три исхода переноса |
| `TestEventsApplyDirDeletedPinnedRemoves`, `TestEventsApplyDirMovedPinnedOldSubtreeRemoved` | каталоги |
| `TestConflictName`, `TestConflictNameCollision` | схема имени, суффикс ` (2)` |
| `TestEventsApplyConflictCopyFailureKeepsLocal` | отказ создания копии → skip, правленная запись не тронута |
| `TestEventsDeferredBackoffAndDeadline` | пауза 1→32 с, срок 60 с по обеим причинам |
| `TestEventsWalkNotDeferredByFormerPeakWindow` | бывшее окно не переносит |
| `TestCheckFreshnessBackendNewerPinnedRevalidates`, `TestCheckFreshnessBackendNewerOutOfSyncConflictCopy` | сверка свежести |
| `TestWalkRemovesPinnedGhost` (гейт Q6) | pinned-призрак удалён |

Существующие тесты с ожиданием skip у pinned/правленных переписываются; каждое изменение
ожидания объясняется в tasks.md.

## Risks / Trade-offs

- [Revert из процесса serve на Windows не проверен] → спайк 5.1 до реализации; резерв —
  копирование содержимого (медленнее на больших файлах, всегда работает).
- [`CfUpdatePlaceholder` с дегидратацией и `CfHydratePlaceholder` на pinned-записи из
  процесса провайдера не проверены] → спайк 5.2; при отказе платформы —
  unpin/update/repin/hydrate или гидрация чтением; требование по результату.
- [Pinned-обновление большой записи = полная перекачка данных при каждом `FILE_WRITTEN`]
  → осознанная цена решения № 2 (копия должна быть актуальной офлайн).
- [Срок отложенных 60 с вместо 600 с для журнала: событие, ждущее долгой выгрузки,
  снимается и не применяется] → решение № 4; неприменённое восполняет периодический обход
  (fix-cfapi-events-reconcile-schedule).
- [Правленная цель переноса: конфликтная копия создаётся, но её выгрузка зависит от
  события закрытия] → резерв — сверки (локальная часть и полный обход ставят обычный файл
  без записи backend в очередь выгрузки).
- [Pinned-файлы старого поддерева при DIR_MOVED «новое уже построено» теряют pin] → копия
  поддерева построена обходом без pin; решение № 1 допускает; вопрос владельцу (ниже).
- [Снятие окна: обходы начнут попадать в утренние часы] → решение № 8; нагрузку
  компенсирует джиттер 30 минут.

## Migration Plan

Формат состояния не меняется. После обновления pinned-записи, прежде застревавшие на старых
версиях, обновятся при ближайшем событии или сверке; правленные записи начнут получать
конфликтные копии. Откат — реверс; конфликтные копии — обычные файлы, после отката
выгружаются как новые.

## Решённые вопросы владельца 07.12

Все шесть вопросов закрыты владельцем (тексты дельт совпадают с подтверждёнными
трактовками — изменений требований не потребовалось):

1. **G1**: follow-up (этот change) — подтверждено; B0 v0.3 не делается.
2. **G2/Q6 — снят, риск принят дословно**: «если клиенту сузили права, то мы удаляем файлы
   у пользователя, даже запиненые. Да — клиент массово сотрёт локальные копии (в т.ч.
   офлайн-копии pinned-файлов)». Признак «скрыта фильтром прав» не нужен; удаление по
   листингу применяется с pinned, защитная оговорка убрана.
3. Дата-время в имени конфликтной копии — **mtime правленной записи** (как предложено).
4. `FILE_DELETED`/`FILE_RENAMED` правленной записи — **skip** (как предложено).
5. `DIR_MOVED` «новое уже построено» — pin старого поддерева **теряется** (как предложено).
6. Pinned-запись с правками при `FILE_WRITTEN` — **pin уходит с копией**, исходное имя
   получает unpinned запись серверской версии (как предложено).
