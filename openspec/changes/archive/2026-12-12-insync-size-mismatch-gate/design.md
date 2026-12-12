# Design: insync-size-mismatch-gate

Дизайн архитектора (консолидированная версия 12.12) с решениями владельца:
D-relax включён; точка фикса — гейт :2033 (не сброс в walk); лечение на walk-триггерах
для v3.0.16; ограничения (same-size, freshAmbiguous ±2с, clock-skew >2с) приняты.

## 1. Стратегия детекции

Walk — детектор (уже существует, 0 RPC в walk-горутине), воркер — исполнитель.
Live-time в classify выключен (решение владельца + фактура: `job.FileSize > 0` не
отличает запись от чтения; watcher-путь строит job с FileSize=0, watcher.go:413;
слияние коалисера только по lower(path)). Скоуп: гейт чинит весь класс
walk-детектированных local-newer in-sync расхождений, включая правки при выключенном
serve. Время жизни расхождения ограничено walk-триггерами (старт serve / RunWalk по
триггерам подписки); follow-up — отложенная верификация по write-событиям (вне скоупа).

## 2. Сравнение

Предикт — **готовый `compareVersion == freshLocalNewer`** (freshness.go:72-92):
размер строго, mtime новее более чем на freshMtimeSlack=2с; бэкенд-сторона —
BackendEntry из свежего List (BackendFS.List/ReaddirPlus), локальная — `StatOf`.
Size-only снят (чужая правка, ещё не применённая локально, выглядит так же — гейт
повторяет решение walk на свежем List, строго консервативнее walk). Hash нет
(гидрация всего дерева). Поля CFPlaceholderStandardInfo как детектор — нет (семантика
в дефекте не проверена; OnDiskDataSize не равен логическому размеру).
**Ограничения (приняты владельцем)**: freshAmbiguous (правка в пределах 2с от mtime
синхронизированной версии) и same-size правки не ловятся; перезапись чужой правки при
перекосе часов >2с — остаточный риск R3.

## 3. Точка фикса: гейт :2033 в runIngest (P2)

| | P1: сброс в freshness перед queueUpload | P2: гейт :2033 |
|---|---|---|
| Основание решения | Листинг walk-а, может быть устаревшим | Свежий List в момент исполнения |
| Устаревший листинг | Ложный сброс и лишняя выгрузка | Равные размеры → пропуск, состояние не тронуто |
| Живой держатель | Сброс блокирует walk-горутину; неуспех → лечения нет | Воркер под бюджетом; задача идёт дальше по бюджетам |
| Блокировки | Нет uploadPathLock, гонка с идущей выгрузкой пути | Под uploadPathLock (:1977) |
| Кэш boundedSyncState | Может вернуть in-sync на :1986 | Не зависит: продолжаем явно |
| Покрытие постановщиков | Только помнящие сброс | Все сходятся в runIngest |
| Совместимость с D-relax | Нет (ложные сбросы на устаревших листингах) | Да |

**Механизм сброса**: `SetInSyncStateByPath(path, InSyncStateNotInSync)`
(pkg/cfapi/operations.go:358, consts.go:288 — биндинг существует, пользователей нет;
grep NotInSync|ClearInSync вне тестов — только чтение cleanup.go:815). Не
UpdateFlagClearInSync (тот же CfOpenFileWithOplock с лишними полями), не Revert
(теряется identity). Обёртка — новая bounded-обёртка сброса рядом с setInSyncBounded
(ingest.go:2504): та же морфология callWithBudget + бюджет ingestFinalizeBudget;
setInSyncBounded шлёт только InSync (:2508 — `p.istore.SetInSync(local)`), для сброса
нужен путь к SetInSyncStateByPath с состоянием (см. E2).

**Последовательность**:
1. Walk: isPh, inSync, freshLocalNewer → queueUpload (freshness.go:189-191).
2. queueUpload: db.reqs (:713) либо fallback journalAdd(OpUpload) (:718).
3. Воркер: uploadPathLock (:1977) → повторная классификация (:1986 — БЕЗ кэша,
   честный STANDARD) → in-sync.
