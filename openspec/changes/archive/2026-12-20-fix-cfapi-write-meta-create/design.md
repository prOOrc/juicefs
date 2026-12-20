# Design

Related Requirements: SoT `domain-cfapi-provider` — «Выгрузка новых и изменённых файлов»,
«Сверка при старте», «Локальные файлы не перезаписываются», «Отложенные операции при
недоступном hub», «Периодический маркер выгрузки»; ADR-005 (Windows-транспорт V3). Мотивация
и границы — proposal.md (`Why`, `What Changes`, `Risks`, `Non-goals`), требования —
`specs/domain-cfapi-provider/spec.md`.

Ссылки `path:line` — по коду worktree на момент проектирования. Change
`fix-cfapi-replay-idempotency` применяется в ветке РАНЬШЕ этого: его механизмы уже в коде и
здесь только используются. Номера строк `ingest.go` и `journal.go` при apply сверяются по
именам функций.

## Architectural Context

Sync root обслуживает один процесс `juicefs clouddrive serve` (`cmd/clouddrive.go:1056-1215`):
после маркера готовности `StartIngest` (`cmd/clouddrive.go:1194`) поднимает пул выгрузки
(`startIngestPool`, `pkg/cfprovider/ingest.go:3992-4030`: маршрутизатор, коалисер, воркеры,
watcher, replayer журнала), затем `StartWalk` без подписки или `events.Run` с подпиской
(`cmd/clouddrive.go:1196-1201`); стартовый скан в режиме подписки — хук `walkHook`
(`cmd/clouddrive.go:1167-1172`) → `RunLocalScan` / `RunWalk`.

Ограничения, которые определяют решение:

- Фильтр не доставляет `NOTIFY_FILE_CLOSE_COMPLETION` для plain-файлов (`watcher.go:20-24`);
  единственный детектор новых файлов при работающем движке — `ReadDirectoryChangesW`
  (`runFileWatcher`, `watcher.go:267-418`).
- Классификация события выполняется синхронно в цикле watcher'а (`watcher.go:411-415`) и может
  занимать до `stateQueryTimeout` = 3 c на событие (`ingest.go:1436`, `boundedSyncState`
  `ingest.go:1467`); пока цикл занят, новый запрос `ReadDirectoryChangesW` не выставлен.
- Буфер watcher'а — 64 КиБ (`watcher.go:76`); переполнение — `ERROR_NOTIFY_ENUM_DIR`.
- Записи backend доступны только листингом каталога: `backendEntryStat` — это
  `p.backend.List(ctx, path.Dir(fsPath))` (`ingest.go:2139-2155`); `ingestBackend.Stat` даёт
  только inode и тип.
- Событие факта «имя в hub» достаточно: зонд стенда 17:50 (read-only, всё дерево) — из 1750
  plain-файлов вне индекса 1163 (28,8 ГБ) имеют локальный mtime новее серверного (в среднем на
  ~4 суток: копии из реставрации, у серверных версий оригинальные mtime), 72 равны, 15 старше,
  500 (7,9 ГБ) в 151 локальном каталоге отсутствуют в hub. mtime не доказательство правки.
- Механизмы предшествующего change `fix-cfapi-replay-idempotency` в коде: намерение выгрузки
  `Journal.Intent` пишется в `ops.journal` до `Create`/`OpenWrite` и снимается только на успехе
  финализации и выходах «ничего делать не надо» (`ingest.go:2919-2944`, `:3455-3472`); проба
  «нет писателя» `ingestWriterProbe` до чтения и до подтверждения (`ingest.go:200-208`,
  `:3197-3199`, `:3396-3398`); квитанция полноты и `MarkFlushed` (`ingest.go:3389-3424`);
  гвард регресса для непричинных задач (`ingest.go:3244-3254`); финализирующий повтор
  (`journal.go:933-980`).

Цепочка выгрузки нового файла по коду (проверена чтением):

| Шаг | Код |
|---|---|
| Событие ФС: `FILE_ACTION_ADDED`/`MODIFIED`/`RENAMED_NEW_NAME` | `watcher.go:97-103`, `watcher.go:374-416` |
| Классификация: plain → задача `ingestTask{fsPath, local, key, origin}` | `classifyNotifyClose`, `ingest.go:1544`; тип задачи `ingest.go:455-460` |
| Коалисер 2 c, ключ `strings.ToLower(fsPath)` | `ingestDebouncer.run`; `ingestDebounceDelay`, `ingest.go:121` |
| Воркер | `ingestWorker`, `ingest.go:2858` |
| Намерение, повторная классификация, кулдаун, реестр зависших | `runIngest`, `ingest.go:2895-3191` |
| Открытие источника, проба «нет писателя» | `ingest.go:3132-3199` |
| `Create` / `EEXIST` → `OpenWrite` | `ingest.go:3264-3281` |
| Порции `Pwrite`, квитанция полноты, `Truncate`, `Flush`, `MarkFlushed` | `ingest.go:3288-3424` |
| Финализация plain: remove → recreate (`MARK_IN_SYNC\|DEHYDRATE`) → `idx.Put` | `finalizeIngest`, `ingest.go:3526-3659` |
| Отказы backend → `OpUpload` в журнале, replayer | `ingest.go:3267-3269`, `3275-3277`, `3333-3335`, `3404-3406`, `3412-3414`; `journal.go:801-883` |

Дефекты пути (подтверждены кодом; нумерация используется далее):

- **D1 — `RunLocalScan` перезаписывает серверные версии.** `walk.go:713-715`: запись без
  index-строки, STANDARD ответил «не плейсхолдер» → `identityPlain` → `p.queueUpload(...)`
  без какого-либо обращения к hub. Далее `Create` даёт `EEXIST` (имя в hub) → `OpenWrite` →
  содержимое серверной записи заменяется (`ingest.go:3264-3281`), затем replace-after-upload
  превращает файл в плейсхолдер. Полный обход тот же класс не выгружает:
  `classifyOccupied` — conflict (`placeholders.go:862`), `reconcileDir` — `continue` для
  имени в hub с неизвестным индексу inode (`reconcile.go:106-108`).
- **D2 — стартовый скан не заходит в локальные каталоги вне индекса.** Обход идёт от листинга
  hub (`walkOne`, `walk.go:526-545`), `reconcileDir` ставит только файлы (`reconcile.go:146-149`),
  `localScanDir` для plain-каталога без записи в индексе пишет Warn «skipped» без спуска
  (`walk.go:698-709`).
- **D3 — потеря событий watcher'а не компенсируется.** Переполнение: Warn и `continue`
  (`watcher.go:355-360`); отказ открытия (`watcher.go:270-288`) и ошибки цикла
  (`watcher.go:335-369`) — `return` навсегда.
- **D4 — отказ пересоздания плейсхолдера после `Flush` не терминален.** Локальный файл удалён
  (`removeUploadedLocal`, `ingest.go:3671`), пересоздание не завершено, Warn + `return false`
  (`ingest.go:3634-3644`); намерение `OpUpload` с квитанцией остаётся в журнале
  (`ingest.go:3462-3472`), но replayer снимает его как перманентное «local file is gone»
  (`journal.go:920-923`); для операции с квитанцией удаление не ставится (решение оркестратора
  18.12). Плейсхолдера, записи индекса и имени на диске нет.
- **D5 — неподтверждённая выгрузка с исчезнувшим источником снимается молча.** Тот же возврат
  `executeUploadOp` (`journal.go:920-923`) не различает квитанцию: запись, созданная
  оборванной или отклонённой выгрузкой нового файла (`Create`, `ingest.go:3264-3281`), остаётся
  в hub пустой или обрезанной, а полный обход после рестарта создаёт по ней плейсхолдер на всех
  клиентах.

