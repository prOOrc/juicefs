# Design: fix-cfapi-self-event-identity

## Architectural Context

CfAPI-провайдер (pkg/cfprovider) получает собственные события двумя каналами:
NOTIFY-колбэки фильтра (несут `FileID` — первые 8 байт FileIdentity = inode backend,
design D6) и watcher на `ReadDirectoryChangesW` (pkg/cfprovider/watcher.go:267 —
события идентичности НЕ несут, `watchEvent{name, action}`). Существующая защита от
эхо — окно 10 с по пути (`selfEventUntil`, ingest.go:914-940) + реестр пар rename
(ingest.go:944-975, уже identity-подход для переносов) + перевставка окна от
завершения мутации (`rearmSelfEvents`, events_apply.go:234-246). Окно слепо к
авторству события: глотает и эхо, и реальную правку/удаление пользователя того же
пути (класс R1), и само становится орудием зомби-гонки 11.12.

Реестр собственных мутаций — надстройка над окном, не замена: он знает, ЧТО мы
мутировали (какие идентичности удалены/размещены), и решает по совпадению
идентичности/живости/счётчика; окно остаётся фолбэком для сигналов без записи и
без идентичности.

## Component Map

- `selfMutationRecord` (pkg/cfprovider/ingest.go, рядом с :914-940):
  `removedID` (inode удалённого нашей мутацией; 0 — неизвестна), `placedID`
  (inode размещённого; 0 — неизвестна), `settled` (false — мутация в полёте),
  `placed` (после мутации по пути жив размещённый нами объект),
  `removalPending` (сколько эхо REMOVED ожидается), `until time.Time`.
- `p.selfMutations map[string]*selfMutationRecord` (provider.go, рядом с :189-200)
  под `selfEventMu` (тот же домен блокировки, короткие критические секции).
- API: `markSelfMutation(fsPath, removedID, expectRemoved)` — ДО syscall;
  `settleSelfMutation(fsPath, removed bool, placedID uint64, placed bool)` — ПОСЛЕ;
  `selfMutationGate(fsPath, kind, fileID, alive) → echo|real|undecided`.
- Часы — `ingestClock` (ingest.go:375-381, инъекция fakeClock в тестах);
  ленивое истечение по образцу `selfEventSuppressed` (:920-932).
- Идентичность ответа: `classifyIdentityInfo` (pkg/cfprovider/identity.go:73-85)
  расширяется возвратом `identity uint64` (`InodeIdentity()` того же ответа,
  cfapi/identity.go:78-84) и `known bool` (сентинел «не плейсхолдер»);
  `placeholderSyncState` (ingest.go:991-996) и `boundedSyncState` (:1180)
  прокидывают без второго запроса `istore.StandardInfo`.
- Потребители гейта: `classifyNotifyClose` (:1138-1142), `handleLocalRemoved`
  (:699-701), `deletePlaceholderCore` (:1916-1918).

## Execution Flow

Гейт решает только при ЖИВОЙ завершённой записи; иначе/undecided — окно.
Обозначения: R — запись, X — идентичность сигнала (`FileID`), alive — Lstat.

Сигналы удаления (removal: watcher REMOVED, NOTIFY-delete, close-deleted):

| Условие | Вердикт |
|---|---|
| R нет или истекла | undecided → окно |
| R объявлена, не завершена | echo (для REMOVED: счётчик −1) |
| R завершена, `placed`, путь существует | echo |
| R завершена, `placed`, путь отсутствует | **real** — R1 |
| R завершена, `placed`, живость неизвестна (ошибка Lstat, не not-exist) | undecided → окно |
| R завершена, не `placed`, X = 0 (REMOVED) | счётчик > 0 → echo, счётчик −1; иначе **real** |
| R завершена, не `placed`, X ≠ 0, `removedID` = 0 | undecided → окно |
| R завершена, не `placed`, X = `removedID` | echo |
| R завершена, не `placed`, X ≠ `removedID` | **real** |

Сигналы close (classifyNotifyClose; подавление сегодня только при `fromWatcher`):

| Условие | Вердикт |
|---|---|
| R нет, или объявлена и не завершена | undecided → окно (как сейчас, до запроса) |
| X ≠ 0: X = `placedID` или X = `removedID` | undecided → окно (до запроса, ноль I/O) |
| X ≠ 0, чужая | **real** (до запроса) — окно не применяется |
| X = 0, R завершена | решение ОТЛОЖЕНО до единственного STANDARD-запроса :1180: сентинел «не плейсхолдер» → **real**; identity известна и чужая → **real**; identity совпала или неизвестна → окно |
| X = 0, R нет или в полёте | окно как сейчас (до запроса) |

