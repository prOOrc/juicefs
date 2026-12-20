# Proposal: fix-cfapi-cancel-key-aliasing

## Why

Регрессия линии движка `d063b628` (CfAPI-движок v3, Windows 26300): явная
гидратация файла больше 8 МиБ командой `juicefs clouddrive hydrate` падает
после первого диапазона (`[progress] hydrate-tree: progress index=0
done=8388608 …` → `state=failed code=hydrate_failed`, exit 1, `alloc` = 8 МиБ).
Файлы ≤ 8 МиБ (один диапазон) гидрируются. Стенд 19.12.2026, 09:06–09:27.

Факты (трасса serve `--verbose`, A/B-сборки от `d063b628`, контроль):

- **F29 — все запросы файла неразличимы по ключу.** У каждого FETCH_DATA и
  CANCEL_FETCH_DATA `RequestKey == 0` (`CF_REQUEST_KEY_DEFAULT`,
  pkg/cfapi/consts.go:30), `TransferKey` один на файл. Трасса S3 (16 МиБ):
  implicit `off=0 len=16777216 flags=0x0`, затем explicit `flags=0x2`
  `off=0 len=8388608`, `off=8388608 len=4096`, `off=8388608 len=8388608` —
  ключ один у всех.
- **F30 — поздняя отмена попадает в следующий запрос.** В тот же миллисекунд,
  что завершение диапазона 1, в одной пачке с `NOTIFY_FILE_CLOSE_COMPLETION`,
  приходит `CANCEL_FETCH_DATA requestKey=0 flags=0x2 class=canceled`; следом
  джоба диапазона 2 завершается `FETCH_JOB … phase=canceled cause=filter-cancel`
  («canceled before start», pkg/cfprovider/fetch.go:1114-1120), ответ
  `0xc000cf1b` принят фильтром, парный запрос 4 КиБ отвергнут
  `CfExecute: HRESULT 0x8007018e`. Движок сам отменил запрос, который ядро не
  отменяло.
- **F31 — могильного камня в движке нет.** `OnCancelFetchData`
  (pkg/cfapi/dispatcher.go:240-266) ставит флаг только заданиям, стоящим в
  реестре на момент колбэка. Дефект — слипание ключа: реестр `activeFetch`
  keyed по `(TransferKey, RequestKey)`, при `RequestKey == 0` ключ один на все
  запросы передачи, а `OnFetchData` перезаписывает значение
  (`d.activeFetch[key] = job`, dispatcher.go:205) — в реестре живёт только
  последний зарегистрированный запрос. Ветка «несколько активных — никто не
  отменяется» (dispatcher.go:250-261) недостижима: при `RequestKey == 0` в
  карте не бывает больше одной записи на передачу. Убитая джоба 8 МиБ
  существовала в очереди на момент отмены — «применять только к
  существующим заданиям» необходимо, но недостаточно: отмене нужен адрес.
- **F32 — отмена адресуется по диапазону, и адрес уже доставлен до пакета.**
  Thunk маршаллит `Cancel.FileOffset`/`Length` в `CancelFetchDataJob`
  (pkg/cfapi/callbacks.go:99-106, :320-321; layout —
  pkg/cfapi/dispatcher_test.go:430-445), диспетчер эти поля не читает и не
  логирует (dispatcher.go:245).
- **F33 — триггер — последнее закрытие хендла файла.** Контроль (serve
  `d063b628`, CLI линии `311d27d4`): PASS за 11 с, ни одного CANCEL — там
  `windows.CloseHandle` на защищённом хендле падал `ERROR_INVALID_HANDLE`
  (F25), хендлы жили до выхода процесса, файл не закрывался между диапазонами.
  Внутрипроцессная `osStore.Hydrate` 256 МиБ (`splitRanges` = 8 параллельных
  диапазонов по 32 МиБ, каждый со своим хендлом и `CfCloseHandle`,
  pkg/cfprovider/hydration.go:365-446, :504-516) — `HYDRATE_SUMMARY
  result=ok` за 46 с: пока хотя бы один хендл файла открыт, закрытие не
  последнее. CLI линии `d063b628` открывает и закрывает `CfOpenFileWithOplock`
  на каждый диапазон (pkg/cfapi/operations.go:497-509) — каждое закрытие
  последнее, отмена приходит на каждом стыке диапазонов, пока следующий
  диапазон уже выставил свои запросы.