## Goals / Non-Goals

**Goals:**

- Серверная версия никогда не заменяется содержимым plain-файла вне индекса по решению скана —
  в обоих режимах старта и в компенсирующем rescan.
- Plain-файл, созданный при остановленном движке (в корне и в новых каталогах), выгружается
  при старте без действий пользователя.
- Потеря событий детектирования восполняется сканом за ограниченное время: триггеры
  (переполнение, восстановление watcher'а, отброшенные задания диспетчера) плюс периодический
  страховочный скан.
- Каждый исход задачи выгрузки нового файла различим в логе; отказ пересоздания плейсхолдера
  восстанавливается без рестарта.
- Решение скана по plain-файлу наблюдаемо: маркер, счётчики строки итога, строка `Hub:` в
  `clouddrive status <путь>`.
- Неподтверждённая выгрузка с исчезнувшим источником не оставляет в hub запись-призрак и не
  снимается молча.

**Non-Goals (дизайн-уровень; запреты исполнителя — в proposal.md):**

- Гейт полноты/неподвижности источника, намерение и квитанция журнала, replay поверх
  существующей записи — `fix-cfapi-replay-idempotency` (Integration Points); меняется только
  ветка «источник отсутствует» в `executeUploadOp` (§7).
- Конфликтная копия и выгрузка по содержимому для plain-файлов с именем в hub: не создаётся
  (вопрос владельца — Open Questions).
- Символические ссылки и reparse-точки: спуск только в каталоги по `os.Lstat`; политика для
  файловых ссылок прежняя.

## Component Map

| Компонент | Файл | Изменение |
|---|---|---|
| `classifyScanPlain`, `noteScanPlain`, `scanLocalOnlyDir`, `scanLocalSubtree`, `localScanStats`, `PlainHubStatus` | `pkg/cfprovider/scanplain.go` | новый файл |
| Цикл reconciler'а: `requestLocalRescan`, `requestDirReconcile`, `runReconcileLoop`, `reconcileDirFromHub` | `pkg/cfprovider/rescan.go` | новый файл |
| `RunLocalScan`, `runLocalScan`, `localScanDir` | `pkg/cfprovider/walk.go` | эксклюзивность, причина, счётчики, классификатор, спуск в каталоги |
| `reconcileDir` | `pkg/cfprovider/reconcile.go` | журнал-гард для plain-файла вне hub; локальный каталог вне hub и индекса |
| `runFileWatcher` → `runFileWatcherSupervisor` + `watchOnce` | `pkg/cfprovider/watcher.go` | перезапуск с паузой, маркеры, rescan |
| `ingestRouter`, `finalizeIngest`, `startIngestPool`, `runIngest` | `pkg/cfprovider/ingest.go` | отброшенные задания; восстановление плейсхолдера; запуск reconciler'а; строки исходов |
| Поля провайдера | `pkg/cfprovider/provider.go` | состояние reconciler'а, интервалы, счётчики |
| `executeUploadOp`, `retireUnconfirmedUpload` | `pkg/cfprovider/journal.go` | источник отсутствует без квитанции: листинг родителя и замена на удаление; идущая выгрузка проверяется до источника |
| `cloudDriveStatus`, `cloudDriveStatusPath`, `cloudDrivePlainHubLine` | `cmd/clouddrive.go` | `State: plain` и строка `Hub:` для plain-файла |

`pkg/cfapi`, `pkg/fs`, `pkg/meta` не меняются; `cmd/` меняется только в перечисленных
функциях `status`. Точки входа `RunLocalScan(ctx)`, `StartIngest(ctx)`, `StartWalk(ctx)`,
`RunWalk(ctx)` сохраняют сигнатуры — хук `walkHook` в `cmd/clouddrive.go:1167-1172` не меняется.

## Execution Flow

### 1. Классификация plain-файла вне индекса (D1)

Единая функция решения; единственный входной факт — наличие имени в листинге родительского
каталога hub:

```go
// scanPlainDecision — решение скана по plain-файлу вне индекса.
type scanPlainDecision int

const (
	scanPlainUpload    scanPlainDecision = iota // имени нет в hub — задача выгрузки нового файла
	scanPlainKeep                               // имя есть в hub — задача не ставится никогда
	scanPlainHeld                               // путь ведёт журнал или идущая выгрузка — без задачи
	scanPlainUnproven                           // листинг hub не получен — пропуск до следующего скана
	scanPlainReadOnly                           // режим без записи — задача не ставится
)

// classifyScanPlain — единое правило для RunLocalScan и reconcileDir.
// inHub — имя найдено в листинге родительского каталога hub (без учёта регистра),
// hubErr — ошибка этого листинга. Размер и mtime в решении не участвуют.
func (p *Provider) classifyScanPlain(rel string, inHub bool, hubErr error) scanPlainDecision {
	if p.readOnly {
		return scanPlainReadOnly
	}
	if p.uploadPendingOrActive(rel) || (p.journal != nil && p.journal.HasOpsFor(rel)) {
		return scanPlainHeld // повтор ведёт replayer, идущую выгрузку — воркер
	}
	switch {
	case hubErr != nil:
		return scanPlainUnproven
	case inHub:
		return scanPlainKeep // mtime не доказательство правки (зонд стенда 17:50)
	}
	return scanPlainUpload
}
```

- `uploadPendingOrActive` (`ingest.go:528-536`) — ожидающая `OpUpload` либо идущая выгрузка
  пути; `HasOpsFor` (`journal.go:690-700`) — любая операция журнала по пути. С момента
  `fix-cfapi-replay-idempotency` у каждой идущей выгрузки есть намерение в журнале, поэтому
  гард стоит ДО проверки hub: оборванная выгрузка нового файла (имя уже создано в backend)
  остаётся за replayer'ом и не получает второго решения.
- **`RunLocalScan` / `localScanDir`** (`walk.go:713-715`): вместо безусловного
  `p.queueUpload` для `identityPlain` — ленивый листинг каталога `dir`: `p.backend.List(ctx, dir)`
  выполняется при первом `identityPlain`-файле каталога и кэшируется до конца обработки
  каталога (локальная переменная `localScanDir`; `ctx` становится параметром функции). Имя
  ищется по `strings.ToLower`. Первый вызов классификатора — с `inHub=false, hubErr=nil`:
  он возвращает Upload для любого пути, кроме удержанных журналом либо read-only, поэтому
  листинг нужен только там, где он может изменить решение.

```go
// localScanDir (фрагмент): кэш листинга каталога hub — локальные переменные функции.
var (
	hubNames map[string]struct{} // нижний регистр имени → «имя есть в hub»
	hubErr   error
	hubDone  bool
)
dirHubNames := func() (map[string]struct{}, error) {
	if !hubDone {
		entries, err := p.backend.List(ctx, dir)
		hubErr = err
		hubNames = make(map[string]struct{}, len(entries))
		for _, e := range entries {
			hubNames[strings.ToLower(e.Name)] = struct{}{}
		}
		hubDone = true
	}
	return hubNames, hubErr
}
...
	case identityPlain:
		// Гард журнала и read-only — до листинга: путь, который ведёт replayer
		// или воркер, не стоит запроса к hub.
		decision := p.classifyScanPlain(rel, false, nil)
		if decision == scanPlainUpload {
			hub, lerr := dirHubNames() // один листинг на каталог — при первом plain-файле
			_, inHub := hub[strings.ToLower(name)]
			decision = p.classifyScanPlain(rel, inHub, lerr)
		}
		if decision == scanPlainUpload {
			p.queueUpload(ingestTask{fsPath: rel, local: local, key: strings.ToLower(rel)})
			stats.queuedUpload++
		} else {
			stats.noteScanPlain(rel, decision)
		}
```

```go
// noteScanPlain — строка и счётчик прохода по решению классификатора.
func (s *localScanStats) noteScanPlain(rel string, d scanPlainDecision) {
	switch d {
	case scanPlainKeep:
		s.plainKept++
		logger.Debugf("local scan %s: plain file, name in hub; kept as is [scan_plain_kept] reason=name_in_hub", rel)
	case scanPlainHeld:
		s.journalHeld++
		logger.Debugf("local scan %s: plain file; journal or active upload holds the path; skipped [scan_plain_held]", rel)
	case scanPlainUnproven:
		s.unproven++
		logger.Debugf("local scan %s: plain file, hub listing failed; not proven [scan_plain_unproven]", rel)
	}
}
```

- `queueUpload` (`ingest.go:877-890`) помечает задачу `originScan`; скан не вызывает
  `runIngest` напрямую и не строит задачи с `originEvent`.
- **`reconcileDir`** (`reconcile.go:79-169`): ветка «имя в hub, inode неизвестен индексу»
  остаётся без изменений — уже `continue` (`reconcile.go:106-108`), конфликт учтён
  `classifyOccupied` в `populateDirectory`. Ветка «имени нет в hub» для plain-файла
  (`reconcile.go:146-149`) проходит `classifyScanPlain(rel, false, nil)`: Upload →
  `queueUpload`, Held → пропуск с Debug-строкой `[scan_plain_held]`; остальные решения там
  недостижимы (`reconcileDir` выходит по `p.readOnly` на входе, `reconcile.go:80`).

### 2. Локальный каталог вне индекса (D2)

```go
// scanLocalOnlyDir — локальный каталог без плейсхолдера и без записи в индексе.
// Возврат true — каталог известен backend и индексу; записи каталога классифицируются.
func (p *Provider) scanLocalOnlyDir(ctx context.Context, rel string) bool {
	local := localJoin(p.root, rel)
	if p.ibackend == nil || p.walkSkipTouched(rel) || (p.journal != nil && p.journal.HasOpsUnder(rel)) {
		return false // повтор или конфликт ведёт журнал / применитель
	}
	e, err := p.backendEntryStat(ctx, rel)
	switch {
	case err == nil && !e.IsDir:
		logger.Warnf("local scan %s: name occupied by a backend file; conflict, skipped [scan_local_dir]", rel)
		return false
	case err == nil:
		// Усыновление без мутации диска — как classifyOccupied (a).
		return p.idx.Put(e.Inode, rel) == nil
	case !errors.Is(err, os.ErrNotExist):
		logger.Warnf("local scan %s: backend stat: %v; not proven [scan_local_dir]", rel, err)
		return false
	}
	if err := p.propagateDirCreate(ctx, rel); err != nil {
		// Правило журнала notifyDirCreate (ingest.go:2832-2843).
		return false
	}
	return true
}
```

- `propagateDirCreate` (`ingest.go:2759-2803`) — существующий примитив создания каталога по
  событию: `Mkdir` (допускает `EEXIST`), `Stat`, `Convert(MARK_IN_SYNC)`, `idx.Put`.
- Тип записи берётся из `p.store.StatOf` (`os.Lstat`): каталоги-ссылки и junction
  (name-surrogate reparse point, `IsDir() == false` у `Lstat`) не спускаются.
- **Режим подписки** (`localScanDir`, `walk.go:698-709`): plain-каталог без записи в индексе
  вместо Warn «skipped» → `scanLocalOnlyDir`; при `true` путь добавляется в очередь спуска
  `*dirs`, записи каталога классифицируются основным циклом `RunLocalScan`.
- **Режим без подписки** (`reconcileDir`, ветка «имени нет в hub», `reconcile.go:121-149`):
  локальный каталог без записи в индексе → `scanLocalOnlyDir`; при `true` —
  `scanLocalSubtree(ctx, rel)`: локальное перечисление и `localScanDir` по поддереву.
  `identityForeign` и `identityUnknown` каталоги остаются «skipped + Warn» как прежде
  (stale-каталоги движковой эры восстанавливает `classifyOccupied` по требованию «Walk
  восстанавливает stale-записи движковой эры»).
- Отказ создания: Warn `[scan_local_dir]`; транзиентная ошибка → `journalAdd(OpMkdir)`; записи
  каталога в очередь не ставятся (их `Create` получил бы `ENOENT`); повтор — следующим сканом.
- Записи каталога, отсутствующего в hub, при первом листинге получают «имени нет в hub» →
  выгрузка как новые (класс local-only стенда: 500 файлов в 151 каталоге).

### 3. Компенсирующий rescan (D3) и точечная сверка каталога (D4)

Горутина `runReconcileLoop` стартует в `startIngestPool` (`ingest.go:3992-4030`) до watcher'а.

```go
const (
	localRescanInterval    = 15 * time.Minute // период страховочного скана
	localRescanMinInterval = time.Minute      // минимум между окончанием и началом сканов
	localRescanUnprovenMax = 3                // подряд проходов с unproven > 0 до передачи периоду
)

func (p *Provider) runReconcileLoop(ctx context.Context, stop chan struct{}) {
	ticker := time.NewTicker(p.localRescanInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-ticker.C:
			p.requestLocalRescan("periodic")
		case <-p.rescanWake:
		}
		for dir, reason := range p.takeDirRequests() { // точечные сверки каталогов
			p.reconcileDirFromHub(ctx, dir, reason)
		}
		reason, ok := p.pendingRescan()
		if !ok {
			continue
		}
		if wait := p.rescanWait(); wait > 0 { // анти-шторм: не раньше localRescanMinInterval
			if !p.sleepJournal(ctx, stop, wait) {
				return
			}
			continue
		}
		if p.walkOrScanRunning() { // полный обход идёт — снимок журнала касаний занят
			p.dropRescanRequest()
			continue
		}
		p.dropRescanRequest()
		p.runLocalScanGuarded(ctx, reason) // RunLocalScan под ctx, отменяемым stop
	}
}
```

- `requestLocalRescan(reason)` / `requestDirReconcile(dir, reason)` — неблокирующие: флаг
  `rescanPending` + причина (последняя побеждает) либо множество `rescanDirs`; сигнал —
  буферизованный канал `rescanWake` ёмкости 1. Вызов до старта цикла (тесты, старт) безопасен.
- Триггеры: `noteWatcherOverflow` (watcher, причина `watcher-overflow`), восстановление
  watcher'а (`watcher-recovered`), роутер (`queue-overflow`), проход скана с `unproven > 0`
  (`unproven-retry`), тикер (`periodic`).
- `runLocalScan` при `unproven > 0` ставит `rescanPending` с причиной `unproven-retry`, пока
  счётчик подряд таких проходов `rescanUnprovenPasses` меньше `localRescanUnprovenMax`; проход
  с `unproven == 0` счётчик сбрасывает. Дальше — периодический скан: постоянная ошибка
  листинга одного каталога не превращается в скан каждую минуту.
- `reconcileDirFromHub(ctx, dir, reason)`: `p.backend.List(ctx, dir)` →
  `populateDirectory(ctx, p, dir, entries)` (`placeholders.go:758`); ошибка листинга —
  Warn `[dir_reconcile]`. Плейсхолдер отсутствующего локально имени создаётся веткой to-create,
  `reconcileDir` того же вызова ставит в очередь удаления записи индекса без файла.

Константы change:

| Константа / поле | Значение | Назначение |
|---|---|---|
| `localRescanInterval` | 15 мин | период страховочного скана (тикер `runReconcileLoop`) |
| `localRescanMinInterval` | 1 мин | минимум между окончанием и началом сканов |
| `localRescanUnprovenMax` | 3 | подряд проходов с `unproven > 0`, после которых `unproven-retry` уступает периодическому скану |
| `watcherRetryBase` / `watcherRetryMax` | 1 с / 30 с | пауза перезапуска watcher'а: база и потолок |
| `dropPollInterval` | 2 с | период опроса `Dispatcher.Dropped()` роутером (поле `Provider`, injectable) |

### 4. Супервизор watcher'а (D3)

```go
const (
	watcherRetryBase = time.Second
	watcherRetryMax  = 30 * time.Second
)

// Точки подмены для тестов (инвариант «Движок проверяется без CfAPI»).
var (
	watchOpenRoot      = openWatchRoot             // CreateFile каталога sync root
	watchGetOverlapped = windows.GetOverlappedResult
)

func (p *Provider) runFileWatcherSupervisor(ctx context.Context, db *ingestDebouncer, d *cfapi.Dispatcher, stop chan struct{}) {
	delay, degraded := watcherRetryBase, false
	for {
		p.watchOnce(ctx, db, d, stop, degraded) // тело прежнего runFileWatcher
		if ctx.Err() != nil || stopClosed(stop) {
			return
		}
		degraded = true
		logger.Warnf("watcher %s: stopped; restart in %s [watcher_degraded]", p.root, delay)
		if !p.sleepJournal(ctx, stop, delay) {
			return
		}
		delay = min(delay*2, watcherRetryMax)
	}
}
```

- Тело цикла выносится в `watchOnce`: каждый прежний `return` по ошибке остаётся `return`;
  отличие — управление возвращается супервизору, а не завершает горутину. Отмена по
  `ctx`/`stop` и ветка `ERROR_OPERATION_ABORTED` завершают цикл без повтора.
- При успешном открытии и первом выставленном `ReadDirectoryChanges`, если `degraded` —
  `logger.Infof(...[watcher_recovered])` и `requestLocalRescan("watcher-recovered")`.
  Первый запуск за запуск serve маркер не пишет и скан не запрашивает.
- Ветка `ERROR_NOTIFY_ENUM_DIR` / `ERROR_MORE_DATA` (`watcher.go:355-360`): прежний Warn
  дополняется маркером `[watcher_overflow]` и `noteWatcherOverflow()`; `continue` сохранён.

### 5. Роутер и финализация (D3, D4)

- `ingestRouter` (`ingest.go:1867-1935`): новый `case` тикера `p.dropPollInterval` (поле
  `Provider`, по умолчанию 2 c, injectable — тесты): `d.Dropped()` (`pkg/cfapi/dispatcher.go:416`)
  вырос — Warn `[notify_dropped]` с приращением и `requestLocalRescan("queue-overflow")`.
- `finalizeIngest`, ветка `default` цепочки пересоздания (`ingest.go:3634-3644`) — после
  `settleSelfMutation`:

```go
		default:
			// Удаление состоялось, размещение не завершилось (зависло/отказ).
			p.settleSelfMutation(task.fsPath, true, 0, false)
			// Имени на диске нет — повтор «при следующем close» невозможен; плейсхолдер
			// восстанавливает точечная сверка каталога по листингу hub.
			p.requestDirReconcile(path.Dir(task.fsPath), "recreate-failed")
			if errors.Is(rerr, errSourceStuck) {
				return false, rerr
			}
			p.ingestFailed.Add(1)
			logger.Warnf("ingest %s: recreate placeholder: %v (content uploaded; placeholder restore queued)", task.fsPath, rerr)
			return false, nil
```

- Точечная сверка запрашивается ТОЛЬКО в этой ветке. `removeUploadedLocal == false`
  (`ingest.go:3596-3603`: файл занят либо исчез) и `resultExists` (`ingest.go:3617-3633`: имя
  занято пользователем) запрос не ставят — см. Integration Points.
- `runIngest`, выход `fi.IsDir()` (`ingest.go:3182-3184`): Debug-строка с путём.

### 6. Диагностика `clouddrive status <путь>`

```go
// PlainHubStatus — строка `Hub:` команды `clouddrive status <путь>` для plain-файла
// sync root: решение скана по правилу «Скан не выгружает plain-файл с именем в hub».
// compareVersion — только описание, на решение скана не влияет.
func PlainHubStatus(size int64, mtime time.Time, inHub bool, e BackendEntry, err error) string {
	switch {
	case err != nil:
		return fmt.Sprintf("not checked (hub listing failed: %v); the scan uploads nothing until the listing succeeds", err)
	case !inHub:
		return "name not in hub; the scan uploads it as a new file"
	case e.IsDir:
		return "name in hub is a directory; not uploaded by the scan"
	}
	relation := "same time, different size"
	switch compareVersion(size, mtime, e) {
	case freshEqual:
		relation = "equal"
	case freshLocalNewer:
		relation = "newer"
	case freshBackendNewer:
		relation = "older"
	}
	return fmt.Sprintf("name in hub; local %s; not uploaded by the scan (only a change made while serve is running is uploaded)", relation)
}
```

- `cmd/clouddrive.go`, `cloudDriveStatusPath` (`:726-803`): для plain-файла запрос
  `PlaceholderStandardInfoByPath` (`pkg/cfapi/cfapi.go:475`) завершается ошибкой класса
  «не плейсхолдер» — `cfapi.IsNotAPlaceholder(ierr)` (`pkg/cfapi/identity.go:52`); сегодня эта
  ветка печатает `placeholder state query failed (...)`. Новое: `parts = append(parts, "plain")`
  и строка `Hub:`. Прочие ошибки запроса — прежний текст.
- `cloudDrivePlainHubLine(c, indexPath, fi)`: второй аргумент `META-URL` не задан →
  `not checked (pass META-URL as the second argument to compare the name with the hub)`;
  задан → `buildCloudDriveStack(metaURI, stsNodeOptionsFrom(c), c.String("subdir"))` (одна
  попытка, как `withCloudDriveStack`, `cmd/clouddrive.go:1461-1472`), листинг родителя
  `cfprovider.NewBackendFS(stack.fsys).List(ctx, path.Dir(indexPath))` (как `cloudDriveLs`,
  `:1497-1520`), поиск имени без учёта регистра → `cfprovider.PlainHubStatus(...)`.
  `ArgsUsage` команды — `[PATH] [META-URL]`; `setup(c, 0)` ограничений на число аргументов
  не ставит (`cmd/main.go:284-293`).
- CLI-контракт: второй аргумент необязателен; без него команда работает как раньше, отличая
  только `State: plain`; с ним для plain-файла добавляется строка `Hub:` после `State:`.
  Форматы существующих строк (`Path:`, `Index path:`, `Index:`, `State:`) байт-в-байт прежние —
  параллельный change `fix-cfapi-fetch-fail-fast` (другая ветка) добавляет строку `Broken:`.

### 7. Очистка записи неподтверждённой выгрузки (D5)

```go
// executeUploadOp — повтор выгрузки. Изменение (fix-cfapi-write-meta-create, D5; ревью
// итерации 2): живая выгрузка пути проверяется ДО источника; решение по квитанции — по
// ПЕРЕЧИТАННОЙ живой записи (снимок прохода мог уступить MarkFlushed воркера);
// исчезнувший источник без квитанции разбирает retireUnconfirmedUpload; источник с
// квитанцией — снятие + запрос точечной сверки каталога (плейсхолдер подтверждённой
// версии восстанавливается, ревью M4).
func (p *Provider) executeUploadOp(ctx context.Context, op *JournalOp) error {
	fsPath := p.backendPathOf(op.Path)
	local := localJoin(p.root, fsPath)
	key := strings.ToLower(fsPath)
	p.activeMu.Lock()
	_, inFlight := p.activeUploads[key]
	p.activeMu.Unlock()
	if inFlight {
		return errUploadInFlight // намерение принадлежит идущей задаче — в т.ч. при исчезнувшем источнике
	}
	if _, err := os.Stat(local); err != nil {
		if !os.IsNotExist(err) {
			return err
		}
		if live, ok := p.journal.Pending(OpUpload, fsPath); ok && live.Flushed {
			p.requestDirReconcile(path.Dir(fsPath), "recreate-failed")
			return permanentOpErrorf("local file %s is gone; upload dropped", fsPath)
		}
		if op.Flushed {
			p.requestDirReconcile(path.Dir(fsPath), "recreate-failed")
			return permanentOpErrorf("local file %s is gone; upload dropped", fsPath)
		}
		return p.retireUnconfirmedUpload(ctx, fsPath)
	}
	if op.Flushed {
		done, err := p.finalizeFlushedOp(ctx, op, fsPath, local)
		if done || err != nil {
			return err
		}
		// Квитанция не совпала с источником/записью — обычный путь ниже.
	}
	return p.runIngest(ctx, ingestTask{fsPath: fsPath, local: local, key: key, origin: originReplay})
}

// retireUnconfirmedUpload — источник операции без квитанции исчез: неподтверждённая
// выгрузка ценности не имеет, локальное намерение пользователя — удаление. Для пути,
// ИЗВЕСТНОГО индексу, замена ставит удаление по ИНДЕКСНОМУ inode — чужая запись hub
// сохраняется гардом executeDeleteOp «another identity» (как у живого пути
// handleLocalRemoved); путь вне индекса — ino=0, удаление по имени.
func (p *Provider) retireUnconfirmedUpload(ctx context.Context, fsPath string) error {
	if p.backend == nil {
		logger.Warnf("journal upload %s: source gone before confirmation; backend lister unavailable; upload dropped [journal_source_gone] reason=source_gone_listing_failed", fsPath)
		return permanentOpErrorf("local file %s is gone; upload dropped", fsPath)
	}
	var ino uint64
	if p.idx != nil {
		if found, ok := p.idx.LookupPath(fsPath); ok {
			ino = found // индексный inode (гард живого пути), не inode собственного листинга
		}
	}
	be, err := p.backendEntryStat(ctx, fsPath)
	switch {
	case errors.Is(err, os.ErrNotExist) || (err == nil && be.IsDir):
		logger.Infof("journal upload %s: source gone before confirmation; no backend entry; upload dropped [journal_source_gone] reason=source_gone_no_entry", fsPath)
		return permanentOpErrorf("local file %s is gone; upload dropped", fsPath)
	case err != nil && classifyListError(err) == listPermanent:
		logger.Warnf("journal upload %s: source gone before confirmation; parent listing failed permanently (%v); upload dropped [journal_source_gone] reason=source_gone_listing_failed", fsPath, err)
		return permanentOpErrorf("local file %s is gone; parent listing: %v", fsPath, err)
	case err != nil:
		return err // транзиентный отказ листинга: операция остаётся, повтор replayer'ом
	}
	if rerr := p.journal.ReplaceUploadWithDelete(fsPath, ino); rerr != nil {
		return rerr
	}
	logger.Warnf("journal upload %s: source gone before confirmation; entry queued for delete by inode %d [journal_source_gone] reason=source_gone", fsPath, ino)
	return nil // Ack прежнего снимка — no-op: операция заменена
}
```

- Точка изменения одна — `executeUploadOp`. Страховочный rescan такие пути не видит: запись с
  операцией журнала удерживается классификатором (`scanPlainHeld`), отсутствующий локально файл
  в перечисление не попадает. Воркер, получивший «open local: gone», намерение не снимает — его
  разбирает replayer на следующем проходе.
- `ReplaceUploadWithDelete` (`journal.go:391-420`) — существующий примитив живого пути
  (`handleLocalRemoved`, `ingest.go:835-849`): снимает `OpUpload` и ставит `OpDelete{Path, Ino}`.
  Исполнение — `executeDeleteOp` (`journal.go:1031`): локальная запись появилась снова — удаление
  снимается; inode по пути иной — запись не трогается; ENOENT — исполнено.
- Классификация ошибок листинга — `classifyListError` (`walk.go:83-93`): перманентная
  (родителя нет, доступ) — снятие с Warn, транзиентная — повтор с нарастающей паузой.
- Строки (маркер `[journal_source_gone]`): Warn `reason=source_gone` — удаление поставлено;
  Info `reason=source_gone_no_entry` — записи нет; Warn `reason=source_gone_listing_failed` —
  листинг недоступен постоянно или lister не подключён.

## Invariants

1. **Скан не выгружает plain-файл с именем в hub.** Задача выгрузки из сверки для
   plain-файла вне индекса ставится только если имени нет в листинге родительского каталога
   hub. Проверяется `TestClassifyScanPlain`, `TestRunLocalScanPlainHubNameKept`,
   `TestRunLocalScanPlainHubNameNeverQueued`, `TestReconcilePlainHubNameNeverQueued`.
2. **Новый файл не минует выгрузки.** (а) при живом watcher — событие → задача; (б) при
   остановленном движке — стартовый скан ставит задачу для файла в корне и в любом локальном
   каталоге вне индекса; (в) при потере событий — компенсирующий скан не позже
   `localRescanInterval`. Проверяется `TestRunLocalScanOfflineCreatedFileUploadedAfterStart`,
   `TestWalkLocalOnlyDirScanned`, `TestWatcherOverflowRequestsLocalRescan`.
3. **Не более одного скана; журнал касаний не делится.** `walkRunning` и `localScanRunning`
   читаются и выставляются под одним `p.mu`; `walkTouchSince` (`provider.go:347`) используется
   только одним проходом. Проверяется `TestReconcileLoopSkipsWhileWalkRunning`,
   `TestRunLocalScanExclusive`.
4. **Скан не обходит гвард полноты источника.** Задача скана идёт через `queueUpload`
   (`originScan`) в общий `runIngest`; файл, открытый на запись, откладывается без записи в
   backend, намерение `OpUpload` остаётся, следующий скан путь не дублирует. Проверяется
   `TestScanQueuedUploadHonorsSourceGuard`.
5. **Каждый исход задачи различим.** Таблица исходов `runIngest`/`finalizeIngest` для
   plain-файла:

   | Исход | Носитель | Код |
   |---|---|---|
   | выгружен | Info `ingest <путь>: uploaded <N> bytes, in sync`; `idx.Put`; намерение снято | `ingest.go:3655-3658`, `3647-3651`, `3455-3461` |
   | ожидает (отказ backend) | Warn с путём + `OpUpload` | `ingest.go:3267-3269`, `3275-3277`, `3333-3335`, `3404-3406`, `3412-3414` |
   | ожидает (занят/завис/нестабилен) | Warn `[ingest_source_blocked]` / `[ingest_source_stuck]` / `[ingest_source_unstable]` + `OpUpload` | `ingest.go:732-784` |
   | ожидает (финализация не завершена) | Warn `pending (file busy)` / `recreate placeholder` + `OpUpload` с квитанцией | `ingest.go:3683-3693`, `3634-3644` |
   | отказ (источник исчез) | Warn `open local: ...; skipped`; далее replayer (§7): записи нет — Info `reason=source_gone_no_entry` и снятие; запись есть — Warn `reason=source_gone` и замена на удаление | `ingest.go:3160-3161`, `journal.go:920-923` (ветка до change) |
   | отказ сверки | `[scan_plain_kept]`, счётчики `plain-kept` / `journal-held` / `unproven` строки `local scan:` | `scanplain.go` |
   | остановка serve | строки может не быть; намерение `OpUpload` остаётся; повтор — replayer после рестарта | `ingest.go:2963-2968`, `3141-3146`, `3291-3296` |

   Проверяется `TestIngestNewFileTerminalOutcomes`.

6. **Живой путь записи не меняется.** `classifyNotifyClose`, ветка `EEXIST → OpenWrite` в
   `runIngest`, `finalizeFlushedOp` — без изменений; `executeUploadOp` меняется только в ветке
   «источник отсутствует» (§7); существующие тесты (`TestIngestPoolEndToEnd`,
   `TestReconcileConflictNotTouched`, `TestProviderWithoutEventsStartsWalk`,
   `TestJournalReplaySkipsInFlightUpload`) остаются зелёными.
7. **Неподтверждённая выгрузка не оставляет запись-призрак.** Операция без квитанции при
   исчезнувшем источнике снимается только после листинга родителя: запись есть — замена на
   удаление по ИНДЕКСНОМУ inode (вне индекса — по имени; чужая запись с иным inode
   сохраняется гардом executeDeleteOp, ревью M1), записи нет — Info; запись с квитанцией не
   удаляется (квитанция — по перечитанной живой записи, ревью M2), точечная сверка каталога
   восстанавливает плейсхолдер (ревью M4). Проверяется
   `TestJournalReplaySourceGoneQueuesDelete` (случаи «чужая запись с именем операции»,
   «инод индекса совпадает», «путь вне индекса»),
   `TestJournalReplaySourceGoneCleansCreatedEntry`,
   `TestJournalReplaySourceGoneStaleSnapshotSeesReceipt`.

## Decisions & Rationale

- **Двухходовое правило «имя в hub → скан не выгружает», без сверки версий.** Зонд стенда:
  1163 из 1750 plain-файлов новее сервера по mtime только потому, что это копии из
  реставрации. Любое правило по размеру/mtime давало бы на этом стенде шторм перезаписей
  («всегда перезаписывать» — 1250, «локаль новее» — 1163); доказательством правки располагает
  только событийный путь (изменение при работающем serve). Плата — офлайн-правка такого файла
  автоматически не выгружается (proposal.md, Risks; конфликтная копия — вопрос владельца).
- **Классификатор на сверке, а не в воркере.** Альтернатива — guard в `runIngest` по `EEXIST`
  для plain-файла. Отклонена: она меняла бы живой путь (запись пользователя поверх имени из
  hub обязана выгружаться по событию) и финализирующий повтор (change
  `fix-cfapi-replay-idempotency`). Решение принимается в источнике задачи — до `queueUpload`.
- **Журнал-гард до проверки hub, отдельный счётчик `journal-held`.** С намерением в журнале у
  каждой идущей выгрузки повторное `Add` обновляло бы `ts`, а `Ack` снимает только свою версию
  (`journal.go:423`); кроме того, «kept» и «ведётся журналом» — разные наблюдаемые состояния
  для гейта стенда (`plain-kept` равно числу plain-файлов с именами в hub).
- **Листинг родителя один раз на каталог, только при наличии plain-файла вне индекса.**
  `backendEntryStat` — это листинг (`ingest.go:2143`); точечного Stat с size/mtime в
  `ingestBackend` нет. Каталоги без таких записей дают ноль запросов — существующие тесты
  «ноль листингов» (`TestProviderWithoutEventsStartsWalk`) сохраняют смысл.
- **`compareVersion` только для диагностики `status`.** Единая функция сверки свежести
  (`freshness.go:86-106`) описывает соотношение версий в строке `Hub:`; на решение скана её
  вердикт не влияет.
- **Скан не обходит гвард полноты источника.** Гвард (change `fix-cfapi-replay-idempotency`,
  I-1/I-8) стоит в `runIngest` до `Create`/`OpenWrite` и действует для задач любого
  происхождения; для скана это норма, а не помеха: отложенный файл виден счётчиком
  `journal-held`, после закрытия писателя его выгружает replayer (≤ 30 c) либо следующий скан.
- **Создание каталога тем же примитивом `propagateDirCreate`.** Живой путь уже создаёт и
  конвертирует локальный каталог (`ingest.go:2759-2803`); для offline-созданного каталога
  другого способа сделать возможной выгрузку его файлов нет (`Create` файла даёт `ENOENT`,
  пока родителя нет в backend — `permanentJournalErrno` (`journal.go:990`) не относит
  `ENOENT` к перманентным, операция крутилась бы в журнале).
- **Периодический скан 15 минут, а не только триггеры.** Триггеры закрывают известные потери;
  таймер даёт верхнюю границу для неизвестных и для пропусков самого скана (недоказанные
  записи, отказ создания каталога, занятая запись). Стоимость на дереве стенда (3899 записей):
  по одному `idx.LookupPath`, `os.Lstat` и STANDARD-запросу на запись плюс несколько
  листингов — секунды локального I/O; к hub обращений нет, пока нет plain-файлов вне индекса.
- **Интервалы — константы без флага.** `localRescanInterval` (15 мин) и `localRescanMinInterval`
  (1 мин) заданы полями `Provider` в `New` (`provider.go:360-416`): значения совпадают по
  порядку с периодами движка и не требуют настройки на стенде. Точка будущего флага —
  `With…`-опция провайдера по образцу `WithFetchWatchdogTimeout` (`provider.go:509`) и флаг
  `serve` в `cmd/clouddrive.go` (образец `events-subscription`, `:278`) в цепочке `:1147`;
  добавляется, если телеметрия стенда покажет иные потребности. В спеке — имена, не значения.
- **Классификация остаётся в цикле watcher'а.** Вынос в отдельную горутину уменьшал бы частоту
  переполнений, но меняет порядок «событие → окно супрессии → задача»; переполнение теперь
  компенсируется сканом, поэтому вынос — follow-up (Open Questions).
- **`requestDirReconcile` вместо записи `OpUpload`.** Replayer журнала снял бы `OpUpload` как
  «local file is gone; upload dropped» (`journal.go:920-923`) — имени на диске нет. Точечная
  сверка использует готовый `populateDirectory` и восстанавливает плейсхолдер из записи backend.
- **Значения пауз watcher'а — 1 c → 30 c.** Те же база и потолок, что у существующих
  нарастающих пауз движка: `readyLoop` (`provider.go:887`, база `retryDelay` —
  `provider.go:409`) и replayer журнала (`journalRetryBase`/`journalRetryMax`,
  `journal.go:743-744`).
- **Строка `Hub:` — чистая функция в `pkg/cfprovider`.** Решение и его текст живут рядом с
  классификатором и проверяются таблицей без CfAPI; `cmd/clouddrive.go` только собирает data
  path и печатает строку.
- **MODIFIED «Сверка при старте» полным блоком.** Правка трёх мест: локальная часть (листинг
  по правилу классификатора), выбор режима («без полного листинга hub»), сценарий «Старт с
  подтверждённым курсором без листинга hub». Уточнение «Сверка свежести SHALL NOT писать в
  индекс»: индекс пишут усыновление и создание каталогов локальной части (уже так в коде —
  `walk.go:694`, `ingest.go:2781`); прежняя формулировка относилась к сверке свежести.
- **Очистка записи неподтверждённой выгрузки — по листингу родителя (решение оркестратора
  18.12; закрывает открытый вопрос `fix-cfapi-replay-idempotency`).** Неподтверждённая выгрузка
  ценности не имеет, локальное намерение пользователя — удаление; молчаливое снятие оставляет в
  hub пустую или обрезанную запись, которую полный обход после рестарта превращает в
  плейсхолдер «битого» файла на всех клиентах. Отклонённые альтернативы: (а) снимать молча —
  прежнее поведение; (б) удалять только записи с отметкой «создана этой выгрузкой» в операции
  журнала — требует нового поля и строки журнала на каждую созданную запись, расходится с
  требованием соседа «в файле журнала ровно одна строка `OpUpload` пути» и с семантикой живого
  пути `handleLocalRemoved`, который удаляет по пути любую ожидающую выгрузку. Принято правило,
  симметричное живому пути; СУЖЕНО по ревью итерации 2 (§7, Open Questions): inode для замены —
  из индекса (гард «another identity» сохраняет чужую запись), вне индекса — по имени.
- **Идущая выгрузка проверяется до источника.** Прежний порядок снимал намерение как
  «local file is gone», пока задача пути ещё шла (окно remove+recreate финализации: имя на диске
  временно отсутствует) — намерение с квитанцией терялось до отказа пересоздания. Теперь
  операция ожидает завершения задачи (`errUploadInFlight`).

## Risks / Trade-offs

- [1250 plain-файлов с именами в hub остаются plain] → так решено владельцем (решение
  оркестратора 18.12 по зонду 17:50); серверные версии не трогаются, каждые 15 минут они лишь
  переоцениваются (Debug-строки, счётчик `plain-kept` в Info-строке `local scan:` — по одной
  строке на проход).
- [Офлайн-правка plain-файла с именем в hub не выгружается автоматически] → принятое
  ограничение (proposal.md, Risks): локальные данные не теряются; конфликтная копия —
  Open Questions.
- [Первый старт на стенде: 500 local-only файлов (7,9 ГБ) выгружаются как новые] → ожидаемый
  эффект — серверное содержимое восстанавливается из локальных копий; при 10–13 c на порцию
  выгрузка занимает часы, ход виден по `[progress] ingest:`; каждая задача скана выполняет
  один листинг родителя в гварде регресса (`ingest.go:3244-3254`) — порядка 500 листингов.
- [Периодический скан ставит задачу файлу, который ещё пишут] → гвард полноты источника
  (change `fix-cfapi-replay-idempotency`, I-1/I-8) откладывает задачу без записи в backend:
  намерение остаётся в журнале, повтор — replayer'ом после закрытия писателя; следующий скан
  путь не дублирует (`journal-held`). Гвардия `finalizeIngest` не даст пометить in-sync
  изменившийся файл.
- [Оборванная выгрузка нового файла без намерения в журнале (журнал потерян)] → имя уже в
  hub, скан файла не касается, replayer операции не видит: усечённая серверная запись остаётся
  до выгрузки по событию. Намерение пишется на диск до `Create` и переживает жёсткий останов,
  поэтому случай требует потери `ops.journal`.
- [Запись с именем операции существовала до выгрузки (`OpenWrite` по `EEXIST`) либо создана
  другим клиентом] → для index-пути сохраняется гардом «another identity»; для пути вне
  индекса удаляется по имени — семантика живого пути, решение оркестратора 18.12 (Open
  Questions).
- [RESIDUAL (ревью финал): источник исчез НЕ по удалению пользователя при незакрытом
  намерении и нетронутом backend (исходы `ingest_source_blocked`/`_unstable`/`_stuck` без
  Create)] → при реплее (§7) удалится НЕПОВРЕЖДЁННАЯ серверная версия: правило D5
  симметрично живому пути и не различает «backend тронут». Follow-up (вне волны): маркер
  «backend тронут» в записи журнала — retire БЕЗ маркера снимает намерение и запрашивает
  точечную сверку каталога, С маркером ставит OpDelete; требует собственного дизайна и
  решения владельца.]
