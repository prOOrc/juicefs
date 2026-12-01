# Design: add-cfapi-events-consumer

Контекст: серверный контракт реализован (`add-watch-events-rpc`, `add-meta-events-bridge`,
capability `domain-events-delivery` в change моста). Этот change — клиент: подписчик +
применитель + интеграция с обходом. Пометки: `[по фактуре]` — точное имя/сигнатуру
сверить при apply (перечень — в tasks 0.x); `[НОВЫЙ ТЕСТ]` — тест создаётся в этом
change; `[ВЛАДЕЛЕЦ]` — решение владельца (вынесено в proposal-ревью).

## D1. Где живёт подписчик

Тонкий метод в `pkg/meta` + вся логика в `pkg/cfprovider`.

- `pkg/meta/watch.go` (без build-тегов): интерфейс, чтобы не трогать большой интерфейс
  клиента меты и его моки:

```go
const WatchProtocolVersion uint32 = 1

// WatchEventsStreamer — необязательная возможность клиента меты: серверный стрим WatchEvents.
type WatchEventsStreamer interface {
    OpenWatchEvents(ctx context.Context, cursor []byte) (pb.MetaService_WatchEventsClient, error)
    SetOnAuthzGenerationChange(fn func())
}
```

- `pkg/meta/grpc_client_events.go` (те же build-ограничения, что у `grpc_client.go`):
  `OpenWatchEvents` на структуре клиента (grpc_client.go:85-155) по образцу
  `ScanChangelog` (grpc_client_lifecycle.go:198-221): `withAuth` (заголовки
  `x-session-id` + authorization, :525-572) → `client.WatchEvents` с
  `ProtocolVersion=1, Cursor=cursor` → обёртка стрима с `cancel`. Имя
  `OpenWatchEvents` (не `WatchEvents`), чтобы не столкнуться с одноимённым методом
  сгенерированного клиента при любой форме вложения `[по фактуре]`.
- Обоснование: прецедент `ScanChangelog` не содержит реконнекта внутри меты; сеансная
  реконнект-механика (HubOnline/Offline, `chrootSubdir`, :127-133) уже живёт в меты,
  подписчик получает ошибку стрима и уходит в свой backoff. Выносить применителя в
  отдельный пакет нельзя: ему нужны непубличные `checkFreshness`/`createEntry`/
  `markSelfEvent` (freshness.go:135-206, placeholders.go:222-286, ingest.go:571-575),
  а тесты cfprovider уже работают без cldapi.dll.

## D2. Применитель: пакет, API, воркеры

Новые файлы — в `pkg/cfprovider`, без build-тегов (CfAPI только через существующие
обёртки), поэтому компилируются и тестируются на любой ОС:

```go
// events.go
type EventsConfig struct { /* P1–P14, см. DefaultEventsConfig */ }
func DefaultEventsConfig() EventsConfig

type WalkNeed int
const ( NeedLocalScan WalkNeed = iota; NeedFullWalk )

type EventsHooks struct {
    // Walk вызывается из Run на старте и по расписанию; до возврата события не применяются.
    Walk func(ctx context.Context, need WalkNeed, reason WalkReason) error
}

type EventsMeta interface { // совпадает с meta.WatchEventsStreamer
    OpenWatchEvents(ctx context.Context, cursor []byte) (pb.MetaService_WatchEventsClient, error)
    SetOnAuthzGenerationChange(fn func())
}

func (p *Provider) WithEvents(meta EventsMeta, cfg EventsConfig, hooks EventsHooks) *Provider // прецедент .WithJournal (:226)
func (p *Provider) Events() *Events
func (e *Events) Run(ctx context.Context) error   // блокируется до ctx.Done
func (e *Events) Shutdown(timeout time.Duration)
func (e *Events) State() EventsState
```

Файлы: `events.go` (API, конфиг), `events_stream.go` (читатель, backoff, watchdog,
машина состояний), `events_cursor.go`, `events_dedup.go`, `events_apply.go` (маппинг),
`events_defer.go` (отложенные), `events_walk.go` (журнал касаний, пик-часы,
планировщик), `events_metrics.go`, `events_shell_windows.go` / `events_shell_other.go`
(`SHChangeNotify`, best-effort), `localstate.go` (вынесенные из `freshness.go` хелперы).

