# Design: cfapi-close-sign-post

## Точка

`classifyNotifyClose` (ingest.go:1119): `:1164` — `isPlaceholder, inSync, _, err :=
p.boundedSyncState(ctx, local)` → снять `_` с modified (четвёртый результат, I/O
нулевой). `:1190-1193` (in-sync-skip) — сузить:

```go
if isPlaceholder && inSync && !isUntrackedLocalEdit(inSync, modified) {
    logger.Debugf("close completion %s: placeholder in sync -> ignore", fsPath)
    return ingestTask{}, false
}
```

In-sync с признаком проваливается к `:1194` — существующий путь постановки (роутер
`db.submit` / `queueUpload` с дедупом журнала). Предикат `isUntrackedLocalEdit`
(freshness.go:55) переиспользуется.

## Pending-путь (`:1150-1156`)

Сегодня `commitHydrationAfterClose == true` завершает классификацию до `:1164`.
Если пользователь записал в файл в ходе сессии гидрации без изменения размера,
подпись коммита совпадает, коммит вернёт true — правка потеряется. Правка:

```go
if entry, pending := p.needsResize.Pending(key); pending {
    _, inSyncPre, modifiedPre, perr := p.boundedSyncState(ctx, local)
    preSuspect := perr == nil && isUntrackedLocalEdit(inSyncPre, modifiedPre)
    if p.commitHydrationAfterClose(ctx, fsPath, key, entry) && !preSuspect {
        ... return ingestTask{}, false
    }
    // commit=false ИЛИ preSuspect — провал к классификации (:1164), где правило одно
}
```

Конструкция не зависит от того, сбрасывает ли Update коммита modified (P-c) —
признак зафиксирован до коммита. Цена — одно чтение на редком Pending-пути.
(Если commit=false при preSuspect и фильтр ещё держит pending — задача уйдёт, воркер
перечитает признак и перерарбитрирует; запись регистра до TTL/Commit накрывается
гвардом runIngest :2516-2532.)

## Спека-конфликт с «Коммитом FETCH-гидрации»

Сценарии «Закрытие, плейсхолдер остался in-sync» / «Закрытие, плейсхолдер усечён до
устаревшего размера» заканчиваются «...задача выгрузки не создаётся» — при признаке
(правка в ходе сессии) теперь задача ставится. Оговорка вносится в THEN этих
сценариев (дельтой MODIFIED «Коммит FETCH-гидрации»: тело не меняется, все сценарии
по именам). Тело «Классификация close-completion…» сжимается до не-роста относительно
текущего SoT-тела (валидатор 2.2.0).

## Тест-модель (T-серия, рядом с C1)

| Код | Условие | Ожидание |
|---|---|---|
| T1 | In-sync, modified=15, без Pending, FileSize любой | одна задача через путь :1194; 0 Update, 0 SetInSyncState; listCalls=0; регресс-строки: таймаут (:1176) и отказ чтения (:1187) — прежнее поведение |
| T2 | In-sync, modified=0, FileSize ненулевой | = C1 без изменений (якорь негатива; в фикстуре C1 задать modified=0 явно) |
| T3 | Pending, commit=true, признак до коммита | коммит один раз; задача поставлена после; listCalls=0 |
| T4 | Pending, commit=false, in-sync, modified>0 | задача, не ignore |
| T5 | Pending, commit=true, без признака | ignore; 0 задач (чистая гидрация читателя) |
| T6 | Серия close одного пути с признаком | одна задача (дедуп журнала); после исхода (modified=0 в fake) новых нет |

Fake: ModifiedDataSize в StandardInfo харнесса close-пути; управление Pending;
управляемый результат commitHydrationAfterClose (реюз фикстур hotfix-серии F +
closeCommitFixture :5386). C1 не расширять (якорь негатива) — T1 рядом.

## Риски

- Р-1: readOnly-ветка `:1120` первая — close читателя с признаком в read-only
  режиме отсекается до классификации (ожидаемо: read-only не выгружает; T1/T4
  тестируются на обычном режиме).
- Р-2: серия close — дедуп журнала даёт одну задачу; после исхода гейта признак
  исчезает (выгрузка) либо файл остаётся подозрением (skip-исходы — каждая серия
  даёт один List в воркере; зависимость от решения L2 «equal+modified → выгрузка» —
  при выгрузке схождение с первого раза).
- Р-3: watcher-супрессия 10с — вне change (proposal Non-goals).
- Р-4: P-c (сбрасывает ли Update коммита modified) — конструкция Pending-пути от
  него независима; семантика фиксируется юнит-тестом fetch-commitment.

## Apply-заметки (13.12)

Фактические решения apply (тела дельты не менялись):

- **Классификация (1.1)**: ровно по эскизу — `modified` связан, skip сужен
  `!isUntrackedLocalEdit(inSync, modified)`; существующая постановка `:1194`
  без своего queueUpload. Комментарии classifyNotifyClose (шапка функции,
  блок Pending, блок классификации) переписаны на актуальные.
- **Pending-путь (2.1)**: ровно по эскизу — pre-check `boundedSyncState` до
  `commitHydrationAfterClose`, `preSuspect := preErr == nil &&
  isUntrackedLocalEdit(...)`, ignore-return при `commit && !preSuspect`.
  Существующие close-commit тесты (verify/force/no-signature/pinned/
  backend-error) остались зелёными без правок: их pre-check читает
  STANDARD-запись с modified=0 либо отсутствующую (не подозрение).
- **listCalls в T3/T4 = 1, а не 0**: эскизная таблица ожидала 0, но
  `commitHydrationAfterClose` обязан сделать stat свежей записи
  (`backendEntryStat` → один `List`) на ЛЮБОМ исходе, включая skip.
  Ассерты ужесточены до «ровно 1 = только stat коммита»: pre-check и
  классификация/постановка backend не читают (прибавка нулевая,
  R2-прецедент цел). listCalls=0 дословно держится в T1 (без Pending) и T6.
- **T6, вторая фаза**: после исхода (setModified 0) close даёт
  `classifyNotifyClose → ok=false` — submit'а в коалисер НЕТ вообще,
  поэтому ожидание через счётчики коалисера (Received/FiredConsumed)
  неприменимо; исход фиксируется прямой проверкой ok=false + assertNoTask.
- **T2**: C1 не расширялся — в его фикстуре только явный
  `store.setModified(t, local, 0)` (якорь негатива) и комментарий; ассерты
  не тронуты.
- **Регресс-строки таймаута/отказа чтения** (T1, tasks 1.1): прежними
  тестами (TestClassifyStateQueryTimeoutKeepsRouterAlive, plain→upload)
  — новых под-сценариев в T1 не заводилось.
- **Приёмка (5.1)**: build OK; vet — `./pkg/cfprovider/...` и `./pkg/cfapi/...`
  чисто; vet `./...` с тегами на Windows спотыкается о внешний модуль
  go-fuse (пре-существующее, вне change). Полный прогон: 430 top-level
  PASS (было 426 = 425 PASS + 1 SKIP; +5 новых top-level: T1, T3-T6) +
  1 SKIP, новые T1 (с двумя сабтестами FileSize) и T3-T6
  зелёные; пре-флейков не наблюдалось. `openspec validate --strict` —
  valid (5.3 не тикается — стенд владельца).