- [Квитанция стоит, источник исчез при остановленном serve] → операция снимается без удаления
  (решение оркестратора): подтверждённая версия остаётся в backend, полный обход создаёт по ней
  плейсхолдер. Живой путь в той же ситуации ставит удаление по inode (`ingest.go:3541-3552`) —
  асимметрия наследуется от общего правила движка для простоя (решение оркестратора 18.12,
  Open Questions).
- [`Dropped()` считает и переполнение FETCH (`dispatcher.go:224`)] → `[notify_dropped]` может
  запросить скан без потери close-уведомлений; лишний скан дешев, маркер честно называет число.
- [Скан во время полного обхода] → запрос снимается, скан не стартует: `walkTouchSince` —
  один слот на проход, параллельный скан стёр бы снимок обхода.
- [Стенд: медленные PUT (10-13 c на 4 МиБ)] → выгрузка свидетелей (1 ГиБ + 414 МиБ) займёт
  десятки минут; маркер `[progress] ingest:` показывает ход; отказ backend уходит в `OpUpload`.
- [Каталог, удалённый на сервере, но локально plain и без индекса, будет пересоздан] →
  смешанный случай (plain-каталог с own-плейсхолдерами внутри) практически не возникает;
  `HasOpsUnder` отсекает каталоги с ожидающими операциями журнала.