**Один последовательный применитель, а не два параллельных воркера** (отклонение от B0
«≤2 воркера» — используется 1, лимит соблюдён). События на один путь должны идти по
порядку (delete+create same name → единственная запись inode2; rename с занятой
целью); параллельные воркеры ломают порядок check-then-act даже при глобальном замке
мутаций. Отложенные события не блокируют применителя (таймер-колесо). Длинные
операции (DIR_MOVED) — один `os.Rename`, очередей нет.

## D3. Мутации применителя — переиспользование walk-кода

```go
func entryFromEvent(ev *pb.WatchEvent) (BackendEntry, bool) // size, mtime_ns, mode, inode; ok=false при невалидном пути
```

Рефакторинг `freshness.go` (поведение walk сохраняется): `checkFreshness` делится на
`assessFreshness(e, rel, localPath) (assess, error)` (вердикт + состояние
pinned/in-sync/own-plain-foreign) и выбор действия. Walk на `localNewer` по-прежнему
ставит выгрузку; применитель на `localNewer` ничего не делает (см. D4, FILE_WRITTEN).
`localstate.go`: `localPlaceholderState(localPath)` — вынесенная существующая проверка
pinned/out-of-sync/ambiguous `[по фактуре: текущее имя хелпера]`.

Правки журнала и индекса:
- `journal.go`: `HasOpsFor(rel string) bool`, `HasOpsUnder(prefix string) bool` —
  рядом с `HasDeleteFor`.
- индекс: `indexAfterBackendDirRename(oldRel, newRel)` — перенос записей префикса,
  рядом с существующим `indexAfterBackendRename` `[по фактуре: API индекса]`.

Порядок «файл, затем индекс» при удалении: сбой между шагами оставляет запись индекса
без файла — её уберёт очередь удаления при следующей сверке; обратный порядок породил
бы «усыновление» призрака.

## D4. Маппинг (реальные значения enum)

Проверки идут сверху вниз, первая сработавшая завершает.

| type | Правило |
|---|---|
| `FILE_WRITTEN`(7) | локальной записи нет или inode ≠ `ev.inode` → как FILE_CREATED; plain/foreign/unknown → конфликт (без мутаций, Warn); pinned → skip+Warn; вне in-sync → skip+Warn; `HasOpsFor` → отложить (журнал); size равен и \|Δmtime\| ≤ 2с → без действий; иначе `markSelfEvent(lower(rel))` → `store.Update(localPath, makeFsMetadata(entry), UpdateFlagVerifyInSync\|UpdateFlagDehydrate)` (тот же вызов, что freshness.go:195-196) → `fsys.InvalidateAttr(inode)` |
| `FILE_CREATED`(1) | имени нет → `createEntry` (identity = inode, MARK_IN_SYNC\|DEHYDRATE); plain → конфликт; own с тем же inode → без действий; own с другим inode → identity-first замена (старый in-sync, не pinned, `!HasOpsFor`): удалить старый (файл, потом индекс), создать новый; иначе конфликт; foreign/unknown → конфликт; `HasOpsFor` → отложить |
| `FILE_DELETED`(3) | записи нет → без действий; own in-sync, не pinned, без журнала → `markSelfEvent` → удалить файл → удалить запись индекса → `InvalidateEntry(parent, name)`; правки/pinned/журнал/plain/foreign → skip+Warn; busy → отложить |
| `FILE_RENAMED`(5) | `old_path` пуст или старого нет → как FILE_CREATED(`path`); новое имя занято, журнал на старом или новом, старый pinned/вне in-sync → skip+Warn (запись остаётся на старом пути); иначе `markSelfEvent` на оба пути → `os.Rename` → `indexAfterBackendRename` → `InvalidateEntry` старый родитель/имя и новый → `InvalidateAttr(inode)`; busy → отложить |
| `DIR_CREATED`(2) | существует → без действий; родитель есть → `createEntry` каталога; родителя нет → Lookup меты по компонентам от корня, достроить цепочку; занято plain/журналом → skip+Warn |
| `DIR_DELETED`(4) | нет → без действий; пуст и `!HasOpsUnder` → `markSelfEvent` → rmdir → индекс → `InvalidateEntry`; непуст, но все дети — own-плейсхолдеры с отложенным удалением → отложить; иначе skip+Warn |
| `DIR_MOVED`(6) | `old_path` пуст или старого нет → как DIR_CREATED(`path`); старый и новый существуют → новый авторитетен: удалить старое поддерево, если `!HasOpsUnder`, нет pinned, нет занятых дескрипторов, иначе skip+Warn; старый есть, нового нет: `HasOpsUnder(старый)` → skip+Warn; иначе достроить родителей нового → `markSelfEvent` оба пути → `os.Rename` → `indexAfterBackendDirRename` → инвалидация обоих → `InvalidateAttr(inode)`; busy → отложить |
| `UNKNOWN`(0), вне 1..7 | игнор + счётчик, стрим жив |

