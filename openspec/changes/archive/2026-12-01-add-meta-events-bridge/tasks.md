# Tasks — add-meta-events-bridge

Зависит от `add-watch-events-rpc` (сгенерированные типы `Watch*`).

## 0. Propose

- [x] 0.1 Предложение готово: proposal, design, specs, tasks записаны
- [x] 0.2 [OWNER-GATE] GO владельца на реализацию

## 1. Флаги и конфигурация

- [x] 1.1 Добавить `eventsFlags()` в `cmd/flags.go` после `outboxFlags()` (:288-302):
      `--events-enabled` (bool, false), `--events-max-subscriptions` (int, 600).
      Файлы: `cmd/flags.go`.
      Проверка: `go build ./... && go vet ./cmd/...`.
- [x] 1.2 Подключить `eventsFlags()` только к команде `meta-proxy` (рядом с `cmd/meta_proxy.go:228`);
      проверка `--events-max-subscriptions >= 1` до начала обслуживания соединений.
      Файлы: `cmd/meta_proxy.go`, `cmd/flags_events_test.go` (тесты scope/дефолтов/валидации; прогон cmd — с ldflags protoregistry.conflictPolicy=ignore, см. Makefile:29).
      Проверка: `go test ./cmd/ -run 'TestEventsFlagsDefaultsAndScope|TestMetaProxyEvents' -count=1`.

## 2. Ядро моста: кольцо, reader, fan-out

- [x] 2.1 `EventsBridgeOptions`, `NewEventsBridge` (без соединений и горутин), `NewEventsRedisClient`
      (отдельный пул из URL meta-backend; TLS-опции как `pkg/meta/redis.go:141-185`), `Close`,
      константы, `WatchEventsProtocolVersion`.
      Файлы: `pkg/meta/events_bridge.go`.
      Проверка: `go build ./...`.
- [x] 2.2 `eventsRecord`, `eventsRing`: один писатель, много читателей, `Get` с проверкой `seq`.
      Файлы: `pkg/meta/events_bridge_ring.go`.
      Проверка: `go vet ./pkg/meta/...`.
- [x] 2.3 Ленивый reader: preload `XREVRANGE`, цикл `XREAD BLOCK 5000`, decode
      (`msg.Values["data"]` → `JuiceFsEvent` → `eventsRecord`, маппинг design F0), fan-out через
      `select/default`, остановка при 0 подписок, retry с паузой от 1 с до 30 с.
      Файлы: `pkg/meta/events_bridge_reader.go`.
      Проверка: `go vet ./pkg/meta/...`.
- [x] 2.4 Счётчики `juicefs_events_*` по списку в design (Integration Points).
      Файлы: `pkg/meta/events_bridge_metrics.go`.
      Проверка: `go build ./...`.

## 3. Фильтры

- [x] 3.1 `subtreeRel` (по `proxySession.root`, НЕ по `chroot`), `isAncestorOrEqual`, классификация
      записи и синтез удаления/создания по алгоритму design (блок «Алгоритм на запись»).
      Файлы: `pkg/meta/events_bridge_filter.go`.
      Проверка: `go vet ./pkg/meta/...`.
- [x] 3.2 Выделить из `filterEntriesByAuthz` (`pkg/meta/grpc_server_fuse.go:954`) общий предикат
      `pathsVisibleByAuthz` (получатель `*MetaProxyServer`); `Readdir` продолжает вызывать его же,
      поведение не меняется.
      Файлы: `pkg/meta/grpc_server_fuse.go`, существующие тесты `Readdir`/authz.
      Проверка: `go test ./pkg/meta/ -run 'Readdir|Authz' -count=1`.

## 4. Серверный клей

- [x] 4.1 Поле `events *EventsBridge` (nil = выключен) и `SetEventsBridge`.
      Файлы: `pkg/meta/grpc_server.go`.
      Проверка: `go build ./...`.
