# Tasks: fix-event-path-truncation

Ветка agio-drive-v2 (фактура — по 17bdf416d). Все команды — из корня /Users/i.obukhov/github/juicefs.

Порядок: группы 1-4 последовательны (один файл, pkg/meta/redis_event.go). Группа 5 — параллельно с 4 (другой файл). Группа 6 — после 4 и 5. Группа 7 — последняя.

## 1. Climb surface (pkg/meta/redis_event.go)

- [ ] 1.1 Зафиксировать точки вызова: `grep -n "reconstructPath(" pkg/meta/*.go`. Ожидаемые вызовы — doWrite, doRename, doBatchUnlink, doUnlink, doRmdir, все вне watch-замыканий. Список с line-номерами — в отчёте задачи.
  - Files: нет (проверка)
  - Verify: `grep -n "reconstructPath(" pkg/meta/*.go`
- [ ] 1.2 Ввести тип climbStage с константами climbStageGetAttr, climbStageNotDirectory, climbStageNoGrandparent, climbStageReaddir, climbStageNameNotFound, climbStageEmptyName, climbStageCount; errPathUnresolved; climbError (stage, ino, attempts, cause) с Error, Unwrap, Is; параметры climbRetryPerRead = 1, climbRetryPerClimb = 2, climbRetryBackoff = 20ms, climbWarnInterval = 10s.
  - Files: pkg/meta/redis_event.go
  - Verify: `go build ./... && go vet ./pkg/meta/...`

## 2. Retry helper (pkg/meta/redis_event.go)

- [ ] 2.1 Реализовать isClimbRetryable по D5 design.md: ложь для nil, `syscall.ENOENT` (маркер «не найдено» doGetAttr/doReaddir — V-гейт V4 снят), отменённого ctx (ctx.Err() != nil) и context.Canceled; истина для прочего, включая context.DeadlineExceeded при живом ctx.
  - Files: pkg/meta/redis_event.go
  - Verify: `go build ./... && go vet ./pkg/meta/...`
- [ ] 2.2 Реализовать retryClimbRead: попытка чтения; вызов climbReadFault (если не nil) с (op, ino, err); если ошибка не повторяема или исчерпан лимит на чтение или на подъём — вернуть ошибку; иначе пауза climbRetryBackoff с удвоением и full jitter, прерываемая через ctx.Done(); уменьшить остаток повторов подъёма.
  - Files: pkg/meta/redis_event.go
  - Verify: `go build ./... && go vet ./pkg/meta/...`
- [ ] 2.3 Юнит-тесты retry-хелпера без Redis.
  - Files: pkg/meta/redis_event_climb_test.go
  - Verify: `go test ./pkg/meta/ -run 'TestIsClimbRetryable|TestRetryClimbReadBounds' -count=1 -v`

## 3. Climb refactor (pkg/meta/redis_event.go)

- [ ] 3.1 Перенести тело reconstructPath (pkg/meta/redis_event.go:197-281) в climbDirPath: ранние возвраты для корня сессии ("/") и TrashInode ("") — дословно; цикл подъёма — с чтениями через retryClimbRead; каждое из шести прерываний возвращает ("", *climbError) с соответствующей стадией. Возврат накопленного суффикса удалить.
  - Files: pkg/meta/redis_event.go
  - Verify: `go build ./... && go vet ./pkg/meta/...`
- [ ] 3.2 Реализовать reconstructPathStrict и joinClimbPath: пустое name → ("", climbError{climbStageEmptyName}); иначе climbDirPath(parent) и joinClimbPath(dirPath, name).
  - Files: pkg/meta/redis_event.go
  - Verify: `go build ./... && go vet ./pkg/meta/...`
- [ ] 3.3 Превратить reconstructPath в обёртку: reconstructPathStrict; при err != nil — recordUnresolvedClimb(parent, name, err) и возврат "".
  - Files: pkg/meta/redis_event.go
  - Verify: `go build ./... && go vet ./pkg/meta/... && grep -n "reconstructPath(" pkg/meta/*.go`

## 4. Observability (pkg/meta/redis_event.go)

- [ ] 4.1 Реализовать recordUnresolvedClimb: извлечь *climbError через errors.As; увеличить счётчик стадии; logger.Debugf по каждому событию; logger.Warnf не чаще одного раза на стадию за climbWarnInterval (atomic-метка времени), с полем suppressed (обнулить после выдачи). Счётчик восстановлений после повтора. Доступ climbFailureCount.
  - Files: pkg/meta/redis_event.go
  - Verify: `go build ./... && go vet ./pkg/meta/...`

## 5. doBatchUnlink (pkg/meta/redis.go)

- [ ] 5.1 Заменить по-entry вызовы reconstructPath на один вызов climbDirPath(ctx, parent) до цикла (сейчас pkg/meta/redis.go:2089-2097 — по-entry, V-гейт V2 снят); при ошибке — recordUnresolvedClimb один раз на батч и dirPath = ""; в цикле evPaths[i] = joinClimbPath(dirPath, batch[i].name). Условие «outbox включён» (m.eventEmissionEnabled) и порядок «до txn» сохранить.
  - Files: pkg/meta/redis.go
  - Verify: `go build ./... && go vet ./pkg/meta/...`
