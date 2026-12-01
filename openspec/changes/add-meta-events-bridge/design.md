# Design — add-meta-events-bridge

## Architectural Context

- Слой `pkg/meta`, только прокси. Движок, клиент, `pkg/cfprovider` не затрагиваются.
- Источник событий: поток outbox (ключ из `OutboxConfig.Stream`, default `juicefs:outbox`,
  регистратор `cmd/flags.go:288-302`). Запись публикуется в той же `TxPipelined`, что и мутация
  (`pkg/meta/redis.go:1352`, `publishFileWrittenToPipe` `redis_event.go:42/54`, `pipe.XAdd`
  `redis_outbox.go:103-115`; поле payload — `"data"`, строка JSON), поэтому порядок ID записей
  равен порядку фиксации (FR-DLV-003). Модель источника: at-least-once; окно удержания счётное,
  до `TrimMaxLen` (дефолт 10000) записей; различие томов — поле `volume` в payload.
- Существующая инфраструктура прокси:
  - `MetaProxyServer` встраивает `pb.UnimplementedMetaServiceServer` (`grpc_server.go:50`);
    конструктор `meta.NewMetaProxyServer(m Meta, cacheMaxSize int, newEngine EngineFactory)`
    (`grpc_server.go:103-112`), вызов `cmd/meta_proxy.go:273`;
  - цепочка стрим-перехватчиков `cmd/meta_proxy.go:406-412`: `SessionStreamInterceptor`
    (`grpc_server_session.go:520-527`) → `ServiceIdentity.StreamInterceptor` (`service_identity.go:176`)
    → OIDC strict stream (`cmd/meta_proxy.go:345-346`, тело `pkg/oidc/interceptor.go:212-236`);
    тела перехватчиков НЕ держат блокировок и дедлайнов на жизнь стрима и не имеют allowlist'а
    методов — долгоживущий стрим совместим с ними без изменений;
  - stream-близнеца у `AuthzInterceptor` нет (unary `authz_interceptor.go:132`,
    `cmd/meta_proxy.go:377`) — авторизация в хендлере, как у `Readdir`;
  - пост-фильтр `Readdir`: `(*MetaProxyServer).filterEntriesByAuthz(ctx, parentInode, entries)`
    (`grpc_server_fuse.go:954`, вызовы `:905`, `:913`); обход: `oidc.IsServiceIdentity(ctx)`
    (`:955`) и `s.authzInterceptor == nil || !s.authzInterceptor.enabled` (`:961`); userID из ctx —
    `extractUserID` (`:965` → `authz_interceptor.go:104`); предикаты `CheckPermission(ctx, userID,
    path, View, op)` и `CheckBulkPermissions(ctx, userID, paths, View)` интерфейса `AuthzClient`
    (`authz_interceptor.go:60-64`); fail-closed пустым списком (`:965-968`, `:1006-1015`);
  - сеанс: `sessionFromContext(ctx)` (`grpc_server_session.go:408-413`), создаётся в `TagConn`
    (`:490-498`); без сеанса перехватчик возвращает `codes.Internal "meta-proxy: no session for rpc"`
    (`:545`); поддерево — `proxySession.root` (`""` = корень тома, иначе форма `/a/b`; пути
    событий том-абсолютные — `inode_path_cache.go:30-31` «full volume paths»,
    `rootPathFromContext` `:67-74`). Внимание: поле `proxySession.chroot` — pool-key без слэшей
    (`normalizeSubdir`, `:292-294`), для фильтрации путей НЕ использовать;
  - поколение прав: сервер читает через KeyManager RPC `GetPermissionGeneration`
    (`pkg/meta/keymanager_pb`; вызов в `FlushSession` `grpc_server_lifecycle.go:106-121`,
    тип `uint64`; при ошибке поле остаётся 0 — клиенты реагируют только на рост);
  - кэш authz: `NewCachingAuthzClient` по `--authz-cache-ttl` (default 30s, `cmd/meta_proxy.go:171-175`,
    `:365-369`); связи кэша с поколением прав нет (инвалидация только по TTL/вытеснению);
  - пул движков: `meta.NewClient(uri string, conf *Config) Meta` (`pkg/meta/interface.go:772`),
    вызовы `cmd/meta_proxy.go:243` (базовый движок) и `:265` (фабрика пула); outbox движков шарит
    клиент (`redis.go:298`);
  - один том на процесс: `--meta-backend` — одиночный StringFlag (`cmd/meta_proxy.go:88-91`);
    имя тома — `m.Load(true)` → `format.Name` (`:245-252`, лог `"Volume %q loaded"` `:250`).

## Component Map

Новые файлы (имена свободны, с `pkg/meta/events.go` не конфликтуют):