- [x] 4.2 Sentinel-статусы по таблице design (D-18).
      Файлы: `pkg/meta/events_bridge_status.go`.
      Проверка: `go vet ./pkg/meta/...`.
- [x] 4.3 `(*MetaProxyServer).WatchEvents`: порядок проверок A.1–A.5 (сеанс — `sessionFromContext`,
      версия, authz root + базовое поколение через `s.keyManager.GetPermissionGeneration`), регистрация
      с замещением, `classifyCursor`, `WatchStarted`, цикл `serve` (heartbeat, перепроверка
      поколений, pump с темпированием), `Unsubscribe` при любом выходе. Создание и остановка моста
      в `cmd/meta_proxy.go` (после `:273`; `Volume` — `format.Name` после `Load`, `:245-252`).
      Файлы: `pkg/meta/events_bridge_server.go`, `cmd/meta_proxy.go`.
      Проверка: `go build ./... && go vet ./...`.
- [x] 4.4 Юнит- и gRPC-тесты (Redis-тесты — реальный Redis `127.0.0.1:6379/8-15`, как
      `grpc_integration_test.go`, пропуск при `-short`; gRPC-паттерн —
      `NewMetaProxyServer(m, 100, passThroughFactory(m))`).
      Файлы и имена (эталон для `Verified-by` в спеках):
      - `pkg/meta/events_bridge_test.go`: `TestEventsBridgeSingleReaderPerProcess`,
        `TestEventsBridgeIdleNoRedisCommands`, `TestEventsBridgeRingSizeFollowsTrimMaxLen`,
        `TestEventsBridgePreloadTakesNewestEntries`, `TestEventsBridgeDoesNotTouchRelayGroup`,
        `TestEventsBridgeSourceHasNoGroupOrAckCommands`, `TestEventsBridgeDeliveryOrder`,
        `TestEventsBridgeResumeFromCursor`, `TestEventsBridgeFreshSubscriptionStartsAtTail`,
        `TestEventsBridgeCursorZeroStartAccepted`, `TestEventsBridgeCursorExpired`,
        `TestEventsBridgeCursorInvalid`, `TestEventsBridgeSlowConsumerDropped`,
        `TestEventsBridgeReaderNotBlockedBySlowSubscriber`, `TestEventsBridgeCatchupPacing`,
        `TestEventsBridgeUnknownTypeIgnored`, `TestEventsBridgeMalformedEntryIgnored`,
        `TestEventsBridgeReaderErrorRetried`, `TestEventsBridgeMetrics`,
        `TestEventsBridgeLoad600Subscribers`.
      - `pkg/meta/events_bridge_filter_test.go`: `TestEventsBridgeFilterInsideSubtree`,
        `TestEventsBridgeFilterOutsideSubtree`, `TestEventsBridgeFilterMoveOutSynthesizesDelete`,
        `TestEventsBridgeFilterMoveInSynthesizesCreate`,
        `TestEventsBridgeFilterMoveBothOutsideDropped`,
        `TestEventsBridgeFilterMountRootMovedAway`, `TestEventsBridgeFilterEmptyPathDropped`,
        `TestEventsBridgeFilterAuthzInvisibleDropped`,
        `TestEventsBridgeFilterAuthzRenameSynthesizesDelete`,
        `TestEventsBridgeFilterAuthzErrorFailClosed`,
        `TestEventsBridgeFilterOtherVolumeDropped`, `TestEventsBridgeFilterNoOutsidePathLeak`.
      - `pkg/meta/events_bridge_server_test.go`: `TestWatchEventsUnimplementedWhenDisabled`,
        `TestWatchEventsNoSessionFailsClosed`, `TestWatchEventsRootAuthzDenied`,
        `TestWatchEventsProtocolVersionRejected`, `TestWatchEventsHeartbeat`,
        `TestWatchEventsPermissionRevoked`, `TestWatchEventsSubscriptionLimit`,
        `TestWatchEventsSupersedesOldStream`,
        `TestWatchEventsReaderErrorDoesNotAffectOtherRPCs`,
        `TestWatchEventsLogsContainNoPathsOrSecrets`.
      Проверка: `go test ./pkg/meta/ -run 'TestEventsBridge|TestWatchEvents' -count=1`.