- **F34 — обе формы отказа — одна и та же отмена.** С включённым детектором
  AV-stall ошибочно отменённая джоба взята воркером и отвечена отменой —
  `hydrate_failed` сразу. С выключенным хуком `noteAVScan` та же джоба лежит в
  полосе и выбрасывается при выборке без ответа
  (`popReadyLocked`, pkg/cfprovider/fetch_lanes.go:502-509) — ядро ждёт ответ
  до собственного таймаута: 60 с тишины, `CANCEL_FETCH_DATA … flags=0x1
  class=timeout`, `hydrate_failed` за 62,6 с. A/B: (A) хук детектора выключен
  — FAIL; (B) `defaultHydrateRange` вернули `windows.CloseHandle` — FAIL
  (CLI — другой процесс); (C) CLI линии `311d27d4` — PASS. Детектор AV-stall и
  serve-гидратор к причине отношения не имеют.

Что следует для дизайна: платформа вправе прислать отмену после ответа
(`IO_ABORTED` на закрытии последнего хендла передачи), поставщик обязан такую
отмену игнорировать; различить запросы по `RequestKey` на этой платформе
нельзя — единственный адрес в колбэке отмены — диапазон; CLI не должен
закрывать хендл файла между диапазонами (внутрипроцессный путь держит хендлы
открытыми всю гидратацию файла).

## What Changes

- **Адресация отмены в диспетчере** (`pkg/cfapi/dispatcher.go`, `OnFetchData`,
  `OnCancelFetchData`, `Complete`): реестр активных заданий хранит все задания
  передачи в порядке регистрации; один колбэк CANCEL_FETCH_DATA ставит флаг
  не более чем одному заданию — по непустому `RequestKey` (уникальное
  совпадение) либо по равенству обязательного диапазона задания диапазону
  отмены. Отмена без диапазона (`Length <= 0`, `RequestKey == 0`), отмена с
  диапазоном, которого нет среди активных заданий передачи, и отмена с
  диапазоном задания передачи, снятого с учёта менее чем за 10 с (эхо
  ответа), не отменяют ни одного задания. Могильный камень не вводится.
- **Диагностика отмены**: запись `CANCEL_FETCH_DATA:` (dispatcher.go:245)
  получает поля `off`, `len`, `active` (активные задания передачи в момент
  колбэка) и `match` (класс исхода: `none`, `unaddressed`, `echo`, `stale`,
  `request-key`, `range`).
- **Один защищённый хендл на файл в CLI-гидратации**: `cfapi.HydrateHandle`
  `[НОВЫЙ]` (`OpenHydrateHandle`, `Range`, `Close`) вместо
  `cfapi.HydrateRangeByPath` (удалён); `HydrateOps.Range` → `HydrateOps.Open` +
  интерфейс `HydrateFile` `[НОВЫЙ]`; `InconsistentOps.HydrateRange` →
  `InconsistentOps.HydrateOpen`. Применяется в `clouddrive hydrate`
  (`runHydrateFile`) и `clouddrive repair-inconsistent --apply` (шаг 7).
- **Закрытие защищённых хендлов без результата** (коммит 3, дефект
  Integration #2): `cfapi.CfCloseHandle` — вызов без результата (контракт
  платформы `STDAPI_(VOID)`, cfapi.h:786-789; регистр возврата не трактуется
  как HRESULT — на стенде успешное закрытие даёт `0x00000001`, обёртка
  прочитала его как отказ); ветки «отказ закрытия» (Warn) удалены в
  `runHydrateFile`, шаге 7 `RepairInconsistent` и `Close` гейта дегидратации;
  `(*HydrateHandle).Close` всегда возвращает nil.

Не меняется: код `pkg/cfprovider/fetch.go` (ответ фильтру, статусы, порционная
доставка, `FETCH_JOB` / `FETCH_CANCEL` / `FETCH_CANCEL_REJECTED`; правится
только комментарий заголовка пакета),
`osStore.Hydrate` / `hydrateRanges` / `defaultHydrateRange` (внутрипроцессный
путь; в `defaultHydrateRange` меняется только форма вызова закрытия — `_ =`
убрано), планировщик полос и выброс отменённых джоб при выборке, агрегатор,
сессии widening, размеры диапазонов `HydrateChunk`, грамматика маркеров
`[progress] hydrate-tree:` и `[progress] repair-inconsistent:`, argv команд.

## Non-goals

- НЕ менять `serveFetchJob`, `readFetch`, `readFetchPortioned`, ответ
  `TRANSFER_DATA` / `RESTART_HYDRATION` и форматы `FETCH_JOB`, `FETCH_CANCEL`,
  `FETCH_CANCEL_REJECTED` (существующие тесты fetch-диагностики зелёные без
  правки ожиданий).
