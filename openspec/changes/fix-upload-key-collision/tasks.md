# Tasks — fix-upload-key-collision

Зависит от: ничего (применяется первым в очереди fix-change'ов линии v3; не требует
архивирования add-cfapi-events-consumer).

## 1. Ключ задания выгрузки

- [ ] 1.1 `pkg/cfprovider/walk.go:644` и `:675` (`RunLocalScan`): `key: strings.ToLower(name)`
      заменить на `key: strings.ToLower(rel)`. Файлы: `pkg/cfprovider/walk.go`.
      Проверка: `CGO_ENABLED=0 go build -tags "cfapionly,nosqlite,nogspt,nogateway,nowebdav" ./cmd`.
- [ ] 1.2 `pkg/cfprovider/reconcile.go:112` и `:126` (`reconcileDir`): `key: low` заменить на
      `key: strings.ToLower(rel)`. Файлы: `pkg/cfprovider/reconcile.go`.
      Проверка: та же сборка.
- [ ] 1.3 Тест `TestLocalScanQueuesUploadKeyedByPath` (`pkg/cfprovider/events_walk_test.go`):
      `a/doc.txt` (plain) и `b/doc.txt` (плейсхолдер вне in-sync); после `RunLocalScan`
      перехвачены два задания с ключами `/a/doc.txt` и `/b/doc.txt`.
      Проверка: `go test ./pkg/cfprovider/ -run TestLocalScanQueuesUploadKeyedByPath -count=1`.
- [ ] 1.4 Тест `TestReconcileQueuesUploadKeyedByPath` (`pkg/cfprovider/reconcile_test.go`):
      два каталога с одноимённой записью; `reconcileDir` ставит два задания с ключами полного
      пути. Проверка: `go test ./pkg/cfprovider/ -run TestReconcileQueuesUploadKeyedByPath -count=1`.
- [ ] 1.5 Тест `TestDebouncerKeepsSameNameInDifferentDirs` (`pkg/cfprovider/ingest_test.go`):
      два задания с ключами `/a/doc.txt` и `/b/doc.txt` до истечения delay выходят в `out` оба.
      Проверка: `go test ./pkg/cfprovider/ -run TestDebouncerKeepsSameNameInDifferentDirs -count=1`.
- [ ] 1.6 Grep-критерий: ключ-имя не остался ни в одной постановке выгрузки.
      `grep -n 'key: strings.ToLower(name)' pkg/cfprovider/*.go` — 0 совпадений;
      `grep -n 'key: low' pkg/cfprovider/*.go` — 0 совпадений;
      `grep -n 'key: strings.ToLower(rel)' pkg/cfprovider/*.go` — не менее 5 совпадений
      (freshness.go и четыре исправленные точки).

## 2. Спека и валидация

- [ ] 2.1 Дельта `specs/domain-cfapi-provider/spec.md`: ADDED «Ключ задания выгрузки»
      (сценарии «Одноимённые записи в локальной сверке», «Одноимённые записи в reconcileDir»;
      Verified-by на тесты 1.3–1.5).
      Проверка: `openspec validate fix-upload-key-collision --strict`.

## Definition of Done

- `go build ./...` зелёный; сборка выпускным рецептом
  `CGO_ENABLED=0 go build -tags "cfapionly,nosqlite,nogspt,nogateway,nowebdav" ./cmd` — exit 0.
- `go vet ./pkg/cfprovider/...` (те же теги) чисто.
- `go test ./pkg/cfprovider/... -count=1` зелёный (существующие тесты walk/reconcile/ingest —
  без правок ожиданий; если правка ожиданий понадобится, она объясняется в этом файле).
- Grep-критерий 1.6 выполнен; вывод двух команд с 0 совпадений приложен сюда.
- `openspec validate fix-upload-key-collision --strict` — без ошибок и предупреждений.
