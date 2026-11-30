# Tasks — fix-outbox-trim-zero-guard

## 0. Propose

- [x] 0.1 Предложение готово: proposal, design, specs, tasks записаны
- [ ] 0.2 [OWNER-GATE] GO владельца на реализацию

## 1. Гард

- [ ] 1.1 Проверить вызыватели функций публикации `pkg/meta/redis_outbox.go:90-98` и `:115-122`:
      результаты конвейера не читаются по индексу, который сдвигается пропуском `XTRIM`
      (инвариант I3 design).
      Файлы: нет (или правка вызывателя при необходимости).
      Проверка: `grep -n "TrimMaxLen\|publishFileWrittenToPipe\|publishRecordToPipe" pkg/meta/*.go`.
- [ ] 1.2 Поставить `pipe.XTrimMaxLen` под условие `TrimMaxLen > 0` в `:97` и `:122`.
      Файлы: `pkg/meta/redis_outbox.go`.
      Проверка: `go build ./... && go vet ./pkg/meta/...`.

## 2. Тесты

- [ ] 2.1 `TestOutboxTrimMaxLenZeroKeepsStream`, `TestOutboxTrimMaxLenZeroBatchKeepsStream`,
      `TestOutboxTrimMaxLenPositiveTrims` — на Redis так же, как существующие тесты outbox.
      Файлы: `pkg/meta/redis_outbox_test.go`.
      Проверка: `go test ./pkg/meta/ -run TestOutboxTrimMaxLen -count=1`.
- [ ] 2.2 `TestOutboxTrimMaxLenUsageUnchanged` — usage флага дословно совпадает.
      Файлы: `cmd/outbox_test.go`.
      Проверка: `go test ./cmd/ -run TestOutboxTrimMaxLenUsageUnchanged -count=1`.
- [ ] 2.3 Справка не менялась.
      Файлы: `cmd/outbox.go`.
      Проверка: `grep -n '0 to disable trimming' cmd/outbox.go`.

## 3. Регрессия

- [ ] 3.1 Существующие тесты outbox и мета-слоя зелёные.
      Файлы: нет.
      Проверка: `go test ./pkg/meta/... -count=1` и `make test.meta.core`.

## Definition of Done

- `go build ./...` — зелёный.
- `go vet ./...` — зелёный.
- `go test ./pkg/meta/... ./cmd/... -count=1` — зелёный; `make test.meta.core` — зелёный.
- `golangci-lint run ./pkg/meta/... ./cmd/...` — без новых замечаний.
- `openspec validate fix-outbox-trim-zero-guard --strict` — зелёный.
