# Tasks — fix-events-bridge-reader-live-tail

Зависит от: add-meta-events-bridge (заархивирован); компаньон-чарт agio-cloud исполнен
(add-drive-meta-proxy-events-bridge, stage на agio-v1.4.4_20261201b_8195aab0).

## 1. Метрики моста в registry команды

- [x] 1.1 `EventsBridgeOptions.Registerer prometheus.Registerer` (док-комментарий: nil →
      `prometheus.DefaultRegisterer`, прод-путь — wrapRegister-registry из cmd).
      `newEventsMetrics(reg prometheus.Registerer)` регистрируется в переданный registerer
      (soft-register с `AlreadyRegisteredError` сохраняется). Файлы:
      `pkg/meta/events_bridge.go`, `pkg/meta/events_bridge_metrics.go`.
      Проверка: `go build ./...`.
- [x] 1.2 Вынести общий набор меток из `wrapRegister` (cmd/mount.go) в хелпер
      `metricsCommonLabels(c *cli.Context, mp, name string) prometheus.Labels`; `wrapRegister`
      использует его; новый хелпер без поведенческих изменений. Файлы: `cmd/mount.go`.
      Проверка: `go build ./... && go vet ./cmd/...`.
- [x] 1.3 `cmd/meta_proxy.go`: перед созданием моста собрать
      `prometheus.WrapRegistererWith(metricsCommonLabels(c, "meta-proxy", volume), registry)`
      из registry `wrapRegister` и передать в `EventsBridgeOptions.Registerer` (только при
      включённом мосту; при выключенном — без изменений). Комментарий о связи с
      add-redis-pool-metrics. Файл: `cmd/meta_proxy.go`.
      Проверка: локальный meta-proxy `--events-enabled --metrics 127.0.0.1:<port>` — в
      `/metrics` присутствуют `juicefs_events_subscriptions` и `juicefs_events_reader_idle_windows_total`
      с метками `mp="meta-proxy"`, `vol_name`.
- [x] 1.4 Тест `TestEventsBridgeMetricsExposeThroughRegisterer` (pkg/meta/events_bridge_test.go):
      мост с `Registerer = WrapRegistererWith(prometheus.Labels{"mp":"meta-proxy","vol_name":"v"}, prometheus.NewRegistry())`
      → `Gather()` содержит `juicefs_events_subscriptions` и `juicefs_events_reader_idle_windows_total`
      с указанными метками. Расширить `TestEventsBridgeMetrics`: idle-счётчик в матрице.
      Проверка: `go test ./pkg/meta/ -run 'TestEventsBridgeMetrics' -count=1`.

## 2. Чистая классификация отмены reader'а

- [x] 2.1 В `runReader` ветка не-тихой ошибки: перед Warn/счётчиком —
      `ctx.Err() != nil || errors.Is(err, context.Canceled)` → Debug «events bridge: reader
      stopped» и выход; без `reader_errors_total`, без WARNING. Файл:
      `pkg/meta/events_bridge_reader.go`.
      Проверка: `go vet ./pkg/meta/...`.
- [x] 2.2 Тест `TestEventsBridgeReaderCancelSilent` (pkg/meta/events_bridge_test.go): подписка с
      captured-логгером → тихий стрим ≥1 блок-окна → unsubscribe (отмена в `XREAD`) → нет
      WARNING «reader error», `reader_errors_total == 0`, `reader_idle_windows_total > 0`.
      Проверка: `go test ./pkg/meta/ -run 'TestEventsBridgeReaderCancelSilent' -count=1`.

## 3. Счётчик тихих окон

- [x] 3.1 `juicefs_events_reader_idle_windows_total` (Counter; Help — сигнал живости: здоровый
      reader тикает каждые ≤5с на тихом стриме); инкремент в тихой ветке `isQuietXRead`.
      Файлы: `pkg/meta/events_bridge_metrics.go`, `pkg/meta/events_bridge_reader.go`.
      Проверка: `go test ./pkg/meta/ -run 'TestEventsBridgeReaderQuietStreamNoErrors' -count=1`
      (существующая регрессия тихого окна зелёная).

## 4. Спека и валидация

- [x] 4.1 Дельта `specs/domain-events-delivery/spec.md`: MODIFIED «Bridge observability
      without secrets» (+ `juicefs_events_reader_idle_windows_total`; видимость в `/metrics`
      команды; отмена — не ошибка; сценарии Quiet cycles counted / Metrics visible on the
      command metrics endpoint / Cancellation is not an error; Verified-by на тесты 1.4/2.2).
      Заголовки существующих сценариев — дословно.
      Проверка: `openspec validate fix-events-bridge-reader-live-tail --strict`.

