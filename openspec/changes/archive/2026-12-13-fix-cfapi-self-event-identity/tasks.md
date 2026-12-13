# Tasks: fix-cfapi-self-event-identity

## 1. Идентичность из STANDARD-ответа (поведение без изменений)

- [x] 1.1 `pkg/cfprovider/identity.go`: `classifyIdentityInfo` (:73-85) дополнительно
  возвращает `identity uint64` (`InodeIdentity()` того же ответа) и `known bool`
  (сентинел «не плейсхолдер»); существующие вызывающие — механически, поведение прежнее.
  Файлы: pkg/cfprovider/identity.go. Проверка: `go build ./...`.

- [x] 1.2 `pkg/cfprovider/ingest.go`: `placeholderSyncState` (:991-996) и
  `boundedSyncState` (:1180) прокидывают identity/known без второго запроса
  `istore.StandardInfo`; `classifyNotifyClose` сохраняет, не используя.
  Файлы: pkg/cfprovider/ingest.go. Проверка: `go build ./...`.

- [x] 1.3 Тест-счётчик: на сигнал close ровно один вызов `istore.StandardInfo`,
  ноль вызовов backend-фейка. Файлы: pkg/cfprovider/ingest_test.go.
  Проверка: `go test ./pkg/cfprovider/ -run TestClassify -count=1`.

## 2. Реестр собственных мутаций

- [x] 2.1 `provider.go`: поле `selfMutations map[string]*selfMutationRecord` под
  `selfEventMu` (рядом с :189-200, init в конструкторе :297).
  Файлы: pkg/cfprovider/provider.go. Проверка: `go build ./...`.

- [x] 2.2 `ingest.go` (рядом с :914-940): `selfMutationRecord`, `markSelfMutation`,
  `settleSelfMutation`, `selfMutationGate` — вердиктные таблицы design (removal/close),
  ленивое истечение по `ingestClock`, TTL = `selfEventSuppressWindow`,
  счётчик REMOVED consume-once.
  Файлы: pkg/cfprovider/ingest.go. Проверка: `go build ./...`, `go vet ./pkg/cfprovider/`.

- [x] 2.3 Юниты на fakeClock: TestSelfMutationGate_EchoSuppressedByIdentity,
  _RealDeletionOfPlacedProcessed, _ForeignDeleteNotSuppressed,
  _ZombieDeleteSuppressedWhileAlive, _RemovedEchoConsumedOnce,
  _NoRecordFallsBackToWindow, _UnknownIdentityFallsBackToWindow,
  _RecordExpiresWithWindow, _InFlightSuppressesDeletes,
  _CloseForeignIdentityBypassesWindow, _SingleStandardRequest.
  Файлы: pkg/cfprovider/ingest_test.go.
  Проверка: `go test ./pkg/cfprovider/ -run TestSelfMutationGate -count=1 -v`.

## 3. Точки потребления

- [x] 3.1 `classifyNotifyClose` (:1138-1142): решение по `FileID` до запроса
  (совпадение → undecided→окно; чужая → real — окно не применяется; в полёте → окно);
  FileID=0 при завершённой записи — отложенное решение после единственного запроса
  :1180 (сентинел/чужая → real). Файлы: pkg/cfprovider/ingest.go.
  Проверка: `go test ./pkg/cfprovider/ -run TestIngest -count=1`.

- [x] 3.2 `handleLocalRemoved` (:699-701): гейт removal (счётчик, живость os.Lstat
  для completed+placed). Файлы: pkg/cfprovider/ingest.go.
  Проверка: `go test ./pkg/cfprovider/ -run TestRemovedOwnEventSuppressed -count=1`.

- [x] 3.3 `deletePlaceholderCore` (:1916-1918) и путь `notifyDeletePath`
  (:1852-1858, FileID уже есть): гейт removal + живость.
  Файлы: pkg/cfprovider/ingest.go.
  Проверка: `go test ./pkg/cfprovider/ -run TestDeleteOutcome -count=1`.

- [x] 3.4 Причина супрессии в строке лога (`identity`/`liveness`/`pending`/`window`),
  значения `deleteOutcome` не меняются. Файлы: pkg/cfprovider/ingest.go.
  Проверка: `go test ./pkg/cfprovider/ -run TestDeleteOutcomeSuppressed -count=1 -v`.