- [ ] 5.2 Расширить список `watchGuardForbiddenCalls` в pkg/meta/redis_watch_guard_test.go (гвард сопоставляет по имени метода — V-гейт V3 снят): добавить climbDirPath, reconstructPathStrict, retryClimbRead.
  - Files: pkg/meta/redis_watch_guard_test.go
  - Verify: `go test ./pkg/meta/ -run TestWatchGuardAST -count=1 -v`

## 6. Tests (pkg/meta/redis_event_climb_test.go)

Сборка redisMeta, создание дерева и чтение outbox-стрима — по образцу TestChrootedRenamePublishesSubdirBothPaths (pkg/meta/redis_event_chroot_test.go). Тесты, задающие climbReadFault, не вызывают t.Parallel() и восстанавливают seam и параметры через t.Cleanup.

- [ ] 6.1 TestIsClimbRetryable: nil → false; syscall.ENOENT → false; отменённый ctx → false; context.Canceled → false; произвольная ошибка → true; context.DeadlineExceeded при живом ctx → true.
- [ ] 6.2 TestRetryClimbReadBounds: ошибка, затем успех → 2 попытки; две ошибки подряд → 2 попытки и ошибка (лимит на чтение); исчерпанный лимит подъёма → 1 попытка; отменённый ctx → 1 попытка без паузы.
- [ ] 6.3 TestReconstructPathTransientGetAttrFailureIsRetried: climbReadFault возвращает транзиентную ошибку на первом doGetAttr; путь канонический; счётчик восстановлений +1; счётчики стадий без изменений.
- [ ] 6.4 TestReconstructPathTransientReaddirFailureIsRetried: то же для doReaddir.
- [ ] 6.5 TestReconstructPathRetryExhaustionIsEmpty: climbReadFault возвращает транзиентную ошибку на каждом doGetAttr; doUnlink успешен; в событии path пуст; climbFailureCount(climbStageGetAttr) +1.
- [ ] 6.6 TestReconstructPathNotFoundIsNotRetried: doGetAttr возвращает syscall.ENOENT; ровно одно чтение; path пуст; счётчик climbStageGetAttr +1.
- [ ] 6.7 TestReconstructPathNeverReturnsPartialPath: таблица по четырём структурным прерываниям (предок не директория; grandparent == 0; имя отсутствует в entries родителя; пустое name) — в каждом случае "" и ошибка errors.Is(err, errPathUnresolved) у reconstructPathStrict.
- [ ] 6.8 TestReconstructPathRootAndTrashShortCircuit: родитель m.root → "/name" без чтений; родитель TrashInode → "" без чтений; счётчики без изменений.
- [ ] 6.9 TestReconstructPathCancelledContextStopsRetries: отменённый ctx, ошибка чтения; ровно одно чтение; "".
- [ ] 6.10 TestReconstructPathFailureCountersPerStage: прерывание на climbStageReaddir; +1 только у этой стадии.
- [ ] 6.11 TestReconstructPathFailureWarnThrottled: два вызова recordUnresolvedClimb на одной стадии → (true, false), suppressed == 1; другая стадия → true.
- [ ] 6.12 TestDoBatchUnlinkResolvesParentPathOnce: дерево /a/b с родителем b; батч из 5 entries; climbReadFault считает чтения — ровно столько, сколько требует один подъём глубины 2 (4 обращения), а не 5 × 4; пути всех событий — /a/b/<name>.

  - Files: pkg/meta/redis_event_climb_test.go
  - Verify: `go test ./pkg/meta/ -run 'TestReconstructPath|TestDoBatchUnlinkResolvesParentPathOnce' -count=1 -v`

## 7. Verification

- [ ] 7.1 Паритет-скоуп: события и climb-хелперы упоминаются только в redis-файлах.
  - Verify: `grep -nE "publishEvent|reconstructPath|climbDirPath|reconstructPathStrict" pkg/meta/*.go | grep -v "/redis" | grep -v "_test.go"` — пустой вывод
- [ ] 7.2 Регрессия: пакета meta целиком, включая TestWatchGuardAST и TestChrootedRenamePublishesSubdirBothPaths.
  - Verify: `go test ./pkg/meta/... -count=1`
- [ ] 7.3 Core-сюита meta.
  - Verify: `make test.meta.core`
- [ ] 7.4 (опционально, V-гейт M1) Экспорт счётчиков climbFailureCount и восстановлений как Prometheus-счётчиков по образцу существующих метрик pkg/meta; только если в форке есть панель метрик pkg/meta.
  - Files: pkg/meta/redis_event.go, файл метрик по образцу форка
  - Verify: `go build ./... && go test ./pkg/meta/... -count=1`

## Definition of Done

- [ ] `gofmt -l pkg/meta` — пустой вывод
- [ ] `go build ./...`
- [ ] `go vet ./...`
- [ ] `go test ./pkg/meta/... -count=1` — зелёный, включая новые тесты, TestWatchGuardAST и TestChrootedRenamePublishesSubdirBothPaths
- [ ] `make test.meta.core` — зелёный
- [ ] `golangci-lint run ./pkg/meta/...` — без замечаний (или `make lint` целиком, по Makefile репозитория)
- [ ] Каждый сценарий delta spec имеет Verified-by на существующий и проходящий тест
- [ ] Основная сессия: `openspec validate fix-event-path-truncation --strict`; после реализации и ревью — `openspec archive --yes`