## 5. Верификация живьём (вне peak hours; результаты — сюда, честно)

- [x] 5.1 Гейты: `CGO_ENABLED=0 go build -tags "cfapionly,nosqlite,nogspt,nogateway,nowebdav" ./cmd`
      (машина владельца); vet (те же теги) `./pkg/meta/...`; scoped
      `go test -tags … ./pkg/meta/ -run 'TestEventsBridge|TestWatchEvents|TestOpenWatchEvents'
      -timeout 600s` (средовая пятёрка Windows+Docker-NAT документируется, не чинится);
      `openspec validate … --strict`; grep строк канала: нет FATAL/путей/токенов.
      Результат: исполнены при apply (коммит 9b75cb3e): build ./pkg/meta/... ./cmd/ =0
      (darwin, CGO_ENABLED=0-рецепт gosigar-блока задокументирован); tagged build =0; vet
      ./pkg/meta/... ./cmd/... чисто; meta named set ok 22.7s (оба новых теста также под
      -race ok); cmd named set с ldflags `protoregistry.conflictPolicy=ignore` 5/5 PASS;
      gofmt чисто; validate --strict valid; локальный смоук --metrics: все juicefs_events_*
      в /metrics с метками mp/vol_name. Windows-сборка линии с этим кодом исполнена
      позже (двух-serve бинарь 02aa0792 круга 11.1 потребителя — Windows-машина); средовая
      пятёрка TestEventsBridge* — документирована (примечание к гейтам 12.1
      add-cfapi-events-consumer).
- [x] 5.2 events-probe контроль: скрейп `/metrics` прокси содержит `juicefs_events_*` (после
      деплоя образа с фикс-ом; до деплоя — на локальном стенде по 1.3). ✅ 22:09 МСК — stage
      (см. «Пост-деплой» ниже) + локальный смоук.
- [x] 5.3 Полный круг по схеме 11.1 против stage: два `clouddrive serve` (продюсер без флага +
      потребитель `--events-subscription`) на
      `grpc://vector-stage.meta.drive.agio.services:443?tls=1&oidc-*`, chroot
      `companies/home-john-doe`, disposable подкаталог; 7 типов (FILE_CREATED/FILE_WRITTEN/
      FILE_DELETED/DIR_CREATED/DIR_DELETED/FILE_RENAMED/DIR_MOVED), resume рестартом
      потребителя; латентность «запись продюсера → применено потребителем» p50/p95
      (гейт p50 ≤2с / p95 ≤5с). Результат: ЗАКРЫТ — серверная половина исполнена 01.12 (mac,
      events-probe: 7/7 типов, p50=0.704с/max=0.851с — «Результаты 5.3» ниже); клиентский
      двух-serve круг исполнен 02.12 на Windows-машине владельца и закрыт как задача 11.1
      add-cfapi-events-consumer (после координатного фикса, образ 20261202b_02aa0792):
      delivered 0→137, applied=13+, ВСЕ 7 ТИПОВ применены, гейт p50≈313мс/max≈2182мс
      ВЫПОЛНЕН (метрика гейта — одиночная операция, прецедент 9b75cb3e), burst 30/30,
      resume рестартом потребителя. Полная запись — tasks.md 11.1
      add-cfapi-events-consumer («ЗАКРЫТИЕ 11.1 02.12»).
- [x] 5.4 Диагностическая фактура сеанса 01.12 вечер (F1–F9 design.md) подтверждена в этом
      tasks.md; stage-подкаталог убран, токены не залогированы, port-forward'ы остановлены.
      (Дополнено 01.12 ночь: пост-деплой факты + локальная живая регрессия + stage-OIDC
      блокер — см. ниже.)

## Definition of Done

- `go build ./...` зелёный; `go vet ./pkg/meta/... ./cmd/...` чисто.
- `go test ./pkg/meta/ -run 'TestEventsBridge|TestWatchEvents|TestOpenWatchEvents' -count=1`
  зелёный (средовые падения документируются по прецеденту архива моста).
- `openspec validate fix-events-bridge-reader-live-tail --strict` — без новых ошибок.
- grep новых лог-строк моста: нет `(?i)\bfatal\b`, путей, токенов.
- Живое доказательство 5.2/5.3 записано с фактами до/после.

