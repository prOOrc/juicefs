# Proposal: fix-cfapi-dehydrate-lazy-open

## Why

Примитив дегидратации (change `add-cfapi-dehydrate-primitive`,
`pkg/cfprovider/dehydrate.go`) на стенде (Windows build 26300, трасса FETCH
19.12.2026) не решает свою задачу и выявил платформенное ограничение:

1. **Дегидрация из CLI-процесса неэффективна (15/15).** `clouddrive dehydrate`
   на гидратированном in-sync плейсхолдере: CLI-процесс сам инициирует monolith
   implicit recall сразу после `CfUpdatePlaceholder(DEHYDRATE|MARK_IN_SYNC)` —
   файл остаётся гидратированным. Цепочка по коду: пост-проверка по пути сразу
   после обновления читается с `0x8007017C` (ERROR_CLOUD_FILE_INVALID_REQUEST),
   а цикл `dehydratePlaceholder` (dehydrate.go:456-480) на любой неуспех
   пост-проверки открывает гейт заново и делает **второй** update — уже на
   дегидрированном файле; повторное эксклюзивное открытие с WRITE_ACCESS идёт
   ретраями по занятости до ~14 с (брошенный kernel-`CloseHandle` oplock держит
   файл «in use») и, по гипотезе, является инициатором recall. CLI длится
   3–15 с на файл.
2. **Снимок состояния на хендле гейта — подозреваемый вклад.** Эксперимент
   `AGIO_CF_DEHYDRATE_SNAP=query` (снимок отдельным query-хендлом вместо
   `CfGetPlaceholderInfo` на хендле гейта): self-recall нет, файл дегидрирован,
   `clouddrive status` — «placeholder, dehydrated (in-sync)» — 1/1.
   Причина расхождения Go и .NET-харнесса при сопоставимых вызовах cldapi не
   найдена.
3. **«Monolith-вид» и stall 120 с — открытый вопрос платформы.** Плейсхолдеры,
   дегидрированные через update из .NET-харнесса: закрытие гейта
   `CfCloseHandle` → первый data-open запрашивает файл целиком (monolith FETCH)
   и висит ровно 120 с (5/5); закрытие kernel `CloseHandle` → «ленивый вид»
   (ranged FETCH 65536/4096, открытые движком плейсхолдеры открываются за
   ≈13 мс) — 5/5. Для Go-варианта со снимком query-хендлом первый open тоже
   запросил monolith (1/1, стенд упал по независимой причине — истёк OIDC-токен
   движка).

Сегодня примитив не отбрасывает данные ни в одном прогоне (15/15) и не
печатает `state=ok`; стенд-гейты G1–G6 базового change не могут быть приняты.

**Коррекция 19.12.2026** (design.md, раздел «Коррекция 19.12.2026»): пункты
1–3 — наблюдения при работающем Defender без path-exclusion. Self-recall,
«in use ~14 с», «monolith-вид» и stall ~121 с — артефакты антивируса
(AV-stall), а не свойства плейсхолдера или способа закрытия гейта. Без AV
update-дегидратация эффективна, и файл открывается лениво (open 11–12 мс).
Дефект кода, который устраняет этот change, остаётся в силе: безусловный
второй update по нечитаемому состоянию и чтение состояния на хендле гейта.

## What Changes

- **Снимок состояния гейтов — отдельным запросным хендлом под oplock гейта.**
  `cloudDriveDehydrateGate.Snapshot` читает `CfGetPlaceholderInfo` на
  запросном хендле, открытом по пути цели (FILE_READ_ATTRIBUTES, полный
  совместный доступ), пока держится oplock гейта. На хендле гейта остаются
  только `CfSetPinState`, `CfUpdatePlaceholder` и закрытие kernel
  `CloseHandle`. Эксклюзивность и момент чтения не меняются: oplock гейта
  блокирует конфликтующие открытия других процессов на всё время от открытия
  гейта до обновления.