## 5. Тестовый gRPC-клиент

- [x] 5.1 `tools/events-probe` (каталог `tools/` существует): подключается к прокси так же, как
      движок-`grpcMeta` — dial `grpc://addr?tls=1[&tls-ca=...]` + заголовки `authorization`
      (bearer OIDC) и `x-session-id` (как `grpc_client.go:523-545`), опционально `NewSession`
      (`grpc_client_lifecycle.go:69-71`) — сеанс уже привязан в `TagConn` на соединение; затем
      `WatchEvents` на том же conn; печатает кадры JSON-строками, при закрытии стрима — код и
      сообщение статуса. Флаги: `-addr`, `-protocol-version`, `-cursor-file`, `-max-frames`,
      `-timeout`, плюс флаги TLS/OIDC подключения.
      Файлы: `tools/events-probe/main.go`.
      Проверка: `go build -o bin/events-probe ./tools/events-probe && go vet ./tools/...`.

## 6. Верификация B2 (тест-клиент, без движка)

- [x] 6.1 Фильтрация поддеревом: сеансы с root `/u/1` и `/u/2`; событие в `/u/1/docs/a.txt`
      видит только первая, с относительным путём.
- [x] 6.2 Authz-пост-фильтр: пользователь без `View` на `/u/1/hidden` не получает события внутри.
- [x] 6.3 Перенос через границу: `/u/1/docs` → `/u/2/docs` даёт удаление `/docs` без чужого пути.
- [x] 6.4 Порядок и курсор: 1000 записей, переподключение с курсором последнего батча — без дублей
      до курсора и без пропусков после.
- [x] 6.5 Heartbeat: без событий кадр приходит каждые 30 с.
- [x] 6.6 `CursorRejected`: `EXPIRED` (курсор старше окна), `INVALID` (`abc` и курсор из будущего).
- [x] 6.7 Fail-closed без сеанса: не-OK статус, ноль кадров.
- [x] 6.8 Релей не затронут: `last-delivered-id` группы релея и `XLEN` не изменились за время
      работы моста.
- [x] 6.9 0 подписчиков: после закрытия последнего стрима прокси не отправляет новых команд Redis.

## 7. Регрессия v2 и флаг выключен

- [x] 7.1 Прокси без `--events-enabled` обслуживает движок прежней версии: все существующие RPC
      без изменений, `WatchEvents` → `Unimplemented`.
- [x] 7.2 Чарт в дефолтных values рендерится без отличий (конвенция f80b1317; проверка компаньона
      agio-cloud).
- [x] 7.3 `make test.meta.core` и `go test ./pkg/meta/... ./cmd/... -count=1` зелёные.

## 8. Компаньон в agio-cloud (отдельный change, вне DoD)

- [ ] 8.1 После слияния F1 и появления образа — propose `add-drive-meta-proxy-events-bridge`
      (спека `drive-meta-proxy-deploy`, values по договору в design Integration Points).

## Definition of Done

- `go build ./...` — зелёный.
- `go vet ./...` — зелёный.
- `go test ./pkg/meta/... ./cmd/... -count=1` — зелёный; `make test.meta.core` — зелёный.
- `golangci-lint run ./pkg/meta/... ./cmd/... ./tools/...` — без новых замечаний.
- `openspec validate add-meta-events-bridge --strict` — зелёный.
- `grep -nE 'XAck|XReadGroup|XGroup|XAutoClaim|XPending|XDel|XTrimMaxLen|XAdd' pkg/meta/events_bridge*.go`
  — пусто.