Точки постановки: запись объявляется до syscall мутации и завершается после неё —
в тех же местах, где сегодня `markSelfEvent`/`rearmSelfEvents`. Применитель:
обработчики событий собирают факты (пути, removedID, placedID, placed), `rearmSelfEvents`
(events_apply.go:234-246) дополнительно завершает записи при `verdictApplied`;
rename — обе части пары (снятие цели :1100 — removedID цели, перенос :1118-1124 —
removedID по новому пути + placedID по нему). Не-applier сайты завершают записи
вслую: finalize replace-after-upload (ingest.go:2811 — removedID задачи,
placedID backend-inode выгруженного), коммит FETCH-гидрации (:1281 — placed:
inode не меняется), ремонт гварда (:1331), `createEntry` (placeholders.go:251 —
placedID = e.Inode после создания), walk removeGhost (events_walk.go:274 — removed),
конфликтная копия (events_conflict.go:98 — remove источника + rename; обратная пара
отката :110), in-place ревалидации через `revalidatePlaceholder` (events_apply.go:757 —
placed, identity не меняется).

Лог: в строке исхода `suppressed` добавляется причина
`identity` (совпадение FileID) / `liveness` (placed жив) / `pending` (мутация в полёте)
/ `window` (фолбэк окна); значения `deleteOutcome` не меняются.

## Invariants

- К фильтру — ровно один STANDARD-запрос на сигнал close; к backend — ноль обращений
  ради решения реестра (R2 цел); новых Cf*-вызовов нет; `os.Lstat` — только для
  removal-сигнала при живой завершённой записи с `placed` (≤ окно после своей мутации).
- Существующие тесты супрессии остаются зелёными без правок: они ставят окно через
  `markSelfEvent` без записей реестра → гейт возвращает undecided → окно решает как
  раньше (сценарий «No record falls back to path window»).
- `markSelfEvent`/`selfEventSuppressed`/`selfRename*`/stuck-реестр/`skipKnownUnchanged`/
  `finalizeIngest`/`knownPlaceholder` не меняются.
- Эхо порождается syscall мутации → объявление ДО syscall исключает «эхо раньше записи»
  по построению; счётчик REMOVED уменьшается уже в фазе «объявлена».
- Одна мутация даёт несколько эхо → запись живёт до TTL, consume-once только у счётчика.
- Мутация дольше окна: запись «в полёте» истекает → поведение деградирует к сегодняшнему.

## Decisions & Rationale

- D1. Два слоя, реестр первым: решает точечно по идентичности; окно — фолбэк без
  изменений (риск регрессии минимален, все существующие тесты живы).
- D2. Запись до syscall / завершение после — по образцу `markSelfRename`
  (events_apply.go:1118-1119); сниматься при первом совпадении нельзя: одна мутация
  порождает несколько эхо (REMOVED + close).
- D3. Вердиктные таблицы (см. Execution Flow): identity-совпадение — echo; чужая
  идентичность или отсутствие пути при живом размещённом — real; остальное — окно.
- D4. Идентичность close из `FileID` (нулевой I/O) или из ответа уже выполняемого
  STANDARD-запроса; отклонена обёртка `CfGetPlaceholderIdentity` (второй запрос
  ломает бюджет).
- D5. Живость — один `os.Lstat`, единственное исключение из бюджета; только removal
  при живой записи с `placed`; ошибка кроме not-exist → undecided (Windows
  delete-pending даёт неоднозначность — решение уходит окну, удаление доедет по NOTIFY).
- D6. Счётчик REMOVED consume-once: первое лишнее REMOVED после собственного эха —
  real (потеря эхо из-за переполнения буфера watcher'а окном ограничена 10 с и
  подстрахована NOTIFY-путём).
- D7. Пользователь удаляет объект между объявлением и нашим syscall: его REMOVED
  съедается счётчиком — конечное состояние совпадает с целью мутации, потери нет.
- D8. Решения владельца по open questions (13.12, по рекомендациям архитектора в
  рамках GO на конвейер): Q1 правка того же объекта в окне — остаётся на окне,
  вне change; Q2 walk/конфликтные точки — записи ставятся (единый grep-инвариант);
  Q3 приёмка — живой стенд A1-A4 до archive; Q4 причина супрессии — в лог.
  Q5 (сохраняет ли платформа inode при перезаписи) — информационный, на корректность
  не влияет; Q6 — сломавшийся тест разбирать по месту, вслепую не править.