- **Пост-проверка — ограниченный опрос по пути.** После обновления состояние
  читается до `DehydrateVerifyAttempts` (20) раз с паузой
  `DehydrateVerifyDelay` (1 с). Повторный update — только по устойчиво
  читаемому состоянию «плейсхолдер in sync без правок, данные на диске»
  (`DehydrateVerifySettle` = 3 чтения подряд), на новом хендле и после
  повторного прохождения гейтов. Нечитаемое состояние (ошибка запроса,
  `0x8007017C`, sharing), уже дегидрированная запись и запись-не-плейсхолдер
  повторного update **не получают** — отказ `verify_failed` без повторного
  открытия гейта. Правка после обновления — отказ `not_synced` без повтора.
- **Бюджет ожидания одной цели** `DehydrateTargetTimeout` (50 с): все паузы
  внутри обработки цели-плейсхолдера (ретраи открытия гейта, опрос)
  прерываются по истечении; первая попытка бюджетом не обрезается
  (27 с + 19 с < 50 с), бюджет меньше предела отсутствия прогресса
  `DehydrateStallTimeout` (60 с), поэтому легитимно медленная цель не даёт
  ложного `error code=stall`.
- **Вердикт по «monolith-вид + 120 с»** (design.md, «Вердикт B»): рецепт
  обновления остаётся. **Коррекция 19.12:** вердикт **B(2)** зафиксирован —
  update-рецепт достаточен без AV; «monolith-вид» и stall — AV-stall при
  Defender без path-exclusion (change `fix-cfapi-av-scan-stall`). Пересоздание
  плейсхолдера рецептом движка в serve-процессе **отвергнуто** — change не
  открывается; правило «открывается по провалу S3» снято. Гейт S3 остаётся
  формальным критерием вида файла при исключённом пути.
- Не меняется: грамматика маркеров `[progress] dehydrate-tree:`, перечни кодов
  `skip`/`failed`/`error`, коды выхода, `DehydrateStallTimeout` (60 с),
  busy-бюджет гейта (10 × 3 с), `DehydrateUpdateAttempts` (2), флаги
  обновления `DEHYDRATE|MARK_IN_SYNC`, класс G (деградировавшие записи),
  `RunDehydrate` (dehydrate_cli.go), serve-пути дегидратации, `pkg/cfapi`
  (поведение обёрток), форматы журналов состояния.

## Non-goals

- НЕ пересоздавать плейсхолдеры (remove + `createEntry`) — ни из CLI, ни из
  serve. Коррекция 19.12: пересоздание отвергнуто — лечит не причину (stall
  идёт и на никогда не дегидрированных плейсхолдерах), отдельный change не
  открывается (design.md, «Контуры follow-up»). Из CLI
  удаление известно serve как чужая мутация и передаётся в backend
  (`deletePlaceholderCore` → `propagateDelete`, ingest.go:2589-2663, 2459) —
  запрещено и правилом владельца «ничего не удалять в backend».
- НЕ вызывать `CfCloseHandle` и НЕ менять способ закрытия гейта **в этом
  change**. Коррекция 19.12: прежнее обоснование («стенд: monolith-вид 5/5»)
  — артефакт Defender; хендл `CfOpenFileWithOplock` — ProtectedHandle, kernel
  `CloseHandle` над ним — no-op. Переход на `CfCloseHandle` выполняет change
  `fix-cfapi-av-scan-stall` (MODIFIED требования спеки этого change).
- НЕ менять serve-пути дегидратации обновлением: `ensureDehydrated`
  (placeholders.go:1068-1080), `commitHydrationAfterClose` /
  `repairAfterGuardRefusal` / `finalizeDeclaredSize` (ingest.go:1766-1932),
  `revalidatePlaceholder` (events_apply.go:814-832), fallback `createEntry`
  (placeholders.go:315-329).
- НЕ менять класс G (деградировавшие записи): его пост-проверка остаётся
  одиночным чтением; опрос вводится только для класса P.
