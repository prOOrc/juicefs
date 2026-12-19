# Design: fix-cfapi-dehydrate-lazy-open

Мотивация — proposal.md («Why»), поведенческий контракт —
specs/domain-cfapi-provider/spec.md (дельта к change
`add-cfapi-dehydrate-primitive`). Здесь — как это устроено и чем решается
вопрос «monolith-вид + 120 с». Все имена, помеченные `[НОВЫЙ]`, вводятся этим
change; остальные существуют в репозитории (сверены по HEAD 311d27d4).
**Коррекция 19.12.2026** (следующий раздел) имеет приоритет над остальным
текстом: места, опиравшиеся на прежние факты 1–5, помечены «Коррекция 19.12».

## Коррекция 19.12.2026 (по доказанной матрице стенда)

Раздел записан после гейтов 19.12.2026 04:30–05:30 (A/B/A, три движка, четыре
регистрации). Дельта-спеки этого change не меняется.

### Что доказано

| # | Факт |
|---|---|
| К1 | «Monolith-вид 5/5», «stall ~121 с на каждое открытие», «self-recall при выходе», «in use ~14 с после update» — артефакты Microsoft Defender real-time protection на sync root БЕЗ path-exclusion (stall 120,5–121,3 с на каждом открытии, 5/5 файлов, на движках exp3/exp2/line). С исключением пути: update-дегидрированный файл открывается чужим процессом за 11–12 мс (3/3; ranged FETCH, alloc=0), чтение 64 КиБ ~0,8 с, self-recall 0/3, «in use» нет. Страдают и никогда не дегидрированные плейсхолдеры — состояние плейсхолдера не при чём; «ленивость только у `createEntry`» — артефакт пробы |
| К2 | Механизм: AV-скан при открытии → cldflt требует ВЕСЬ файл (`RequiredLength == FileSize`, инициатор = opener) → движок отвечает < 1,5 с успехом → при `STREAMING_ALLOWED` данные не сохраняются → 2 × 60 с таймауты → ranged FETCH с `0x8007018e` → открытие возвращается через ~121 с |
| К3 | Модификаторы политики не лечат: 0x8 (`ALLOW_FULL_RESTART_HYDRATION`), 0x4 (`AUTO_DEHYDRATION_ALLOWED`), Partial — stall сохраняется; modifier 0x0 (без streaming) — полная гидратация за ~12 с на первом открытии (неприемлемо). `CfDehydratePlaceholder` — легаси, блокируется |
| К4 | Хендл `CfOpenFileWithOplock` — ProtectedHandle (cfapi.h): не Win32-хендл (`GetHandleInformation`/`CloseHandle` → ERROR_INVALID_HANDLE 6, счётчик дескрипторов процесса при открытии не меняется); незакрытый защищённый хендл — утечка ~3 дескрипторов ядра; закрывать только `CfCloseHandle`. Расхождение Go/.NET и «с `CfCloseHandle` — 120 с stall, с kernel `CloseHandle` — ленивый вид» — тоже артефакты Defender (kernel `CloseHandle` был no-op) |
| К5 | Живой круг на линейном движке 311d27d4 с исключённым Defender: create → upload → hydrate (9,3 с / 72 МиБ) → dehydrate → hydrate (md5 совпал, open 11 мс) → dehydrate — 18 PASS; update-дегидратация держится (alloc=0, RECALL); «status не гидрирует» — PASS |

Доказанная матрица и диагностика AV-stall — change `fix-cfapi-av-scan-stall`
(design.md, разделы «Root Cause (факты стенда F22–F27)» и «Детектор AV-stall»;
runbook `docs/en/deployment/agio-drive-antivirus-exclusion.md`).

### Таблица решения: вердикт B(2)

| Наблюдение | Прежняя трактовка | Трактовка 19.12 | Решение |
|---|---|---|---|
| Первый data-open зависает на ~120 с, monolith FETCH | «Monolith-вид» плейсхолдера после update; кандидат — способ закрытия гейта | AV-stall: Defender без path-exclusion (К1, К2) | **Update-рецепт достаточен БЕЗ AV — вердикт B(2) подтверждён.** Follow-up «пересозданием в serve» не открывается (отвергнут) |
| Self-recall при выходе CLI | H1 (info-запрос на хендле гейта) / H2 (повторное открытие с WRITE_ACCESS) | AV-скан при закрытии и выходе процесса под активным Defender; с исключением — 0/3 | H1/H2 как причины self-recall не подтверждены. Исправление A (опрос, правило повтора, бюджет цели) остаётся: оно устраняет безусловный второй update и держит бюджеты |
| «In use ~14 с», нечитаемое окно `0x8007017C` после update | Платформенное окно занятости | Артефакт Defender; с исключением отсутствует | Бюджет опроса 20 × 1 с остаётся запасом (первое читаемое чтение завершает опрос); калибровка — S2 |
| «С `CfCloseHandle` — 120 с, с kernel `CloseHandle` — ленивый вид» | Свойство закрывающего вызова | Артефакт: kernel `CloseHandle` над ProtectedHandle — no-op (К4) | Решение D2 «`CfCloseHandle` не вводится» основано на артефакте. **Код закрытия в этом change не меняется**; переход на `CfCloseHandle` — change `fix-cfapi-av-scan-stall` (MODIFIED требования «…перечитывает состояние на эксклюзивном хендле», сценарий «Закрытие гейта») |

### Следствия для гейтов

- **Предусловие S1–S5:** путь sync root — в исключениях Defender
  (`Add-MpPreference -ExclusionPath`); применение проверяется до прогона и
  записывается в отчёт. Без предусловия каждый открытый с data-доступом файл
  даёт AV-stall, и гейты измеряют не дегидратацию, а антивирус.
- **S6** — информационный, не критерий приёмки (раздел «Стенд-гейты»).
- Вне change: lazy-чтение сторонним процессом большого (72 МиБ) файла шло
  ~12 КиБ/с (ядро просит по 4 КиБ, ~400 мс/запрос) — с дегидратацией не связано,
  исследуется отдельно.

## Architectural Context

**Сегодня (класс P — плейсхолдер).** `dehydratePlaceholder`
(pkg/cfprovider/dehydrate.go:427-481): гейты по пути → цикл до
`DehydrateUpdateAttempts` (2): `openDehydrateGateWithRetry` (:621-641,
`CfOpenFileWithOplock(EXCLUSIVE|WRITE_ACCESS)`, ретраи по занятости 10 × 3 с) →
`dehydrateGatePhase` (:488-528: `gate.Snapshot()`, гейты identity / in-sync и
`ModifiedDataSize == 0` / ожидающая операция / pin → `SetUnpinned` →
`UpdateDehydrate`) → `gate.Close()` (kernel `CloseHandle`,
cmd/clouddrive.go:1387-1393) → пост-проверка `ops.StandardInfo(path)`.
Пост-проверка — одно чтение; **любой** его неуспех (ошибка чтения, в том числе
`0x8007017C`, нарушение контракта, либо `OnDiskDataSize > 0`) ведёт к новому
витку цикла — повторному открытию гейта и второму `CfUpdatePlaceholder`.
`cloudDriveDehydrateGate.Snapshot` (cmd/clouddrive.go:1369-1371) читает
`CfGetPlaceholderInfo` **на хендле гейта** (`PlaceholderStandardInfoByHandle`,
pkg/cfapi/gate.go:55-69).

