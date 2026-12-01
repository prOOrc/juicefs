# Tasks — add-watch-events-rpc

## 0. Propose

- [x] 0.1 Предложение готово: proposal, design, specs, tasks записаны
- [x] 0.2 [OWNER-GATE] GO владельца на реализацию

## 1. Proto и генерация

- [x] 1.1 Добавить в `pkg/meta/pb/meta.proto` rpc `WatchEvents` (после `meta.proto:127`) и сообщения
      с enum (в конец файла) по design-блоку «Proto-фрагмент».
      Файлы: `pkg/meta/pb/meta.proto`.
      Проверка: `git diff pkg/meta/pb/meta.proto` содержит только добавленные строки.
- [x] 1.2 Сгенерировать `pkg/meta/pb/meta.pb.go` и `pkg/meta/pb/meta_grpc.pb.go` командой из design.
      Файлы: `pkg/meta/pb/meta.pb.go`, `pkg/meta/pb/meta_grpc.pb.go`.
      Проверка: `git diff --stat pkg/meta/pb/` и ревью диффа — только добавления с префиксом `Watch*`;
      шапки содержат `protoc-gen-go v1.36.11`, `protoc-gen-go-grpc v1.6.2`.
- [x] 1.3 Убедиться, что все реализации `pb.MetaServiceServer` собираются (встраивают заглушку).
      Файлы: нет (при необходимости — тестовые фейки).
      Проверка: `grep -rn "MetaServiceServer" --include=*.go .` и `go build ./... && go vet ./...`.

## 2. Контракт и UNIMPLEMENTED по умолчанию

- [x] 2.1 Тест `TestWatchEventsUnimplementedByDefault` в `pkg/meta/grpc_server_watch_events_test.go`:
      `WatchEvents` на `MetaProxyServer` без моста возвращает `codes.Unimplemented` с сообщением
      заглушки, кадров нет.
      Проверка: `go test ./pkg/meta/ -run TestWatchEventsUnimplementedByDefault -count=1`.
- [x] 2.2 Тесты `TestMetaServiceExistingMethodsPreserved` и `TestWatchEventsContractShape`
      в `pkg/meta/pb/meta_contract_test.go`: прежние методы на месте, форма контракта по design.
      Проверка: `go test ./pkg/meta/pb/ -count=1`.

## 3. Регрессия v2

- [x] 3.1 Существующие тесты мета-слоя зелёные.
      Файлы: нет.
      Проверка: `make test.meta.core` и `go test ./pkg/meta/... -count=1`.

## Definition of Done

- `go build ./...` — зелёный.
- `go vet ./...` — зелёный.
- `go test ./pkg/meta/... ./cmd/... -count=1` — зелёный; `make test.meta.core` — зелёный.
- `golangci-lint run ./pkg/meta/... ./cmd/...` — без новых замечаний.
- `openspec validate add-watch-events-rpc --strict` — зелёный.
- Дифф `pkg/meta/pb/meta.proto` и сгенерированных файлов содержит только добавления с префиксом `Watch*`.

Примечание к верификации (01.12, Windows-машина владельца, go1.26.5, redis 7-alpine в Docker Desktop):
2.1/2.2 — прогон зелёный локально (TestWatchEventsUnimplementedByDefault, pkg/meta/pb целиком). 3.1 —
целевые наборы зелёные на mac применителя и Windows (контракт, authz/fail-closed, флаг, trim, -race на
mac); полный pkg/meta сьют средово падает на ОБОИХ платформах вне change: mac — смерть процесса
идентична baseline 27ec5cc7d (A/B применителя), Windows — `<FATAL> Invalid meta driver: sqlite3`
(TestDumpMetaV2RecordsSourcesqlite3, CGO/sqlite среда) и cmd `unknown option: --enable-xattr`
(пре-существенно). Прецедент класса — fix-outbox-trim-zero-guard (reviewer APPROVED при задокументированных
средовых падениях). Сборка выпускным рецептом (CGO_ENABLED=0 -tags
cfapionly,nosqlite,nogspt,nogateway,nowebdav ./cmd) и vet ./pkg/meta/... ./tools/... — PASS на Windows.
