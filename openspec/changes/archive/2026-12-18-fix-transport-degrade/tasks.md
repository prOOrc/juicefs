# Tasks: fix-transport-degrade

Базовая линия (Windows, чистое дерево 86c1b2ba, теги движка
`cfapionly,nosqlite,nogspt,nogateway,nowebdav`): `go vet -tags
cfapionly,nosqlite,nogspt,nogateway ./pkg/object/` чист. С тегом `nowebdav`
тестовый пакет `pkg/object` не собирается — pre-existing
(`object_storage_test.go:976`, `undefined newWebDAV`), вне этого change. Поэтому
тесты пакета запускаются **без** `nowebdav`; production-код проверяется сборкой
с полным набором тегов (4.6).

## 1. Lifetime wrapper: close exactly once

- [x] 1.1 `pkg/object/restful.go`: в `expire()` убрать
      `SetDeadline(time.Now().Add(5 * time.Second))` (сейчас :185), оставить
      единственный `Close()` под `sync.Once` (design.md D4).
      Verify: `go build ./...` (на хосте — эквивалент из 4.2)
- [x] 1.2 `pkg/object/restful_test.go`: фейк `closeCountingConn` (счётчик
      `Close` поверх `net.Conn`) на `net.Pipe()` и тесты:
      `TestLifetimeConnTransparentBeforeDeadline` — срок не истёк, запись и
      чтение проходят в исходном виде, `Close` не вызван;
      `TestLifetimeConnReadAfterDeadlineClosesConn` — срок в прошлом, `Read`
      возвращает ошибку, `Close` ровно один раз;
      `TestLifetimeConnWriteAfterDeadlineClosesConn` — то же для `Write`;
      `TestLifetimeConnClosesUnderlyingConnExactlyOnce` — 64 горутины (32
      читателя + 32 писателя) по 100 вызовов `Read` и `Write` после срока,
      `Close` ровно один раз.
      Verify: `go test -tags cfapionly,nosqlite,nogspt,nogateway -run 'TestLifetimeConn' -count=1 -v ./pkg/object/`

## 2. Dialer and dial function: keep-alive 15 s, single wrapped exit

- [x] 2.1 `pkg/object/restful.go`: константа `tcpKeepAlive = 15 * time.Second`
      и `newDialer()` (`Timeout` 10 с, `KeepAlive` 15 с) вместо 30 секунд и
      локальной переменной в `init()` (сейчас :195) (design.md D6).
      Verify: `go build ./...` (на хосте — эквивалент из 4.2)
- [x] 2.2 `pkg/object/restful.go`: `connMaxLifetime` → экспортируемая
      `ConnMaxLifetime` с doc-комментарием; замыкание `DialContext` (сейчас
      :205-227) → именованная `dialContext(ctx, network, address)` с единственной
      точкой выхода под обёрткой `lifetimeConn` для обеих веток — IP-литерал и
      имя хоста (`resolver.Fetch` → `dialParallel`); ошибка диала возвращается до
      обёртки (design.md D5, D8, Target Code).
      Verify: `go build ./...` (на хосте — эквивалент из 4.2) &&
      `go vet -tags cfapionly,nosqlite,nogspt,nogateway ./pkg/object/`
- [x] 2.3 `pkg/object/restful.go`: комментарии :152-158, :161-163, :190-194
      переписать по факту: повтор делает слой данных (`RetryMaxAttempts = 1`,
      pkg/object/s3.go:593; `MaxRetries` в pkg/chunk), keep-alive в Go включён по
      умолчанию и здесь только фиксируется значением 15 с, носитель
      исправления — ротация соединений. Удалить «SDK retries», «never detected»,
      «~60-90s».
      Verify: `grep -n -E 'SDK retries|60-90s|never detected' pkg/object/restful.go` — без вывода
- [x] 2.4 `pkg/object/restful_test.go`:
      `TestNewDialerEnablesTCPKeepAlive` — `newDialer().KeepAlive == 15*time.Second`,
      `.Timeout == 10*time.Second`;
      `TestDialContextWrapsEveryConnWithLifetime` — таблица `127.0.0.1:<port>` /
      `localhost:<port>` со слушателем `startTCPListener` (restful_test.go:28):
      результат — `*lifetimeConn`, оставшийся срок в `(0, ConnMaxLifetime]`;
      `TestDialContextDialErrorPassesThrough` — таблица `127.0.0.1` (без порта) /
      `127.0.0.1:0`: ошибка, соединение `nil`.
      Verify: `go test -tags cfapionly,nosqlite,nogspt,nogateway -run 'TestNewDialerEnablesTCPKeepAlive|TestDialContext' -count=1 -v ./pkg/object/`
