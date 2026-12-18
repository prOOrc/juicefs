# Tasks: add-fetch-aggregator

Все команды — из корня ворктри
`C:/Users/iobukhov/github/juicefs.worktrees/feature/fix-cfapi-followups`, Windows.

## 1. Реализация

- [x] T1 `pkg/cfprovider/fetch_aggregator.go`: типы `fetchAggregator`/`aggFile`/
  `aggHandle`/`aggWindow` + `newFetchAggregator/serve/resetFile/resetAll/snapshot`
  по design.md D10 (окно-якорь, растущий префикс, intent-порог 64КиБ, RA ≤4 окон,
  free-list буферов, TTL 60с, LRU, fillSem≤2, порядок блокировок a.mu→h.mu).
  Проверка: юнит-тесты на фейках (fetchFile в памяти, программные задержки open,
  короткие чтения, EOF, ошибки) — все 11 сценариев спеки как тесты
  TestFetchAgg* (fetchagg_test.go) [НОВЫЕ ТЕСТЫ].
- [x] T2 Хуки fetch.go: вынос open-последовательности в `openFetchFile`
  (fetch.go:637-659, readFetch пользуется тем же хелпером — поведение не
  меняется); переключатель перед readFetch (fetch.go:328) с guard
  `session == nil && len < B`; хвост после TransferData (fetch.go:380) без
  изменений. Проверка: агрегатор OFF — путь readFetch побайтно прежний
  [НОВЫЙ ТЕСТ TestFetchAggDisabledUnchanged].
- [x] T3 Флаги `--fetch-aggregate` (default OFF) и `--fetch-agg-windows`
  (default 8) по образцу `--hydration-workers` (cmd/clouddrive.go:181, 813,
  provider.go:53); shutdown — `resetAll` после остановки воркеров; `resetFile`
  на удалении сессии (hydration.go, все причины) и на cancel FETCH_DATA;
  сброс на события изменения/удаления файла (events → resetFile) — D11.
  Проверка: TestFetchAggResetOnSessionRemove [НОВЫЙ ТЕСТ].
- [x] T4 Диагностика: FETCH_AGG (редкие события) + счётчики + FETCH_AGG_SUMMARY
  ≤1/5с в fetch_diagnostics.go (формат FETCH_JOB). Проверка:
  TestFetchAggDiagnostics [НОВЫЙ ТЕСТ].

## 2. Верификация

- [x] 2.1 `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -buildvcs=false .`
- [x] 2.2 `CGO_ENABLED=0 go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfprovider/ ./cmd/`
- [x] 2.3 `CGO_ENABLED=0 go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfprovider/ -count=1` — полный пакет (вкл. 30 тестов add-explicit-self-hydration, тесты (а) и FETCH_AGG).
- [x] 2.4 `CGO_ENABLED=0 go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./cmd/ -run TestClouddrive -count=1` — cmd-регресс.
- [x] 2.5 `openspec validate add-fetch-aggregator --strict` — зелёный.
- [x] 2.6 gofmt изменённых файлов (CRLF-checkout — проверка по LF-нормализованному содержимому).

## 3. Стенд-приёмка (A/B, один билд, флаг OFF/ON)

- [ ] 3.1 Плеер-паттерн харнессом: последовательность off/len из FETCH_JOB реального плеера (4КБ ReadFile: первые 64КиБ, seek EOF−1МиБ, 1МиБ подряд, seek, 16МиБ подряд) — wall time, МБ/с, p50/p95 на джобу. Ожидание: с 8-12КБ/с до единиц МБ/с.
- [ ] 3.2 Opens на 4МиБ: ~1024 (OFF) против 1 (ON); амплитуда байтов бэкенд/выдача для последовательного и разового (заголовки N файлов) чтений — фон не стартует без intent.
- [ ] 3.3 Память: RSS ≤ +32МиБ сверх базовой (1 и 4 потока).
- [ ] 3.4 Bulk без регрессии: 4 × ~17МБ/с при простое и при активном плеере.
- [ ] 3.5 Soak 30 мин seek-heavy: без watchdog-срабатываний, число хэндлов стабильно, reset/cancel — без use-after-close.
- [ ] 3.6 Реальный кейс владельца: непрогретый mov в плеере — время до первого кадра и seek при ON.

## Definition of Done

- tagged build/vet — зелёные; `go test ./pkg/cfprovider/ -count=1` — зелёный;
  cmd-регресс — зелёный; `openspec validate --strict` — зелёный.
- Стенд-приёмка 3.1-3.6 снята (A/B OFF/ON), цифры в coord-канал mac.
- Решение о default ON и проводке конфиг-ключа аппа (паттерн
  add-engine-tuning-args @f557d7c) — отдельно владельцу после цифр.
