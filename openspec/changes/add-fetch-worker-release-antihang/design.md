# Design: add-fetch-worker-release-antihang

## Architectural Context

Пул гидратации (HEAD 3c534445):

- `startFetchPool` (pkg/cfprovider/fetch.go:112) запускает фидер полос, воркеры и
  слив переполнения. При полосах (`--fetch-lanes`, дефолт ON — cmd/clouddrive.go:232)
  воркер — `fetchLanesWorker` (fetch.go:272-299): `lanes.acquire` → `handleFetchData`
  → `lanes.done(lj)` либо `yieldBack`. Без полос — `fetchWorker` (fetch.go:226-238).
- `handleFetchData` (fetch.go:350-642) синхронно ведёт джобу до ответа и держит
  горутину воркера всё это время. Сторож — `time.AfterFunc(p.fetchWatchdogTimeout)`
  (fetch.go:384-394), только Warn. `finish()` (fetch.go:366-375) — CAS: датчик
  `hydrateActive`, `d.Complete(job)` — ровно один раз, вызывается обработчиком.
- Блокирующие точки read-фазы: `p.fetchPathOf` → `ResolveIno` (fetch.go:768, контекст
  пула), `openFetchFile` → `fbackend.Open` (fetch.go:793), `f.Pread` (fetch.go:945,
  :1036), ожидания агрегатора (fetch_aggregator.go:543 `awaitFillFront` ≤ 2 с,
  :643 `awaitHandle`), `p.store.TransferData` → CfExecute (fetch.go:550, :1065).
- `mctx` джобы — `meta.WrapWithCancel(ctx пула serve, …)` (fetch.go:789), отменяется
  defer'ом в конце; per-job дедлайна нет. `meta.Context` встраивает `context.Context`
  (pkg/meta/context.go:26-36) и передаётся в gRPC-заглушку как есть
  (`m.client.Read(m.withSessionID(ctx), req)`, pkg/meta/grpc_client_data.go:40) —
  отмена контекста прерывает незавершённый RPC.
- Планировщик полос `fetchLanes` (fetch_lanes.go:267-289): `high`/`low` — `list.List`,
  счётчики `runHigh`/`runLow`/`idle`/`yielding` под `l.mu`; `done(lj)` (fetch_lanes.go:570)
  и `yieldBack(lj)` (:543) — единственные точки декремента; `acquire(afterYield=true)`
  снимает учёт уступающей джобы (:369-408). Выполняемые джобы планировщик не хранит —
  только счётчики.
- Проба после ответа — fire-and-forget горутина (fetch.go:629-640) →
  `probeFetchMismatch` (:1113) → `placeholderFactsOf` → `PlaceholderStandardInfoByPath`
  (pkg/cfapi/cfapi.go:426) → `openPlaceholderHandle` (:373-389): файл открывается
  `GENERIC_READ|GENERIC_WRITE`, шаринг `FILE_SHARE_READ|FILE_SHARE_WRITE`.
- Прецеденты в пакете: бюджеты вызовов выгрузки (`ingest_budget.go:69`
  `callWithBudget`, реестр зависших `stuck`, кулдаун `blockedUntil` — ingest.go:141-170).

## Goals / Non-Goals

Goals:
- Воркер пула никогда не занят джобой, которая не прогрессирует дольше предела.
- Ровно один ответ фильтру на джобу при любом исходе, включая оставленную.
- Счётчики полос симметричны: каждый инкремент имеет ровно один декремент.
- Re-issue платформы по зависшему файлу не плодит параллельные джобы и не идёт чаще
  паузы файла.
- Спам `fetch-probe-failed` при параллельной гидратации устранён.

Non-Goals: см. proposal.md.

## Decisions

### D1. Один механизм на оба предела — «часы прогресса» `fetchRun`

На каждое выполнение джобы создаётся объект выполнения `fetchRun` (новый файл
`fetch_run.go`): один перезаряжаемый таймер `time.AfterFunc`, признак abandon, счётчик
доставленного и отмена контекста backend-вызова.

- Таймер взводится на `fetchFirstByteTimeout` в момент старта read-фазы
  (`phase.Store("read")`, fetch.go:408).
- Каждое событие прогресса перезаряжает таймер: пока джоба не передала фильтру ни байта —
  на `fetchFirstByteTimeout`, после первой успешной передачи — на `fetchWatchdogTimeout`.
- Срабатывание = abandon с причиной `first-byte` (ни байта в трансфер) или `stall`.
- Терминал останавливает таймер.

Так `--fetch-watchdog-timeout` становится пределом простоя после первого байта, а новый
флаг — пределом до первого байта. Отдельного таймера на «весь job» нет: гигант
(4 ГБ ≈ 10 мин при 7.2 МБ/с) больше не получает ложного срабатывания на 60-й секунде.

Отклонение от формулировки задачи «0 байт ушло в трансфер»: событием прогресса считается и
возврат `Pread` с `n > 0` (см. D2), иначе монолит 8 МиБ на канале медленнее ~0.27 МБ/с
ложно оставлялся бы на 30-й секунде при непрерывном чтении.

### D2. Что считается прогрессом

Два события, оба на горутине обработчика:

1. `f.Pread` вернула `n > 0` — backend отдаёт данные (fetch.go:945 монолит, :1036
   порционная);