- НЕ менять внутрипроцессный путь гидратации: `osStore.Hydrate`,
  `hydrateRanges` (параллельные поддиапазоны), `rangeHydrator`,
  `defaultHydrateRange` (хендл на поддиапазон) — путь рабочий и становится
  основным механизмом change `fix-cfapi-write-cold-placeholder`. Единственное
  касание — форма вызова закрытия в `defaultHydrateRange`: `_ =` убрано, так
  как у `CfCloseHandle` больше нет результата; поведение то же.
- НЕ вводить могильный камень (запоминание отмены для будущих заданий с тем же
  ключом или диапазоном); НЕ отвечать фильтру на джобы, выброшенные полосой
  как отменённые (требование «Отменённые ядром джобы ДОЛЖНЫ выбрасываться при
  выборке» change `add-fetch-priority-lanes` не меняется).
- НЕ считать пересечение диапазонов адресом отмены; НЕ применять отмену более
  чем к одному заданию на колбэк.
- НЕ возвращать `windows.CloseHandle` для значений `CfOpenFileWithOplock` (F25
  остаётся в силе); НЕ удерживать хендлы CLI до выхода процесса.
- НЕ менять `CfOpenFileWithOplock`-флаги, политики и модификаторы регистрации
  sync root, `HydrateChunk`, `DefaultHydrateParallel`, `HydrateStallTimeout`,
  пул воркеров, полосы, агрегатор, реестр сессий.
- НЕ менять подкоманды `repair` (не гидрирует), `pin`, `unpin`, `dehydrate`,
  `hash`, `status`; НЕ менять детектор AV-stall.
- НЕ добавлять флаг конфигурации или переключатель отката — откат revert'ом
  коммита; НЕ менять `pkg/meta`, `pkg/fs`, gRPC-контракты; НЕ добавлять
  зависимости в go.mod.
- App-сторона (разбор маркеров hydrate-tree), инсталлятор, релиз — вне change.

## Related Requirements

BRD для agio Drive отсутствует — зафиксировано в `specs/index.md` («Замечания»:
бизнес-контекст живёт в архитектурном плане v13, changes ссылаются на SRS-001 и
ADR напрямую). SRS-001 (шифрование) к предмету отношения не имеет.

| Requirement | Якорь | Связь |
|---|---|---|
| ADR-005 Windows-транспорт V3 — провайдер Cloud Files API на Go | specs/decisions/ADR-005-cfapi-provider-windows-transport.md | Транспорт: колбэки FETCH_DATA/CANCEL_FETCH_DATA и их адресация |
| Отмена гидратации | openspec/specs/domain-cfapi-provider/spec.md:227 | MODIFIED: отмена применяется только к адресату |
| Гидратация по требованию | spec.md:201 | Ответ фильтру не меняется |
| Диагностика таймаутов фильтра и FETCH | spec.md:601 | Запись `CANCEL_FETCH_DATA:` получает диапазон и класс исхода |
| fetch-job-diagnostics | spec.md:1819 | `FETCH_CANCEL` / `FETCH_CANCEL_REJECTED` без изменений |
| Защищённые хендлы освобождаются CfCloseHandle (не архивирован) | openspec/changes/fix-cfapi-av-scan-stall/specs/domain-cfapi-provider/spec.md:53 | Хендл CLI-гидрации закрывается после последнего диапазона файла, а не после каждого диапазона; `CfCloseHandle` — без результата (сценарий «Отказ закрытия гейта» заменён сценарием «Закрытие без результата») |
| hydrate гидрирует файл диапазонами по 8 МиБ (не архивирован) | openspec/changes/add-fetch-worker-release-antihang/specs/clouddrive-hydrate/spec.md:62 | Диапазоны и порядок те же; хендл файла один |
| Отменённые ядром джобы ДОЛЖНЫ выбрасываться при выборке (не архивирован) | openspec/changes/add-fetch-priority-lanes/specs/fetch-priority-lanes/spec.md:89 | Не меняется; выброс теперь происходит только для адресованных отмен |

Порядок влития: после `fix-cfapi-av-scan-stall` (группа задач 3 — `CfCloseHandle`;
на линии `d063b628` влита). Change оформлен отдельно, а не итерацией
`fix-cfapi-av-scan-stall`: его Non-goals запрещают менять обработку FETCH_DATA
(«детектор только наблюдает»), а причина регрессии — в адресации отмен
диспетчера; закрытие хендлов там лишь вскрыло дефект. Откат и стенд-гейты
независимы.

## Capabilities

### New Capabilities

Нет.

### Modified Capabilities