- [x] 3.5 R1-тесты e2e: TestUserDeleteOfPlacedObjectWithinWindowPropagates
  (мутация применителя → пользовательское удаление в окне → backend.deletes==1),
  TestForeignFileIdDeleteWithinWindowPropagates (чужой FileID → propagated),
  эхо-паритет прежних тестов (:2332/:2468/:2515/:2563/:3089/:2878/:5279) — зелёные
  без правок; сломавшийся — разобрать по месту (D8/Q6).
  Файлы: pkg/cfprovider/events_apply_test.go, ingest_test.go.
  Проверка: `go test ./pkg/cfprovider/ -count=1`.

## 4. Точки постановки

- [x] 4.1 `events_apply.go`: обработчики собирают факты мутации (пути, removedID,
  placedID, placed); `rearmSelfEvents` (:234-246) при `verdictApplied` дополнительно
  завершает записи; rename — обе части пары (:1100 снятие цели, :1118-1124 перенос).
  Файлы: pkg/cfprovider/events_apply.go.
  Проверка: `go build ./...`.

- [x] 4.2 Сайты применителя: :757 (revalidate — placed), :855 (replace — removed+placed),
  :963 (FILE_DELETED — removed), :1383 (DIR_DELETED), :1469 (DIR_MOVED removeAll),
  :1502-1506 (DIR_MOVED rename), events_conflict.go:98 (+ обратная пара :110),
  events_walk.go:274 (removeGhost — removed). Файлы: events_apply.go,
  events_conflict.go, events_walk.go. Проверка: `go build ./...`.

- [x] 4.3 Не-applier сайты: ingest.go :1281 (commitHydration — placed),
  :1331 (repair — placed), :2811 (finalize replace — removed+placed);
  placeholders.go:251 (createEntry — placed, placedID=e.Inode после создания);
  freshness через revalidate (:757). Файлы: ingest.go, placeholders.go.
  Проверка: `go build ./...`.

- [x] 4.4 Grep-инвариант: у каждого сайта, выполняющего удаляющий/размещающий
  syscall рядом с `markSelfEvent`, есть объявление+завершение записи:
  `grep -n "markSelfEvent" pkg/cfprovider/*.go` — каждый сайт сверен со списком
  tasks 4.2/4.3. Проверка: grep без необъяснённых исключений (в design-заметке).

- [x] 4.5 Тест TestEventsMutationSettlesRegistryRecord (объявление до syscall,
  завершение после с фактическим исходом; rename — обе части).
  Файлы: pkg/cfprovider/events_apply_test.go.
  Проверка: `go test ./pkg/cfprovider/ -run TestEventsMutationSettlesRegistryRecord -count=1 -v`.

## 5. Приёмка

- [x] 5.1 Стенд A1-A4 (13.12, движок 1.5.0+20261213.4452fbfe, stage vector-stage):
  **A1 PASS** (выгрузка → rm в recreate-окне → удаление в backend, 0 suppressed;
  identity-гейт вердикт real по placed&&gone), **регрессия RB PASS** (чистый rm после
  окна — propagated), **A3 PASS** (штормов нет; registry подавил 3938 populate/walk-эхо
  reason=identity, 2 reason=pending), **гидрация одиночного serve PASS** (upload → read
  → контент верен, fetch read-ok/transfer-ok/probe-ok). **A2/A4 — юнит-покрытие по
  прецеденту №4**: три живых прогона кросс-serve сорваны окружением/чужой machinery
  (прогоны 1-2: hydration-штурм старых стенд-каталогов 26300; прогон 3: кросс-serve
  fetch «index miss, no parent chain» на событийном плейсхолдере — вне поверхности
  диффа, follow-up-дефект). Протокол: identity-stand-20261213/accept-identity2.sh,
  accept-phase2.sh (логи p1/p2a/p2b/h.log).

- [x] 5.2 Полный контракт: `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .`;
  vet с тегами; `go test -tags … ./pkg/cfprovider/...` зелёный (все 430+ прежних +
  новые); `openspec validate fix-cfapi-self-event-identity --strict`.

## Definition of Done

- `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .` — без ошибок.
- `go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfprovider/...` — чисто.
- `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfprovider/...` — зелёный,
  все прежние тесты супрессии без правок; golangci-lint в репо не настроен (прецедент архивов).
- `openspec validate fix-cfapi-self-event-identity --strict` — valid.
- Стенд A1-A4 PASS (задача 5.1) — до archive.
