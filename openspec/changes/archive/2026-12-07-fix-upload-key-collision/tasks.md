# Tasks — fix-upload-key-collision

Зависит от: ничего (применяется первым в очереди fix-change'ов линии v3; не требует
архивирования add-cfapi-events-consumer).

## 1. Ключ задания выгрузки

- [x] 1.1 `pkg/cfprovider/walk.go:644` и `:675` (`RunLocalScan`): `key: strings.ToLower(name)`
      заменить на `key: strings.ToLower(rel)`. Файлы: `pkg/cfprovider/walk.go`.
      Проверка: `CGO_ENABLED=0 go build -tags "cfapionly,nosqlite,nogspt,nogateway,nowebdav" ./cmd`.
      ✔ exit 0.
- [x] 1.2 `pkg/cfprovider/reconcile.go:112` и `:126` (`reconcileDir`): `key: low` заменить на
      `key: strings.ToLower(rel)`. Файлы: `pkg/cfprovider/reconcile.go`.
      Проверка: та же сборка. ✔ exit 0; `low` остался ключом карт `hub`/`presentNames`.
- [x] 1.3 Тест `TestLocalScanQueuesUploadKeyedByPath` (`pkg/cfprovider/events_walk_test.go`):
      `a/doc.txt` (plain) и `b/doc.txt` (плейсхолдер вне in-sync); после `RunLocalScan`
      перехвачены два задания с ключами `/a/doc.txt` и `/b/doc.txt`.
      Проверка: `go test ./pkg/cfprovider/ -run TestLocalScanQueuesUploadKeyedByPath -count=1`.
      ✔ PASS. Стенд — по `TestRunLocalScanQueuesPlainAndOutOfSync` (каталоги `a`/`b` — own
      через `seedDir`, спуск BFS); задания перехвачены коалесером (`p.ingestDb = db`,
      чтение `db.reqs`) — журнал ключа не хранит.
- [x] 1.4 Тест `TestReconcileQueuesUploadKeyedByPath` (`pkg/cfprovider/reconcile_test.go`):
      два каталога с одноимённой записью; `reconcileDir` ставит два задания с ключами полного
      пути. Проверка: `go test ./pkg/cfprovider/ -run TestReconcileQueuesUploadKeyedByPath -count=1`.
      ✔ PASS. По образцам `TestReconcileOutOfSyncPlaceholderQueued`/`TestReconcilePlainFileQueued`
      (`populateDirectory` для `/a` и `/b`); `/a/doc.txt` — plain без записи backend,
      `/b/doc.txt` — плейсхолдер вне in-sync (обе исправленные ветки), ключи — через коалесер.
- [x] 1.5 Тест `TestDebouncerKeepsSameNameInDifferentDirs` (`pkg/cfprovider/ingest_test.go`):
      два задания с ключами `/a/doc.txt` и `/b/doc.txt` до истечения delay выходят в `out` оба.
      Проверка: `go test ./pkg/cfprovider/ -run TestDebouncerKeepsSameNameInDifferentDirs -count=1`.
      ✔ PASS (по образцу ветки «разные пути» `TestIngestCoalescing`: fakeClock, счётчики
      Received/FiredConsumed, `recvTask`/`assertNoTask`).
- [x] 1.6 Grep-критерий: ключ-имя не остался ни в одной постановке выгрузки.
      `grep -n 'key: strings.ToLower(name)' pkg/cfprovider/*.go` — 0 совпадений;
      `grep -n 'key: low' pkg/cfprovider/*.go` — 0 совпадений;
      `grep -n 'key: strings.ToLower(rel)' pkg/cfprovider/*.go` — не менее 5 совпадений
      (freshness.go и четыре исправленные точки). ✔ Вывод (07.12, apply):

```
$ grep -n 'key: strings.ToLower(name)' pkg/cfprovider/*.go
(0 совпадений, exit 1)
$ grep -n 'key: low' pkg/cfprovider/*.go
(0 совпадений, exit 1)
$ grep -n 'key: strings.ToLower(rel)' pkg/cfprovider/*.go
pkg/cfprovider/freshness.go:188:		p.queueUpload(ingestTask{fsPath: rel, local: localPath, key: strings.ToLower(rel)})
pkg/cfprovider/walk.go:644:			p.queueUpload(ingestTask{fsPath: rel, local: local, key: strings.ToLower(rel)})
pkg/cfprovider/walk.go:675:			p.queueUpload(ingestTask{fsPath: rel, local: local, key: strings.ToLower(rel)})
pkg/cfprovider/reconcile.go:112:			p.queueUpload(ingestTask{fsPath: rel, local: local, key: strings.ToLower(rel)})
pkg/cfprovider/reconcile.go:126:			p.queueUpload(ingestTask{fsPath: rel, local: local, key: strings.ToLower(rel)})
(5 совпадений — freshness.go и четыре исправленные точки)
```

## 2. Спека и валидация

- [x] 2.1 Дельта `specs/domain-cfapi-provider/spec.md`: ADDED «Ключ задания выгрузки»
      (сценарии «Одноимённые записи в локальной сверке», «Одноимённые записи в reconcileDir»;
      Verified-by на тесты 1.3–1.5).
      Проверка: `openspec validate fix-upload-key-collision --strict`.
      ✔ `Change 'fix-upload-key-collision' is valid`, exit 0 — без ошибок и предупреждений.
      Дельта при apply не менялась (финальная с Verified-by).

## Definition of Done

- `go build ./...` зелёный; сборка выпускным рецептом
  `CGO_ENABLED=0 go build -tags "cfapionly,nosqlite,nogspt,nogateway,nowebdav" ./cmd` — exit 0.
- `go vet ./pkg/cfprovider/...` (те же теги) чисто.
- `go test ./pkg/cfprovider/... -count=1` зелёный (существующие тесты walk/reconcile/ingest —
  без правок ожиданий; если правка ожиданий понадобится, она объясняется в этом файле).
- Grep-критерий 1.6 выполнен; вывод двух команд с 0 совпадений приложен сюда.
- `openspec validate fix-upload-key-collision --strict` — без ошибок и предупреждений.

## Примечание к гейтам (apply 07.12, Windows-машина владельца)

Полный `go build ./...` без тегов и `go test ./pkg/cfprovider/` без тегов падают
пре-существенно (известный Windows-класс, прецедент — примечание к 12.1
add-cfapi-events-consumer): `winfsp/cgofuse` — `fuse_common.h: No such file or directory`,
`juicedata/go-fuse` — `undefined: Attr`; тест-пакет `pkg/cfprovider` тянет эту цепочку через
`pkg/meta`, поэтому сьют тоже собирался с тегами. Гейты закрыты tagged-прогонами:

- `CGO_ENABLED=0 go build -tags "cfapionly,nosqlite,nogspt,nogateway,nowebdav" ./cmd` — exit 0.
- `CGO_ENABLED=0 go build -tags "…" ./pkg/cfprovider/... ./pkg/meta/...` — exit 0.
- `CGO_ENABLED=0 go vet -tags "…" ./pkg/cfprovider/...` — чисто.
- `go test -tags "…" ./pkg/cfprovider/ -count=1` — `ok … 3.042s`, 264 PASS / 0 FAIL
  (254 прежних + 3 новых + подросшие семьи прочих fix-change'ов линии); существующие тесты —
  без правок ожиданий (как и предвидел design.md D3).
- Точечные прогоны 1.3–1.5 — PASS каждый.