`xattrs` игнорируются (нет примитива и требования). `mode` используется только в
`entryFromEvent` для создания (read-only атрибут — тем же путём, что walk) и для
контроля «файл/каталог».

Уточнение к FILE_WRITTEN: «не новее → нет действий» трактуется как «size и mtime
совпадают в допуске»; любое расхождение применяется, даже если mtime события старше
локального (загрузка с сохранением старых времён) или размер разошёлся при mtime в
допуске (две правки подряд). В PoC-сверке оба случая — `localNewer`/ambiguous; для
события это ложные срабатывания: in-sync плейсхолдер по определению равен последней
известной версии hub.

## D5. DIR_MOVED и FILE_RENAMED: `os.Rename` + перенос индекса

Выбор против «материализация нового поддерева по листингу, затем удаление старого»
(Q9: cfapi-примитива переноса нет — `CfUpdatePlaceholder` не умеет rename):

- атомарность: одно имя никогда не отсутствует; при падении между шагами
  materialization остаётся полу-построенное новое поддерево и «старое»-призрак, нужен
  журнал незавершённых переносов; при `os.Rename` промежуточных состояний нет;
- identity, pin-состояние и гидратация всех детей сохраняются (B0 «перенос с
  сохранением identity» буквально);
- проводник получает одну операцию переименования, без «папка исчезла и появилась»;
- индекс: для файла уже есть `indexAfterBackendRename`; для каталога нужен один новый
  хелпер переноса префикса.

Риски и закрытие: (1) ingest получит callback переименования каталога — супрессия
`markSelfEvent` на путь каталога обязательна; задача apply проверяет, что обработчик
переименования каталога в ingest консультирует окно супрессии `[по фактуре]`; (2)
открытые дескрипторы внутри поддерева → sharing violation → busy-отложение; (3) inode
старого родителя для `InvalidateEntry` определяется Lookup-цепочкой по `old_path` до
переноса (в событии только новый `parent`).

Pinned записи внутри переносимого каталога переносятся вместе с ним (данные и
pin-состояние не меняются, путь соответствует hub). Решение в зоне молчания B0 —
вынесено на ревью владельца `[ВЛАДЕЛЕЦ]`.

## D6. Синтетика границы

`*_DELETED` с `parent=0`, `name=""` применяются по `path`; inode родителя для
инвалидации — Lookup-цепочка по `path` до мутации. `DIR_DELETED` с `path="/"`
(перенесён сам корень маунта) — игнор + Warn + счётчик `root_moved`: chroot сеанса
привязан к inode, пространство имён остаётся доступным, удалять sync root нельзя.

## D7. Машина состояний и что видит супервизор