4. Гейт: StatOf + backendEntryStat + compareVersion:
   - не freshLocalNewer (equal/backendNewer/ambiguous, ошибки Stat/List, не-файл) →
     `return nil` как сегодня, состояние не тронуто;
   - freshLocalNewer → лог `[insync_size_mismatch_gate] path local=N backend=M` →
     сброс NotInSync под бюджетом (гард ingestStuckGate — R4) → продолжать как
     not-in-sync (`inSync = false`).
5. Далее без изменений: кулдаун (:2042) → реестр stuck (:2050) → открытие (:2059) →
   gateKnown/skipKnownUnchanged (:2119: бэкенд 6 vs локально 23 → mismatch →
   выгрузка) → finalize → честный MarkInSync.

**Под живым держателем**: сброс через CfOpenFileWithOplock блокируется — таймаут
бюджета, лог `[insync_reset_failed]`, задача не прерывается (продолжается по бюджетам
выгрузки; записи stuck для сброса не ставится). Запись журнала остаётся до успешной
выгрузки (stuckSourceOutcome:639 дедуп-журналирование сохраняется).

**R4 (уточнено донором)**: реальный конфликт — поздно приземляющийся брошенный
SetInSync (№4) поверх нашего NotInSync: late-горутина снимает запись реестра
(:2510), но эффект CfSetInSyncState применён фильтром. Защита: гард
`ingestStuckGate(key)` ПЕРЕД сбросом (паттерн events_apply.go:1118-1120) — тест G10.
Повторная классификация честная (E5: кэша в boundedSyncState нет) — если брошенный
SetInSync приземлился, retry увидит inSync=true и закроет цикл skip'ом, петли нет.
Граничный случай TTL 30м (вызов всё ещё висит, гард перестал защищать) — принят.

**Classify и J1**: classify не трогается (R2-прецедент); J1
(TestJournalReplayUploadHitsGateSkip :4101-4129) структурно не затронут — до гейта
:2119 можно дойти, только миновав in-sync-ветку :2033, правка внутри неё сохраняет
return nil для недоказанных случаев.

Эскиз (не финальный код; скобки всегда):

```go
if isPlaceholder && inSync {
    diverged, localSize, beSize, err := p.verifyInsyncDivergence(ctx, task)
    if err != nil || !diverged {
        return nil // как сегодня
    }
    logger.Infof("[insync_size_mismatch_gate] path=%s local=%d backend=%d", task.fsPath, localSize, beSize)
    if !p.ingestStuckGate(task.key) {
        if err := p.setInSyncStateBounded(ctx, task.key, task.local); err != nil {
            logger.Warnf("[insync_reset_failed] path=%s err=%v", task.fsPath, err)
        }
    }
    inSync = false
}
```

## 4. D-relax (подписной режим, решение владельца)

Ветка D15 (freshness.go:183-188): условие `p.events != nil && identityOwn &&
!journal.HasOpsFor(rel)` перестаёт skip-ать — падение в :189-191 (queueUpload на
воркер-верификацию); `cntStaleListing` сохраняется как диагностика. Безопасность
обеспечивает гейт: сценарий D15 «откат сервера его же контентом» — применитель
довёл плейсхолдер до новой серверной версии (mtime свежее устаревшего листинга) —
на свежем List даёт равные размеры → skip без сброса и без выгрузки.

SoT: требование «Сверка при старте» — MODIFIED сценария «Устаревший листинг не
вызывает выгрузку» (spec.md:754-757): THEN меняется на «задача поставлена в очередь
выгрузки для воркер-верификации, счётчик stale_listing увеличен»; тело SHALL (где
D15-исключения нет) не меняется. Сценарий «Призрак удаляется полным обходом»
(companion removeGhost) не затрагивается. Тест events_walk_test.go:621-663
адаптируется (D1).

## 5. Точки изменения

