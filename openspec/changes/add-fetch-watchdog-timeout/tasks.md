# Tasks: add-fetch-watchdog-timeout

## 1. Опция провайдера

- [x] 1.1 pkg/cfprovider/provider.go: `DefaultFetchWatchdogTimeout` рядом с
  `DefaultFetchWorkers` (:49-53); константа из pkg/cfprovider/fetch.go:73 удалена.
- [x] 1.2 pkg/cfprovider/provider.go: поле `fetchWatchdogTimeout`; дефолт в `New`
  (:295-303).
- [x] 1.3 pkg/cfprovider/provider.go: сеттер `WithFetchWatchdogTimeout` рядом с
  `WithFetchWorkers` (:360); `d <= 0` → дефолт; doc-комментарий «до Start».
- [x] 1.4 pkg/cfprovider/fetch.go:235/:240 — значение провайдера; токен
  `fetch-watchdog` сохранён.
- [x] 1.5 Лог эффективного значения при старте (подстрока `fetch watchdog
  timeout`; D6).
- Verify: `go build ./... && go vet ./pkg/cfprovider/...`

## 2. Тесты

- [x] 2.1 `TestDefaultFetchWatchdogTimeoutValue`.
- [x] 2.2 `TestNewUsesDefaultFetchWatchdogTimeout`.
- [x] 2.3 `TestWithFetchWatchdogTimeout` (таблица).
- [x] 2.4 `TestFetchWatchdogKillsStalledFetch` (baseline `fetch-watchdog`,
  `Eventually`; stalled fake — блокирующий reader с cleanup).
- Verify: `go test ./pkg/cfprovider/ -run 'FetchWatchdog|FetchHydration' -count=1 -v`

## 3. CLI-флаг

- [x] 3.1 cmd/clouddrive.go: `cli.DurationFlag` `--fetch-watchdog-timeout` рядом
  с `--hydration-workers` (:176-184), usage с требованием единицы.
- [x] 3.2 cmd/clouddrive.go:787: `WithFetchWatchdogTimeout(c.Duration("fetch-watchdog-timeout"))`
  после `WithFetchWorkers`.
- [x] 3.3 cmd/clouddrive_flag_test.go: `TestFetchWatchdogTimeoutFlagRegistered`
  (DurationFlag присутствует, дефолт 60s).
- Verify: `go build ./... && go vet ./cmd/... && go test ./cmd/... -count=1`

## 4. Гейт G1 — бинарник

- [x] 4.1 Сборка с тегом `cfapionly` (рецепт стенда).
- [x] 4.2 `<bin> clouddrive --help` содержит `--fetch-watchdog-timeout` и `1m0s`.
- [x] 4.3 `<bin> clouddrive --fetch-watchdog-timeout nope serve x` — ошибка
  парсинга с именем флага (флаг распознан на позиции родителя).
- [x] 4.4 `<bin> clouddrive serve x --fetch-watchdog-timeout nope` — исход
  зафиксировать в design.md (ошибка или молчаливое игнорирование; оба исхода
  подтверждают позицию «до serve»).
- [x] 4.5 `<bin> clouddrive --hydration-workers nope serve x` — та же ошибка
  парсинга (контроль существующего флага).

## Definition of Done

- `go build ./...`, `go vet ./...` — зелёные (pkg/fuse на Windows-хосте —
  известное преждесуществующее, эквивалент tagged-сборкой).
- `go test ./pkg/cfprovider/... ./cmd/... -count=1` — зелёные; `go test ./...`
  не хуже базы ветки.
- Пункты 4.1–4.5 выполнены, исход 4.4 записан.
- `openspec validate add-fetch-watchdog-timeout --strict` проходит.