**Факты стенда 19.12.2026** (Windows build 26300, трасса FETCH: pid/image
инициатора через CF_PROCESS_INFO; собраны основной сессией — автором change не
перепроверялись). Факты приведены как наблюдения в том виде, в каком собраны;
их интерпретация исправлена разделом «Коррекция 19.12.2026»: «monolith-вид»,
stall 120 с, self-recall, «in use до ~14 с», окно `0x8007017C` (факты 2–4) и
расхождение Go/.NET (факт 5) — артефакты Defender без path-exclusion, а не
свойства плейсхолдера или закрывающего вызова; факт 1 («ленивый вид» движковых
плейсхолдеров, ≈13 мс) — артефакт пробы: «ленивость только у `createEntry`»
(F27 там же):

| # | Факт |
|---|---|
| 1 | Плейсхолдеры движка (после выгрузки; convert-DEHYDRATE на пустом файле) — «ленивый вид»: при открытии платформа запрашивает только читаемый диапазон (FETCH len=65536, затем 4096), open ≈13 мс, данные не персистятся |
| 2 | Плейсхолдеры, дегидрированные `CfUpdatePlaceholder(DEHYDRATE\|MARK_IN_SYNC)` из .NET-харнесса (`CfOpenFileWithOplock(0x3)`): закрытие гейта `CfCloseHandle` → «monolith-вид» — первый data-open = monolith FETCH на весь файл; движок отдаёт его за <1 с (`status=0x0, hresult=0x0`), но `CreateFile` висит ровно 120 с, файл остаётся дегидрированным (данные отброшены) — 5/5. Закрытие kernel `CloseHandle` → «ленивый вид», стабилен после выхода дегидрирующего процесса, `clouddrive status` читается — 5/5. Флаги `ALLOW_PARTIAL` (до и вместе), пауза 2 с перед закрытием, post-open query — на вид не влияют |
| 3 | Прод-CLI (Go): 15/15 — CLI-процесс сам инициирует monolith implicit recall сразу после update, файл остаётся гидратированным; CLI длится 3–15 с (ретраи открытия гейта по занятости: после kernel-`CloseHandle` брошенный oplock держит файл «in use» до ~14 с). Пост-проверка сразу после update читается с `0x8007017C` → цикл делает второй update на уже дегидрированном файле |
| 4 | Эксперимент `AGIO_CF_DEHYDRATE_SNAP=query` (снимок отдельным query-хендлом вместо хендла гейта): 1/1 — self-recall нет, файл дегидрирован, `clouddrive status` = «placeholder, dehydrated (in-sync)»; при первом открытии платформа запросила monolith (вид «monolith», дальнейшее не проверено — стенд упал: истёк OIDC-токен движка) |
| 5 | Причина расхождения Go и .NET при идентичных вызовах cldapi не найдена. Defender (`MsMpEng.exe`) читает head/tail 64 КиБ дегидрированных файлов ranged-fetch'ами — первый open может удлиняться до ~1.6 с |

**Контекст платформы и движка.** Sync root регистрируется с политикой
гидрации PROGRESSIVE + `HydrationPolicyModifierStreamingAllowed`
(cmd/clouddrive.go:148-150, 581-596) — ranged FETCH является нормой, monolith
FETCH на весь файл для такой политики — исключение. Fetch-путь движка: порция
`hydrationPortion` = 8 МиБ (pkg/cfprovider/hydration.go:63), фрагмент
`fetchBlock` = 4 МиБ (fetch.go:59); комментарий fetch.go:1115-1121 фиксирует
практический таймаут фильтра 120 с — то же значение, что и stall из факта 2.
By-path STANDARD-запрос открывает файл с FILE_READ_ATTRIBUTES и полным
совместным доступом (`placeholderQueryOpenMode`, pkg/cfapi/cfapi.go:408-417) —
без data-доступа и без гидрационной семантики; в serve тот же запрос повторяется
по занятости (`placeholderSyncState`, ingest.go:1475-1503), а зависание
`CreateFile` по записи в pending-delete покрыто потолком `stateQueryTimeout`
(ingest.go:1509).

**Что принадлежит этому change.** Дефект факта 3 в коде — безусловный второй
update после неуспешной пост-проверки (dehydrate.go:473-479) и чтение
состояния на хендле гейта. На момент проектирования причина self-recall не была
доказана и работали две гипотезы. **Коррекция 19.12:** self-recall — артефакт
Defender (раздел «Коррекция 19.12.2026», К1); ни H1, ни H2 как его причина не
подтверждены. Исправление остаётся в силе по собственным основаниям — убирает
безусловный второй update по недоказанному состоянию и info-запрос с хендла
гейта. Гипотезы сохранены как история проектирования:

- **H1.** `CfGetPlaceholderInfo` на oplock-хендле с WRITE_ACCESS меняет
  состояние хендла/записи так, что следующее чтение по пути отвечает `0x17C`, а
  платформа завершает дегидратацию с отличиями от рецепта .NET-харнесса
  (эксперимент 4: без этого вызова self-recall не возник — 1/1).
- **H2.** Повторное `CfOpenFileWithOplock(EXCLUSIVE|WRITE_ACCESS)` по
  дегидрированному плейсхолдеру из чужого процесса требует гидрации данных для
  выдачи записываемого хендла — это и есть monolith implicit recall от pid
  CLI (факт 3: recall возникает «сразу после update», т.е. на втором открытии
  гейта, после ретраев по занятости).

## Goals / Non-Goals

**Goals:**

- Дегидрация из CLI-процесса эффективна: после прогона файл остаётся
  дегидрированным, CLI-процесс не инициирует FETCH.
- Ровно один `CfUpdatePlaceholder` на цель во всех исходах, кроме доказанного
  отсутствия эффекта; ни одного вызова на хендле гейта, кроме мутаций и
  закрытия.
- Гейты безопасности, классификация, коды исходов, грамматика маркеров и коды
  выхода — прежние.
- Вердикт по «monolith-вид + stall 120 с» — получен 19.12: B(2), update-рецепт
  достаточен без AV (раздел «Коррекция 19.12.2026»).

**Non-Goals:** см. proposal.md. Главное: без пересоздания записей, без правок
serve-путей и класса G, без новых флагов update и переключателей в продукте.
**Коррекция 19.12:** код закрытия гейта (kernel `CloseHandle`) в этом change не
меняется — он уже применён и проверен; переход на `CfCloseHandle` выполняет
change `fix-cfapi-av-scan-stall` (MODIFIED требования «Примитив дегидратации
перечитывает состояние на эксклюзивном хендле»). Контроль того, что после
его влития не осталось вызовов kernel `CloseHandle` над значением
`CfOpenFileWithOplock`, — в DoD самого `fix-cfapi-av-scan-stall`.

**Решение оркестратора.** Env-переключатель рецепта в продукте не нужен: A/B на
стенде — временными сборками экспериментальной ветки `exp/dehydrate-recipe`
(в линию не попадает).

## Component Map