2. `p.store.TransferData` вернулась без ошибки — порция доставлена фильтру (:1065;
   финальный ответ монолита — терминал, перезарядка не нужна).

Предел после первого события — `fetchFirstByteTimeout`, после первой успешной передачи —
`fetchWatchdogTimeout`. Ожидание агрегатора (`serve`) перезарядок не делает и покрыто
пределом от старта read-фазы (его собственные ожидания ≤ 2 с + окно 4 МиБ).

### D3. Обработчик — единственный, кто отвечает; воркер только ждёт сигнал abandon

Горутина-обработчик запускается на каждое выполнение джобы; горутина воркера ждёт
`done` обработчика либо закрытый канал abandon. Обработчик всегда доводит джобу до
ровно одного ответа — в том числе после abandon (он остаётся жить без слота). Воркер
никогда не отвечает фильтру: гонки «двойного ответа» нет по построению.

```go
// pkg/cfprovider/fetch.go

// fetchHooks — хуки выполнения джобы (nil-поля — нет хука).
type fetchHooks struct {
    yield func() bool // уступка полосы (lanes.shouldYield)
}

var errFetchAbandoned = errors.New("fetch job abandoned: worker slot released")

// runFetchJob выполняет джобу в отдельной горутине и возвращает управление воркеру
// либо по терминалу обработчика, либо в момент abandon — слот свободен, не дожидаясь
// возврата блокирующего вызова backend. Обработчик числится в p.wg: Add идёт, пока
// счётчик держит сам воркер (wg.Add при нулевом счётчике запрещён — здесь он ненулевой).
// yield — фабрика хука уступки: получает объект выполнения, чтобы заглохнуть после
// abandon (D5); nil — без уступки (legacy, тесты).
func (p *Provider) runFetchJob(ctx context.Context, job *cfapi.FetchDataJob, yield func(run *fetchRun) bool) error {
    run := newFetchRun(p, job)
    defer run.stopClock()
    var h fetchHooks
    if yield != nil {
        h.yield = func() bool { return yield(run) }
    }
    done := make(chan error, 1)
    p.wg.Add(1)
    go func() {
        defer p.wg.Done()
        done <- p.serveFetchJob(ctx, job, run, h)
    }()
    select {
    case err := <-done:
        return err
    case <-run.abandonCh():
        return errFetchAbandoned
    }
}

// handleFetchData — прежний вход для существующих вызовов и тестов: та же джоба,
// синхронно, без обёртки (часы и abandon действуют).
func handleFetchData(ctx context.Context, p *Provider, job *cfapi.FetchDataJob, yld ...func() bool) error {
    var h fetchHooks
    if len(yld) > 0 {
        h.yield = yld[0]
    }
    run := newFetchRun(p, job)
    defer run.stopClock()
    return p.serveFetchJob(ctx, job, run, h)
}
```

Цена — одна горутина и две операции канала на джобу; буфер и владение файлом не
передаются между горутинами (в отличие от схемы «воркер отвечает за оставленную джобу»).

```go
// pkg/cfprovider/fetch_run.go

// fetchRun — состояние одного выполнения fetch-джобы: часы прогресса (D1/D2), признак
// abandon и отмена контекста backend-вызова. mu — короткие критические секции; доступ
// к полям — только через методы.
type fetchRun struct {
    p   *Provider
    job *cfapi.FetchDataJob

    mu        sync.Mutex
    timer     *time.Timer
    armed     bool
    abandoned bool
    cause     string        // "first-byte" | "stall" — причина последнего взвода
    delivered int64         // байты, доставленные фильтру этой джобой
    cancel    context.CancelFunc // отмена jctx (openFetchFile/агрегатор)
    changed   chan struct{}      // закрытие — abandon, ровно один раз
}

func newFetchRun(p *Provider, job *cfapi.FetchDataJob) *fetchRun

// arm — взвод часов на предел d (перезарядка); после abandon — no-op.
func (r *fetchRun) arm(d time.Duration)
// progress — событие прогресса: transferred=false — Pread вернул n > 0 байт;
// transferred=true — передача фильтру прошла (delivered += n). Перезарядка часов:
// delivered == 0 → предел первого байта (cause first-byte), иначе предел простоя
// (cause stall).
func (r *fetchRun) progress(n int64, transferred bool)
// bindCancel — публикация отмены jctx (вызывается один раз на выполнение).
func (r *fetchRun) bindCancel(c context.CancelFunc)
// isAbandoned — атомарное чтение признака abandon.
func (r *fetchRun) isAbandoned() bool
// abandonCh — канал, закрываемый при abandon.
func (r *fetchRun) abandonCh() <-chan struct{}
// stopClock — остановка часов на терминале.
func (r *fetchRun) stopClock()
// onExpire — колбэк таймера: единственная точка abandon.
func (r *fetchRun) onExpire()
```

`onExpire` под `mu`: если часы взведены и abandon ещё не было — ставит признак, снимает
взведение, читает `cancel`; вне `mu`: вызывает `cancel()` (если опубликована), пишет Warn
и закрывает `changed`. Признак `watchdog` на терминале ставит обработчик (Changes).

### D4. Ответ abandon — существующий статус отмены

