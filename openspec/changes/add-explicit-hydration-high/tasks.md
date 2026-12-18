# add-explicit-hydration-high — tasks

## 1. Классификация
- [ ] 1.1 pkg/cfprovider/fetch_lanes.go: classifyFetch — сигнатура с ВАРИАДИЧЕСКИМ
      пятым параметром (существующие 4-арг вызовы тестов остаются валидными):
      `classifyFetch(highLenMax, length int64, selfInitiated, hintedHigh bool, explicitHydration ...bool) fetchLane`,
      новое правило 3 (после hintedHigh и !selfInitiated, до правила длины).
- [ ] 1.2 pkg/cfprovider/fetch.go:256 (feeder): `explicit := job.Flags&cfapi.CallbackFetchDataFlagExplicitHydration != 0`,
      передать пятым аргументом.
- [ ] 1.3 Новый файл pkg/cfprovider/fetch_lanes_explicit_test.go: таблица из 5 случаев
      (см. design.md) — вызовы classifyFetch напрямую.
- [ ] 1.4 (опционально) fetch_diagnostics.go:161 FETCH_JOB: токен `explicit=0|1`
      (уровень Debug; новый маркер [progress] не вводить).

## 2. Проверка
- [ ] 2.1 go build ./... ; go vet ./... ; go test ./... — зелёные.
- [ ] 2.2 Существующие *_test.go не изменены (git diff --stat).