- [Файловые символические ссылки сканом ставятся в выгрузку как обычные файлы] → прежнее
  поведение (`walk.go:713-715` сегодня), не меняется; наблюдение вынесено владельцу.
- [Остановка посреди скана] → скан проверяет `ctx` на границе каталогов (`walk.go:618-620`);
  цикл передаёт контекст, отменяемый закрытием `stop`, — потолок `Stop` 2 c (`provider.go:842`).
- [Junction/симлинк-каталог] → `os.Lstat` даёт `IsDir() == false` для name-surrogate reparse
  point — спуска нет.
- [`status` с META-URL открывает отдельный data path рядом с работающим serve] → тот же
  паттерн, что `ls`/`hash` (`withCloudDriveStack`): одна попытка, короткоживущий процесс; без
  META-URL команда остаётся чисто локальной.
- [Классификация в цикле watcher'а блокирует до 3 c на событие → переполнения вероятны под
  пачками] → каждое переполнение теперь запрашивает скан; анти-шторм: не чаще
  `localRescanMinInterval`; частота переполнений наблюдаема по `[watcher_overflow]`.
- [`status [PATH]` гидрировал плейсхолдер (дефект найден на стенде 18.12 23:41)] → исправлено
  в интеграционной линии: `cfapi.PlaceholderStateByPath` открывает запись атрибутным режимом
  `placeholderQueryOpenMode` (файлы — FILE_READ_ATTRIBUTES без GENERIC_READ; каталоги —
  GENERIC_READ|FILE_FLAG_BACKUP_SEMANTICS, тип — os.Lstat), тот же режим, что STANDARD-запрос
  (один режим на все state-запросы; тест-хук `placeholderQueryCreateFile` фиксирует режим —
  `TestPlaceholderStateByPathAttributesOnly` в pkg/cfapi). Проба CreateFile
  (FILE_READ_ATTRIBUTES|FILE_FLAG_OPEN_REPARSE_POINT) гидрации не включает — проверено живьём
  (10 с, alloc=0).

