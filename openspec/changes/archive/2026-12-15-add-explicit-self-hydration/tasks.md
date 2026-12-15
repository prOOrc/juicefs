# Tasks: add-explicit-self-hydration

Все команды — из корня ворктри
`C:/Users/iobukhov/github/juicefs.worktrees/feature/fix-cfapi-followups`, Windows.

## 0. Подготовка

- [ ] T0.1 Сверка с SDK на машине сборки (cfapi.h из Windows SDK): `CfHydratePlaceholder`
  (сигнатура, права handle, допустимость из процесса провайдера, одновременные вызовы на
  один файл); `CF_OPERATION_TYPE_RESTART_HYDRATION` и поля RestartHydration;
  `CF_CONNECT_FLAG_BLOCK_SELF_IMPLICIT_HYDRATION` + ошибка заблокированного self-read +
  разрешена ли явная гидратация при включённом флаге; `ProcessInfo.ProcessId` у fetch от
  явной гидратации. Результат — в design.md «Сверка с SDK».
- [ ] T0.2 Заполнить плейсхолдеры артефактов: таблица self-read sites (explorer №5,
  п.6), ⟨SPEC_PIN⟩/⟨REQ_PIN⟩ для MODIFIED (при подтверждении), пути пакетов.

## 1. Реализация

- [ ] T1 Биндинг/проверки: RESTART_HYDRATION-маршаллинг в CfExecute
  (pkg/cfapi — структуры уже в consts.go:232/structs.go:411); layout-тест структур.
  `CfHydratePlaceholder` уже обёрнут (cfapi.go:260) — сверить сигнатуру с T0.1.
  Проверка: `go build ./... && go vet ./...` + layout-тест [НОВЫЙ ТЕСТ].
- [ ] T2 ПРОБА НА СТЕНДЕ (гейт, до T3+): отладочная ветка — явная гидратация
  дегидратированного pinned mov 954 МБ существующим обработчиком fetch; затем с одним
  RESTART на джоб. В FETCH_JOB-логе: размеры джобов, inflight, МБ/мин. Порог: после
  RESTART джобы >= 8 МиБ, агрегат >= 120 МБ/мин. Иначе — СТОП, эскалация (план B:
  запись + ACK_DATA). Протокол пробы в design.md.
- [ ] T3 Реестр сессий, widening, guard'ы (C2). Проверка: 5 тестов TestFetchWidening*
  [НОВЫЙ ТЕСТ].
- [ ] T4 Порционная доставка сессионных джобов (C4). Проверка: 4 теста
  TestSessionDelivery* [НОВЫЙ ТЕСТ]; foreign-тесты без изменений зелёные.
- [ ] T5 `store.Hydrate`: splitRanges, errgroup, helper readPlaceholderHydrated,
  короткое замыкание при ошибке (C1, C3, C6); таблица self-read sites — через helper /
  исключения. Проверка: TestHydrateExplicitBeforeRead, TestHydrateFailureSkipsRead,
  TestHydrationRangeSplit [НОВЫЙ ТЕСТ].
- [ ] T6 CLI-флаг `--block-self-implicit-hydration` (default false, cmd/clouddrive.go
  рядом с --hydration-workers) → Connect в provider.go:466-470 (C5). Проверка:
  TestConnectFlagBlockSelfImplicit [НОВЫЙ ТЕСТ].
- [ ] T7 Summary-лог flow. Проверка: TestHydrationSummaryLog [НОВЫЙ ТЕСТ].

## 2. Юнит/пакетная верификация

- [ ] 2.1 `go build ./...` (pkg/fuse на Windows-хосте — известное преждесуществующее;
  эквивалент — tagged-сборкой из корня).
- [ ] 2.2 `go vet ./pkg/cfprovider/... ./pkg/cfapi/... ./cmd/...` (tagged).
- [ ] 2.3 `go test ./pkg/cfprovider/ -count=1` — полный пакет; `go test ./cmd/ -run
  'TestClouddrive' -count=1` (с тегами).
- [ ] 2.4 GOOS-совместимость по необходимости (windows-only код — tagged vet).

## 3. Стенд-гейт T8 (ручной serve, после 13:00 при пик-часах)

- [ ] T8.1 2.6 ГБ mov: полная гидрация, on-disk растёт >= 120 МБ/мин (цель 180);
  итог <= 22 мин (цель <= 15).
- [ ] T8.2 954 МБ: <= 8 мин. 44 МБ: <= 30 с.
- [ ] T8.3 FETCH_JOB self-path: нет джобов < 1 МиБ, кроме последнего джоба
  поддиапазона; число джобов <= 2 × size / W.
- [ ] T8.4 Валидация: S_p = S_b, чек-сумма как в M2-матрице.
- [ ] T8.5 Foreign без регрессии: EXR-пачка ~5.8 МБ/с, превью малых файлов.
- [ ] T8.6 RSS движка во время гидратации: рост <= F × P + 64 МиБ.
- [ ] T8.7 Unpin во время гидратации: джобы отменены, реестр пуст. Unmount во время
  гидратации: чисто, <= 30 с.
- [ ] T8.8 Флаг ON через конфиг/CLI: гидратация идёт, в логе нет новых ошибок
  ERROR_CLOUD_FILE_*.
- [ ] T8.9 Критерии — по status/respLen и состоянию плейсхолдера; hresult
  0x8007018e НЕ считать критерием (cldflt-квирк, см. diagnostics).

## Definition of Done

- tagged `go build`/`go vet` — зелёные; `go test ./pkg/cfprovider/ -count=1` —
  зелёный; `go test ./...` — не хуже базы ветки (A/B stash для env-отказов).
- T8 протокол в design.md, отмечен.
- `openspec validate add-explicit-self-hydration --strict` — зелёный.
- Коммит на линии feature/fix-cfapi-followups, push origin.

## 4. Архивация

- [ ] 4.1 После T8: `openspec archive add-explicit-self-hydration --yes`; push.
