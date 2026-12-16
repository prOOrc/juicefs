# add-explicit-hydration-high — design

## Context
Флаг ExplicitHydration уже в job.Flags (`cfapi.FetchDataJob.Flags uint32`,
pkg/cfapi/callbacks.go:66-96; копирование в thunk fetchDataCallback). Константа
`CallbackFetchDataFlagExplicitHydration` — pkg/cfapi/consts.go:66.

## Решение
Точки изменения:
1. `classifyFetch` (pkg/cfprovider/fetch_lanes.go:117-128) — добавить параметр
   `explicitHydration ...bool` (ВАРИАДИЧЕСКИЙ: существующие ~30 4-арг вызовов в
   fetch_lanes_test.go должны компилироваться без правок — non-goals) и правило.
   Итоговый порядок:
   1. `hintedHigh → laneHigh`
   2. `!selfInitiated → laneHigh`
   3. НОВОЕ: `explicitHydration && length <= highLenMax → laneHigh`
   4. `length <= highLenMax → laneHigh`
   5. иначе `laneLow`
2. Feeder (pkg/cfprovider/fetch.go:256) — вычислить флаг и передать:

    explicit := job.Flags&cfapi.CallbackFetchDataFlagExplicitHydration != 0
    lanes.admit(job, job.RequiredLength, p.initiatorOf(job.ConnectionKey) == "self", explicit)

3. (опционально) FETCH_JOB в fetch_diagnostics.go:161 — токен `explicit=0|1`.

Единственный вызов classifyFetch — в feeder; тестовые вызовы обновляет только НОВЫЙ
тестовый файл (существующие тесты не правятся).

## Отвергнуто
Безусловное `ExplicitHydration → HIGH`: store.Hydrate движка (widening,
hydration.go:135-151; поддиапазоны :295-322) порождает такие же FETCH гигантской
длины; они перестали бы уступать HIGH-чтениям пользователей (архитектор 16.12).

## Проверка на стенде
FETCH_JOB (fetch_diagnostics.go:161) для блока приложения: initiator=self, полоса HIGH,
флаг explicit=1; маркер `[progress] queue: high=…` растёт на числе блоков в работе.

## Тесты (новый файл fetch_lanes_explicit_test.go)
Таблица через classifyFetch напрямую (не через admit):
- explicit+self+len == HighLenMax → HIGH
- explicit+чужой (selfInitiated=false)+len < HighLenMax → HIGH
- explicit+self+len > HighLenMax → совпадает с полосой того же задания без флага (LOW)
- без флага+self+len <= HighLenMax → HIGH (без изменений)
- без флага+self+len > HighLenMax → LOW (без изменений)
Конструктор задания — как `fetchJob` в fetch_test.go:118-127 (только читать).