Оставленная джоба отвечает `StatusCloudFileRequestCanceled` на недоставленный остаток
диапазона — тот же ответ, что и ветка `job.Cancel` между порциями (fetch.go:931-938,
:1011-1015): `answerOff = RequiredOffset + delivered`, `answerLength = RequiredLength −
delivered`. Новый NTSTATUS не вводится: платформа уже обрабатывает ответ-отмену
(цикл re-issue из журнала стенда), а отказ-ошибка ломал бы медленный, но живой фетч
(живой случай 23:16-23:20: данные пришли через 4 минуты). Ритм re-issue задаёт пауза
файла (D8).

### D5. Счётчики полос: `done` ровно один раз; компенсация `yielding`

Воркер вызывает `lanes.done(lj)` один раз на каждое взятие — после терминала обработчика
или после abandon:

```go
// fetchLanesWorker (fetch.go:272-299), тело цикла
lj, ok := lanes.acquire(afterYield)
if !ok {
    return
}
afterYield = false
logFetchQueueWait(lj.job)
err := p.runFetchJob(ctx, lj.job, func(run *fetchRun) bool {
    if run.isAbandoned() {
        return false
    }
    return lanes.shouldYield(lj)
})
if errors.Is(err, errFetchYielded) {
    lanes.yieldBack(lj)
    afterYield = true
    continue
}
lanes.done(lj) // в том числе после errFetchAbandoned
```

Оставленная горутина-обработчик после abandon может оказаться внутри уступки: `shouldYield`
увеличил `yielding`, а воркер уже вышел из уступить-цикла. Компенсация: `shouldYield`
ставит `lj.yieldPending = true` одновременно с `yielding++`; `yieldBack` снимает флаг;
`done` при живом флаге делает `yielding--` (fetch_lanes.go:495-579). Штатный путь
уступок не меняется — `acquire(afterYield=true)` снимает учёт как прежде, существующие
тесты полос не правятся.

### D6. Отмена контекста backend-вызова

В начале read-фазы обработчик заводит `jctx, jcancel := context.WithCancel(ctx)` и
публикует `jcancel` через `run.bindCancel(jcancel)`; `defer jcancel()`. `jctx` —
родитель `mctx` (`meta.WrapWithCancel(jctx, …)`) и аргумент `fetchPathOf`/`fetchOrRead`
(вместо `ctx` пула). Abandon вызывает `jcancel()`: `ResolveIno`, `Open` и `Pread` идут
через gRPC меты с этим контекстом и возвращаются с ошибкой; ожидания агрегатора тоже
слушают `ctx.Done()`. Возврат вызова, не слушающего контекст, не гарантируется — тогда
обработчик отвечает после его возврата, а до того горутина остаётся в памяти (см. Risks).

### D7. Дедупликация — правило трёх условий на выборке

Планировщик при выборке не берёт ждущую джобу J, пока есть выполняемая R, для которой
одновременно: тот же `job.FileID` (inode — есть у всех колбэчных джоб); пересекаются
обязательные диапазоны `[RequiredOffset, RequiredOffset+RequiredLength)`; одинаковый
класс размера — обе `< 4 МиБ` (`fetchAggWindowBytes`) либо обе `≥ 4 МиБ`; и приоритет:
`R.lane == HIGH` или `R.lane == J.lane`.

- «HIGH не ждёт LOW»: интерактивное чтение не встаёт за фоновым гигантом.
- «Мелкая не ждёт гигант»: чтение заголовка файла (AV, эскиз) не ждёт 10-минутного
  гиганта того же файла — его обслужит окно агрегатора.
- Гигант за гигантом (зомби-цикл re-issue) и мелкая за мелкой — дедуплицируются.

Правило применяется в `popReadyLocked` (пропуск с оставлением в очереди, как уже сделано
для отменённых — fetch_lanes.go:438-459) и учитывается в `pickLocked`, `pickableLocked`,
`shouldYield` (голова HIGH — первая берущаяся, счёт ждущих HIGH — число берущихся) и
`ageTick` (переносится только неперекрытая голова LOW). Выполнение: планировщик хранит
`running []*laneJob` (добавление в `pickLocked`, снятие в `done`/`yieldBack`) — не больше
`workers` записей, проверка O(workers). Legacy FIFO правило не действует.

### D8. Пауза файла (backoff) — в планировщике

`backoff map[uint64]fetchBackoff` под `l.mu` (ключ — `job.FileID`):

```go
type fetchBackoff struct {
    attempts     int
    until        time.Time
    lastFailure  time.Time
}

const (
    fetchBackoffBase        = 2 * time.Second
    fetchBackoffMax         = 30 * time.Second
    fetchBackoffIdleTTL     = 10 * time.Minute
    fetchBackoffCapAttempts = 3                // амендимент D8 17.12
    fetchBackoffLongCap     = 10 * time.Minute // амендимент D8 17.12
)

type fetchOutcome int
const (
    fetchOutcomeOK        fetchOutcome = iota // completed
    fetchOutcomeAbandoned                     // abandon по D1
    fetchOutcomeRejected                      // CfExecute вернул ошибочный HRESULT
)

// noteOutcome — исход терминала джобы (детали амендмента D8 — в блоке
// «Амендимент D8 17.12» ниже): OK снимает паузу файла; серия и TTL-чистка
// считаются от until — конца паузы.
func (l *fetchLanes) noteOutcome(fileID uint64, out fetchOutcome)
```