### Результаты верификации (01.12 вечер, mac-сессия; вне peak hours)

**5.1 Гейты (mac; Windows-часть рецепта — машина владельца):**
- `go build ./pkg/meta/... ./cmd/` = 0; tagged `go build -tags
  "cfapionly,nosqlite,nogspt,nogateway,nowebdav" ./cmd/` = 0 (darwin, CGO; `CGO_ENABLED=0`
  ./cmd на darwin не собирается средово — gosigar v1.3.6 darwin-путь требует CGO;
  CGO_ENABLED=0-рецепт владельца на Windows зелёный, прецедент 12.1 add-cfapi-events-consumer).
- `go vet ./pkg/meta/... ./cmd/...` — чисто (попутно устранён ПРЕ-СУЩЕСТВЕННЫЙ брейк baseline
  a854276b6: задвоение `TestMountFlags_NoCompanyIDFlag` в cmd/mount_unix_test.go ломало
  `go vet ./cmd/...`/`go test ./cmd/` ещё до change'а; оставлена одна копия с provenance-комментарием).
- `go test ./pkg/meta/ -run 'TestEventsBridgeMetrics|…|TestEventsBridgeIdleNoRedisCommands'
  -count=1` = ok 22.7s (5/5, вкл. оба новых теста); два новых теста также под `-race` = ok.
  Полное семейство TestEventsBridge* не гонялось (средовая пятёрка Windows+Docker-NAT —
  прецедент архива моста; redis-тесты на этой машине 5–20× медленнее).
- `go test ./cmd/` с ldflags `protoregistry.conflictPolicy=ignore` (Makefile:41) — 5/5 PASS
  (TestMetricsCommonLabels, TestMountFlags_NoCompanyIDFlag, TestCloudDrive*); без ldflags —
  известный пре-существующий panic protoregistry (authz.proto, minio-форк).
- `openspec validate fix-events-bridge-reader-live-tail --strict` — valid.
- gofmt изменённых файлов — чисто; grep новых лог-строк моста — нет FATAL/путей/токенов.

**5.2 Видимость метрик:** локальный смоук `meta-proxy --events-enabled --metrics
127.0.0.1:19567` против redis://127.0.0.1:6379/15 — в `/metrics` присутствуют ВСЕ
`juicefs_events_*` (subscriptions, subscriptions_total/closed_total, stream_entries_total,
delivered_total, filtered_total, reader_errors_total, **reader_idle_windows_total**,
perm_recheck_errors_total) с метками `mp="meta-proxy"`, `vol_name`, `instance`,
`juicefs_version` — один в один со схемой `go_redis_pool_*` (D1). На stage семейства появятся
с первым деплоем образа, собранного из этого коммита (пуш/деплой — по слову владельца).

**5.3 Полный событийный круг против stage (events-probe, схема серверной стороны 11.1):**
- Двух-serve клиентский круг НЕ выполнялся здесь: команда `clouddrive` регистрируется только
  при `runtime.GOOS=="windows"` (cmd/main.go:99) — остаётся за Windows-машиной владельца
  (записано в 11.1 add-cfapi-events-consumer).
- Серверный круг 7/7 типов через реальный stage-прокси
  (vector-stage.meta.drive.agio.services:443, tls+OIDC, chroot companies/home-john-doe,
  продюсер — grpc://-маунт форка): DIR_CREATED, FILE_CREATED, FILE_WRITTEN, FILE_DELETED,
  FILE_RENAMED, DIR_MOVED, DIR_DELETED — все доставлены живой подпиской.
- Латентность write→кадр (python-таймстемпы, 6 одиночных записей): p50=0.704с, max=0.851с —
  внутри гейта p50≤2с/p95≤5с (замерен серверный сегмент; клиентские ~2с дебаунса выгрузки
  добавятся на стороне потребителя, см. 11.1).
- Прочие живые факты того же сеанса: burst 200 файлов = 817/817 событий без потерь; цикл
  EOF-рестартов 6×(100с+resume) — все записи при живой подписке доставлены (15/18; c1/* —
  до первой подписки, tail-семантика); стримы 15+ мин без EOF; reader непрерывно в `XREAD`
  (CLIENT LIST db3: ровно 1 `cmd=xread`; relay `meta-proxy-outbox` не тронут, lag=0);
  пре-существующая FINDING-атрибутизация 11.1 («reader моста не отдаёт живой хвост») на
  текущем образе не воспроизвелась — код моста байт-идентичен в обоих stage-образах
  (дифф 9cecb7557..a854276b6 пуст), «reader error» 15:48:42Z = cancel-артефакт
  `-timeout 600s` пробы (устраняется 2.1).

**5.4 Уборка:** stage-подкаталоги проб удалены через маунт (burst/cyc/diag-live*/circle2*/
probe-*.bin); диаг-под diag-xread удалён; port-forward'ы (redis, metrics) остановлены;
токены нигде не залогированы (файл /tmp/oidc-fresh2.json 0600, удалён при финальной уборке).

**Пост-деплой + локальная живая регрессия (01.12 ночь; 22:09 / 22:50–22:55 МСК, вне peak hours):**

- **Stage-деплой (5.2, stage-половина):** образ **agio-v1.4.4_20261201c_9b75cb3e** собран
  конвейером agio-cloud (173с, после Harbor-зеркал базовых образов e177ee7f) и задеплоен на
  vector-stage + hector-stage (роллауты complete, «Events bridge enabled» в логах обоих).
  Живой скрейп `/metrics` vector-stage (pf :9567): ВСЕ семейства `juicefs_events_*` впервые
  видны с метками `mp="meta-proxy"`, `vol_name`, `instance`, `juicefs_version=
  "1.5.0+2026-12-01.9b75cb3"` — наблюдаемость D-21 работает на stage (фикс 1.x).
- **Локальная живая регрессия (та же голова 9b75cb3e9, бинарь vcs.revision=9b75cb3e95…
  vcs.modified=false — код идентичен stage-образу):** локальный `meta-proxy
  --events-enabled --metrics 127.0.0.1:19567` (redis db12, пустой стрим):
  1) при старте в `/metrics` присутствуют все `juicefs_events_*` с метками
     mp/vol_name/instance/juicefs_version — ДО первой подписки (фикс 1.x живьём);
  2) probe-подписка 45с на тихий стрим: `subscriptions=1`,
     `subscriptions_total{result="started"}=1`; `reader_idle_windows_total`
     0 → **6 к t+26с** → **9 после disconnect** — тик ≥1/5с, liveness-сигнал живой
     (фикс 3.x);
  3) cancel пробы по таймауту (клиент: «stream closed: DeadlineExceeded … RST CANCEL»):
     `reader_errors_total == 0` (НЕ вырос — фикс 2.x), 
     `subscriptions_closed_total{reason="client_closed"} = 1`, `subscriptions → 0`;
     в логе прокси НЕТ «reader error» (единственные WARNING — AOF-ремарка redis и ожидаемый
     отказ первой попытки с `-new-session` на неотформатированной db12).