## Migration Plan

- Форматы состояния (`placeholders.journal`, `ops.journal`, `events.cursor`) и метаданные не
  меняются; миграция не требуется, откат — предыдущая сборка (вывод `status` для plain-файла
  возвращается к `placeholder state query failed (...)`).
- Первый старт после развёртывания на стенде: 1250 plain-файлов с именами в hub не ставятся в
  выгрузку (строка `local scan: ... plain-kept=1250`); 500 local-only файлов в 151 каталоге
  ставятся и выгружаются (восстанавливают серверное содержимое из локальных копий); свидетели
  владельца (имён в hub нет) ставятся и выгружаются; cold-плейсхолдеры in-sync не трогаются.
- Активный `ops.journal` стенда пуст (0 байт, проверено оркестратором 18.12 16:55) — backlog
  `OpUpload` для plain-файлов с именами в hub при старте не исполняется.

## Integration Points

- **`fix-cfapi-replay-idempotency` (предшествующий change; механизмы уже в коде).** Этот change
  не меняет `finalizeFlushedOp` (`journal.go:951-980`), `runJournalReplay`, `ReplaceUploadWithDelete`,
  `executeDeleteOp`, порядок `runIngest` и гварды; `executeUploadOp` (`journal.go:912-942`)
  меняется только в ветке «источник отсутствует» и порядком проверки идущей выгрузки (§7).
  Используются:
  - **Намерение (I-2).** У каждой идущей выгрузки есть `OpUpload` в журнале. Классификатор
    опирается на это: `uploadPendingOrActive(rel)` || `HasOpsFor(rel)` → `scanPlainHeld`; скан
    не ставит задачу по пути, который ведёт журнал или воркер, и не снимает чужое намерение.
  - **Гвард полноты источника (I-1, I-8) — скан его не обходит.** Задачи скана идут только
    через `queueUpload` (`originScan`) в общий `runIngest`: файл, который другой процесс держит
    открытым на запись, откладывается (`ingestWriterProbe`, `ingest.go:3197-3199`), в backend не
    пишется, намерение `OpUpload` остаётся, маркер `ingest_source_unstable`. В скан не
    добавляются предварительные проверки «открыт на запись» и тест-хуки в обход гварда; тесты
    скана используют закрытые файлы, стык проверяет `TestScanQueuedUploadHonorsSourceGuard`
    (подмена `ingestWriterProbe` уровня пакета).
  - **Гвард регресса (I-4).** Для задач скана он не срабатывает: имя отсутствует в hub, записи
    backend нет; каждый вызов — один листинг родителя (`ingest.go:3244-3254`).
  - **«После `Flush` удаление занято» — согласовано с оркестратором.** `removeUploadedLocal`
    (`ingest.go:3683-3693`) оставляет в журнале `OpUpload` с квитанцией, финализация
    возвращается незавершённой (`ingest.go:3596-3603`), намерение остаётся; replay выполняет
    только финализацию по квитанции (`finalizeFlushedOp`) — без повторной записи. Настоящий
    change эту ветку не меняет и точечную сверку каталога в ней не запрашивает: имя на диске
    занято локальным файлом.
  - **«Удаление состоялось, размещение не завершено» (D4).** Намерение с квитанцией остаётся
    (`ingest.go:3462-3472`), replayer снимает его как «local file is gone» — с квитанцией
    удаление не ставится (§7). Плейсхолдер восстанавливает точечная сверка каталога
    (`requestDirReconcile`). Оба порядка сходятся: сверка раньше — replayer видит плейсхолдер
    in-sync и снимает намерение выходом «already in sync, skipped»; replayer раньше — операция
    снята, сверка создаёт плейсхолдер.
  - **Источник исчез без квитанции (D5).** Открытый вопрос соседа («пустая запись, созданная
    `Create` у оборванной выгрузки») закрывает этот change — §7: операция заменяется удалением
    записи по inode из листинга родителя; записей без квитанции сосед не удаляет.