- `domain-cfapi-provider`: `## MODIFIED Requirements` — «Отмена гидратации»,
  «Защищённые хендлы освобождаются CfCloseHandle» (сценарий «Закрытие без
  результата» вместо «Отказ закрытия гейта»); `## ADDED Requirements` —
  «Запись CANCEL_FETCH_DATA несёт диапазон и класс исхода», «CLI-гидрация
  держит один защищённый хендл на файл».

## Impact

- Код: `pkg/cfapi/dispatcher.go` (реестр, `matchCancelFetchData` `[НОВЫЙ]`,
  `OnCancelFetchData`, `Complete`, `ActiveFetch`, запись `CANCEL_FETCH_DATA:`),
  `pkg/cfapi/operations.go` (`HydrateHandle`, `OpenHydrateHandle` `[НОВЫЙ]`;
  `HydrateRangeByPath` удалён), `pkg/cfprovider/hydrate_cli.go` (`HydrateOps.Open`,
  `HydrateFile` `[НОВЫЙ]`, `runHydrateFile`), `pkg/cfprovider/inconsistent_cli.go`
  (`InconsistentOps.HydrateOpen`, шаг 7 `RepairInconsistent`),
  `cmd/clouddrive.go` (`cloudDriveHydrateOps.Open`,
  `cloudDriveInconsistentOps.HydrateOpen`). Коммит 3: `pkg/cfapi/operations.go`
  (`CfCloseHandle` без результата; `SetInSyncStateByPath`, `SetPinStateByPath`,
  `(*HydrateHandle).Close`), `pkg/cfprovider/hydration.go` (`defaultHydrateRange`
  — форма вызова закрытия), `pkg/cfprovider/hydrate_cli.go` (`runHydrateFile` —
  `defer f.Close()`), `pkg/cfprovider/inconsistent_cli.go` (`closeHandle`),
  `cmd/clouddrive.go` (`cloudDriveCfCloseHandle` — `func(syscall.Handle)`,
  `(*cloudDriveDehydrateGate).Close`).
- Тесты: `pkg/cfapi/dispatcher_cancel_test.go` `[НОВЫЙ]`,
  `pkg/cfprovider/hydrate_handle_test.go` `[НОВЫЙ]`; правки
  `pkg/cfapi/dispatcher_test.go` (два теста адресации отмены),
  `pkg/cfprovider/hydrate_cli_test.go` (фейк `Open`/`HydrateFile`),
  `pkg/cfprovider/inconsistent_cli_test.go` (фейк `HydrateOpen`). Коммит 3:
  `cmd/clouddrive_dehydrate_test.go`
  (`TestClouddriveDehydrateGateClosedWithCfCloseHandle` — сценарий «отказ —
  Warn» заменён на «закрытие без результата»); новых тест-файлов нет, тесты
  pkg/cfprovider групп 3–4 без правки.
- Контракт приложения: argv и маркеры `hydrate-tree` / `repair-inconsistent`
  не меняются.
- Стенд (Windows 26300): гейты G-HYD-0 … G-HYD-7 и повтор G3a4/a5 (tasks.md,
  группа «Стенд»); повтор гейта S7 (`gates-avstall.ps1`) на сборке коммита 3 —
  ожидание `errors=0` (tasks.md, задача 7.8). Замена бинарника и рестарт
  движка — только по объявлению.
- Требование «Защищённые хендлы освобождаются CfCloseHandle» не редактируется в
  дельте `fix-cfapi-av-scan-stall` (решение основной сессии по ревью итерации 2
  того change: чужие хунки в чужой дельте ломают `--strict` и описывают код,
  которого в линии ещё нет). Оговорка несётся ЗДЕСЬ собственной MODIFIED-дельтой
  (spec.md «Защищённые хендлы освобождаются CfCloseHandle»): `HydrateRangeByPath`
  заменён на `OpenHydrateHandle`, хендл CLI-гидрации закрывается после последнего
  диапазона файла; коммит 3 — `CfCloseHandle` без результата (сценарий «Отказ
  закрытия гейта» удалён: модель неверна, у `CfCloseHandle` нет результата —
  design.md «Дефект Integration #2», D12; заменён сценарием «Закрытие без
  результата»). Порядок архивации: `fix-cfapi-av-scan-stall` — раньше этого
  change (до того `openspec validate --strict` показывает INFO «Archive would
  refuse this delta» по этому заголовку — известный артефакт порядка); при
  архивации этого change его MODIFIED-дельта перекрывает сценарий «Отказ
  закрытия гейта» дельты `fix-cfapi-av-scan-stall`, которая не правится.
- `pkg/meta`, `pkg/fs`, `pkg/chunk`, gRPC-контракты, метасервис — без изменений.