| Из | В | Условие |
|---|---|---|
| stopped | syncing | `Run` стартовал |
| syncing | live | `WatchStarted` при непустом сохранённом курсоре (без hub-обхода); или полный обход завершился |
| live | syncing | `WatchCursorRejected` |
| syncing/live | degraded | `Unimplemented`; `FailedPrecondition` версии протокола; `PermissionDenied`; стрим не устанавливается >120 с подряд |
| degraded | live / syncing | `WatchStarted` с подтверждённым / отсутствующим или отклонённым курсором |
| любой | stopped | ctx serve отменён |

В `syncing` хвостовая подписка активна и события применяются — «ожидается обход», а не
разрыв (отклонение от B0 «курсор отклонён при невозможном resync → DEGRADED»).

Строки журнала (стабильные токены, без путей и курсора):

- `[events] state=live reason=cursor-accepted|walk-done`
- `[events] state=syncing reason=no-cursor|cursor-expired|cursor-invalid|recovered`
- `[events] state=degraded reason=unimplemented|protocol|permission|stream-timeout`
- `[events] state=stopped reason=shutdown`
- `[events] resync reason=<r> scheduled_at=<RFC3339> peak_deferred=<bool>`
- `[events] reconcile scheduled_at=<RFC3339>`
- `[events] stats applied=… noop=… conflict=… pinned=… journal=… deferred=… dedup=… unknown=… buffered=…` (раз в 10 мин)

Код канала не вызывает `os.Exit`/`log.Fatal`/`panic`; слово FATAL не печатается ни в
одной ветке; текст gRPC-ошибки логируется как `code=<code> msg=<обрезка 256>`.

## D8. Курсор-файл

`events.cursor` в state-dir (рядом с `ops.journal`, `placeholders.journal`; default
`%LOCALAPPDATA%\AgioDrive\<volume>`, index.go:71). JSON ≤ 4096 байт:
`{"protocol_version":1,"cursor":"<base64 std>","saved_at":"<RFC3339 UTC>"}`. Запись:
tmp в том же каталоге → `Sync` → `Rename` поверх. Сохраняется позиция последнего
**применённого** батча (не последнего полученного), чтобы потерянные между сбросами
события гарантированно повторились. Троттлинг: после 500 применённых событий или раз в
5 с и только при изменении позиции; безусловно — после `WatchStarted` и при
завершении. Heartbeat-курсор тоже сохраняется (по троттлингу): позиция остаётся у
хвоста, иначе нерелевантные записи кольца вытеснят её. Файл отсутствующий, не
разбираемый, длиннее 4096 байт или с `protocol_version != 1` — считается
отсутствующим.

## D9. Реконнект, сердцебиение, сон, деградация

- Backoff: `min(60с, 1с × 2^(n−1)) × (1 + jitter[0;0,2])`; n сбрасывается после
  `WatchStarted`.
- Watchdog: `3 × heartbeat_interval_ms` без кадров (0 в кадре → 30000 мс) → отмена
  стрима → реконнект с применённым курсором. Монотонные часы: после сна системы
  срабатывание сразу при первом тике — ≤90 с.
- Обратное давление: при заполненной очереди читатель не вызывает `Recv`, ничего не
  отбрасывается; `events: slow consumer` → реконнект с курсором.
- Офлайн: пауза до 60 с между попытками, без busy-loop; работа ingest/гидратации не
  блокируется.
- Устаревшие поколения: читатель стрима, замещённого новым (`Aborted superseded` или
  отмена watchdog), выходит без действий — счётчик поколений стрима.
- Классификация статусов окончания — в дельте «Реконнект, сердцебиение и сон» (D-18).

## D10. Дедуп

Кольцо 10000 uuid на процесс (`map` + FIFO), только в памяти. Повтор пакета = 0
мутаций гарантируется прежде всего идемпотентностью маппинга (нет записи → создать;
совпадает → без действий); кольцо — оптимизация повторов после реконнекта внутри
процесса. После рестарта повтор начинается с применённого курсора, поэтому пустое
окно не вредит.

## D11. Echo собственных событий

Каждая мутация применителя начинается с `markSelfEvent(lower(rel))` (10-с окно,
ingest.go:571-575); применитель никогда не пишет в журнал выгрузки. Событие о
собственной выгрузке: пока есть `OpUpload` на имя — отложено (журнал), после —
перечитывание из меты даёт равенство → без действий.