`popReadyLocked` не берёт джобы файлов в паузе (остаются в полосе, воркер не занят).
Сигнал на разблокировку — `noteOutcome` и тик `run` (`PausePoll` = 2 с): разблокировка
запаздывает не больше `PausePoll`, поэтому база взята равной 2 с. Триггеры — только abandon и отвергнутый
фильтром ответ (`term.hrFail`, покрывает `0x8007018e` и `portion failed` из журнала
стенда); отказ чтения backend (EIO/EOF/NotFound) паузу не начинает — ошибки вида
«файл удалён» остаются мгновенными. В legacy FIFO паузы нет.

**Амендимент D8 17.12 — эскалация капа при повторных abandon'ах.** Живая фактура
стенда 17.12 ~02:00–02:40: ~7 файлов ПЕРМАНЕНТНО висят на meta-Read (реставрированные
15.12; серверный класс — прокси без ffe56a64; не лечится ни компакцией — второй проход
gc дал 169 chunks/0 bytes, ни клиентом). Каждая попытка висит ~5 минут серверно, наш
abandon срабатывает на 30-й секунде, прежний кап 30 с давал вечный retry-цикл каждые
~60 с на файл — 7 файлов держали ~7 прокси-слотов ПОСТОЯННО → конгестия: setup-RPC
hydrate-CLI ребёнка стоял 11+ минут, здоровые файлы под штормом читались 180–300 с
вместо 413 мс. Перманентные серверные висяки не должны ретраиться каждые 30 с вечно.
Таблица пауз серии abandon'ов одного файла:

| исход в серии | пауза |
|---|---|
| 1–3 | 2 с / 4 с / 8 с (кап 30 с — быстрый ритм для транзиентных зависаний) |
| 4 | 60 с |
| 5 | 120 с |
| 6 | 240 с |
| 7 | 480 с |
| 8+ | 10 минут (`fetchBackoffLongCap`, потолок — СТАБИЛЬНО) |

Формула: попытки 1–3 — `base << (attempts-1)` с капом `fetchBackoffMax`; попытки 4+ —
`fetchBackoffMax << (attempts-fetchBackoffCapAttempts)` с капом
`fetchBackoffLongCap`. Серия продолжается, пока исходы приходят не позже IdleTTL от КОНЦА
паузы (`now <= until + IdleTTL`) — кап 10 минут держится стабильно (итерация 2 ревью:
гвард серии по `lastFailure` сбрасывал серию 8-го исхода собственным потолком 10 м —
реальный цикл ~29 мин с бёрстом 2/4/8 с; теперь постоянный висяк ретраится ~10.5-минутным
циклом, ~5.7 ретрая/час вместо ~16/час). OK (completed), чтение-отказы (EIO/EOF/NotFound)
и RESTART снимают серию, как completed (классификация `fetchOutcomeOf` даёт OK — запись
удаляется). TTL записи 10 минут остаётся — от КОНЦА паузы: тишина дольше
`until + IdleTTL` вычищает запись, следующий abandon после такой тишины начинает новую
серию с базы (файл «зажил заново» — например сервер починили). Маркер
`[progress] queue` не меняется; Warn-строки `fetch-first-byte`/`fetch-watchdog … worker
released` при эскалированном капе достаточны — новых текстов нет.

### D9. Проба: read-only хендл и скип при живой гидратации файла

1. `pkg/cfapi/cfapi.go`: рядом с `openPlaceholderHandle` — `openPlaceholderQueryHandle`
   (только для STANDARD-запроса), режимы — чистая функция:

```go
// placeholderQueryOpenMode — режим открытия записи для CfGetPlaceholderInfo:
// доступ только на чтение и полный совместный доступ (параллельная гидратация и
// читатели пользователя не должны получать ERROR_SHARING_VIOLATION от пробы);
// FILE_FLAG_BACKUP_SEMANTICS — только каталогам (файловый хендл с ним фильтр
// отвергает 0x8007017c — живая диагностика этапа 5, см. openPlaceholderHandle).
func placeholderQueryOpenMode(isDir bool) (access, shareMode, createFlags uint32) {
    flags := uint32(0)
    if isDir {
        flags = windows.FILE_FLAG_BACKUP_SEMANTICS
    }
    return windows.GENERIC_READ,
        windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE, flags
}
```

   `PlaceholderStandardInfoByPath` (cfapi.go:426) переходит на него; `openPlaceholderHandle`
   для convert/update/revert не меняется (им нужна запись).

2. Счётчик живых джоб файла в `Provider` (`fetchLive map[uint64]int` под отдельным
   мьютексом): `+1` в начале `serveFetchJob` при `job.FileID != 0`, `−1` в `finish()`.
   Горутина пробы (fetch.go:629-640) перед `probeFetchMismatch` проверяет счётчик: у файла
   есть другие живые джобы — проба пропускается (Debug `fetch-phase=probe-skip`), без
   открытия и без `fetch-probe-failed`. Последняя джоба серии всегда пробует.
   Grace-окно (итерация 1, ревью MINOR 7): счётчик переоценивается в течение
   `fetchProbeSkipGrace` = 50 мс — ДЛЯЩАЯСЯ гидратация (застрявшая или секундная
   параллельная джоба) остаётся занятой весь grace, проба пропускается; микросекундное
   перекрытие быстрых последовательных джоб того же файла разрешается затишьем внутри
   окна, проба выполняется. Без grace прямой скип ломает существующий
   `TestFetchPoolTearDownNoActiveSessions` (4 последовательные джобы одного файла
   требуют 4 пробы) — проверено на итерации 1.