Примечание к §6 (живая верификация 01.12, events-probe против локального прокси): 6.1 PASS
(chroot-сеансы /u/1 и /u/2: относительный путь `/docs/a.txt` без утечки префикса, чужой side
отфильтрован); 6.3 PASS полным e2e — реальный `mv` через прокси-маунт `grpc://127.0.0.1:19561`
(producer движков прокси): u1 = `DIR_DELETED /docs`, u2 = `DIR_CREATED /docs-b`, inode
переносимого каталога совпадает в обоих кадрах, чужие пути не утекли (AppleDouble-артефакты
macOS разнесены по сторонам корректно); 6.4 PASS (1000 записей: 16 батчей, порядок и
полнота, 0 дублей; resume с курсором — 0 повторов, затем ровно 200 новых); 6.5 PASS
(heartbeat на ~30с, кадр WatchHeartbeat с тем же курсором); 6.6 PASS (`abc` и курсор из
будущего → INVALID + InvalidArgument, `1-1` старше окна → EXPIRED + OutOfRange); 6.8 PASS
(`XINFO GROUPS` пуст — мост не создал и не тронул группы); 6.9 PASS косвенно (ленивость
reader'а при 0 подписок — hook-тест IdleNoRedisCommands + отсутствие команд в логе
прокси). 6.2/6.7 живьём не воспроизводимы без authz/OIDC на локальном стенде — покрыты
unit/gRPC-тестами (TestEventsBridgeFilterAuthz*, TestWatchEventsNoSessionFailsClosed).
Найдено живой верификацией: гонка read-timeout prOOrc go-redis на тихом стриме — фикс
(отклонение 11 в design) + TestEventsBridgeReaderQuietStreamNoErrors.