## D12. Отложенные события

`deferred` map с ключом `lower(path)`, новое событие на тот же путь заменяет
отложенное. Опрос раз в 2 с. Сроки: busy 60 с, ожидание журнала 600 с; истечение →
skip+Warn+счётчик. При освобождении запись перечитывается из меты (Lookup по
родителю/имени) и применяется её текущее состояние; для удаления — только если записи
в мете нет. Отложенные не блокируют применителя и не удерживают курсор.

## D13. Старт serve и интеграция с walk

```go
// cmd/clouddrive.go, после :755
provider := cfprovider.New(root, volume, nil, cfapi.NewDispatcher(...)).WithData(fsys, idx).WithJournal(journal).WithFetchWorkers(...)
var events *cfprovider.Events
if eventsSubscription { // флаг --events-subscription
    streamer, ok := metaCli.(cfprovider.EventsMeta)
    if !ok { /* FATAL до старта провайдера: программная ошибка */ }
    events = provider.WithEvents(streamer, cfprovider.DefaultEventsConfig(), cfprovider.EventsHooks{Walk: walkHook})
}
provider.Start(ctx)

// :768-776
go func() {
    if err := provider.WaitReady(ctx); err != nil { return }
    provider.StartIngest(ctx)
    if events == nil {
        provider.StartWalk(ctx) // PoC-путь без изменений
        return
    }
    _ = events.Run(ctx)        // сам решает, какой обход нужен, и вызывает Walk-хук
}()

// :781-783
<-ctx.Done()
if events != nil { events.Shutdown(5 * time.Second) }
provider.Stop()
```

`walkHook(ctx, need, reason)`: `NeedLocalScan` → `provider.RunLocalScan(ctx)`;
`NeedFullWalk` → `provider.RunWalk(ctx)`.

Запуск после `WaitReady`, не параллельно: мутации CfAPI требуют подключённого
провайдера и населённого верхнего уровня; `StartIngest` раньше — супрессия
самособытий работает независимо от порядка.

Вердикт старта:

| Первый результат стрима | Состояние | Обход |
|---|---|---|
| `WatchStarted`, сохранённый курсор непуст и принят | live | только локальная часть (`RunLocalScan`), листинг hub не запрашивается |
| `WatchStarted`, курсора не было | syncing | полный обход (`RunWalk`), затем live |
| `WatchCursorRejected` | syncing | новый стрим с пустым курсором (хвост), полный обход по правилам resync |
| `Unimplemented` / protocol / `PermissionDenied` | degraded | полный обход (PoC) |
| стрим не установлен 120 с (стартовое ожидание первого кадра 30 с) | degraded | полный обход (PoC) |

**Локальная часть сверки — уточнение к FR-SUB-003.** Требование «Сверка при старте»
ставит в очередь выгрузки локальные файлы без плейсхолдера и вне in-sync при каждом
запуске serve (сценарий «Локальная правка при выключенном serve выгружается»). Без
hub-обхода это обязан делать обход по локальному диску: `RunLocalScan` перечисляет
локальные каталоги и для каждой записи: нет в индексе → classifyIdentity (plain →
очередь выгрузки, foreign → конфликт, own → усыновление); в индексе и вне in-sync →
очередь выгрузки; запись индекса без файла → очередь удаления. Те же хелперы, что
walk, только источник — диск, а не листинг.

## D14. Точки входа обхода (без `Stop()`)

`walkStarted` — одноразовый за запуск, сброс только в `Stop()` (walk.go:253). Поэтому:

- `StartWalk(ctx)` — без изменений, только PoC-путь.
- Тело BFS выносится в `walkCore(ctx, reason)` (те же 4 воркера, тот же инвариант
  «имя было в перечислении и исчезло», :777-781).
- `RunWalk(ctx) error` — полный обход, реентерабельный и эксклюзивный: `walkRunning`
  под `p.mu`, `ErrWalkRunning` если обход идёт, возвращается по завершении,
  отменяемый через ctx.