- НЕ менять флаги `CfUpdatePlaceholder` (в том числе НЕ добавлять
  `CF_UPDATE_FLAG_ALLOW_PARTIAL` / `CF_UPDATE_FLAG_ALWAYS_FULL` /
  `CF_UPDATE_FLAG_VERIFY_IN_SYNC`) и политику гидрации sync root: пробы флагов —
  экспериментами .NET-харнесса на стенде, не продуктом.
- НЕ менять грамматику маркеров, перечни кодов, коды выхода,
  `DehydrateStallTimeout`, busy-бюджет гейта, `DehydrateUpdateAttempts`,
  `DehydrateOptions`, `RunDehydrate`.
- НЕ добавлять IPC, канал запросов к serve и env-переключатели рецепта
  (`AGIO_CF_DEHYDRATE_SNAP`-подобные) в продукт; A/B на стенде — временными
  локальными сборками.
- НЕ читать содержимое файлов и НЕ обращаться к object storage.
- НЕ менять `Journal`, индекс, `broken.journal`, форматы журналов; CLI-процесс
  по-прежнему не пишет в каталог состояния.
- НЕ менять `pin`/`unpin`/`hydrate`/`repair`/`status`/`cleanup`, serve, walk,
  ingest, fetch-путь.
- App-сторона (переход на `clouddrive dehydrate`) — отдельный change в
  репозитории приложения; включается только после стенд-гейтов этого change
  (Коррекция 19.12: с предусловием «путь sync root — в исключениях real-time
  антивируса» и после влития `fix-cfapi-av-scan-stall`).
- Инсталлятор, релиз, рецепты сборки — вне change.

## Related Requirements

BRD для agio Drive отсутствует — зафиксировано в `specs/index.md`
(«Замечания»: бизнес-контекст живёт в архитектурном плане v13, changes ссылаются
на SRS-001 и ADR напрямую). SRS-001 (шифрование) к дегидратации отношения не
имеет.

| Requirement | Якорь | Связь |
|---|---|---|
| ADR-005 Windows-транспорт V3 — провайдер Cloud Files API на Go | specs/decisions/ADR-005-cfapi-provider-windows-transport.md | Нативные плейсхолдеры и устойчивость к офлайну: дегидрация — четвёртое действие на стороне движка; исправление делает его применимым |
| Дегидратация по API-пути (NOTIFY_DEHYDRATE) | openspec/specs/domain-cfapi-provider/spec.md:897 | Примитив этот путь не использует (update без рукопожатия); требование не меняется |
| Гидратация по требованию | spec.md:201 | Самовызов неявной гидрации из CLI-процесса — дефект на стыке требования; fetch-путь не меняется |
| Блокировка неявной само-гидрации управляется конфигурацией | spec.md:1989 | Тот же класс эффекта (неявная гидрация своим процессом) в serve; требование не меняется |
| Гвардия in-sync при финализации выгрузки | spec.md:291 | Принцип «помечать/дегидрировать только доказанно синхронизированное»; гейты примитива не меняются |
| Признак нетрекнутой локальной правки / Обнаружение нетрекнутой локальной правки | spec.md:1391, spec.md:1407 | `ModifiedDataSize > 0` после обновления — отказ `not_synced` без повтора |
| Локальные файлы не перезаписываются | spec.md:193 | Примитив не удаляет и не пересоздаёт записи; пересоздание отвергнуто (Коррекция 19.12) |
| Выгрузка дефидрированного плейсхолдера запрещена | spec.md:2113 | Тот же консерватизм «недоказанное состояние = отказ»: ok только по доказанному пост-состоянию |
| Распространение удалений, переименований и создания каталогов | spec.md:625 | Чужое для serve удаление передаётся в backend — причина запрета CLI-пересоздания |

Неархивированный change этой ветки, чей контракт меняется этим change'ом:
`add-cfapi-dehydrate-primitive` (дельта `## MODIFIED Requirements` адресует два
его требования — «Примитив дегидратации перечитывает состояние на
эксклюзивном хендле» и «Примитив дегидратации верифицирует эффект после
мутации»; остальные требования, гейты G1–G6 и стык `dehydrateBlocker` не
меняются). Контракты `fix-cfapi-fetch-fail-fast` (стык `dehydrateBlocker`)
соблюдаются без правок.