| Файл | Содержимое |
|---|---|
| `pkg/meta/events_bridge.go` | `EventsBridgeOptions`, `EventsBridge`, `NewEventsBridge`, `NewEventsRedisClient`, `Close`, константы, `WatchEventsProtocolVersion` |
| `pkg/meta/events_bridge_ring.go` | `eventsRecord`, `eventsRing` (single writer / many readers) |
| `pkg/meta/events_bridge_reader.go` | горутина reader: preload, `XREAD BLOCK`, decode, fan-out |
| `pkg/meta/events_bridge_filter.go` | чистые функции: поддерево, классификация переноса, синтез, видимость |
| `pkg/meta/events_bridge_server.go` | `(*MetaProxyServer).WatchEvents`, цикл подписки, лимит, замещение, heartbeat, перепроверка поколений |
| `pkg/meta/events_bridge_status.go` | экспортируемые sentinel-статусы |
| `pkg/meta/events_bridge_metrics.go` | счётчики `juicefs_events_*` |
| `tools/events-probe/main.go` | тестовый gRPC-клиент |

Существующие файлы:

| Файл | Изменение |
|---|---|
| `pkg/meta/grpc_server.go` | поле `events *EventsBridge` (nil = выключен) и метод `SetEventsBridge` |
| `pkg/meta/grpc_server_fuse.go` | выделение из `filterEntriesByAuthz` общего предиката `pathsVisibleByAuthz`; поведение `Readdir` не меняется |
| `cmd/flags.go` | `eventsFlags()` после `outboxFlags()` |
| `cmd/meta_proxy.go` | `eventsFlags()` рядом с `:228`; создание моста после `:273`; `Close` при завершении |
| тесты | `events_bridge_test.go`, `events_bridge_filter_test.go`, `events_bridge_server_test.go`, `cmd/flags_events_test.go` |

## Ключевые блоки кода

Константы и опции:

```go
// pkg/meta/events_bridge.go
package meta

const WatchEventsProtocolVersion uint32 = 1

const (
	eventsDefaultRingSize         = 10000
	eventsDefaultMaxSubscriptions = 600
	eventsDefaultMaxLag           = 1024
	eventsDefaultBatchSize        = 64
	eventsHeartbeatInterval       = 30 * time.Second
	eventsPermRecheckInterval     = 60 * time.Second
	eventsXReadBlock              = 5 * time.Second
	eventsCatchupPause            = 50 * time.Millisecond
	eventsReaderMinBackoff        = time.Second
	eventsReaderMaxBackoff        = 30 * time.Second
	eventsCursorWindowStart       = "0-0"
)

// EventsBridgeOptions — только поля опций; нулевые значения заполняются в NewEventsBridge.
type EventsBridgeOptions struct {
	Stream           string        // OutboxConfig.Stream
	TrimMaxLen       int64         // OutboxConfig.TrimMaxLen; >0 задаёт ёмкость кольца
	Volume           string        // format.Name; "" — не фильтровать по тому
	MaxSubscriptions int           // 0 → 600; <0 — ошибка
	MaxLag           int           // 0 → 1024
	BatchSize        int           // 0 → 64
	Heartbeat        time.Duration // 0 → 30s
	PermRecheck      time.Duration // 0 → 60s
	XReadBlock       time.Duration // 0 → 5s
}

// NewEventsBridge не открывает соединений и не запускает горутин: reader ленивый.
func NewEventsBridge(rdb redis.UniversalClient, opts EventsBridgeOptions) (*EventsBridge, error)

// NewEventsRedisClient создаёт отдельный пул моста из URL meta-backend
// (тот же адрес, что meta.NewClient в cmd/meta_proxy.go:243; опции TLS — как в
// pkg/meta/redis.go:141-185).
func NewEventsRedisClient(url string) (redis.UniversalClient, error)

func (b *EventsBridge) Close() error
```

Кольцо (единственный писатель — reader; читатели — горутины подписок):

```go
// pkg/meta/events_bridge_ring.go
type eventsRecord struct {
	seq     uint64            // сквозной номер моста, позиция в кольце
	id      string            // канонический "<ms>-<seq>" — курсор
	ms, sid uint64
	volume  string
	typ     pb.WatchEventType // WATCH_EVENT_TYPE_UNKNOWN — тип не распознан
	path    string            // путь внутри тома, может быть пустым
	oldPath string
	ev      *pb.WatchEvent    // шаблон остальных полей; nil у повреждённой записи
}

type eventsRing struct {
	slots []atomic.Pointer[eventsRecord]
	head  atomic.Uint64 // всего добавлено
}

func (r *eventsRing) Append(rec *eventsRecord) { // single writer
	r.slots[rec.seq%uint64(len(r.slots))].Store(rec)
	r.head.Add(1)
}

func (r *eventsRing) Get(seq uint64) (*eventsRecord, bool) { // any goroutine
	if seq >= r.head.Load() {
		return nil, false
	}
	rec := r.slots[seq%uint64(len(r.slots))].Load()
	if rec == nil || rec.seq != seq {
		return nil, false // слот уже перезаписан
	}
	return rec, true
}
```

Fan-out и цикл reader:

```go
// pkg/meta/events_bridge_reader.go
func (b *EventsBridge) fanout() {
	for _, s := range *b.subs.Load() { // copy-on-write срез через atomic.Pointer
		select {
		case s.wake <- struct{}{}: // capacity 1
		default: // никого не ждём
		}
	}
}

func (b *EventsBridge) runReader(ctx context.Context) {
	last, err := b.preload(ctx) // XREVRANGE stream + - COUNT ringSize → кольцо от старых к новым
	b.ready(err)
	if err != nil {
		return
	}
	backoff := eventsReaderMinBackoff
	for {
		res, err := b.rdb.XRead(ctx, &redis.XReadArgs{
			Streams: []string{b.stream, last}, Count: int64(b.ringCap()), Block: b.xReadBlock,
		}).Result()
		if err != nil && !errors.Is(err, redis.Nil) {
			b.metrics.readerErrors.Inc()
			b.log("events bridge: reader error")
			if !sleepCtx(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, eventsReaderMaxBackoff)
			continue
		}
		backoff = eventsReaderMinBackoff
		for _, xs := range res {
			for _, m := range xs.Messages {
				rec := b.decode(m) // msg.Values["data"] → JuiceFsEvent → eventsRecord (маппинг design F0)
				b.ring.Append(rec)
				last = rec.id
			}
		}
		if len(res) > 0 {
			b.fanout()
		}
	}
}
```

Reader — ленивый: стартует при появлении первой подписки (после preload закрывается `ready`),
останавливается при уходе последней (`cancel` + ожидание выхода). При старте кольцо пересоздаётся
и заполняется preload. При ошибке `XREAD` reader продолжает с последнего ID кольца, без preload.

Классификация курсора — только по кольцу:

```go
type cursorVerdict int

const (
	cursorOK cursorVerdict = iota
	cursorExpired
	cursorInvalid
)

func (b *EventsBridge) classifyCursor(c []byte) (cursorVerdict, *eventsRecord) {
	switch {
	case len(c) == 0: // с хвоста
		return cursorOK, b.ring.Newest()
	case string(c) == eventsCursorWindowStart:
		return cursorOK, nil // с начала окна
	}
	ms, sid, ok := parseStreamID(c) // "<ms>-<seq>": две десятичные части
	if !ok {
		return cursorInvalid, nil
	}
	newest := b.ring.Newest()
	if newest == nil {
		return cursorExpired, nil // поток пуст — данных для повтора нет
	}
	if ms > newest.ms || (ms == newest.ms && sid > newest.sid) {
		return cursorInvalid, nil // опережает хвост
	}
	if rec, ok := b.ring.Find(ms, sid); ok {
		return cursorOK, rec
	}
	if lessThanOldest(b.ring, ms, sid) {
		return cursorExpired, nil
	}
	return cursorInvalid, nil // внутри диапазона, но такой записи не было
}
```

Фильтр (чистые функции):

```go
// pkg/meta/events_bridge_filter.go
// subtreeRel: (внутри поддерева?, путь относительно корня маунта, "/" для корня).
// root — proxySession.root: "" (корень тома) или "/a/b" (том-абсолютный префикс).
func subtreeRel(root, p string) (bool, string) {
	if p == "" {
		return false, ""
	}
	if root == "" {
		return true, p
	}
	if p == root {
		return true, "/"
	}
	if strings.HasPrefix(p, root+"/") {
		return true, p[len(root):]
	}
	return false, ""
}

func isAncestorOrEqual(root, p string) bool {
	return root == p || strings.HasPrefix(root, p+"/")
}
```

Алгоритм на запись (выполняется в горутине подписки):

1. `Volume != "" && rec.volume != Volume` → пропуск, `other_volume`.
2. `rec.ev == nil` → пропуск, `malformed`. `rec.typ == UNKNOWN` → пропуск, `unknown_type`.
3. Не-перенос (создание, удаление, запись): `path == ""` → `empty_path`;
   `subtreeRel(root, path)` снаружи → `outside_subtree`; видимость по предикату: ошибка →
   `authz_error`, не разрешено → `authz`; иначе событие с относительным путём.
4. Перенос: `path == "" || oldPath == ""` → `empty_path`. Для каждой стороны: внутри поддерева?
   Тогда видимость по предикату. Сторона считается видимой, когда оба ответа «да».
   - обе видимы → перенос с относительными `path` и `old_path`;
   - только прежняя → синтез удаления типа `*_DELETED` по прежнему пути, `old_path = ""`,
     `parent = 0`, `name = ""`;
   - только новая → синтез создания типа `*_CREATED` по новому пути, `old_path = ""`,
     `parent`/`name` нового расположения;
   - ни одной → пропуск (`outside_subtree`, если обе снаружи, иначе `authz`).
   - если прежняя сторона — сам корень маунта или его предок (`isAncestorOrEqual`) и новая сторона
     не видна → синтез удаления с `path = "/"`.
   Тип синтезированного события: каталог при исходном `DIR_MOVED`, иначе файл.

Отправка батча:

```go
// pump читает до BatchSize записей кольца, фильтрует, отправляет один WatchEventBatch.
// Возвращает число рассмотренных записей (0 — дочитали до головы).
func (b *EventsBridge) pump(s *eventsSubscriber, send func(*pb.WatchEventsResponse) error) (int, error) {
	head := b.ring.head.Load()
	if err := b.checkLag(s, head); err != nil {
		return 0, err
	}
	batch := &pb.WatchEventBatch{}
	n := 0
	for n < b.batchSize && s.next < head {
		rec, ok := b.ring.Get(s.next)
		if !ok {
			return 0, ErrEventsSlowConsumer // запись уже перезаписана
		}
		if ev := s.filter(rec); ev != nil {
			batch.Events = append(batch.Events, ev)
			b.metrics.delivered.Inc()
		}
		s.next++
		s.lastID = rec.id
		n++
	}
	if len(batch.Events) == 0 {
		return n, nil // пустой батч не шлём: курсор продвинет heartbeat
	}
	batch.Cursor = []byte(s.lastID)
	return n, send(&pb.WatchEventsResponse{Frame: &pb.WatchEventsResponse_Events{Events: batch}})
}

func (b *EventsBridge) checkLag(s *eventsSubscriber, head uint64) error {
	if s.next+uint64(b.ringCap()) < head { // нужная запись уже перезаписана
		return ErrEventsSlowConsumer
	}
	if head-max(s.next, s.target) > uint64(b.maxLag) { // живое отставание
		return ErrEventsSlowConsumer
	}
	return nil
}
```

Цикл подписки:

```go
func (b *EventsBridge) serve(ctx context.Context, s *eventsSubscriber, send func(*pb.WatchEventsResponse) error) error {
	hb := time.NewTicker(b.heartbeat)
	defer hb.Stop()
	pr := time.NewTicker(b.permRecheck)
	defer pr.Stop()
	if err := send(startedFrame(s)); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err() // клиент закрыл стрим
		case <-s.superseded:
			return ErrEventsSuperseded
		case <-hb.C:
			if err := send(heartbeatFrame(s.lastID)); err != nil {
				return err
			}
		case <-pr.C:
			if s.checkPerm && b.permChanged(ctx, s) {
				return ErrEventsPermissionRevoked
			}
		case <-s.wake:
		}
		// drain: pump до исчерпания, с паузой между батчами дозаполнения
	}
}
```

Хендлер (клей к серверу):

```go
// pkg/meta/events_bridge_server.go
func (s *MetaProxyServer) WatchEvents(req *pb.WatchEventsRequest, stream pb.MetaService_WatchEventsServer) error {
	if s.events == nil {
		return s.UnimplementedMetaServiceServer.WatchEvents(req, stream) // флаг выключен: как заглушка
	}
	ctx := stream.Context()
	// 1) сеанс: sessionFromContext(ctx) (grpc_server_session.go:408-413); nil → тот же
	//    codes.Internal "meta-proxy: no session for rpc", что у sessionFor (:545).
	// 2) protocol_version != meta.WatchEventsProtocolVersion → ErrEventsProtocolVersion.
	// 3) userID := s.authzInterceptor.extractUserID(ctx); authzApply := !(oidc.IsServiceIdentity(ctx)
	//    || s.authzInterceptor == nil || !s.authzInterceptor.enabled) — те же условия, что в
	//    filterEntriesByAuthz (:955-961). authzApply: permGen := s.keyManager.GetPermissionGeneration
	//    (как FlushSession, grpc_server_lifecycle.go:106-121; keyManager == nil → перепроверки нет);
	//    затем корень: pathsVisibleByAuthz(ctx, userID, []string{sess.root}) не разрешён →
	//    ErrEventsPermissionDenied.
	// 4) b := s.events; sub := b.Subscribe(...) → ErrEventsLimitReached / ErrEventsUnavailable.
	// 5) отправка WatchStarted, затем b.serve(ctx, sub, stream.Send).
	// Выход: b.Unsubscribe(sub) до возврата.
}
```

Предикат видимости — выделение из `filterEntriesByAuthz`:

```go
// pathsVisibleByAuthz возвращает множество видимых путей из переданных. При ошибке клиента authz
// возвращает ошибку (вызывающий действует fail-closed). Сервисная идентичность и выключенный authz
// → все пути видимы, без обращения к authz-клиенту. Readdir продолжает вызывать общий код.
func (s *MetaProxyServer) pathsVisibleByAuthz(ctx context.Context, userID string, paths []string) (map[string]bool, error)
```

## Execution Flow

A. Подключение подписки (`WatchEvents`)

1. `s.events == nil` → ответ встроенной заглушки `Unimplemented` (флаг выключен).
2. Сеанс из ctx: `sessionFromContext` (`grpc_server_session.go:408-413`). Нет сеанса →
   `codes.Internal "meta-proxy: no session for rpc"` (`:545`), кадров нет.