- ingest.go: verifyInsyncDivergence (StatOf + backendEntryStat + compareVersion) +
  правка ветки :2033 + новая bounded-обёртка сброса (рядом :2504; state-параметр —
  через расширение ingestStore методом SetInSyncState(path, state) → osStore →
  cfapi.SetInSyncStateByPath, либо прямая cfapi-обёртка в провайдере — решение
  кодера по минимальности, зафиксировать в tasks).
- freshness.go: D-relax ветка.
- Тесты: ingest_test.go, ingest_budget_test.go, events_walk_test.go,
  расширение fakeIngestStore.

Замечания донора кодеру: смещения строк после be72ebd5 (finalizeIngest :2317,
setInSyncBounded :2354); бюджет на List в гейте отсутствует (каждый hit = полный
ReaddirPlus каталога — частота редка по построению; memo не делать, зафиксировать
в комментариях).

## 6. Тест-контракт

| ID | Тест | Ожидание |
|---|---|---|
| G1 | TestRunIngestInSyncLocalNewerResetsAndUploads | 23/6, mtime новее >2с → сброс NotInSync, выгрузка (образец gateRealUploadOnce :3718), итог InSync |
| G2 | TestRunIngestInSyncSameSizeSkips | 6/6 → nil, без сброса |
| G3 | TestRunIngestInSyncRemoteNewerSkips | бэкенд новее → nil |
| G4 | TestRunIngestInSyncAmbiguousSkips | размер разошёлся, |Δmtime| ≤2с → nil |
| G5-G7 | ...BackendMissingSkips / ...ListErrorSkips / ...LocalStatErrorSkips | nil, без сброса |
| G8 | TestRunIngestInSyncStaleListingFreshListEqualSkips | свежий List равен локальному → nil, состояние не тронуто |
| G9 | TestRunIngestInSyncResetBudgetTimeoutStillUploads | сброс вернул бюджет → выгрузка не заблокирована |
| G10 | TestRunIngestInSyncPathInStuckRegistryNoResetAttempt | сброс не вызывается (гард stuck) |
| G11 | TestRunIngestInSyncMismatchIgnoresJobFileSize | FileSize=0 не мешает (детекция в воркере) |
| G12 | TestRunIngestInSyncDuplicateAfterUploadSkips | вторая задача → nil |
| R1 | TestJournalReplayUploadInSyncLocalNewerReachesUpload | OpUpload → выгрузка, Ack один раз; на базовой линии красный |
| W1 | TestWalkLocalNewerInSyncReachesUploadThroughWorker | checkFreshness → db.reqs → runIngest → выгрузка |
| C1 | TestClassifyNotifyCloseInSyncIgnoresFileSize | 0 задач при любом FileSize |
| D1 | адаптация events_walk_test.go:621-663 | постановка на проверку, cntStaleListing растёт |

Остаются зелёными без правок: ingest_test.go:983-991, J1, G1-G8 dd74ad51,
TestCheckFreshnessLocalNewerQueuesUpload. Фейк: расширение fakeIngestStore (запись
вызовов сброса с состоянием; сброс с бюджет-ошибкой; OnDiskDataSize — образцы :617-630,
:1839). Как читать db.reqs и вызывать runIngest — E15 (freshness_test.go:210-232,
gate-шаблон :3786+).

## 7. Стенд

**Условия**: файл в каталоге, который уже есть в бэкенде (EXP-B рецепт; новый
локальный каталог не использовать — parent-ENOENT). После синхронизации файла
выждать ≥10с. Хелпер cfoplock-helper.exe.

**Базовая линия (до apply)**: B-1 грант+append 6→23 → «placeholder in sync ->
ignore», бэкенд 6; B-2 без подписки: триггер walk (рестарт serve) → «local newer;
upload queued», выгрузки нет, бэкенд 6; B-3 с подпиской: cntStaleListing растёт,
постановки нет.

