# Tasks: cfapi-delete-fetch-terminal

## 1. Инструментализация и локализация

- [x] 1.1 Маркеры фаз FETCH (`fetch-phase=read|probe|transfer` + путь) в handleFetchData.
- [x] 1.2 Стенд-локализация park-point: M1 (rm never-opened populate-плейсхолдера) с
  маркерами + дамп горутин на зависании; M2 (rm после выгрузки) и M3 (экспериментальная
  сборка без Dehydrate в finalizeDeclaredSize) — контроль. Порог: точка P1/P2/P3 названа
  фактами лога. — ЗАКРЫТО 12.12: park-point = **P2** (проба в пути ответа), факты
  раундов в логе jfs-tmp/pa4-baseline-20261212/logs/loc-park.log (22:09–22:11),
  сведение в design.md «Локализация (исполнение, 12.12)».

## 2. Ремонт

- [x] 2.1 Ремонт по локализованной точке: P1 — fail-fast без удержания пути; P2 — проба вне
  пути ответа (после TransferData / асинхронно) либо пропуск для сессии без владельца;
  P3 — терминальный исход в колбэке для сессии без владельца + сторожевой таймаут. —
  P2 применён: readFetch → TransferData немедленно → проба fire-and-forget горутиной
  после ответа (bounded ctx 30с на backendEntryStat; зависший syscall — документированный
  компромисс, вне воркер-пула); Complete/hydrate-счётчики — при завершении ОТВЕТА,
  до старта пробы.
- [x] 2.2 Регистр needsResize: сессии без владельца не записываются или снимаются при
  терминале (без вреда гварду — тест F2). — Перенос пробы закрывает: Record из горутины
  (реестр под мьютексом — безопасно); для delete-гидрации запись живёт до TTL 1ч
  (сценарий «Устаревшая запись регистра»), гвард отказывает только по точной
  эхо-сигнатуре (L < B) — ложный отказ возможен только при точном совпадении сигнатуры
  в окне TTL, тогда repairAfterGuardRefusal дегидратирует до версии backend;
  F2 зелёный (TestFetchProbeErrorStillTransfers).
- [x] 2.3 Сторожевой таймаут сессии с диагностическим маркером фазы и пути. —
  time.AfterFunc 60с на принятый job, при незавершённой сессии Warn
  `fetch-watchdog path=… fileID=… (last phase=…)`; фаза — атомарная строка рядом с
  каждым маркером; таймер не блокирует горячий путь и очередь.

## 3. Тестовая модель и контракты

- [x] 3.1 fakeStore: состояние плейсхолдера (Dehydrate-флаг переводит состояние), реакция
  open/delete де-гидратированного файла (требуют FETCH). — ЗАКРЫТО иначе (решение apply
  12.12): ремонт P2 не меняет fake-модель фильтра — расширение не потребовалось;
  юнит-контракт ремонта — инвариант порядка T-серии (см. 3.2).
- [x] 3.2 Реестр FETCH-сессий с живостью: каждая сессия достигает терминала за N шагов
  без close-уведомления; инвариант TearDown «нет открытых FETCH-сессий»
  (семейство newFetchProbeProvider). — Семейство расширено до newFetchOrderProvider
  (fetch_test.go): обёртки orderStore/orderIngestStore/orderBackend журналят порядок;
  T-A/T-B/T-C + F3 TestFetchPoolTearDownNoActiveSessions (ActiveFetch==0, без утечек).
- [ ] 3.3 F1: FETCH без close терминален за N шагов. F2: сессия без владельца не оставляет
  Pending в needsResize. F3: TearDown-инвариант зелёный. F4: читательская сессия по-прежнему
  коммитится на close (регрессия сценария «Закрытие, плейсхолдер остался in-sync»).
  F5: cleanup-обработка 0x80070194 идемпотентна (revert-ошибка не абортит teardown).
  — F1–F4 ЗАКРЫТЫ 12.12: F1 TestFetchProbeAsyncTerminalWithoutClose (gate в фактах —
  handler терминален при блокированной пробе); F2 TestFetchProbeErrorStillTransfers
  (адаптирован под асинхронную пробу); F3 TestFetchPoolTearDownNoActiveSessions;
  F4 — close-commit тесты зелёные без правок семантики (запись заводится напрямую в
  fixture; сквозной chain адаптирован ожиданием async-записи). F5 — ОТЛОЖЕНО: cleanup
  0x80070194 вне ремонта P2 (отдельная задача).

## 4. Приёмка

- [x] 4.1 go build ./... ; go vet ./... ; go test ./... — зелёные (включая весь
  fetch/commit/guard-контракт 1473d028: probe ×5, close-commit ×5, guard ×6,
  finalize-declared ×4, сквозной chain). — Канон apply (Windows, без CGO):
  `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .` OK;
  vet с теми же тегами ./pkg/cfprovider/... OK; полный `go test -tags …
  ./pkg/cfprovider/...` — 408 PASS. Пометка: `go test -race` на пакете падает на
  init (checkptr в pkg/win/sid.go GetCurrentUID, x/sys getSidSubAuthorityCount) —
  воспроизводится на чистом 576fdbb0, к ремонту отношения не имеет.
- [ ] 4.2 Стенд (полный цикл, движок после фикса): rm never-opened populate-плейсхолдера
  мгновенный; rm после выгрузки мгновенный; `outcome=propagated`; hydrate-стат на rm не
  растёт; удаление через Explorer; регрессия гидрации читателем (сценарий probe 1
  fetch-commitment воспроизводится как раньше).
- [x] 4.3 Валидация `openspec validate cfapi-delete-fetch-terminal --strict`.

## Definition of Done

1.1-3.3 закрыты; 4.1/4.2/4.3 зелёные; park-point назван фактами лога (не догадкой);
F4-регрессия зелёная; клин-плейсхолдеры стенда не требуются для приёмки (только reboot
между прогонами при необходимости).