- [x] 2.5 `pkg/object/restful_test.go`:
      `TestClientRequestSurvivesExpiredIdleConn` — `httptest.Server` (HTTP) и
      собственный `http.Transport` без `Proxy`; его `DialContext` оборачивает
      соединение от `newDialer()` в `lifetimeConn` со сроком 2 с и считает
      установки. Таблица методов GET / HEAD / DELETE: первый запрос — 200 (тело
      прочитано и закрыто), пауза 2.5 с, второй запрос — 200, установок ровно 2.
      Verify: `go test -tags cfapionly,nosqlite,nogspt,nogateway -run 'TestClientRequestSurvivesExpiredIdleConn' -count=1 -v ./pkg/object/`

## 3. Lifetime covers data request budget (invariant tests)

- [x] 3.1 `pkg/chunk/cached_store_test.go`:
      `TestRequestTimeoutsFitObjectConnMaxLifetime` — конфиг от `defaultConf`
      теста с обнулёнными `GetTimeout`/`PutTimeout` (подставятся дефолты 60 с,
      pkg/chunk/cached_store.go:1014-1019) через
      `NewCachedStore(...).(*cachedStore)`; утверждения
      `object.ConnMaxLifetime >= 4*conf.PutTimeout` и
      `object.ConnMaxLifetime >= 4*conf.GetTimeout`.
      Verify: `go test -run 'TestRequestTimeoutsFitObjectConnMaxLifetime' -count=1 -v ./pkg/chunk/`
- [x] 3.2 `cmd/object_test.go`:
      `TestDefaultChunkConfFitsObjectConnMaxLifetime` — те же утверждения для
      `getDefaultChunkConf(&meta.Format{BlockSize: 4096})` (cmd/object.go:485-501).
      Verify: `go test -run 'TestDefaultChunkConfFitsObjectConnMaxLifetime' -count=1 -v ./cmd/`

## 4. Verification

- [x] 4.1 gofmt по изменённым файлам пусто; `gofmt -l pkg/object pkg/chunk cmd`
      выдаёт 2 pre-existing файла на чистом HEAD
      (`pkg/object/file_unix_test.go`, `cmd/clouddrive_rm_test.go` — устаревшая
      `// +build`). Рабочая копия хоста выгружена с CRLF, поэтому эквивалент
      проверки форматирования — сравнение `gofmt <файл>` с файлом после
      отбрасывания `\r`.
- [x] 4.2 `go build ./pkg/object/... ./pkg/chunk/... ./cmd/...` с CGO_ENABLED=0
      и тегами движка — зелёный; строгий `go build ./...` падает pre-existing
      (go-fuse Attr, cgofuse fuse_common.h) идентично чистому HEAD.
- [x] 4.3 `go vet -tags cfapionly,nosqlite,nogspt,nogateway ./pkg/object/...`,
      `go vet ./pkg/chunk/...`,
      `CGO_ENABLED=0 go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./cmd/...`
      — чистые; `go vet ./cmd/...` с CGO падает pre-existing (cgofuse
      fuse_common.h).
- [x] 4.4 новые тесты зелёные; полный
      `go test -tags cfapionly,nosqlite,nogspt,nogateway -count=1 ./pkg/object/...`
      — 7 pre-existing падений, идентичных чистому HEAD: `TestSQLite`,
      `TestListPrefixBoundary/sqlite3`, `TestSQLitePutOverwrite` (тег nosqlite),
      `TestDisk2`, `TestListAllWithDelimiterDeepStart/NoTrailingSlashRoot`,
      `TestDirStorage/filestore_file`,
      `TestParseSftpEndpoint/relative_path_starts_with_colon` (Windows-пути).