- **Stage-остаток сегмента «disconnect в логах stage»:** заблокирован регрессией stage-OIDC
  вечера 01.12 (инфра-изменение платформенной стороны, НЕ мост и НЕ этот change):
  1) хост **farm-stage.agio.services** целиком 404 (включая `/graphql`) — маршрут ingress
     снят/переименован; канонический issuer stage-hydra = `platform-stage.agio.services/
     .ory/hydra/public` (values stage + args обоих прокси), discovery 200;
  2) hydra-клиент `31e6138b-…` на platform-stage отвергает ВСЕ redirect-варианты
     `http://localhost:9084/*` (и `127.0.0.1:9777/callback`) — «redirect_uri does not match
     any of the Client's pre-registered redirect urls»; утром 01.12 тот же клиент+redirect
     через farm-хост работал (silent-flow 13:05) — регистрация клиента изменена вечером;
  3) клиентский config.toml.stage (issuer farm-stage) устарел — stage-логин установленного
     клиента с redirect localhost:9084 сейчас, вероятно, сломан тоже (platform-side);
  4) источник свежего токена для stage-probe недоступен → поведение, которое нужно было
     показать на stage, доказано на локальном стенде на байте-идентичном коде + юнит-тесты
     (TestEventsBridgeReaderCancelSilent, TestEventsBridgeMetricsExposeThroughRegisterer).
- **Грабля сессии (для памяти):** лежавший в /tmp бинарь `juicefs-full` оказался сборкой
  a854276b6+dirty (ДО коммита фикса) — `juicefs_events_*` в его /metrics отсутствовали;
  проверять сборку через `go version -m | grep vcs.revision`, пересборка с ldflags
  `-X google.golang.org/protobuf/reflect/protoregistry.conflictPolicy=ignore` (Makefile:41).
