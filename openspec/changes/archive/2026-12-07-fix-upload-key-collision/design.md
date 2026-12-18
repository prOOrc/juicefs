# Design: fix-upload-key-collision

## Context

`ingestTask{fsPath, local, key}` строится в семи точках `pkg/cfprovider`. Поле `key` — ключ
коалесцирования и блокировок, документированный как «lower fsPath» (`selfEventSuppressed`,
`ingest.go:574-577`; `markSelfEvent`, `:592-594`). Четыре точки сверки передают туда имя без
каталога:

```go
// pkg/cfprovider/walk.go:644 и :675 (RunLocalScan)
p.queueUpload(ingestTask{fsPath: rel, local: local, key: strings.ToLower(name)})

// pkg/cfprovider/reconcile.go:112 и :126 (reconcileDir); low — нижний регистр имени,
// ключ карты presentNames
p.queueUpload(ingestTask{fsPath: rel, local: local, key: low})
```

Потребители ключа:

- коалесер — `pending[task.key]` / `tasks[task.key] = task` (`ingest.go:536-537`), выпуск
  `db.out <- tasks[key]` (`:552`);
- `runIngest` — `p.uploadPathLock(task.key)` (`ingest.go:1246`), `p.trackUpload(task.key, h)`
  (`:1249`).

## Goals / Non-Goals

**Goals:** ключ задания одинаков во всех точках постановки и равен полному относительному пути
в нижнем регистре; одноимённые записи разных каталогов не схлопываются; правка меньше
десятка строк с тестами.

**Non-Goals:** хелпер построения ключа; изменение дебаунсера; изменение `queueUpload`;
борьба с коллизиями регистра (одна и та же запись, обратившая регистр имени, — вне рамок:
Windows не различает такие записи в одном каталоге).

## Decisions

### D1. Формат ключа — `strings.ToLower(rel)`

`rel` — fs-путь записи с ведущим `/` (`fsJoin(dir, orig)` в `reconcileDir`; относительный
путь локальной записи в `RunLocalScan`), тот же идентификатор, который кладётся в `fsPath`.
Он совпадает с ключами `freshness.go:188`, `ingest.go:727/738`, `journal.go:690`, поэтому
задания одной записи, поставленные сверкой и watcher-событием, теперь схлопываются корректно
(сегодня «имя» и «полный путь» одной записи — разные ключи, второе задание доходило до
`runIngest` и снималось там повторной классификацией «already in sync»).

### D2. Четыре правки литералом

```go
// pkg/cfprovider/walk.go:644
p.queueUpload(ingestTask{fsPath: rel, local: local, key: strings.ToLower(rel)})
// pkg/cfprovider/walk.go:675
p.queueUpload(ingestTask{fsPath: rel, local: local, key: strings.ToLower(rel)})
// pkg/cfprovider/reconcile.go:112
p.queueUpload(ingestTask{fsPath: rel, local: local, key: strings.ToLower(rel)})
// pkg/cfprovider/reconcile.go:126
p.queueUpload(ingestTask{fsPath: rel, local: local, key: strings.ToLower(rel)})
```

`low` остаётся ключом карты `hub`/`presentNames` — его роль в сравнении имён не меняется.
`name` в `RunLocalScan` остаётся именем записи листинга — используется дальше по коду.

### D3. Тесты

- `TestLocalScanQueuesUploadKeyedByPath` (`events_walk_test.go`): расширение стенда
  `TestRunLocalScanQueuesPlainAndOutOfSync` (`events_walk_test.go:249`) — в корне `a/doc.txt`
  (plain) и `b/doc.txt` (плейсхолдер вне in-sync); после `RunLocalScan` перехваченные задания
  содержат два ключа `/a/doc.txt` и `/b/doc.txt`.
- `TestReconcileQueuesUploadKeyedByPath` (`reconcile_test.go`): по образцу
  `TestReconcileOutOfSyncPlaceholderQueued` (`reconcile_test.go:55`) и
  `TestReconcilePlainFileQueued` (`:150`) — два каталога с одноимённой записью, два задания
  с ключами полного пути.
- `TestDebouncerKeepsSameNameInDifferentDirs` (`ingest_test.go`): два `submit` с ключами
  `/a/doc.txt` и `/b/doc.txt` до истечения delay — в `out` выходят оба задания (регрессия
  «последний выиграл» на уровне коалесера, без стенда провайдера).

Существующие тесты, которые фиксируют старый ключ-имя, на apply сверяются по фактуре: в
`ingest_test.go` ключи задач задаются литералом (`key: "/new.txt"`, `:640` и далее) и от кода
сверки не зависят — правок ожиданий не предвидится.

## Risks / Trade-offs

- [Коалесинг «сверка + watcher» по одной записи теперь реален] → это желаемое поведение:
  второе задание той же записи откладывает дедлайн и выгружает последнюю версию одним
  заданием; прежде второе задание снималось в `runIngest` повторной классификацией.
- [Переключение ключа меняет адресацию `uploadPathLock` между старым и новым кодом в одном
  процессе] → невозможно: процесс одного образа, смешанных заданий нет.
- [Журнал: `queueUpload` при переполнении кладёт `OpUpload` с `Path: task.fsPath`, не с key]
  → журнал от ключа не зависит, поведение не меняется.

## Migration Plan

Отдельного нет: правка совместима с любым состоянием state-dir, откат — реверс коммита.

## Open Questions

- (нет блокирующих)