- `RunLocalScan(ctx) error` — локальная часть.

## D15. Согласование обхода с применителем

События применяются **параллельно** с идущим обходом (отклонение от дословного B0
«применять события после него»): при паузе применения на время обхода большого дерева
накапливается лаг >1024 записей → `events: slow consumer` → цикл реконнектов, либо
курсор выходит из кольца. Идемпотентность обеспечивают:

1. **Журнал касаний** (`events_walk.go`): применитель для каждого мутированного пути
   пишет `seq` в `files`/`dirs` (каталоги — для проверки предков). Обход на старте
   берёт `since = touch.Seq()` и перед любой мутацией записи проверяет
   `TouchedSince(rel, since)` (файл или предок-каталог); true → пропуск + счётчик.
   Закрывает три гонки: обход создаёт призрак по устаревшему листингу после
   удалённого применителем файла; обход ставит в выгрузку plain-файл, который
   применитель только что заменил плейсхолдером; обход откатывает метаданные на
   версию из устаревшего листинга. Журнал живёт только пока идёт обход; лимит 32768
   записей; при переполнении текущий обход отменяется и перезапускается (не более 2
   раз за запуск, затем — без защиты, Warn + счётчик).
2. **Предохранитель устаревшего листинга** (только при включённом флаге): в ветке
   `localNewer` обход не ставит выгрузку, если запись — own-плейсхолдер in-sync без
   операций журнала.

**Призраки.** Пропущенные применения (busy-таймаут, pinned, конфликт) никогда не
«дойдут» следующим событием. Чтобы 24-часовой обход был настоящим предохранителем,
полный обход при включённом флаге удаляет локальные own-плейсхолдеры in-sync, не
pinned, без операций журнала, отсутствующие в **успешном** листинге своего каталога
`[по фактуре: делает ли walk это сегодня — если да, требование закрывается
существующим кодом и тестом]`.

## D16. Resync, пик-часы, 24-часовый обход

```go
// events_walk.go
const (
    peakStartUTC = 6 * 3600  // 09:00:00 МСК
    peakEndUTC   = 10 * 3600 // 13:00:00 МСК, не включительно
)
func inPeakWindow(t time.Time) bool {
    u := t.UTC()
    if wd := u.Weekday(); wd == time.Saturday || wd == time.Sunday { return false }
    s := u.Hour()*3600 + u.Minute()*60 + u.Second()
    return s >= peakStartUTC && s < peakEndUTC
}
// nextOutsidePeak: тот же день 10:00:00 UTC + jitter[0;30мин]; если момент ≤ now — сейчас
```

- Resync (триггеры: нет курсора; курсор отклонён; восстановление без курсора):
  snapshot+tail = стрим с пустым курсором → сразу сохранить `WatchStarted.cursor` →
  полный обход → live. Хвостовая подписка активна всё время.
- Лимитер: не более одного полного обхода за 10 мин на процесс (стартовый —
  исключение).
- В окне: никаких автоматических полных обходов/resync; отложенный — на 13:00:00 МСК
  + джиттер ≤30 мин. Стартовый обход при запуске — исключение. Доставка событий в
  окне не приостанавливается.
- 24-часовый: `lastFullWalkEnd + 24ч + jitter[0;30мин]`; если момент в окне — сдвиг
  на конец окна (худший интервал 28 ч 30 мин); если обход идёт — повтор через час.
- Причины обхода (`WalkReason`): `startup`, `no-cursor`, `cursor-expired`,
  `cursor-invalid`, `degraded-recovery`, `scheduled-24h`, `authz`.

## D17. Смена поколения полномочий

В обработчике heartbeat сеанса (grpc_client.go:737) при изменении значения поколения
вызывается новый колбэк `SetOnAuthzGenerationChange` (отдельный слот, не
`SetOnReconnect`, который занят под `VFS.ReplayWriteJournal`, :429-446). Подписчик:
отменяет стрим → сразу открывает новый с применённым курсором → планирует полный
обход с причиной `authz` в ближайшем разрешённом слоте. Обход нужен для случая выдачи
права на новое поддерево: его записи никогда не существовали локально, и события по
ним не придут. `PermissionDenied "events: permission revoked"` → degraded(permission)
с повторами раз в 60 с либо немедленно по колбэку.