## Capabilities

### New Capabilities

Нет.

### Modified Capabilities

- `domain-cfapi-provider`: `## MODIFIED Requirements` — «Примитив дегидратации
  перечитывает состояние на эксклюзивном хендле» (снимок запросным хендлом под
  oplock гейта; на хендле гейта — только мутации и закрытие kernel
  `CloseHandle`), «Примитив дегидратации верифицирует эффект после мутации»
  (опрос; запрет повторного update по нечитаемому/дегидрированному состоянию;
  повтор только по устойчиво гидратированному без правок; `verify_failed` /
  `not_synced`); `## ADDED Requirements` — «Примитив дегидратации ограничивает
  ожидание одной цели». Коррекция 19.12: дельта-спеки этого change не меняются;
  сценарий «Закрытие гейта» (kernel `CloseHandle`) снимается change'ом
  `fix-cfapi-av-scan-stall` (MODIFIED того же требования).

### Без дельты

- `clouddrive-dehydrate` (введён change'ом `add-cfapi-dehydrate-primitive`, ещё
  не архивирован): грамматика маркеров, перечни кодов `skip`/`failed`/`error`,
  коды выхода, `DehydrateStallTimeout`, параллельность и классификация не
  меняются. Дельта-файл не создаётся.

## Impact

- Код: `pkg/cfprovider/dehydrate.go` (константы `DehydrateVerifyAttempts`,
  `DehydrateVerifyDelay`, `DehydrateVerifySettle`, `DehydrateTargetTimeout`
  `[НОВЫЙ]`; подменяемые переменные; `verifyDehydrated` / `dehydrateVerify`
  `[НОВЫЙ]`; `dehydratePlaceholder`, `openDehydrateGateWithRetry` — бюджет
  цели; комментарии контракта `DehydrateGate.Snapshot`);
  `cmd/clouddrive.go` (`cloudDriveDehydrateGate` — поле `path`, `Snapshot`
  запросным хендлом, `OpenGate` передаёт путь; комментарии);
  `pkg/cfapi/gate.go` — только комментарии (поведение обёрток без изменений;
  `PlaceholderStandardInfoByHandle` остаётся — используется
  `PlaceholderStandardInfoByPath`).
- Тесты: `pkg/cfprovider/dehydrate_test.go` (новые ручки фейка;
  `TestDehydrateVerifiesEffect` расширен, субтест
  `post_snapshot_nil_is_no_effect` заменён; новые
  `TestDehydratePostVerifyBudget`, `TestDehydrateTargetDeadline`);
  `cmd/clouddrive_dehydrate_test.go` (`TestClouddriveDehydrateGateSnapshotUsesQueryHandle`
  `[НОВЫЙ]`).
- Контракт для приложения не меняется: argv, маркеры
  `[progress] dehydrate-tree:`, перечни кодов, коды выхода. Дополнение смысла
  кода `verify_failed` (обновление выполнено, эффект не доказан) — в design.md,
  Integration Points.
- Стенд (Windows 26300): гейты S1–S5 (tasks.md, группа 4) — с предусловием
  «путь sync root — в исключениях Defender» (Коррекция 19.12); S6 —
  информационный, не критерий приёмки. Эксперименты E4–E8 (группа 5; E1–E3
  совпадают с S1–S3) сняты или закрыты объяснением Defender. До выполнения
  S1–S5 change не принимается; вердикт B(2) зафиксирован по доказанной
  матрице (design.md, «Коррекция 19.12.2026»).
- `pkg/meta`, `pkg/fs`, `pkg/chunk`, gRPC-контракты, метасервис — не меняются.
- `docs/` — без изменений: контракт приложения задокументирован в design.md
  базового change; дополнение — в design.md этого change.