### D10. CLI `clouddrive hydrate` — диапазоны 8 МиБ последовательно, файлы параллельно

Контракт с приложением (change аппа `add-recursive-pin-hydrate-dehydrate`):

```
clouddrive hydrate PATH [--recursive] [--root ROOT]
```

- PATH — файл или каталог под `--root`; каталог требует `--recursive`
  (иначе `error code=is_directory_without_recursive`); вне корня —
  `error code=outside_root`. `--state-dir` не нужен: сессии widening имеют смысл только
  в реестре serve-процесса, в CLI-процессе `osStore.Hydrate` их регистрировал бы впустую.
- Классификация до гидрации: обход `filepath.WalkDir`, только файлы; `OnDiskDataSize ≥
  размера` → `skip reason=already_hydrated`; не плейсхолдер → `skip
  reason=not_placeholder`; остальное — список гидратации (порядок обхода). Жёсткие
  ошибки не маскируются (ревью итерации 1, minor 8): прочая ошибка `OnDiskDataSize`
  (не «не плейсхолдер») → `file … state=failed code=hydrate_failed` и код выхода 1
  (сентинел `ErrNotAPlaceholder`; CLI-mapping `cfapi.IsNotAPlaceholder`); прочая ошибка
  `Lstat` цели (не `fs.ErrNotExist`) → `error code=walk_failed`. Счётчики итога:
  `files`/`bytes` считаются по списку гидратации, запись с отказом классификации входит
  в `failed`, но не в `files` (допустимо `files != ok + failed`).
- Файлы обрабатываются `Parallel` (дефолт 2) исполнителями; внутри файла диапазоны
  `HydrateChunk = 8 МиБ` строго последовательно, один `CfHydratePlaceholder` на диапазон
  (примитив `defaultHydrateRange` — `CfOpenFileWithOplock` → `CfHydratePlaceholder` →
  `CloseHandle`).

Почему не `osStore.Hydrate` целиком и не параллельные диапазоны: (1) прогресс
гарантированной частоты — одна строка на завершённый диапазон (≈ 1 с при 7.2 МБ/с), без
чтения STANDARD-информации гидрируемого файла из другой горутины (синхронный I/O по
гидрируемому пути блокируется на локе фильтра — инцидент 12.12, fetch.go:327-342);
(2) диапазон 8 МиБ = `HighLenMax` — один FETCH явной гидрации, HIGH-полоса, тот же
профиль нагрузки, что у «Скачать сейчас» приложения; (3) отказ диапазона не срывает
соседние файлы. Класс изоляции :818 соблюдается: `CfHydratePlaceholder` вызывается из
горутин CLI-процесса, а не воркерами FETCH_DATA serve (MODIFIED «Изоляция пула
гидратации»).

Маркеры в stdout (грамматика одна, `path=` — последний ключ, значение — остаток строки):

```
[progress] hydrate-tree: begin files=<N> bytes=<B> path=<PATH>
[progress] hydrate-tree: skip index=<i> reason=<already_hydrated|not_placeholder> path=<FILE>
[progress] hydrate-tree: file index=<i> state=ok size=<S> path=<FILE>
[progress] hydrate-tree: file index=<i> state=failed code=hydrate_failed size=<S> path=<FILE>
[progress] hydrate-tree: progress index=<i> done=<off+len> size=<S> path=<FILE>
[progress] hydrate-tree: done files=<N> ok=<A> skipped=<S> failed=<F> bytes=<B> path=<PATH>
[progress] hydrate-tree: error code=<outside_root|not_found|is_directory_without_recursive|walk_failed|stall> path=<PATH>
```

Префикс `hydrate-tree:` выбран не `hydrate:` потому, что `[progress] hydrate:` — уже
семейство маркеров активности serve (`[progress] hydrate: active= queued= …`,
pkg/cfprovider/progress.go:136) и парсер приложения его разбирает (agio-drive
pkg/v3/engine.go:34, progress.go:225). `N` — число файлов в списке гидратации (без
пропущенных), `B` — сумма их размеров, `done=` — абсолютный конец последнего диапазона.

Предел отсутствия прогресса `HydrateStallTimeout = 2 минуты`: ни один диапазон не
завершился — строка `error code=stall`, код выхода 1 (застрявший `CfHydratePlaceholder`
прерывает только выход процесса — тот же приём, что у repair, repair.go:55-60).
`ctx.Err()` между диапазонами/файлами — останов без строки (приложение завершает
дочерний процесс).

### D11. Watchdog: от «всего job» к «простою»