- **Растущий файл (писатель ещё пишет).** Watcher даёт события на создании и на каждой
  смене размера/времени записи, коалисер гасит серию 2 c (`ingest.go:121`); скан может
  поставить задачу файлу в процессе записи так же, как это делает событие сегодня. Доказательство
  полноты и неподвижности источника — инварианты I-1/I-8 соседа; гвардия `finalizeIngest`
  (`ingest.go:3527-3560`) не пометит in-sync изменившийся файл.
- **Подписчик событий** (`Events.requestWalk`, `events_walk.go:360`): хук `NeedLocalScan`
  вызывает `RunLocalScan` — сигнатура и семантика «один вызов на старт» сохранены;
  планировщик обходов и `ReconcileInterval`/`WalkMinInterval` не меняются.
- **`clouddrive status <путь>`** (`cmd/clouddrive.go:653-803`): для плейсхолдеров и без пути
  вывод прежний; для plain-файла — `State: plain` и строка `Hub:`. Парсер клиента эти строки не
  читает (контракт клиента — только `[progress]`); приложение подкоманду `status` не вызывает.
  Change `fix-cfapi-fetch-fail-fast` (другая ветка) добавляет строку `Broken:` — форматы
  существующих строк здесь не меняются, конфликт строк разрешается при merge.