- [x] 4.5 make/gluster недоступны на хосте (make нет в PATH; `-tags gluster` не
      собирается — gogfapi/pkg-config, идентично чистому HEAD); достижимый
      эквивалент
      `go test -tags cfapionly,nosqlite,nogspt,nogateway -count=1 ./pkg/object/... ./pkg/chunk/...`
      — множества падений совпадают с чистым HEAD (object: те же 7; chunk:
      `TestCacheManager`, `TestDiskCacheState`; pkg/vfs не собирается на обоих —
      owner_override_test.go).
- [x] 4.6 Сборка движка полным набором тегов:
      `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -o juicefs-engine.exe .`
      — бинарник собран (таргета `cfapionly` в Makefile нет).
- [ ] 4.7 `golangci-lint run ./pkg/object/... ./pkg/chunk/...` — только если
      доступен в PATH (на машине оркестратора его нет). Обязательная замена —
      пункты 4.1 и 4.3.
- [ ] 4.8 Стенд (основная сессия): движок с фиксом на стенде VK S3/HB, не
      меньше 30 минут непрерывной выгрузки файлов и гидратации; скорость на 1-й,
      6-й и 12-й минуте. Критерий: скорость 6-й и 12-й минуты не ниже 50 %
      скорости 1-й (порог — предложение архитектора, подтверждает владелец).
      Замеры зафиксировать в отчёте.

## Definition of Done

- `go build ./pkg/object/... ./pkg/chunk/... ./cmd/...` с CGO_ENABLED=0 и тегами
  движка — зелёный; строгий `go build ./...` падает pre-existing (go-fuse Attr,
  cgofuse fuse_common.h) идентично чистому HEAD (см. 4.2).
- gofmt по изменённым файлам пусто; `gofmt -l pkg/object pkg/chunk cmd` выдаёт
  2 pre-existing файла на чистом HEAD (см. 4.1).
- `go vet -tags cfapionly,nosqlite,nogspt,nogateway ./pkg/object/...` и
  `go vet ./pkg/chunk/...` — чистые;
  `CGO_ENABLED=0 go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./cmd/...`
  — чистый. Тег `nowebdav` в vet `pkg/object` не подставляется: с ним тестовый
  пакет не собирается (pre-existing, `object_storage_test.go:976`).
  `go vet ./cmd/...` с CGO падает pre-existing (cgofuse).
- Новые тесты зелёные; полный
  `go test -tags cfapionly,nosqlite,nogspt,nogateway -count=1 ./pkg/object/...`
  — 7 pre-existing падений, идентичных чистому HEAD (список — 4.4).
- `go test -run 'TestRequestTimeoutsFitObjectConnMaxLifetime' -count=1 ./pkg/chunk/`
  зелёный; `go test -run 'TestDefaultChunkConfFitsObjectConnMaxLifetime'
  -count=1 ./cmd/` зелёный с CGO_ENABLED=0 и тегами движка (без тегов сборка
  cmd на хосте не проходит — pre-existing, см. 4.2/4.3).
- `make test.pkg` — зелёный либо не хуже базы; на хосте make/gluster
  недоступны, эквивалент из 4.5 — множества падений совпадают с чистым HEAD.
- golangci-lint по `.golangci.yml` — если доступен; замечаний по изменённым
  файлам нет (на хосте недоступен — 4.7).
- Регрессионное свойство: на дереве 86c1b2ba до правок новые тесты не
  компилируются (нет `newDialer`, `dialContext`, `ConnMaxLifetime`), а
  `TestDialContextWrapsEveryConnWithLifetime` после выноса `dialContext` без
  обёртки IP-литеральной ветки падает; после групп 1–2 все проходят.
- `go test -race` для `TestLifetimeConnClosesUnderlyingConnExactlyOnce` — если
  toolchain с CGO доступен; иначе непрогоняемость фиксируется в отчёте.
- `openspec validate fix-transport-degrade --strict` проходит (запускает
  оркестратор).

## Workflow follow-up

- Пункт 4.8 и архивация — после review: `openspec archive fix-transport-degrade --yes`.
- Follow-up вне change: предупреждение в `chunk.Config.SelfCheck` при
  `GetTimeout`/`PutTimeout` ≥ `object.ConnMaxLifetime`; решение по `juicefs sync`
  для объектов дольше 5 минут в одиночном копировании; Debug-маркер истечения
  соединения; сборка тестов `pkg/object` под тегом `nowebdav`.