| Компонент | Файл | Роль |
|---|---|---|
| Примитив | `pkg/cfprovider/dehydrate.go` | `dehydratePlaceholder` (опрос, бюджет цели), `verifyDehydrated` / `dehydrateVerify` `[НОВЫЙ]`, `openDehydrateGateWithRetry` (бюджет цели), константы бюджетов `[НОВЫЙ]`, контракт `DehydrateGate.Snapshot` |
| Реальные операции | `cmd/clouddrive.go` | `cloudDriveDehydrateGate` — поле `path`, `Snapshot` запросным хендлом; `cloudDriveDehydrateOps.OpenGate` передаёт путь |
| Обёртки | `pkg/cfapi/gate.go` | только комментарии: хендл `OpenDehydrateGate` не использовать для info-запросов. **Коррекция 19.12:** комментарий «`CfCloseHandle` не используется (monolith-вид 5/5)» основан на артефакте Defender и переписывается change'ом `fix-cfapi-av-scan-stall` вместе с переходом на `CfCloseHandle` |
| Тесты | `pkg/cfprovider/dehydrate_test.go`, `cmd/clouddrive_dehydrate_test.go` | см. tasks.md |

Не меняются: `pkg/cfprovider/dehydrate_cli.go`, `placeholders.go`, `ingest.go`,
`events_apply.go`, `journal.go`, `freshness.go`, `identity.go`, `broken.go`,
`pkg/cfapi/cfapi.go`, `pkg/cfapi/identity.go`, `cmd/clouddrive_other.go`.

## A. Исправление примитива

### Execution Flow

```
Dehydrate (pkg/cfprovider/dehydrate.go), класс P (плейсхолдер)
  гейты по пути: Lstat → StandardInfo → LookupIndex                 (без изменений)
  tctx := ctx + DehydrateTargetTimeout                              [НОВЫЙ: бюджет цели]
  for attempt in 1..DehydrateUpdateAttempts:
    gate := openGateWithRetry(ctx, tctx)        -- busy-бюджет 10 x 3 с И бюджет цели
    snap := gate.Snapshot()                     -- [НОВЫЙ] запросный хендл под oplock гейта
    identity == inode индекса                   иначе unknown
    in sync && ModifiedDataSize == 0            иначе not_synced
    HasPendingOp(fsPath)                        иначе not_synced
    if PinState == PINNED: gate.SetUnpinned()   иначе unpin_failed
    gate.UpdateDehydrate()                      иначе update_failed
    gate.Close()                                -- kernel CloseHandle (код этого change;
                                                --   переход на CfCloseHandle -- fix-cfapi-av-scan-stall)
    verify := verifyDehydrated(ctx, tctx)       -- [НОВЫЙ] опрос по пути (≤ 20 чтений x 1 с)
        OnDisk == 0 && in sync                  -> ok
        OnDisk == 0 && не in sync               -> verify_failed   (повтора нет)
        не плейсхолдер                          -> verify_failed   (повтора нет)
        OnDisk > 0 && (не in sync || Modified>0)-> not_synced      (повтора нет)
        3 чтения подряд: OnDisk > 0, in sync, Modified == 0
                                                 -> retry (attempt 1) | no_effect (attempt 2)
        нечитаемо / бюджет исчерпан без settle   -> verify_failed   (повтора нет)
        отмена ctx прогона в паузе               -> unknown
    if !verify.retry: return verify.result
  no_effect

Dehydrate, класс G (деградировавшая запись) — без изменений
```

### D1. Снимок состояния — запросным хендлом под oplock гейта (TOCTOU-эквивалентность)

`DehydrateGate.Snapshot()` остаётся в интерфейсе (примитив и фейки не
меняются), но контракт читается иначе: состояние цели читается отдельным
запросным хендлом, пока держится oplock гейта.

```go
// DehydrateGate — диапазон жизни одного открытия цели: пока держится oplock
// гейта, читается состояние цели и выполняются снятие pin и обновление.
type DehydrateGate interface {
	// Snapshot — STANDARD-запрос состояния цели ПОД oplock гейта: отдельным
	// запросным хендлом (FILE_READ_ATTRIBUTES, полный совместный доступ),
	// не хендлом гейта (change fix-cfapi-dehydrate-lazy-open, design.md D1).
	Snapshot() (*cfapi.CFPlaceholderStandardInfo, error)
	// SetUnpinned — CfSetPinState(UNPINNED) на хендле гейта.
	SetUnpinned() error
	// UpdateDehydrate — CfUpdatePlaceholder(DEHYDRATE|MARK_IN_SYNC) на хендле.
	UpdateDehydrate() error
	// Close — закрыть хендл гейта (kernel CloseHandle, design.md D2).
	Close()
}
```

Защита от гонки в прежнем дизайне держалась не на чтении *через* хендл гейта,
а на **эксклюзивном oplock**, который этот хендл держит. Поэтому перенос чтения
на второй хендл того же процесса сохраняет гарантию:

1. Эксклюзивный oplock выдаётся только при отсутствии чужих хендлов с
   конфликтующим доступом; пока он держится, конфликтующие открытия других
   процессов (data-чтение, запись, удаление, запись атрибутов) ожидают разрыва
   oplock — с открытия гейта до его закрытия запись никто, кроме нашего
   процесса, изменить не может. Мутации примитива (`SetUnpinned`,
   `UpdateDehydrate`) выполняются в этом же окне — как и раньше.
2. `CfGetPlaceholderInfo` возвращает состояние плейсхолдера **записи**
   (состояние ведёт фильтр), а не хендла: чтение через запросный хендл в тот же
   момент даёт те же решающие значения (InSyncState, ModifiedDataSize,
   PinState, FileIdentity).
3. Запросный хендл — attribute-only (FILE_READ_ATTRIBUTES не участвует в
   share-проверках и не разрывает oplock) и не запрашивает данные. Тот же режим
   уже используется классификацией до гейта (`StandardInfoOfPath`), и
   стенд-эксперимент 4 выполнил update после такого чтения под oplock.
4. Отличие одно: `Snapshot` теперь открывает файл и может отказать (занятость,
   `0x17C`); отказ — `unknown` без мутаций (fail-closed, как прежде для ошибок
   снимка). Нового класса отказов нет: share-проверка на attribute-only доступ
   не действует, а эксклюзивный oplock исключает чужие хендлы.