Ранее таймер взводился один раз на весь job и предупреждал на 60-й секунде даже у
успешно идущего гиганта. Теперь интервал — время без прогресса; срабатывание — abandon.
SoT (domain-cfapi-provider:1778-1799) уже определяет watchdog как «длительность … до
отмены watchdog'ом»; код был warn-only, тест `TestFetchWatchdogKillsStalledFetch`
фиксировал промежуточную семантику и переписывается.

## Changes

Контракты (не реализация):

```go
// pkg/cfprovider/provider.go — рядом с DefaultFetchWatchdogTimeout (:60)
const DefaultFetchFirstByteTimeout = 30 * time.Second

// поле Provider — рядом с fetchWatchdogTimeout (:166)
fetchFirstByteTimeout time.Duration

// опция — рядом с WithFetchWatchdogTimeout (:460)
func (p *Provider) WithFetchFirstByteTimeout(d time.Duration) *Provider // d <= 0 → дефолт

// pkg/cfprovider/fetch.go — проверки abandon в read-фазе (run.isAbandoned())
//   readFetch:        до Open, после Open, перед каждым Pread и после него
//   readFetchPortioned: перед каждым sub-Pread и после, перед каждой передачей порции и после
//   serveFetchJob:    после fetchOrRead — до формирования ответа
// прогресс:          run.progress(n, false) после Pread с n > 0;
//                    run.progress(portionLen, true) после успешной передачи порции
// порядок после Pread: СНАЧАЛА проверка abandon, ЗАТЕМ ветка ошибки чтения — иначе
//   ошибка отменённого backend-вызова ушла бы в терминал `phase=failed cause=other`;
// abandonAnswer (финальные правки ревью итерации 1): diag.readErr = errFetchAbandoned
//   (не context.Canceled, diag.cancel не трогается) → fetchCauseOf даёт `watchdog`;
//   при delivered >= RequiredLength — штатный SUCCESS-ответ (StatusSuccess, nil,
//   delivered, delivered, release): Length=0 фильтр отвергает 0x8007017c; иначе
//   StatusCloudFileRequestCanceled; порционный путь возвращает тот же кортеж, что ветка
//   job.Cancel (fetch.go:1011-1015): (статус, nil, delivered, delivered, release);
// stopClockIfActive (атомарно в одной критической секции): сразу по возврате
//   fetchOrRead — true = часы остановлены до фазы ответа (abandon во время финального
//   CfExecute невозможен), false = abandon уже был → ответ отмены; ветка уступки
//   достижима только при true (потеря джобы в гонке закрыта);
// fetchOutcomeOf: Abandoned ТОЛЬКО при term.status == StatusCloudFileRequestCanceled &&
//   run.isAbandoned(); Success/EIO/RESTART — OK (успех снимает паузу файла);
// перед терминальной записью: if run.isAbandoned() { diag.watchdog.Store(true) }

// pkg/cfprovider/fetch_lanes.go
//   running []*laneJob; backoff map[uint64]fetchBackoff; константы fetchBackoff*
//   overlapBlockedLocked(lj) bool; heldLocked(now, fileID) bool
//   laneJob.yieldPending; firstPickableLocked(lane); pickableLocked согласован с правилом
//   noteOutcome(fileID, out)
// хук из fetch.go на терминале (serveFetchJob):
//   if l := p.fetchLanesPtr.Load(); l != nil && job.FileID != 0 { l.noteOutcome(job.FileID, outcomeOf(run, term)) }
//   outcomeOf (= fetchOutcomeOf): Abandoned только при cancel-ответе И isAbandoned;
//   Success/EIO/RESTART — OK (успех снимает удержание); иначе term.hrFail → Rejected

// pkg/cfapi/cfapi.go
func openPlaceholderQueryHandle(path string, isDir bool) (syscall.Handle, error)
func placeholderQueryOpenMode(isDir bool) (access, shareMode, createFlags uint32)
// pkg/cfapi/operations.go — рядом с SetPinStateByPath (:447)
func HydrateRangeByPath(path string, off, length int64) error
```

`serveFetchJob` (бывшее тело `handleFetchData`): `jctx` (D6), привязка `fetchRun`, взвод
часов на read-фазе, точки abandon, прогресс, терминал с `noteOutcome`. Все существующие
вызовы `handleFetchData(ctx, p, job[, yld])` компилируются без правок.

```go
// pkg/cfprovider/hydrate_cli.go
const (
    HydrateChunk           = int64(8) << 20 // = HighLenMax: один диапазон — один FETCH явной гидрации
    DefaultHydrateParallel = 2
    HydrateStallTimeout    = 2 * time.Minute
)
type HydrateOps interface {
    Lstat(path string) (attrs uint32, size int64, isDir bool, err error) // GetFileAttributesEx, без открытия
    OnDisk(path string) (onDisk int64, err error)                          // STANDARD-запрос; не плейсхолдер — ошибка
    Range(path string, off, length int64) error                            // CfHydratePlaceholder диапазона
}
type HydrateOptions struct {
    Path, Root string
    Recursive  bool
    Parallel   int           // < 1 → DefaultHydrateParallel
    Stall      time.Duration // < 1 → HydrateStallTimeout
    Out        io.Writer
}
// RunHydrate выполняет команду и возвращает код выхода (0 — все файлы ok/skipped).
func RunHydrate(ctx context.Context, ops HydrateOps, opt HydrateOptions) int
```