- D9. Сайты постановки взяты из дословной инвентаризации markSelfEvent
  (включая `createEntry` — размещающая мутация того же инварианта).

## Integration Points

- `classifyNotifyClose` ingest.go:1124 (супрессия :1138-1142 только при fromWatcher;
  callback-путь окном не глохнет — не меняется), STANDARD-запрос :1180.
- `handleLocalRemoved` ingest.go:693 (окно :699-701).
- `deletePlaceholderCore` ingest.go:1900 (окно :1916-1918, исход :1875);
  NOTIFY-delete диспетчер идёт напрямую (ingest.go:1429/:1453 → notifyDeletePath
  :1852-1858), минуя классификатор.
- `rearmSelfEvents` events_apply.go:239 (вызов :228 при verdictApplied);
  сайты :757/:855/:963/:1100/:1118-1124/:1383/:1469/:1502-1506,
  events_conflict.go:98/:110, events_walk.go:274, freshness.go:278-285,
  placeholders.go:245-251, ingest.go:1279-1282/:1329-1332/:2803-2821.
- `classifyIdentityInfo` pkg/cfprovider/identity.go:73-85; identity-аксессоры
  pkg/cfapi/identity.go:67-106 (без изменений).

## Open Questions

- Q1 (вынесено в Non-goals): правка того же объекта в окне — дискриминатор версии
  (size/mtime из того же STANDARD-ответа) отдельным change при необходимости.
- Q5: сохраняет ли платформа inode при перезаписи — влияет только на частоту ветки
  живости; уточнить наблюдением после релиза.
- Хронология гонки 11.12 подтверждена дословно (archive/2026-12-11-cfapi-close-completion-deleted/
  tasks.md:33-51): эхо/зомби-окно сегодня не различает авторство — закрывается D3.

## Apply-заметки (13.12)

Apply **4452fbfe** (поверх propose ec704b3c; 12 файлов, +1073/−49, только pkg/cfprovider;
431→445 top-level тестов зелёных; прежние тесты супрессии без правок, D8/Q6 не
потребовался). Отклонения от design:

1. Гейт возвращает четвёртый вердикт `gateDeferred` — строка close-таблицы
   «X=0, R завершена» (решение отложено до STANDARD-запроса) не выражается
   тройкой echo/real/undecided; сигнатура `selfMutationGate(fsPath, kind, fileID,
   alive) → (verdict, reason)` — reason для лога (задача 3.4).
2. Reason-токен `counter` сверх перечня identity/liveness/pending/window — echo
   по счётчику consume-once (D6) не является ни identity, ни pending; значения
   `deleteOutcome` не менялись (grep-стабильность сохранена).
3. Живость подаётся потребителем через хелпер `selfMutationAlive(fsPath)`
   (registry-guided Lstat — инвариант «Lstat только при живой завершённой
   placed-записи» соблюдён структурно; delete-pending → unknown по D5). alive
   вычисляется до вызова гейта — два коротких взятия selfEventMu; TOCTOU
   безвреден (деградация к окну).
4. `deletePlaceholderCore` получил параметр `sigFileID` — идентичность сигнала =
   FileID задания, не резолв-инод вызывающего (иначе X ошибочно совпадал бы с
   identity записи при FileID=0).
5. Grep-инвариант (задача 4.4): все 15 markSelfEvent-сайтов (18 вызовов, 2 в
   rearm) имеют объявление+завершение записи; необъяснённых исключений нет.

Инцидент базового прогона: самый первый baseline-прогон упал (FAIL без имени —
вывод усечён tail), три последующих полных прогона зелёные — оценён
пре-существующим флейком, не связанным с change.

**Ревью (13.12): APPROVED** (замечаний 0 блокирующих, 1×P3): в существующую
фикстуру `fakeIngestStore` (ingest_test.go:365-368/:429) добавлены поле
`standardCalls` и инкремент в `StandardInfo` — чисто аддитивная
инструментировка, необходимая Verified-by тесту
`TestSelfMutationGate_SingleStandardRequest` («ровно один STANDARD-запрос»);
ни один существующий тест не изменён, ассерты не ослаблены. Формально это
«расширение» фикстуры, а не «добавление» из чек-листа — зафиксировано здесь.
Ревью сверило вердиктные таблицы построчно (removal 9 строк / close с
deferred-веткой), I/O-инварианты, несение поведения, 15 сайтов постановки,
имена тестов vs Verified-by; build/vet/test ревьюером перепрогнаны (445).