Отклонены: (а) снимок до открытия гейта — теряет защиту oplock: между чтением
и update запись может измениться (гейт #5 перестаёт быть решающим); (б) снимок
на хендле гейта после update, до закрытия, — сохраняет H1 и читает
несформировавшееся состояние.

### D2. Хендл гейта — только мутации и kernel `CloseHandle`

**Коррекция 19.12 — решение о способе закрытия основано на артефакте.**
Обоснование «`CfCloseHandle` даёт monolith-вид» (факт 2) опровергнуто:
«monolith-вид» и stall 120 с давал Defender без path-exclusion (К1, К2), а
разница между `CfCloseHandle` и kernel `CloseHandle` в факте 2 — тот же
артефакт (К4): хендл `CfOpenFileWithOplock` — ProtectedHandle, kernel
`CloseHandle` над ним — no-op с ERROR_INVALID_HANDLE. В силе остаются
положения: хендл гейта — только для мутаций; состояние читается запросным
хендлом. Закрытие переводится на `CfCloseHandle` change'ом
`fix-cfapi-av-scan-stall` (`cloudDriveDehydrateGate.Close`, комментарий
`OpenDehydrateGate`; MODIFIED требования «Примитив дегидратации перечитывает
состояние на эксклюзивном хендле», сценарий «Закрытие гейта»). **Код этого
change не меняется:** эскизы D1/D2/D4 и проверки ниже описывают код этого
change до влития `fix-cfapi-av-scan-stall`; проверка `rg … CfCloseHandle …`
после его влития перестаёт быть пустой — это ожидаемо.

```go
// cloudDriveDehydrateGate — DehydrateGate над хендлом cfapi.OpenDehydrateGate
// (design.md D1/D2): хендл гейта — только для SetUnpinned, UpdateDehydrate и
// закрытия; состояние цели Snapshot читает отдельным запросным хендлом по
// path, пока держится oplock гейта.
type cloudDriveDehydrateGate struct {
	h    syscall.Handle
	path string
}

// Snapshot — STANDARD-запрос состояния цели запросным хендлом по пути
// (режим placeholderQueryOpenMode). «Не плейсхолдер» приходит ошибкой
// ERROR_NOT_A_CLOUD_FILE — примитив отказывает unknown.
func (g *cloudDriveDehydrateGate) Snapshot() (*cfapi.CFPlaceholderStandardInfo, error) {
	return cfapi.PlaceholderStandardInfoByPath(g.path, false)
}
```

Последовательность вызовов cldapi на хендле гейта совпадает с рецептом
.NET-харнесса, давшим «ленивый вид» 5/5: открытие → (`CfSetPinState`) →
`CfUpdatePlaceholder` → kernel `CloseHandle`. `CfCloseHandle` не вводится:
по факту 2 он даёт «monolith-вид» (артефакт Defender — см. «Коррекция 19.12»
в начале D2). Проверки: `Snapshot` с недействительным
хендлом гейта отвечает ERROR_NOT_A_CLOUD_FILE для обычного файла
(`TestClouddriveDehydrateGateSnapshotUsesQueryHandle`); `rg -n
"PlaceholderStandardInfoByHandle\(" cmd` и
`rg -n 'NewProc\("CfCloseHandle"\)|\bCfCloseHandle\(' pkg cmd` пусты
(шаблоны — вызовы и биндинг, не комментарии).

### D3. Пост-опрос: классификация чтений и исходы

| Чтение по пути после update | Исход | Повторный update |
|---|---|---|
| плейсхолдер, `OnDiskDataSize == 0`, in sync | `ok` | нет |
| плейсхолдер, `OnDiskDataSize == 0`, не in sync | `verify_failed` | нет |
| определённое «не плейсхолдер» | `verify_failed` | нет |
| плейсхолдер, `OnDiskDataSize > 0`, не in sync или `ModifiedDataSize > 0` | `not_synced` | нет |
| плейсхолдер, `OnDiskDataSize > 0`, in sync, `ModifiedDataSize == 0` | счётчик settle | только после `DehydrateVerifySettle` чтений подряд |
| ошибка чтения (в т.ч. `0x8007017C`, sharing), `(nil, true, nil)` | продолжение опроса | нет |

Исходы без повтора следуют правилу: повторное эксклюзивное открытие с
WRITE_ACCESS по цели, состояние которой не доказано либо данные уже отброшены,
не выполняется никогда (устранение H2). `not_synced` для правки после
обновления — тот же смысл, что у гейта #5: цель изменилась после нашей мутации,
повторный гейт был бы отказан `not_synced`; отказ возвращается без открытия
гейта.

**Решение оркестратора.** Маппинг кодов без новых значений принят по таблице:
`OnDiskDataSize == 0` и in sync — `ok`; `OnDiskDataSize == 0` без in sync,
не-плейсхолдер, нечитаемо или исчерпанный бюджет — `verify_failed` с ровно
одним update; правка после update — `not_synced` без повтора.

```go
// dehydrateVerify — итог пост-опроса: result — исход цели, retry — опрос
// устойчиво показал «плейсхолдер in sync без правок, данные на диске», то есть
// обновление не дало эффекта и допустим один повтор на новом хендле (result
// на этот случай — no_effect для последней попытки).
type dehydrateVerify struct {
	result DehydrateResult
	retry  bool
}

// verifyDehydrated — пост-опрос состояния цели по пути после обновления
// (design.md D3/D4): чтения — до dehydrateVerifyAttempts с паузой
// dehydrateVerifyDelay; dehydrateVerifySettle чтений подряд «гидратирована,
// in sync, без правок» — retry; исчерпание чтений или бюджета цели без settle —
// verify_failed; отмена ctx прогона в паузе — unknown.
func verifyDehydrated(ctx, tctx context.Context, ops DehydrateOps, target DehydrateTarget) dehydrateVerify {
	verifyFailed := dehydrateVerify{result: dehydrateRefused(target, DehydrateCodeVerifyFailed)}
	clean, unreadable, reads := 0, 0, 0
	var lastErr error
	exhausted := false
	for !exhausted {
		info, isPh, err := ops.StandardInfo(target.Path)
		reads++
		switch {
		case err != nil || (isPh && info == nil):
			unreadable++
			clean = 0
			lastErr = err
			if err == nil {
				lastErr = fmt.Errorf("cfprovider: StandardInfo(%s) reported placeholder without info", target.Path)
			}
		case !isPh:
			return verifyFailed
		case info.OnDiskDataSize == 0:
			if info.InSyncState != cfapi.InSyncStateInSync {
				return verifyFailed
			}
			if unreadable > 0 {
				logger.Debugf("dehydrate %s: state readable after %d unreadable read(s)", target.Path, unreadable)
			}
			return dehydrateVerify{result: DehydrateResult{Outcome: DehydrateOk, Size: target.Size}}
		case info.InSyncState != cfapi.InSyncStateInSync || info.ModifiedDataSize > 0:
			return dehydrateVerify{result: dehydrateRefused(target, DehydrateCodeNotSynced)}
		default:
			clean++
		}
		if clean >= dehydrateVerifySettle {
			return dehydrateVerify{retry: true, result: dehydrateRefused(target, DehydrateCodeNoEffect)}
		}
		if reads >= dehydrateVerifyAttempts {
			exhausted = true
			continue
		}
		timer := time.NewTimer(dehydrateVerifyDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return dehydrateVerify{result: dehydrateRefused(target, DehydrateCodeUnknown)}
		case <-tctx.Done():
			timer.Stop()
			if ctx.Err() != nil {
				return dehydrateVerify{result: dehydrateRefused(target, DehydrateCodeUnknown)}
			}
			exhausted = true // бюджет цели истёк в опросе — как исчерпание опроса
		case <-timer.C:
		}
	}
	logger.Warnf("dehydrate %s: effect unproven after %d read(s) (%d unreadable): %v", target.Path, reads, unreadable, lastErr)
	return verifyFailed
}
```

### D4. Правило повтора и цикл попыток

```go
func dehydratePlaceholder(ctx context.Context, ops DehydrateOps, target DehydrateTarget) DehydrateResult {
	// Гейты по пути (design.md B #2-#4) — без изменений: Lstat, StandardInfo,
	// LookupIndex → ino, fsPath.
	// Бюджет ожиданий цели (design.md D5).
	tctx, cancel := context.WithTimeout(ctx, dehydrateTargetTimeout)
	defer cancel()
	for attempt := 1; attempt <= DehydrateUpdateAttempts; attempt++ {
		gate, code, gerr := openDehydrateGateWithRetry(ctx, tctx, ops, target.Path)
		if gerr != nil {
			return dehydrateRefused(target, DehydrateCodeUnknown) // отмена прогона в паузе busy-бюджета
		}
		if code != "" {
			return dehydrateRefused(target, code) // busy (в том числе по бюджету цели) | open_failed
		}
		refusal, updated := dehydrateGatePhase(ops, gate, target, ino, fsPath)
		gate.Close() // kernel CloseHandle (design.md D2)
		if !updated {
			return refusal
		}
		verify := verifyDehydrated(ctx, tctx, ops, target) // design.md D3
		if !verify.retry || attempt == DehydrateUpdateAttempts {
			return verify.result
		}
		if ctx.Err() != nil {
			return dehydrateRefused(target, DehydrateCodeUnknown) // отмена прогона между опросом и повтором
		}
		if tctx.Err() != nil {
			return verify.result // бюджет цели истёк к повтору: no_effect уже доказан settle-чтениями
		}
		logger.Debugf("dehydrate %s: update without effect; single retry on a new handle", target.Path)
	}
	return dehydrateRefused(target, DehydrateCodeNoEffect)
}
```

Повтор — прежний «но-оп платформы №2» (update вернул S_OK без отброса): один
повтор на новом хендле, с полным прохождением гейтов (`dehydrateGatePhase`
перечитывает состояние, identity, in-sync, ожидающую операцию). Изменилось
только условие входа: раньше — любой неуспех пост-проверки, теперь —
исключительно устойчиво читаемое «гидратирована, in sync, без правок».
`DehydrateUpdateAttempts` и код `no_effect` сохраняются.

### D5. Бюджет ожидания одной цели

Опрос добавляет к busy-бюджету гейта до 19 с ожидания на попытку. Без общего
бюджета худший случай цели (2 × 27 с + 2 × 19 с = 92 с) превышал бы
`DehydrateStallTimeout` (60 с) — легитимно медленная цель из одного файла
получала бы ложный `error code=stall`. Поэтому все паузы класса P (ретраи
открытия гейта, паузы опроса) ограничены `DehydrateTargetTimeout` (50 с) от
начала обработки цели. Значение подобрано так, что первая попытка бюджетом не
обрезается (27 с + 19 с = 46 с < 50 с), а цель в целом не достигает предела
отсутствия прогресса (50 с < 60 с). Отмена контекста прогона по-прежнему даёт
`unknown`.

```go
// openDehydrateGateWithRetry — открытие эксклюзивного гейта с busy-бюджетом
// (design.md D2 базового change) И бюджетом цели tctx (design.md D5):
// истечение tctx в занятости — busy; отмена ctx прогона — ctx.Err().
func openDehydrateGateWithRetry(ctx, tctx context.Context, ops DehydrateOps, path string) (DehydrateGate, string, error) {
	for attempt := 1; ; attempt++ {
		gate, err := ops.OpenGate(path)
		if err == nil {
			return gate, "", nil
		}
		if !cfapi.IsSharingOrInUse(err) {
			return nil, DehydrateCodeOpenFailed, nil
		}
		if attempt >= dehydrateGateAttempts {
			return nil, DehydrateCodeBusy, nil
		}
		timer := time.NewTimer(dehydrateGateDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, "", ctx.Err()
		case <-tctx.Done():
			timer.Stop()
			if ctx.Err() != nil {
				return nil, "", ctx.Err() // отмена прогона: tctx наследует ctx
			}
			return nil, DehydrateCodeBusy, nil // бюджет цели истёк в занятости
		case <-timer.C:
		}
	}
}
```

Бюджет цели не прерывает зависший syscall (зависание покрыто пределом
`DehydrateStallTimeout` — выход процесса, как прежде) и не распространяется на
класс G (там ожиданий нет).

**Решение оркестратора.** `DehydrateTargetTimeout` = 50 с подтверждён: защита от
ложного `stall`; первая попытка бюджетом не обрезается.

### D6. Бюджеты

| Константа | Значение | Смысл |
|---|---|---|
| `DehydrateGateAttempts` / `DehydrateGateDelay` | 10 / 3 с | без изменений (27 с) |
| `DehydrateUpdateAttempts` | 2 | без изменений |
| `DehydrateVerifyAttempts` `[НОВЫЙ]` | 20 | чтений состояния по пути после update |
| `DehydrateVerifyDelay` `[НОВЫЙ]` | 1 с | пауза между чтениями (≈19 с ожидания) |
| `DehydrateVerifySettle` `[НОВЫЙ]` | 3 | чтений подряд «гидратирована, in sync, без правок» для повтора |
| `DehydrateTargetTimeout` `[НОВЫЙ]` | 50 с | бюджет всех ожиданий одной цели (< `DehydrateStallTimeout` 60 с) |
| `DehydrateStallTimeout` | 60 с | без изменений |

Бюджет опроса выбран по стендовому числу «in use до ~14 с» после брошенного
oplock (факт 3) с запасом. **Коррекция 19.12:** это число — артефакт Defender
(К1); при исключённом пути окно занятости отсутствует, и опрос обычно
завершается на первом чтении. Константы не меняются — запас безвреден и
защищает от иной занятости; калибровка — гейтом S2. Значения —
экспортированные константы и подменяемые переменные (как
`dehydrateGateAttempts`/`dehydrateGateDelay`, dehydrate.go:611-614):
`dehydrateVerifyAttempts`, `dehydrateVerifyDelay`, `dehydrateVerifySettle`,
`dehydrateTargetTimeout` `[НОВЫЙ]` — тесты заменяют их на миллисекунды и
восстанавливают.

**Решение оркестратора.** 20 × 1 с и settle 3 — стартовые значения; калибровка
гейтом S2.

### D7. Диагностика

stdout — только маркеры (без изменений). В логгер (stderr): одно `Warn` на
цель с исходом `verify_failed` (число чтений, число нечитаемых, последняя
ошибка — калибровка S2); `Debug` при восстановлении читаемости (число
нечитаемых чтений) и при входе в повтор. Новых маркеров и кодов нет.

## B. Вердикт: «monolith-вид + 120 с stall»

### Постановка

Для файлов, дегидрированных через `CfUpdatePlaceholder(DEHYDRATE)`, стенд
до 19.12 показывал: (а) вид файла зависит от способа закрытия гейта —
`CfCloseHandle` даёт «monolith-вид» с stall 120 с на первом открытии, kernel
`CloseHandle` дал «ленивый вид» в .NET-харнессе (5/5), но monolith на первом
открытии в Go-эксперименте 4 (1/1); (б) stall 120 с — дефект пользовательский:
открытие файла висит две минуты, данные отбрасываются. Исправление A
устраняет неэффективность дегидрации; вид файла после исправленного CLI
предстояло доказать на стенде.

**Коррекция 19.12.** Оба наблюдения — артефакты Defender real-time protection
на sync root без path-exclusion (раздел «Коррекция 19.12.2026», К1–К4): stall
идёт и на никогда не дегидрированных плейсхолдерах, способ закрытия гейта на
вид файла не влияет (kernel `CloseHandle` над ProtectedHandle — no-op), а при
исключённом пути update-дегидрированный файл открывается за 11–12 мс (3/3),
self-recall 0/3.

### Вердикт

**Коррекция 19.12 — вердикт B(2) зафиксирован.**

1. **Рецепт обновления остаётся и достаточен без AV (вариант 2).** A делает
   примитив эффективным (один update, опрос, бюджет цели); update-дегидрированный
   файл открывается лениво, дегидратация держится (К5). Ограничение
   «monolith-вид + stall 120 с» снято: это AV-stall без path-exclusion, а не
   свойство плейсхолдера. Формальная запись S3 по ≥ 5 файлов с предусловием —
   основная сессия (таблица «Стенд-гейты»).
2. **Пересоздание в serve (вариант 1) — отвергнуто, change не открывается.**
   Оно лечило бы не причину: под Defender stall идёт и на холодных
   плейсхолдерах, без Defender update-дегидратация работает (К1, К5; F22,
   F26, F27 и таблица «Rejected Contours» в design.md
   `fix-cfapi-av-scan-stall`).
3. **App-интеграция `clouddrive dehydrate`** — отдельный change после
   стенд-гейтов S1–S5 с предусловием (путь sync root — в исключениях
   real-time антивируса) и после влития `fix-cfapi-av-scan-stall` (закрытие
   гейта `CfCloseHandle`, диагностика AV-stall).

**Решение оркестратора (19.12).** Вердикт B(2) подтверждён по доказанной
матрице; follow-up «пересозданием в serve» отвергнут; закрытие гейта
переводится на `CfCloseHandle` change'ом `fix-cfapi-av-scan-stall`, в этом
change код закрытия не меняется. Прежняя формулировка («update-рецепт
остаётся, пересоздание в serve — отдельный change с точкой решения S3,
app-интеграция не включается до вердикта S3») снята как выполненная: вердикт
получен.

### Обоснование

- Выбирать (1) — проектировать новую серверную поверхность по единственному
  наблюдению (1/1), которое противоречит 5/5 .NET-харнесса при той же
  последовательности вызовов на хендле гейта. **Коррекция 19.12:** расхождение
  объяснено — оба наблюдения сделаны под активным Defender без path-exclusion
  (К1, К4); довод против (1) подтверждён.
- A нужен при любом исходе: без него не выполняются гейты G1–G6 базового
  change, не измеряется вид файла и не работают классификация, busy-бюджет и
  маркеры, которые follow-up унаследует. **Коррекция 19.12:** follow-up
  отвергнут — довод остаётся как обоснование необходимости A в этом change.
- (1) меняет действие класса P с in-place update на delete + create: это
  правка требований «дегидратирует плейсхолдер обновлением» и «не удаляет и не
  переименовывает записи» и инвариантов I3/I4 базового change, плюс новая
  поверхность serve с собственными гонками. Смешение с исправлением CLI
  блокирует исправление дизайном серверной части.

### Декомпозиция

| Что | Этот change | Follow-up «пересоздание в serve» (отвергнут — Коррекция 19.12) |
|---|---|---|
| Снимок запросным хендлом, опрос, правило повтора, бюджет цели | да | наследует |
| Гейты G1–G6, классификация, маркеры, коды | без изменений | наследует |
| Действие класса P | update | пересоздание рецептом движка в serve |
| Serve-поверхность (самоподавление, индекс, гонки) | нет | да — предмет дизайна |
| Канал запуска из CLI | нет | да — отдельное решение (IPC / журнал запросов / реактивная нормализация) |
| Serve-пути update-дегидратации (`ensureDehydrated`, `commitHydrationAfterClose`, `repairAfterGuardRefusal`, `finalizeDeclaredSize`, `revalidatePlaceholder`, fallback `createEntry`) | не меняются | по результату E4: либо остаются, либо нормализуются тем же пересозданием |
| Вид файла после дегидрации | измеряется (S3) | гарантия «ленивый вид» — его же критерий приёмки |

**Коррекция 19.12:** правый столбец сохранён только как история
проектирования — follow-up отвергнут, change не открывается. Serve-пути
update-дегидратации не нормализуются; «ленивый вид» доказан для update-рецепта
без AV (К5).

### Контуры follow-up

**Коррекция 19.12: follow-up «пересозданием в serve» отвергнут, контуры
сняты.** Он проектировался как обход «monolith-вида», который оказался
AV-stall без path-exclusion: под Defender stall идёт и на никогда не
дегидрированных плейсхолдерах, без Defender update-дегидратация работает
(К1, К5). Ни один контур обхода не нужен — пересоздание через `createEntry`,
канал запуска из CLI в serve, удержание гейта, `CfDehydratePlaceholder`,
pin → unpin, модификаторы регистрации: обоснование по F22–F26 — таблица
«Rejected Contours» в design.md change'а `fix-cfapi-av-scan-stall`.
Критерии входа «S3 провален + E4/E5 показывают, что вид не управляется
выбором закрывающего вызова и флагами update» не наступили и сняты вместе с
экспериментами E4–E8 (следующая таблица).

История (снятые контуры, к исполнению не подлежат). Рецепт — цепочка
replace-after-upload из `finalizeIngest` (ingest.go:3719-3788): `markSelfEvent`
(:3727) → `markSelfMutation(fsPath, ino, 1)` (:3733) → удаление локальной
записи с повтором по занятости (образец — `removeUploadedLocal`,
:3818-3857) → `recreateUploadedBounded` (:3881-3895) → `createEntry`
(placeholders.go:252-332) → `settleSelfMutation(fsPath, true, ino, true)`
(:3754); самоподавление — реестр `selfMutationGate` (ingest.go:1280) и окно
`markSelfEvent` (`selfEventSuppressWindow` 10 с, ingest.go:1120); backend,
`ops.journal` и индекс не трогает. Риски, снявшие бы его приёмку: открытые
хендлы цели, гонка с watcher вне окна супрессии, отсутствие имени на диске при
отказе пересоздания, метка «битый» по inode, смена NTFS FileId, pinned,
read-only-режим serve.

### Таблица решения

**Коррекция 19.12 — вердикт B(2): update-рецепт достаточен без AV.** S3
читается только при выполненном предусловии (путь sync root — в исключениях
Defender); «monolith-вид», stall и self-recall при активном Defender без
исключения — не исход S3, а AV-stall (диагностика — change
`fix-cfapi-av-scan-stall`).

| Результат S3 (вид файлов после дегидрации исправленным CLI; Defender исключён) | Решение |
|---|---|
| «Ленивый вид»: первый data-open ≤ 2 с, ranged FETCH, stall 120 с отсутствует — **получено 19.12** (11–12 мс, 3/3; self-recall 0/3; живой круг 18 PASS) | **Вариант 2 подтверждён: update-рецепт остаётся, ограничение снимается, follow-up не открывается** — вердикт B(2) |
| «Monolith-вид» или stall хотя бы в 1 из 5 при исключённом пути | Эскалация оркестратору: проверяются предусловие и трасса инициатора (`FETCH_AV_STALL`, pid/image). Follow-up «пересозданием в serve» не открывается — отвергнут |
| Неоднозначно (смешанные картины) | Повтор с трассой инициатора по правилам S3; отдельный эксперимент E7 не нужен — анатомия stall доказана (К2) |
| Stall ~121 с при работающем Defender БЕЗ исключения | Не критерий приёмки (S6 — информационный): ожидаемый AV-stall, лечение — исключение пути (runbook `agio-drive-antivirus-exclusion.md`) |

### Эксперименты стенда (статус на 19.12)

E1–E3 совпадают с гейтами S1–S3 и выполняются с предусловием (исключение
Defender). **Коррекция 19.12:** E4–E8 сняты или закрыты объяснением Defender —
к исполнению не подлежат.

| # | Эксперимент | Что решает | Статус 19.12 |
|---|---|---|---|
| E1 | Эффективность после исправления A | Совпадает с гейтом S1 | гейт S1 (с предусловием) |
| E2 | Калибровка опроса (число нечитаемых чтений, время CLI на файл) | Совпадает с гейтом S2 | гейт S2 (с предусловием) |
| E3 | Вид файла после исправленного CLI | Совпадает с гейтом S3 — точка решения B | решён по доказанной матрице: вердикт B(2) (К5); формальная запись — гейт S3 |
| E4 | Вид плейсхолдеров после serve-путей update-дегидратации: `ensureDehydrated` (усыновление walk), `commitHydrationAfterClose` (регистр `needsResize`), fallback `createEntry` | Объём follow-up: нормализация всех путей или только запрос к serve | **снят** — follow-up отвергнут, нормализация serve-путей не открывается; для вердикта не нужен (решение оркестратора) |
| E5 | Бисекция .NET-харнессом расхождения Go/.NET: by-path attribute-only чтение до гейта, после закрытия, снимок запросным хендлом под oplock; отдельно `CF_UPDATE_FLAG_ALLOW_PARTIAL` после settle | Управляется ли вид вызовами и флагами | **снят** — расхождение объяснено Defender (К1, К4); вид вызовами и флагами не управляется |
| E6 | Подтверждение H2: харнесс дегидрирует файл, закрывает гейт kernel `CloseHandle` и сразу открывает `CfOpenFileWithOplock(0x3)` по дегидрированному файлу | Возникает ли monolith recall от повторного открытия с WRITE_ACCESS | **закрыт объяснением Defender** — при исключённом пути self-recall 0/3; H2 как причина self-recall не подтверждена |
| E7 | Анатомия stall 120 с: трасса monolith FETCH — RequiredOffset/RequiredLength/TotalLength/ExtendedLength, инициатор, форма ответа движка, момент CANCEL_FETCH_DATA, итоговое состояние | Чья проблема stall — платформы или ответа движка | **решён** — stall 120 с = AV-stall; механизм и матрица доказаны (К1–К3; `fix-cfapi-av-scan-stall`, «Root Cause») |
| E8 | Нечитаемое окно: сколько времени после update `CfGetPlaceholderInfo` по пути отвечает `0x8007017C`; блокируется ли attribute-only открытие в окне «in use ~14 с» | Калибровка `DehydrateVerifyAttempts`/`DehydrateVerifyDelay` (O2) | **закрыт объяснением Defender** — «in use ~14 с» и окно `0x8007017C` — артефакты; при исключении отсутствуют. Константы остаются запасом, подтверждение — S2 |

## Invariants

- **I1.** Ни одна мутация цели не выполняется, пока все проверки класса не
  прошли. Мутирующие вызовы те же: `SetUnpinned`, `UpdateDehydrate`, `Convert`
  и закрытие гейта.
- **I2.** `MARK_IN_SYNC` применяется только к записи, доказанно in-sync с
  `ModifiedDataSize == 0` в окне oplock гейта (P), либо строго равной backend
  (G).
- **I3.** Примитив не удаляет, не переименовывает и не создаёт записи; в
  `DehydrateOps` нет соответствующих методов.
- **I4.** `CfDehydratePlaceholder`, `CfRevertPlaceholder`,
  `CfCreatePlaceholders`, `CfHydratePlaceholder` в примитиве не вызываются.
  `[НОВЫЙ]` `CfGetPlaceholderInfo` не вызывается на хендле гейта; `CfCloseHandle`
  не вызывается — верно для кода этого change. **Коррекция 19.12:** запрет
  `CfCloseHandle` снят change'ом `fix-cfapi-av-scan-stall` — защищённые хендлы
  закрываются `CfCloseHandle` (MODIFIED требования «…на эксклюзивном хендле»,
  ADDED «Защищённые хендлы освобождаются CfCloseHandle»); остальная часть I4
  не меняется.
- **I5.** CLI-процесс не пишет в каталог состояния.
- **I6.** Успех (`state=ok`) печатается только по пост-чтению по пути с
  `OnDiskDataSize == 0` и in sync. `[НОВЫЙ]` Повторный update — только по
  устойчиво читаемому «гидратирована, in sync, без правок»; ни одного
  повторного открытия гейта после update при нечитаемом или дегидрированном
  состоянии.
- **I7.** Для класса P листинг backend не выполняется; для G — не более одного
  на каталог за прогон.
- **I8.** Один поток печати; `path=` — последний ключ.
- **I9.** Существующие пути serve не изменяются ни строкой кода.
- **I10.** Fail-closed: любая неопределённость — отказ с явной причиной и
  кодом выхода 1. `[НОВЫЙ]` Время ожидания одной цели класса P ограничено
  `DehydrateTargetTimeout` < `DehydrateStallTimeout`.

## Integration Points

Контракт приложения не меняется: argv, маркеры, перечни кодов, коды выхода —
как в design.md базового change. Дополняется смысл трёх кодов:

| Исход | Смысл | Рекомендация пользователю |
|---|---|---|
| `failed code=verify_failed` | обновление выполнено, эффект не доказан: состояние нечитаемо за бюджет опроса, запись дегидрирована, но не in sync, либо перестала быть плейсхолдером | повторить; повторный прогон по уже дегидрированному файлу даёт `skip reason=already_dehydrated`; при повторе — диагностика |
| `failed code=not_synced` после обновления | запись изменена после обновления (правка или снятие in-sync) | дождаться выгрузки, повторить |
| `failed code=busy` | в том числе занятость дольше `DehydrateTargetTimeout` на повторном открытии | закрыть файл, повторить |

Ограничение платформы (для change'а app-интеграции) — **Коррекция 19.12:**
снято. Вид файлов, дегидрированных через update, доказан без AV: первый
data-open 11–12 мс, ranged FETCH (К1, К5). Зависание на ~121 с возникает только
при Defender real-time protection на sync root без path-exclusion — это
AV-stall, а не свойство плейсхолдера. Предусловие app-интеграции: путь sync
root — в исключениях real-time антивируса (runbook
`docs/en/deployment/agio-drive-antivirus-exclusion.md`, change
`fix-cfapi-av-scan-stall`); без исключения приложение ориентируется на
диагностику `FETCH_AV_STALL` и строку `AV stall:` в `clouddrive status`.

## Risks / Trade-offs

| Риск | Митигация |
|---|---|
| Причина self-recall — не H1/H2: после исправления recall воспроизводится | **Коррекция 19.12 — риск снят:** self-recall — артефакт Defender (К1), при исключённом пути 0/3; бисекция E5 не нужна. Правило A/B остаётся: временные сборки ветки `exp/dehydrate-recipe`, без переключателей в продукте |
| Запросный хендл под oplock разрывает oplock либо мешает update на иных сборках | Гейт S4 (CF-трасса: ровно один update, состояние дегидрировано); contingency — снять D1 (снимок вернуть на хендл гейта до update), сохранив правило повтора D4 — H2 устраняется и без D1 |
| Нечитаемое окно после update дольше бюджета опроса | **Коррекция 19.12:** наблюдавшееся окно — артефакт Defender (К1), при исключении отсутствует. Запас остаётся на случай иной занятости: `verify_failed` на реально дегидрированных файлах; калибровка S2, при необходимости рост `DehydrateVerifyAttempts` в пределах `DehydrateTargetTimeout` |
| Состояние нечитаемо в процессе до его выхода | Контракт «повторный прогон подтверждает `already_dehydrated`» на стороне app (Open Question O6) |
| «Monolith-вид» + stall 120 с после исправленного CLI (эксперимент 4 — 1/1) | **Коррекция 19.12 — риск снят:** AV-stall без path-exclusion (К1, К2); follow-up «пересоздание в serve» отвергнут. Остаточный риск — Defender без исключения на стенде или у пользователя: каждое открытие ~121 с. Митигация: предусловие гейтов; детектор и runbook — `fix-cfapi-av-scan-stall` |
| Бюджет цели обрезает повтор при тяжёлой занятости | Осознанный размен: `busy` / `verify_failed` / `no_effect` по фазе; повторный прогон; первая попытка бюджетом не обрезается |
| Зависание by-path чтения (pending-delete) | Как прежде: предел `DehydrateStallTimeout`, выход процесса |
| Защищённый хендл гейта не закрывается: kernel `CloseHandle` над ProtectedHandle — no-op, хендл живёт до выхода CLI-процесса (утечка ~3 дескрипторов ядра на незакрытый хендл) | В этом change код не меняется; устраняется change'ом `fix-cfapi-av-scan-stall` (`CfCloseHandle`), замер `HandleCount` — его стенд-гейты |
| Lazy-чтение сторонним процессом большого (72 МиБ) файла ~12 КиБ/с (ядро просит по 4 КиБ, ~400 мс/запрос) — найдено 19.12 | Вне change: с дегидратацией не связано, исследуется отдельно; не путать с AV-stall при чтении трасс S3 |
| Гейт S3 или S6 выполнен без предусловия (Defender не исключён) | Результат недействителен: измерен AV-stall, а не дегидратация; повторить после `Add-MpPreference -ExclusionPath` |

## Migration Plan

Миграции нет: меняется поведение существующего примитива в CLI-процессе.
Откат — revert; состояние backend и каталога состояния не затронуто. Включение
в приложение — отдельным change после стенд-гейтов. **Коррекция 19.12:** после
стенд-гейтов S1–S5 с предусловием (исключение sync root из real-time
антивируса) и после влития `fix-cfapi-av-scan-stall`.

## Стенд-гейты

**Предусловие S1–S5 (Коррекция 19.12):** путь sync root — в исключениях
Defender real-time protection (`Add-MpPreference -ExclusionPath <root>`);
применение проверяется до прогона и записывается в отчёт. Без предусловия
каждое открытие с data-доступом даёт AV-stall ~121 с (К1, К2), и гейты
измеряют не дегидратацию, а антивирус — результат такого прогона
недействителен.

Заполняется основной сессией (tasks.md, группа 4; эксперименты группы 5
сняты — таблица «Эксперименты стенда»). Факт 19.12: живой круг на линейном
движке 311d27d4 с исключённым Defender — create → upload → hydrate (9,3 с /
72 МиБ) → dehydrate → hydrate (md5 совпал, open 11 мс) → dehydrate — 18 PASS;
update-дегидратация держится (alloc=0, RECALL); «status не гидрирует» — PASS.

| Гейт | Сценарий | Критерий | Результат |
|---|---|---|---|
| S1 | Эффективность | ≥ 10 прогонов: `file state=ok`, `clouddrive status` — dehydrated (in-sync), в CF-трассе нет FETCH от pid CLI | — |
| S2 | Калибровка опроса | распределение числа нечитаемых чтений и длительности CLI на файл; константы подтверждены или уточнены | — |
| S3 | Вид файла | 5/5 первый data-open ≤ 2 с, ranged FETCH; нет stall 120 с — вердикт B(2) по таблице решения | 19.12, Defender исключён: open 11–12 мс (3/3), ranged FETCH, alloc=0, self-recall 0/3; формальная запись по ≥ 5 файлов — основная сессия |
| S4 | Один update | в CF-трассе ровно один `CfUpdatePlaceholder` на цель, нет `CfOpenFileWithOplock` после update, нет `CfGetPlaceholderInfo` на хендле гейта | — |
| S5 | Гейты G1–G6 базового change | по критериям tasks.md `add-cfapi-dehydrate-primitive` | — |
| S6 | Defender без исключения (информационный) | повтор S3 на ≥ 5 файлах при работающем Defender БЕЗ path-exclusion | **Не критерий приёмки.** Ожидается AV-stall ~121 с на каждом открытии (К2) — его диагностирует `fix-cfapi-av-scan-stall` (`FETCH_AV_STALL`, строка `AV stall:` в `status`). Прежняя формулировка («первый open с ranged-fetch'ами `MsMpEng.exe` ≤ ~2 с, без monolith FETCH») невыполнима по доказанному механизму и снята. Исход записывается в отчёт как подтверждение предусловия |

## Open Questions

- **O1.** Какая из гипотез (H1 — info-запрос на хендле гейта, H2 — повторное
  открытие с WRITE_ACCESS по дегидрированной записи) вызывает self-recall;
  подтверждение — E6. **Коррекция 19.12 — решён:** ни одна из гипотез не
  подтверждена — self-recall есть артефакт Defender (К1), при исключённом пути
  0/3. Исправление A остаётся по собственным основаниям (устранение
  безусловного второго update).
- **O2.** Длительность нечитаемого окна после update и достаточность 20 × 1 с —
  S2/E8. **Коррекция 19.12 — решён:** наблюдавшееся окно — артефакт Defender,
  при исключении отсутствует (E8 закрыт); константы остаются запасом,
  подтверждение — гейт S2.
- **O3.** Вид плейсхолдеров после serve-путей update-дегидратации — E4; от
  ответа зависит объём follow-up. **Коррекция 19.12 — снят:** follow-up
  отвергнут, нормализация serve-путей не открывается, E4 не нужен.
- **O4.** Нужен ли опрос в пост-проверке класса G (сейчас одиночное чтение) —
  после гейта G5. Решение оркестратора: отложено до исхода G5 — non-goal с
  точкой решения.
- **O5.** Канал запуска serve-пересоздания (IPC / журнал запросов / реактивная
  нормализация) — решение follow-up. **Коррекция 19.12 — снят:** follow-up
  отвергнут, канал применять не к чему. Запись оркестратора сохраняется как
  правило: запрет «без IPC» — локальный non-goal базового change, не правило
  владельца; правила владельца: прямой Redis клиентам запрещён навсегда,
  компакция никогда из клиентского приложения, ничего не удалять в backend из
  клиента.
- **O6.** Если состояние нечитаемо в процессе до его выхода — достаточно ли
  контракта «повторный прогон подтверждает `already_dehydrated`» для
  app-стороны. **Коррекция 19.12:** наблюдавшийся случай — артефакт Defender
  (К1); вопрос остаётся на случай иной занятости.
- **O7.** (Коррекция 19.12) Кто применяет исключение Defender: решено —
  владелец (security-настройка); в change'ах движка это предусловие гейтов и
  требование конфигурации (`fix-cfapi-av-scan-stall`, runbook
  `docs/en/deployment/agio-drive-antivirus-exclusion.md`), для app-интеграции
  — предусловие включения.
- **O8.** (Коррекция 19.12, вне change) Lazy-чтение сторонним процессом
  большого файла ~12 КиБ/с (ядро просит по 4 КиБ, ~400 мс/запрос) — с
  дегидратацией не связано, исследуется отдельно.