**Сборка B — PASS-маркеры**: N-вариант (p.events==nil): PASS-N1 «local newer;
upload queued»; PASS-N2 `[insync_size_mismatch_gate]`; PASS-N3 «uploaded 23 bytes»;
PASS-N4 бэкенд 23, InSync после finalize. S-вариант (подписной, D-relax): те же
маркеры через RunWalk-триггер. PASS-5: следующая правка уходит обычной задачей;
PASS-6 (с держателем): walk не зависает, Ack без выгрузки нет, лечение после
освобождения; PASS-7 (контроль): здоровый файл — без срабатываний гейта.

**Измерять**: время от триггера до «uploaded 23 bytes»; длительность сброса с
держателем и без; число List в гейте за walk.

## 8. Риски

| # | Риск | Ответ |
|---|---|---|
| R1 | D15 маскирует дефект в подписном режиме | D-relax (решение владельца) |
| R2 | Пачка реальных невыгруженных правок на первом walk | Целевое поведение; воркер+кулдаун; мерять PASS-7 |
| R3 | Перезапись чужой правки при перекосе часов >2с | Принято (владелец); гейт консервативнее walk |
| R4 | Брошенный SetInSync (№4) поверх нашего NotInSync | Гард ingestStuckGate перед сбросом; повторная классификация честная (E5) |
| R5 | freshAmbiguous и same-size | Документированные ограничения (владелец) |
| R6 | Сброс блокируется живым оплоком | Только воркер под бюджетом; walk не блокируется |
| R7 | List на каждый in-sync skip | Редко по построению; memo не делать (зафиксировать) |
| R8 | Промежуточная выгрузка в сессии записи | Только если фильтр сбрасывает in-sync при close, а не при записи; проба |
| R9 | Залипшая правка + затем чужая — populate может перезаписать локальную | Не адресовано (вне скоупа) |

## Non-goals

Hash-сверка; size-only детекция в classify; live-верификация по write-событиям;
периодический walk; правки classify/роутера; гейт dd74ad51 и семантика J1;
freshAmbiguous и same-size; конфликты с чужой правкой; RevertPlaceholder; новые
локальные каталоги (parent-ENOENT); детекция оплоков; UI/инсталлятор.

## Фактура для кодера (доноры)

E2: setInSyncBounded ingest.go:2504 (key, local, logPath; бюджет ingestFinalizeBudget
30с; таймаут → ingestStuckMark(key, finalize) + errSourceStuck; late → clear);
реестр stuck: ingestStuckKey :450, Mark :457 (≤1), Clear :469, Live :485 (TTL 30м),
Gate :507; для сброса — новая обёртка с состоянием (SetInSyncStateByPath — cfapi
operations.go:358, consts.go:288 InSyncStateNotInSync=0); ingestStore не имеет
SetInSyncState — расширение интерфейса или прямой cfapi-вызов в провайдере.
E3: uploadPathLock :1977; классификация :1986; in-sync skip :2033-2036; кулдаун
:2042 (read-only предиката нет — read-only отфильтрован в classify :1066-1069);
stuck-гейт :2050; открытие :2059; gateKnown :2119; backendEntryStat :1409-1424 —
свежий List каждый раз, мемо нет.
E5: boundedSyncState :1007-1049 БЕЗ кэша — честный STANDARD 3с каждый вызов.
E8: journal: nil→Ack :617-621; permanent→Ack+drop :622-626; прочее (stuck/blocked) →
RotateToTail :632, 8 ротаций → giving up за цикл :634-637; stuckSourceOutcome
сам дедуп-журналирует OpUpload (ingest.go:630-641, :639).
E14/E15: фикстуры J1 (:4101-4129, gateRealUploadOnce :3718 — реальная
последовательность WriteFile→Chtimes→runIngest→финализация), divergedStore
(freshness_test.go:195-205), db.reqs чтение (:225-228), runIngest-шаблон :3786+,
notifyJournalTestProvider :1882.
E10: indexRecord {Ino, Path} — size/mtime НЕ хранятся; гейт без List невозможен.
D15: origin add-cfapi-events-consumer design.md:311-330; сценарий SoT «Устаревший
листинг не вызывает выгрузку» spec.md:754-757; тест events_walk_test.go:621-663.