3. `protocol_version != 1` → `FailedPrecondition` `events: unsupported protocol_version`, кадров нет.
4. Идентичность: `userID` из ctx (`extractUserID`, `grpc_server_fuse.go:965`). Если применяется
   authz (не сервисная идентичность, authz включён — условия `:955-961`): прочитать поколение
   через `s.keyManager.GetPermissionGeneration` (как `FlushSession`; `keyManager == nil` →
   перепроверки нет) и только затем проверить `View` на `sess.root` через `pathsVisibleByAuthz`.
   Отказ → `PermissionDenied` `events: mount root not permitted`.
5. Лимит: активных подписок (не считая стрим этого же сеанса) ≥ `MaxSubscriptions` →
   `ResourceExhausted` `events: subscription limit reached`.
6. Под `EventsBridge.mu`: запустить reader, если он не работает; дождаться `ready`. Ошибка preload
   → `Unavailable` `events: stream unavailable`.
7. Под тем же `mu`: заместить прежний стрим этого сеанса (закрыть его `superseded`), добавить
   подписку в copy-on-write срез, зафиксировать `target = head` кольца. Счётчик подписок — длина
   среза.
8. `classifyCursor`: отказ → кадр `WatchCursorRejected` и статус `InvalidArgument`/`OutOfRange`.
9. `next` = позиция после найденной записи (для хвоста — `head`, для `0-0` — старейшая запись
   кольца); `lastID` = курсор точки возобновления (`0-0`, если кольцо пусто).
10. Кадр `WatchStarted{cursor, heartbeat_interval_ms}`.
11. Цикл `serve`.

B. Цикл подписки — `select` по пяти источникам: `ctx.Done` (клиент закрыл), `superseded`,
`wake` (reader добавил записи), тик heartbeat, тик перепроверки поколений. После пробуждения
`pump` повторяется до исчерпания; между батчами дозаполнения (позиции до `target`) — пауза 50 мс,
если живое отставание ≤ `maxLag/2`. Любой отправленный кадр сбрасывает таймер heartbeat. Тик
heartbeat через 30 с тишины → `WatchHeartbeat{cursor = lastID}`. Тик перепроверки:
`s.keyManager.GetPermissionGeneration`; значение отличается от базового → `PermissionDenied`
`events: permission revoked`. Ошибка RPC при перепроверке — лог и счётчик, стрим живёт,
повтор на следующем тике.

C. Отвал подписчика: `ctx.Done` → `Unsubscribe` (удаление из среза под `mu`; если подписок 0 —
остановка reader) → возврат `ctx.Err()`.

D. Замещение: шаг A.7 закрывает `superseded` прежней подписки; её цикл возвращает `Aborted`.

E. Флаг выключен: мост не создаётся, поле равно nil, ни горутин, ни соединений.

F. Ошибка Redis в reader: счётчик, лог без URL, пауза 1→30 с, продолжение с последнего ID кольца.
Подписки живут, heartbeat идёт.

G. Медленный подписчик: `checkLag` в начале `pump` → `ResourceExhausted` `events: slow consumer`.

## Invariants

- I1. Reader никогда не блокируется на подписчиках: отправка в `wake` только через `select/default`.
- I2. Ёмкость кольца ≥ `TrimMaxLen`, если `TrimMaxLen > 0`.
- I3. Каждая подписка доставляет записи строго по возрастанию ID потока.
- I4. Из своего пула мост отправляет только `XREVRANGE` и `XREAD`; поколение прав — через
  KeyManager gRPC, не через Redis.
- I5. Флаг выключен → 0 горутин и 0 соединений моста; 0 подписок → 0 команд Redis.
- I6. Флаг выключен → `WatchEvents` отвечает в точности как встроенная заглушка.
- I7. Ни одной сетевой отправки и ни одного вызова authz-клиента/KeyManager под `EventsBridge.mu`.
- I8. В логах, метриках и сообщениях статусов нет путей, имён файлов, токенов и URL meta-backend.
- I9. Первый кадр любого принятого стрима — `WatchStarted`; отказные стримы не имеют других кадров,
  кроме `WatchCursorRejected`.
- I10. Не более одного активного стрима на сеанс.

## Decisions & Rationale

- **D-01 Один reader, ленивый старт/остановка.** Один `XREAD BLOCK 5s` на процесс — это и есть
  «сердцебиение» прокси к источнику; при 0 подписок reader остановлен, поэтому лишних запросов
  нет вообще (NFR-LOAD-001).
- **D-02 Отдельный пул Redis.** Заблокированный `XREAD` постоянно занимает соединение, а отмена
  блокированного чтения закрывает его; в общем клиенте движков (`redis.go:247`, `redis.go:298`)
  это било бы по `TxPipelined`. Пул моста строится из того же URL, что `meta.NewClient`
  (`cmd/meta_proxy.go:243`; TLS-опции как `pkg/meta/redis.go:141-185`). Пул моста отправляет
  только `XREVRANGE` и `XREAD`; поколение прав — через уже существующий KeyManager-клиент сервера
  (`FlushSession`, `grpc_server_lifecycle.go:106-121`), прямого Redis-ключа `drivepermgen` в форке
  нет.