- **`[progress] ingest:`** (`progress.go:108-139`): `queued` учитывает журнал и окно коалисера —
  исход «ожидает» наблюдаем как ненулевой `queued` при `active=0`.
- **Windows-специфика:** `ReadDirectoryChangesW` OVERLAPPED-цикл и отмена `CancelIoEx`
  (`watcher.go:291-318`) не меняются; проверки watcher'а — только на Windows (файл за
  build-тегом `windows`).

## Open Questions

- **Конфликтная копия для plain-файла с именем в hub** (требует решения владельца): офлайн-правка
  такого файла сканом не выгружается. Варианты — конфликтная копия с выгрузкой как нового файла,
  сверка по содержимому, ручная команда. До решения действует правило «скан не выгружает».
- **Файловые символические ссылки при скане** (сегодня — выгрузка как обычного файла): отдельный
  вопрос владельцу, в этот change не входит.
- **Follow-up: вынос классификации из цикла watcher'а** — уменьшает частоту переполнений буфера;
  меняет порядок «событие → окно супрессии → задача», поэтому требует собственного дизайна.
- **[Решено оркестратором 18.12, сужено по ревью итерации 2; обоснование уточнено по
  ревью финал] Удаление записи при исчезнувшем источнике.** Итоговое правило (§7):
  для пути, ИЗВЕСТНОГО индексу, удаляется только запись с inode индекса; запись hub с
  иным inode (создана другим клиентом до/вместо выгрузки) сохраняется с Warn — гард
  живого пути `executeDeleteOp` «another identity» (inode из собственного листинга делал
  проверку тавтологичной); для пути вне индекса — удаление по имени, остаточный риск
  принят, как у живого пути. Правило симметрично живому пути `handleLocalRemoved`:
  локальное удаление при незакрытой выгрузке становится OpDelete — независимо от того,
  успела ли выгрузка тронуть backend. Честная оговорка по исходам: для исходов, не писавших в backend
  (`ingest_source_blocked`; `_unstable` на первой пробе; `_stuck` в фазе open — всё до
  Create), серверная версия цела, и удаление при реплее оправдано только если источник
  исчез по удалению пользователя; асимметрия с общим правилом простоя (удаления за время
  простоя не переносятся) признана сознательно: путь с незакрытым намерением —
  единственный класс, где удаление переносится, как если бы watcher успел увидеть его
  до остановки; для исходов с записью (Create/OpenWrite/Pwrite/Truncate/Flush) прежняя
  версия действительно уничтожена или частично перезаписана `Truncate`/порциями —
  усечённая запись хуже удаления. Отметка «создана этой выгрузкой» не вводится: без
  нового поведения она даёт только новое поле журнала и расхождение с живым путём
  (см. residual-риск в Risks).
- **[Решено оркестратором 18.12] Квитанция стоит, источник исчез при остановленном serve —
  операция снимается без удаления.** Это частный случай общего правила движка: локальные
  изменения за время простоя не переносятся в backend (после рестарта walk создаёт плейсхолдер
  по серверной записи). Удалять подтверждённую версию без свидетельства живого пути нельзя.
  Асимметрия с живым путём (`ingest.go:3541-3552`) наследуется от этого правила; follow-up
  вне волны — общий механизм переноса локальных удалений и переименований за время простоя
  (требует собственного дизайна).
- **Значения интервалов** (`localRescanInterval`, `localRescanMinInterval`) — константы; флаг
  добавляется по телеметрии стенда (точка расширения — Decisions & Rationale).