## D18. `--read-only`

Применитель в read-only работает по общим правилам: удалённые изменения должны быть
видны, а правила конфликтов (plain/pinned) и так защищают всё локальное. Применитель
никогда не ставит в очередь выгрузку ни в каком режиме.

## D19. Метрики

Реестра прометея в движке нет; регистрация по прецеденту `InitMetrics(reg)`
(base.go:639, fs.go:238), толерантная (`reg == nil` → no-op):
`cfprovider.InitEventsMetrics(reg prometheus.Registerer)`.

`cfapi_events_state{state}`, `cfapi_events_frames_total{frame}`,
`cfapi_events_reconnects_total{reason}`, `cfapi_events_applied_total{type,verdict}`,
`cfapi_events_deferred`, `cfapi_events_buffered_events`, `cfapi_events_buffer_bytes`,
`cfapi_events_cursor_saves_total`, `cfapi_events_walks_total{reason}`,
`cfapi_events_walk_skipped_touched_total`, `cfapi_events_stale_listing_skipped_total`,
`cfapi_events_apply_seconds`, `cfapi_events_delivery_latency_seconds{source="mtime"}`.

Латентность «от фиксации на сервере» клиенту неизвестна (в `WatchEvent` нет времени
коммита); для FILE_WRITTEN приближение — `mtime_ns`. Метки не содержат путей: только
тип, вердикт, причина.

## D20. Имя флага движка

`--events-subscription` (bool, default `false`), serve. Симметрия имён: у прокси
`--events-enabled` включает мост-потребителя, у продюсера `--outbox-enabled`; у
клиента флаг назван по действию, чтобы одно имя не означало разное в разных
бинарниках. Дополнительных `--events-*` флагов в MVP нет (P1–P14 — константы
`DefaultEventsConfig`).

## D21. Приложение (смежный change `add-engine-events-subscription` в репо приложения)

```go
// pkg/v3/engine.go
type EngineSpec struct {
    // ... существующие поля
    EventsSubscription bool // передать движку --events-subscription
}
func EngineArgs(spec EngineSpec) []string {
    args := []string{"serve", spec.MetaURL, "--root", spec.RootPath, "--sts-enabled", "--state-dir", spec.StateDir}
    if spec.Subdir != "" { args = append(args, "--subdir", spec.Subdir) }
    if spec.EventsSubscription { args = append(args, "--events-subscription") }
    return args
}
```

`MountService.specFor` (mounts.go:355-366) заполняет `EventsSubscription` из настройки
приложения (булев ключ секции V3 конфигурации `pkg/config` `[по фактуре: структура и
ключ настройки]`). Супервизор (supervisor.go:448, `cfg.Args`) не меняется.

Дефолт настройки приложения — `true` `[ВЛАДЕЛЕЦ]`: UI нет до волны 2, значит дефолт и
есть значение; при `true` и отсутствии моста клиент по B0 уходит в DEGRADED и
работает как PoC (стартовый обход), процесс жив, супервизор не рестартует; при
`false` функция недостижима до волны 2. Дефолт движка остаётся `false`, чтобы ручной
запуск и старые приложения не меняли поведение.

Супервизор-невмешательство: код канала не пишет FATAL, не меняет exit-код, не
завершает процесс. `DEGRADED` в состояниях супервизора не появляется (волна 2).

## D22. Видимость в проводнике

Создание/удаление/перенос идут через обычные файловые API — проводник видит их без
F5. `CfUpdatePlaceholder` меняет метаданные: строка свойств может не обновиться без
F5. Best-effort: `SHChangeNotify(SHCNE_UPDATEITEM, SHCNF_PATHW, path)` через
`LazyDLL("shell32.dll")` в `events_shell_windows.go` (CGO_ENABLED=0 сохраняется),
no-op на других ОС; проверяется только живой пробой, в unit-гейты не входит.