cmd/clouddrive.go: `DurationFlag --fetch-first-byte-timeout` рядом с
`--fetch-watchdog-timeout` (:192) и `.WithFetchFirstByteTimeout(c.Duration(...))` в цепочке
serve (:1037); подкоманда `hydrate` (`ArgsUsage: "PATH [--recursive]"`) →
`cloudDriveHydrate` (как `cloudDriveRepair` :889-939: `setup(c, 1)`, путь относительно
`--root`, реальные ops — `GetFileAttributesEx`, `PlaceholderStandardInfoByPath`,
`cfapi.HydrateRangeByPath`; `code != 0` → `cli.Exit("", code)`).

## Testing

Все тесты — на существующих фейках пакета: `newFetchTestProvider` (fetch_test.go:131),
`waitFor` (:149), `stalledFetchBackend` (:1205), `fakeStore.transferCalls()`,
`logCapture` (счёт подстрок от baseline). Тесты последовательные, без `t.Parallel()`.

| Тест | Что проверяет |
|---|---|
| `fetch_run_test.go::TestFetchRunAbandonReleasesWorkerSlot` | lanes, workers=1, stuck-Pread: после `WithFetchWatchdogTimeout`/first-byte тика слот свободен — HIGH-джоба берётся и отвечает; после отпускания фейка ответ оставленной — ровно один (cancel), без паники, `bufs.Busy()==0`, `hydrateActive==0` |
| `…::TestFetchRunAbandonSingleAnswerAndTerminal` | терминал `phase=canceled cause=watchdog`, ровно один Warn, `Complete` вызван, счётчики полос: `active` маркера queue упал на 1 и не меняется после позднего возврата |
| `TestFetchFirstByteAbandonsStalledRead` | 50 мс first-byte, stalled backend: слот свободен, один cancel-ответ, Warn `fetch-first-byte` |
| `TestFetchFirstByteProgressRearms` | фейк отдаёт порции медленнее предела целиком, но каждый Pread быстрее предела: джоба не оставлена, ответ SUCCESS, предупреждений 0 |
| `TestFetchFirstByteDefaultAndSetter` | `New` → `DefaultFetchFirstByteTimeout`; `0`/`-1s` → дефолт; `45s` принимается |
| `TestFetchStallWatchdogAbandonsAfterFirstPortion` | порционный гигант: первая порция доставлена, второй Pread замирает — abandon по пределу простоя; ответ cancel на остаток |
| `TestFetchAbandonCompatHandleFetchData` | прямые вызовы `handleFetchData` (как существующие тесты) под abandon: один ответ, возврат `errFetchAbandoned` |
| `TestFetchLanesOverlapBlocked` | правила трёх условий: таблица (та же полоса, HIGH→LOW, мелкая/гигант, без пересечения, чужой файл) |
| `TestFetchLanesOverlapReleasedByAbandon` | после abandon перекрывающаяся ждущая джоба берётся |
| `TestFetchLanesBackoffHoldsAndResets` | прогрессия 2/4/8 с, сброс по `completed`, TTL 10 мин (фейковые часы `l.now`) |
| `TestFetchLanesBackoffNoHoldOnReadError` | EIO-терминал паузу не начинает |
| `TestFetchLanesYieldingCompensationOnAbandon` | гонка уступка/abandon: `yielding` возвращается к исходному |
| `fetch_lanes_test.go` (существующий) | без правок: `acquire(true)` снимает учёт уступки как прежде |
| `TestPlaceholderQueryOpenMode` | таблица: `GENERIC_READ`, share READ\|WRITE\|DELETE, BACKUP только для каталога |
| `TestPlaceholderStandardInfoNoSharingViolation` | temp-файл, открытый тестом с `FILE_SHARE_READ`: STANDARD-запрос не возвращает ERROR_SHARING_VIOLATION (не плейсхолдер — иная ошибка) |
| `TestFetchProbeSkippedWhileFileHydrating` | у FileID жива вторая джоба — проба не открывается, `fetch-probe-failed` не пишется; последняя джоба пробует |
| `cmd/clouddrive_flag_test.go::TestFetchFirstByteTimeoutFlagRegistered` | родитель `clouddrive` содержит DurationFlag `--fetch-first-byte-timeout` с дефолтом 30s |
| `hydrate_cli_test.go::TestRunHydrate*` | см. tasks 6.3 |

Дополнение итерации 1 (фиксы ревью, все `--- PASS`):

| Тест | Что проверяет |
|---|---|
| `TestFetchAbandonAfterLastPortionAnswersSuccess` | обе порции доставлены SUCCESS, финальный CfExecute дольше предела простоя → третьего вызова с `Length=0` нет, терминал `completed`, `hydrateFailed=0` (фикс MAJOR-1) |
| `TestFetchSuccessTerminalNoBackoffAfterSlowFinalTransfer` | монолит с медленным финальным CfExecute → ответ SUCCESS, `err=nil`, паузы файла нет (фикс MAJOR-2) |
| `TestFetchLanesShouldYieldAfterDoneNoLeak` | `shouldYield` после `done` → false, `yielding=0`, `running=0` (утечка I3 закрыта) |
| `TestFetchOutcomeOf` | таблица: EIO→OK, abandon+cancel→Abandoned, abandon+SUCCESS→OK, hrFail→Rejected, RESTART→OK |
| `TestFetchRestartStopsProgressClock` | stopClock на входе рестарт-ветки; RESTART-ответ под дедлайн не попадает |
| `TestFetchLanesAgeTickSkipsOverlappedHead` | перекрытая голова LOW не переносится ageTick'ом, после терминала — переносится |
| `TestRunHydrateClassifyHardErrorFailsFile` | прочая ошибка OnDisk → `state=failed code=hydrate_failed`, код 1, соседи продолжаются |
| стресс-зонд ревьюера (итерация 2) | I1-I4: 9 прогонов, полосы 4 воркера / 60 джоб / abandon на jitter-Pread / уступки — `violations=0`, потерянных джоб нет (живёт в Temp/agio-review-antihang/iter2, в пакет не включён) |