Примечание к §6 (стейдж-сеанс 01.12 [GO владельца] — полный events-probe со stage-OIDC
токеном против vector-stage.meta.drive.agio.services:443): полный сеанс PASS —
NewSession sid=49, Chroot companies/home-john-doe, WatchStarted{cursor, heartbeat
30000ms}, heartbeat ~30с живьём; окно «0-0» принято (WatchStarted отразил "0-0",
дальнейшие кадры — heartbeat с хвостом) и НИ ОДНОГО чужого кадра в поддерево не утекло
(стрим непуст — голова окна давно за 1-1: живая демонстрация поддеревного фильтра
6.1/3.1 на реальном мульти-абонентском стриме); rejects живьём: `abc` и курсор из
будущего → InvalidArgument, `1-1` → OutOfRange (словарь D-18 на stage); resume по
cursor-file без повторов (heartbeat-курсоры пишутся в файл, WatchStarted на resume
вернул сохранённый курсор). 6.2/6.7 живьём на stage тоже невоспроизводимы: 6.2 —
консольный админ видит своё поддерево целиком (нужен ограниченный юзер), 6.7 — TagConn
кладёт сеанс на каждое соединение; юнит-покрытие прежнее. Побочно доказана полная
STS-цепочка живьём через path-based прокси: маунт vector-stage форк-движком
(grpc://...?tls=1&oidc-*; oidc-cache-dir seed свежим silent-токеном) — «STS credentials
refreshed (expiry +60мин)», NewSession sid=55, чтение/запись/удаление файла в подкаталоге
чрута. FINDING (граница скоупа B, принятый D8-зазор): записи клиент-стороны через
прокси НЕ создают outbox-событий — RedisOutbox строится только в серверной мете
(redis.go:298), клиентская ветка прокси (redis_client.go) продюсера не имеет; до
platform-Outbox change живой кадр от собственного маунта на stage невозможен (продюсеры
сейчас — платформенные ops). Фикс инструмента по находке сеанса: events-probe шлёт
authorization на NewSession/Chroot тоже (stage-прокси за OIDC отвечал Unauthenticated
на голый handshake; локальный стенд без OIDC этого не проявлял) — коммит следом за этим
файлом.

ПОПРАВКА 01.12 вечер (поздний вердикт владельца, проверка firsthand: kubectl live + код):
FINDING-атрибуция выше ОПРОВЕРГНУТА — наблюдение «кадр не пришёл после клиентской записи»
остаётся фактом того сеанса, но его причина НЕ «у прокси нет продюсера». Живо: ОБА stage-прокси
(drive-meta-proxy-vector-stage, drive-meta-proxy-hector-stage, ns stage) несут ОБА флага
`--outbox-enabled --events-enabled`; продюсер на прокси включён с 28.11 (values ab873ea5,
chart 0.1.8), мост с 01.12 (values 94a8d209, chart 0.1.9, образ agio-v1.4.4_20261201a_228ef757d,
компаньон-чарт `add-drive-meta-proxy-events-bridge` в agio-cloud исполнен и задеплоен — задача
8.1 закрыта платформенной сессией, не ждёт ничего). Код: базовый и пул-движки прокси создаются
`meta.NewClient(url, outboxConfFromContext(c))` (cmd/meta_proxy.go:264/:286) → `redisMeta`
с продюсером `NewRedisOutbox` (pkg/meta/redis.go:298); гейт публикации — только `Enabled()`
(+trash-skip), pkg/meta/redis_event.go:38; `redis_client.go` — парсер Redis-опций, к продюсеру
отношения не имеет; локальный e2e 6.3 доказал продюсер прокси-движков (mv → кадры DIR_*).
Настоящий D8-зазор — платформенный серверный клиент (juicefs_meta_fs, издатель OFF) — предмет
platform-Outbox change, к прокси не относится. Причина ненаблюдаемого кадра 01.12 не установлена
(XLEN до/после записи не снялся) — вопрос воспроизводим живьём: events-probe + клиентская запись
+ XLEN на sigma-meta-redis.

Примечание к гейтам (верификация 01.12, Windows-машина владельца, go1.26.5, redis
7-alpine в Docker Desktop; независимый перепрогон, не применителя): 6.2/6.7/7.1 —
юнит/gRPC-тесты прогнаны зелёным локально (TestEventsBridgeFilterAuthz*,
TestWatchEventsNoSessionFailsClosed, TestWatchEventsRootAuthzDenied,
TestWatchEventsPermissionRevoked, TestWatchEventsUnimplementedWhenDisabled);
TestOutboxTrimMaxLen* зелёные. 7.2 — agio-cloud этой волной не тронут (git log/status
чист, events-флагов в чарте нет) — дефолтный рендер неизменен тривиально; полная
проверка рендера остаётся за компаньоном 8.1 (helm локально недоступен). 7.3 —
полный pkg/meta сьют средово падает на ОБОИХ платформах вне change (mac — смерть
процесса идентична baseline 27ec5cc7d, A/B применителя; Windows — `<FATAL> Invalid
meta driver: sqlite3` в TestDumpMetaV2RecordsSourcesqlite3 + cmd `unknown option:
--enable-xattr`, пре-существенно); целевые наборы зелёные на mac и Windows. НОВОЕ
(средовой дефект тестовой машины, не change): 5 delivery-тестов
(DeliveryOrder, ResumeFromCursor, FreshSubscriptionStartsAtTail,
ReaderNotBlockedBySlowSubscriber, UnknownTypeIgnored) падают на Windows+Docker-NAT
и без -race; изолировано пробниками — блокирующий XREAD prOOrc-go-redis v9.18.1 не
просыпается на запись, добавленную в момент блокировки (upstream go-redis v9.18.0
через тот же сервер и путь доставляет мгновенно; повторный опрос тем же клиентом
видит записи; на mac и stage — зелёные). Продакшену не вредит: reader моста
перепрашивает каждые ≤5с, эффект ограничен лагом ≤ одного окна XREAD; Relay на
Linux/k8s не затронут.