- **D-03 Кольцо — единственный буфер.** Подписчики читают кольцо напрямую, уведомление — 1-слотовый
  канал. Альтернатива с личными очередями (600 × 1024 слотов) требует дедупликации между повтором
  из кольца и живой очередью; здесь путь один.
- **D-04 Ёмкость кольца = TrimMaxLen, preload через `XREVRANGE`.** Пока reader жив, кольцо не уже
  удерживаемого окна. `XREVRANGE … + - COUNT N` берёт самые новые записи независимо от того,
  включено ли усечение.
- **D-05 Классификация курсора по кольцу, без `XRANGE`.** `XRANGE` не восстанавливает усечённую
  историю и добавляет round trip на каждое переподключение. Правила: пусто → хвост; `0-0` → начало
  окна; запись есть в кольце → принять; старше старейшей или кольцо пусто → `EXPIRED`; не
  разбирается, отсутствует в диапазоне, новее хвоста → `INVALID`. Побочный эффект: курсор, только
  что вытесненный из кольца, даёт ложный `EXPIRED` и лишний resync — редко и безопасно.
- **D-06 Переполнение = сброс подписки.** Блокировать reader нельзя (D-01), терять события молча
  нельзя (дыра в кэше клиента). Сброс с явным статусом заставляет клиента переподключиться с его
  курсором; данные ещё в кольце. Порог 1024 записи живого отставания.
- **D-07 Темпирование дозаполнения.** Батч ≤ 64 рассмотренных записей, пауза 50 мс (≈1280
  записей/с на подписку), чтобы полный backlog 10000 записей не заливал 600 клиентов разом. При
  живом отставании > 512 пауза снимается — подписчик догоняет, а не отбрасывается.
- **D-08 Курсор батча и heartbeat.** Курсор = последняя рассмотренная запись, включая
  отфильтрованные: «молчащий» подписчик всё равно продвигает точку возобновления и не получает
  ложный `EXPIRED` после долгой тишины.
- **D-09 Фильтрация в горутине подписчика, не в reader.** Медленный authz-клиент замедляет только
  этого подписчика; reader всегда лёгкий (decode + append + fan-out).
- **D-10 Видимость по сторонам — один алгоритм для поддерева и authz.** Сторона переноса видима,
  когда она внутри поддерева И разрешена предикатом. Обе → перенос; только прежняя → удаление;
  только новая → создание; ни одной → пропуск. Это дословно FR-AUTH-003, а заодно закрывает
  «призрак» старого пути при переносе в невидимую пользователю папку. Чужой путь никогда не
  отправляется.
- **D-11 Пустой путь → пропуск со счётчиком.** Без пути нельзя определить ни поддерево, ни права;
  резолвить путь через meta-backend нельзя (Non-goal). Для переноса пустой любой из сторон —
  тоже пропуск.
- **D-12 Неизвестный тип и битая запись → пропуск со счётчиком** (FR-SUB-012). Переслать
  неизвестный тип нельзя безопасно: у него неизвестная семантика путей. Нулевое значение enum
  сервер не отправляет.
- **D-13 Порядок проверок: флаг → сеанс → версия → authz → лимит.** Версия — чистая проверка, не
  тратит authz; неавторизованный вызов не занимает слот лимита.
- **D-14 Поколения: базовое значение до корневой проверки, рост → закрытие.** Если права изменились
  между чтением и проверкой, проверка увидит новое состояние. Остаточное окно равно TTL кэша
  `NewCachingAuthzClient` (`--authz-cache-ttl`, default 30s, `cmd/meta_proxy.go:171-175`) — связи
  кэша с поколением нет (`authz_cache.go` инвалидирует только по TTL/вытеснению), это тот же
  остаточный риск, что у `Readdir` сегодня. Ошибка RPC `GetPermissionGeneration` не роняет стрим —
  повтор на следующем тике.
- **D-15 Ошибка предиката при фильтрации → fail-closed пропуск.** Зеркалит поведение `Readdir`
  (`grpc_server_fuse.go:954`, fail-closed `:965-968`, `:1006-1015`). Альтернатива — закрыть стрим
  `Unavailable` — вынесена в вопросы владельцу.
- **D-16 Лимит и замещение.** Лимит → `ResourceExhausted` (NFR-SCL-003). Новый стрим того же
  сеанса замещает прежний, а не отвергается: иначе переподключение зависело бы от таймаута
  полузакрытого TCP.
- **D-17 Два флага, остальное константы.** `--events-enabled`, `--events-max-subscriptions` —
  требования NFR-ROLL-001/002 и NFR-SCL-003. Периоды heartbeat и перепроверки нельзя увеличивать
  конфигом выше требований (30 с, 60 с), поэтому это константы; тесты уменьшают их через опции.
- **D-18 Словарь статусов** — таблица ниже; причина различается кодом и стабильным сообщением,
  без новых зависимостей (errdetails).
- **D-19 Heartbeat 30 с, без gRPC keepalive** (P2): `heartbeat_interval_ms` в `WatchStarted`.
- **D-20 Ошибка reader не закрывает подписки**: Redis недоступен — недоступен и том; подписки
  переживают и получают всё удерживаемое после восстановления.