Переписанный `TestFetchWatchdogKillsStalledFetch` (fetch_test.go:1273, единственная правка
существующего теста): 50 мс first-byte + stalled backend → слот свободен не позднее
предела + 1 с, ровно один ответ со статусом отмены, ровно одно предупреждение
`fetch-first-byte` (по Testing-таблице design.md — предел первого байта короче),
отпускание фейка не даёт второго ответа, буфер возвращён.

## Invariants

- I1. Каждое выполнение джобы имеет ровно один ответ фильтру: отправляет его
  горутина-обработчик — по терминалу или после abandon.
- I2. `lanes.done(lj)` вызывается ровно один раз на каждое `acquire`, вернувшее джобу;
  оставленный обработчик счётчики полос не трогает.
- I3. `yielding` симметричен: каждый `yielding++` имеет ровно один декремент (`acquire`
  после уступки либо компенсация в `done`).
- I4. `finish()` — CAS: `hydrateActive` и `Complete` ровно один раз на выполнение.
- I5. Джоба с прогрессом не оставляется: любое событие D2 перезаряжает часы.
- I6. HIGH-джоба не ждёт LOW-джобу; мелкая джоба не ждёт гиганта.
- I7. Провайдер без опций: `fetchFirstByteTimeout == DefaultFetchFirstByteTimeout`.
- I8. `openPlaceholderHandle` (convert/update/revert) не меняется.

## Risks / Mitigations

| Риск | Митигация |
|---|---|
| Заблокированный вызов не слушает контекст: оставленная горутина живёт до его возврата | частота ограничена паузой файла (≤ 1 на 30 с на файл) и дедупликацией; буфер остаётся за обработчиком и освобождается им сам (BufferPool.Close занятые не трогает, bufferpool.go:159-171); для meta-Read отмена доходит до gRPC (D6) |
| `Stop()` ждёт `p.wg` с потолком 2 с (provider.go:798): оставленные обработчики держат `wg` | прежнее поведение для зависших воркеров (Warn `[ingest_stop_cap]`); прод-стоп — TerminateProcess; без изменений |
| Маркер `[progress] hydrate: active` держится до ответа оставленной джобы | слоты видны в `[progress] queue: active` — он падает сразу; без изменений контракта |
| Ложный abandon на канале медленнее ~0.27 МБ/с | прогресс по `Pread` (D2) не даёт оставить читающую джобу; настройка `--fetch-first-byte-timeout` |
| Платформа мгновенно re-issue после ответа-отмены | пауза файла (D8) откладывает re-issue |
| `CfGetPlaceholderInfo` на хендле только для чтения | каталоги уже открываются `GENERIC_READ` (cfapi.go:381) — тот же вызов; стенд-гейт 7.3 |
| Пропуск пробы теряет регистрацию `needsResize` | пробует всегда последняя джоба серии; окно гонки закрыто полным шарингом (D9) |
| CLI hydrate: pin каталога до гидратации провоцирует монолитный FETCH при открытии (design add-download-now) | тот же порядок (pin → `CfHydratePlaceholder` диапазонами), что у pinned-revalidate serve (events_apply.go:844-860); стенд-гейт 7.5 |
| Движок и приложение версии не совпадают (нет подкоманды `hydrate`) | приложение получает `No help topic for 'hydrate'`, код выхода 3, строки-итога нет → `hydrate_no_result` |
| `cmd/clouddrive.go` правят задачи 2.1 и 6.2 | отдать правки в этом файле одному исполнителю либо применять последовательно |

## Migration Plan

Миграции нет. Дефолты: first-byte 30 с, предел простоя — прежние 60 с. Откат —
`--fetch-first-byte-timeout 24h` (предел почти недостижим) при сохранении предела
простоя, либо `--fetch-lanes=false` (без дедупликации и паузы).

## Open Questions

- Текст предупреждения `fetch-watchdog` меняется («no progress for … worker released»):
  внешних потребителей строки в репозитории нет (grep по `no terminal answer` — только
  fetch.go и fetch_test.go). Если на стенде есть внешние дашборды — сохранить старую
  подстроку `fetch-watchdog path=… fileID=…`.
- Отмена контекста прерывает meta-Read: проверено по коду (мета-контекст доходит до
  gRPC-заглушки), не прогоном. Стенд-гейт 7.4: после abandon в логе терминал
  `FETCH_JOB … cause=watchdog` появляется в течение секунд, а не по таймауту фильтра.