- **D-21 Метрики без меток пользователей и сеансов** (FR-AUTH-006, низкая кардинальность).
  Механизм — `github.com/prometheus/client_golang` (как `pkg/meta/base.go:45`); имена сознательно
  с префиксом `juicefs_events_` (существующие метрики meta-слоя без префикса — префикс исключает
  коллизии). Логгер — `utils.GetLogger` (`pkg/meta/utils.go:88`).
- **D-22 Договор чарта** — см. Integration Points; сам чарт отдельным change в agio-cloud.
- **D-23 Фильтр по тому.** Опция `Volume` = `format.Name` (`m.Load(true)`, `cmd/meta_proxy.go:245-252`).
  Прокси обслуживает ровно один том: `--meta-backend` — одиночный StringFlag (`:88-91`). Если
  поток окажется общим для нескольких томов, фильтр обязателен: пути чужого тома могут случайно
  попасть под префикс поддерева.

### Словарь статусов закрытия стрима

| Условие | Код | Сообщение |
|---|---|---|
| флаг выключен | `Unimplemented` | делегирование `pb.UnimplementedMetaServiceServer` |
| нет сеанса | как у остальных RPC сеанса (`Internal`) | — |
| `protocol_version != 1` | `FailedPrecondition` | `events: unsupported protocol_version` |
| нет прав на корень | `PermissionDenied` | `events: mount root not permitted` |
| лимит подписок | `ResourceExhausted` | `events: subscription limit reached` |
| курсор INVALID | `InvalidArgument` + кадр `WatchCursorRejected` | `events: cursor rejected` |
| курсор EXPIRED | `OutOfRange` + кадр `WatchCursorRejected` | `events: cursor rejected` |
| поколение прав изменилось | `PermissionDenied` | `events: permission revoked` |
| медленный подписчик | `ResourceExhausted` | `events: slow consumer` |
| замещён новым стримом | `Aborted` | `events: superseded by a newer stream` |
| поток недоступен (preload упал) | `Unavailable` | `events: stream unavailable` |

## Integration Points

- **Redis** (отдельный пул): `XREVRANGE` (однократно при старте reader), `XREAD BLOCK 5000` (цикл).
  Других команд нет.
- **KeyManager**: `GetPermissionGeneration` (как `FlushSession`) — базовое значение при подписке и
  перепроверка раз в 60 с; `keyManager == nil` → перепроверки нет.
- **authz-клиент**: общий с `Readdir` предикат через `pathsVisibleByAuthz` (выделение из
  `filterEntriesByAuthz`, `grpc_server_fuse.go:954`); кэш `NewCachingAuthzClient`.
- **Перехватчики**: цепочка не меняется; тела не держат блокировок и allowlist'ов
  (`grpc_server_session.go:520-527`, `pkg/oidc/interceptor.go:212-236`) — долгоживущий стрим
  совместим.
- **Флаги и конфигурация**: `eventsFlags()`; стрим и `TrimMaxLen` мост берёт из
  `outboxConfFromContext(c).Outbox` (`cmd/meta_proxy.go:70-79`) — один источник с продюсером
  прокси; `Volume` — `format.Name` после `Load` (`:245-252`).
- **Метрики и логи**: prometheus client_golang (`pkg/meta/base.go:45`), логгер
  `utils.GetLogger` (`pkg/meta/utils.go:88`). Имена метрик:
  `juicefs_events_subscriptions`, `juicefs_events_subscriptions_total{result}`,
  `juicefs_events_subscriptions_closed_total{reason}`, `juicefs_events_stream_entries_total`,
  `juicefs_events_delivered_total`, `juicefs_events_filtered_total{reason}`,
  `juicefs_events_reader_errors_total`. Значения `reason` фильтрации: `other_volume`,
  `outside_subtree`, `authz`, `authz_error`, `empty_path`, `unknown_type`, `malformed`.
  Значения `result` подключений: `started`, `permission_denied`, `limit`, `cursor_expired`,
  `cursor_invalid`, `protocol_unsupported`. Значения `reason` закрытий: `client_closed`,
  `revoked`, `slow_consumer`, `superseded`, `unavailable`.
- **Договор о values чарта `drive-meta-proxy` (agio-cloud, компаньон B2)**:

  ```yaml
  events:
    bridge:
      enabled: false          # → --events-enabled; false = деплоймент рендерится байт-в-байт прежним
      maxSubscriptions: ""    # int или ""; пусто → флаг не рендерится, дефолт бинаря 600
  ```

  ```yaml
  {{- if .Values.events.bridge.enabled }}
  - --events-enabled
  {{- end }}
  {{- with .Values.events.bridge.maxSubscriptions }}
  - --events-max-subscriptions
  - {{ . | quote }}
  {{- end }}
  ```

  Условия договора: (1) оба значения в дефолте — рендер без отличий (конвенция f80b1317,
  chart 0.1.7); (2) стрим моста — `outbox.producer.stream`, отдельных ключей нет; если чарт
  рендерит `--outbox-stream` только при `outbox.producer.enabled`, компаньон обязан рендерить его
  и при `events.bridge.enabled`; (3) новых секретов, портов, RBAC и NetworkPolicy нет;
  (4) guard-fail не требуется.

- **Тестовая инфраструктура**: Redis-тесты — реальный Redis `127.0.0.1:6379`, DB 8–15
  (как `grpc_integration_test.go:42`), пропуск при `-short`; юниты без Redis — `memkv://`;
  паттерн gRPC-тестов — `NewMetaProxyServer(m, 100, passThroughFactory(m))`
  (`grpc_server_fuse_test.go:152`); goleak в go.mod не объявлен — не добавляем.

## Open Questions

Решены владельцем 30.11 при ревью propose:

1. Ошибка authz при фильтрации события → **пропуск со счётчиком** (как `Readdir`); D-15 подтверждён.
2. Медленный подписчик → **сервер не вводит паузу** перед переподключением (клиент делает backoff).
3. Half-open стримы (подвисший клиент держит слот лимита до TCP-таймаута) → **ограничение волны 1
   принято** (дефолт не оспорен; замещение при переподключении покрывает обычный случай); серверные
   KeepaliveParams/MaxConnectionAge — кандидат в отдельный change, если живьём понадобится.
4. Тест-клиент → **`tools/events-probe`** (скрытая подкоманда `juicefs` отвергнута владельцем:
   «засоряем клиент»).
5. Порядок архива → **F4 → F0 → F1** (F4 и F0 независимы, F1 зависит от F0).
6. Имя capability → **`domain-events-delivery` подтверждено** (отклонение от B0 §7.3 принято).

## Отклонения apply (30.11–01.12, зафиксированы при реализации F1a/F1b)

1. Метрика `juicefs_events_perm_recheck_errors_total` добавлена — Invariant B требует «лог и
   счётчик» при ошибке перепроверки поколений, а список Integration Points такого имени не
   содержал.
2. Сигнатура `pump` — `(int, bool, error)`: флаг `sent` нужен инварианту B «любой отправленный
   кадр сбрасывает таймер heartbeat» (иначе пустые батчи подавляли бы heartbeat).
3. Цикл подписки — метод `MetaProxyServer` (`serveEventsStream` в `events_bridge_server.go`),
   а не `EventsBridge`: перепроверка поколений требует `s.keyManager`; `classifyCursor`/`pump`/
   `checkLag` остались на мосте.
4. Замещение стрима — регистрация нового, затем swap в реестре сеанса и `close(prev.superseded)`:
   атомарная версия A.7 потребовала бы правки `registerSubscription` F1a; наблюдаемые
   инварианты I10/D-16 сохранены, окно двойной регистрации чуть шире.
5. Root-проверка сеанса на корне тома пропускается (конвенция `isAlwaysAllowed`, как в
   перехватчике и parent-check `Readdir`) — иначе сеанс без chroot зависел бы от наличия
   правила на "/" в authz-сервисе.
6. `old_path` синтетических событий принудительно очищается — enforce контракта proto и D-10
   (чужой путь не отправляется) при кривизне продюсера.
7. Путь Unavailable (preload упал) — без инкрементов счётчиков (значения нет ни в `result`,
   ни в причинах закрытия).
8. Ошибка извлечения userID при подписке → PermissionDenied `events: mount root not permitted`
   (fail-closed, зеркалит deny `Readdir`).
9. Реестр текущего стрима сеанса — `eventsStreamRegistry` (поле `eventStreams`): нужен для
   лимита «не считая стрим этого же сеанса» и замещения (I10/D-16); design хранилище не называл.
10. Регистрация подписок F1a — per-start объект `eventsReaderRun` (wait-канал + resolved/err
    под mu): закрыта гонка «второй подписчик успевал добавиться до конца preload с target=0»
    (получал весь backlog вместо хвоста) + зависший wait на 1-слотовом канале.

11. Живая верификация §6 (events-probe против реального прокси) показала цикл «reader error»
    ~каждые 5с при активной подписке на тихом стриме. Reader моста теперь классифицирует
    «тихое окно» blocking XREAD: `redis.Nil` ИЛИ net.Error с Timeout()==true — без
    reader_errors/WARNING (Debug), backoff сбрасывается; реальные ошибки (dial refused,
    reset) считаются как раньше. Обоснование: prOOrc-форк go-redis v9.18.1 семантически
    идентичен upstream v9.18.0 в read-timeout blocking-команд (cmdTimeout = Block+10s);
    точный механизм live-цикла на стенде не изолирован, поэтому классификация сделана
    защитной (таймаут-форма на blocking XREAD ≡ «нет данных в окне»), прецедент — релей
    outbox (redis_outbox.go:275-295, тикер-ретраи). Регрессия —
    TestEventsBridgeReaderQuietStreamNoErrors (фаза B инжектирует именно таймаут-форму —
    падает без фикса на любой машине).
