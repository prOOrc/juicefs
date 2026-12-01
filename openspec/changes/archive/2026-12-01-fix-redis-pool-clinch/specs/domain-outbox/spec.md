## MODIFIED Requirements

### Requirement: Event emission from meta operations

The `redisMeta` engine SHALL publish events for the following operations, writing each event into
the same Redis pipeline as the metadata mutation: `doMknod` → `FileCreated` or `DirCreated`
(with `mode & 0777`), `doUnlink` → `FileDeleted`, `doRmdir` → `DirDeleted`, `doRename` →
`FileMoved` or `DirMoved`, `doWrite`/`doFallocate` → `FileWritten` (with resulting file length).
Event emission SHALL be a no-op when the outbox is disabled or not configured. Events for inodes
at or above `TrashInode` SHALL NOT be published.

Путь события (`reconstructPath` для `FileWritten`; оба пути — старый и новый — для Moved) и
снимок xattr `s3-meta` SHALL вычисляться ДО входа в мета-транзакцию (`m.txn`/`rdb.Watch`),
вне watch-колбэка, и только при включённом outbox. Внутри watch-колбэков (txf-замыкания)
чтения общим клиентом (`rdb.Get`/`rdb.HScan`/`rdb.HGet` и иные вызовы не по конну транзакции)
для эмиссии событий ЗАПРЕЩЕНЫ — в колбэке выполняются только операции по конну транзакции
(`tx.*`, `pipe.*`) и XADD события через pipeline транзакции. При выключенном outbox эмиссия
SHALL выполнять ноль дополнительных чтений общим клиентом — ни реконструкции пути, ни снимка
xattr. JSON эмитированных событий SHALL остаться совместимым с прежней версией (состав и
формат полей — как в требовании «Event model», включая omitempty-семантику пустого пути).

Эмиссия каждого события по-прежнему SHALL заполнять `uuid` (генерация `uuid.New`) и `mtime`
(Unix nanoseconds, вычисляемый из `Attr.Mtime` — секунды — и `Attr.Mtimensec`). Эмиссия Moved
SHALL включать снимок xattr `s3-meta` (whitelist), вычисленный до транзакции.
`doSetXattr`/`doRemoveXattr` событий НЕ эмитируют; новые типы событий для xattr-операций
не вводятся.

#### Scenario: Rename of a directory publishes DirMoved

- **WHEN** `doRename` moves a directory entry from `(parentSrc, nameSrc)` to `(parentDst, nameDst)`
- **THEN** exactly one `DirMoved` event SHALL be added to the pipeline with the directory inode, destination parent/name and both reconstructed paths

#### Scenario: Outbox disabled suppresses all events

- **WHEN** the outbox is not enabled (`--outbox-enabled` absent)
- **THEN** meta operations SHALL complete without any XADD to the outbox stream

#### Scenario: Outbox disabled performs zero extra client reads

- **WHEN** the outbox is not enabled и выполняется `doWrite` над inode с непустым деревом предков
- **THEN** ни одно чтение общим клиентом, вызванное эмиссией события (реконструкция пути —
  `GET` inode/родителей, `HSCAN` родительских каталогов, `HGET` xattr), не выполняется:
  счётчик команд redis-соединения не содержит команд эмиссии сверх команд самой мутации

#### Scenario: UUID is generated for every emitted event

- **WHEN** выполняется любая из перечисленных meta-операций при включённом outbox
- **THEN** событие в стриме содержит непустой `uuid`

#### Scenario: Write event carries mtime in nanoseconds

- **WHEN** `doWrite` выполняется при включённом outbox
- **THEN** событие `FileWritten` содержит `mtime`, равный Unix-времени записи в наносекундах
  (`Attr.Mtime`×10⁹ + `Attr.Mtimensec`)

#### Scenario: Rename publishes s3-meta snapshot

- **WHEN** `doRename` выполняется при включённом outbox и inode-источник имеет xattr `s3-meta`
- **THEN** эмитированное событие Moved содержит `xattrs["s3-meta"]` с исходным значением, а
  трансформация FilterEvent moved-from-tmp → Created сохраняет `xattrs`

#### Scenario: No s3-meta means omitted xattrs

- **WHEN** `doRename` выполняется при включённом outbox и xattr `s3-meta` у inode отсутствует
- **THEN** поле `xattrs` в JSON события отсутствует (omitempty)

#### Scenario: Xattr operations emit nothing

- **WHEN** выполняются `doSetXattr` или `doRemoveXattr`
- **THEN** в outbox-стрим не добавляется ни одного события

#### Scenario: Failed path reconstruction does not fail the mutation

- **WHEN** вычисление пути события до транзакции завершилось ошибкой (путь `""`)
- **THEN** мета-мутация коммитится штатно; событие при включённом outbox эмитируется с
  omitempty-семантикой пустого пути (как прежде), при выключенном — не эмитируется

#### Scenario: Deep-path writes commit without pool timeouts under pressure

- **WHEN** параллельные мутации с глубиной пути ≥ 12 выполняются против redis-меты с пулом
  из 2 соединений и PoolTimeout 300ms (репро-стенд инцидента)
- **THEN** ни одна мутация не завершается ошибкой «connection pool timeout», вызванной
  эмиссией событий, и все события добавлены в pipeline своих транзакций

Verified-by: pkg/meta/redis_event_test.go::TestRedisRenamePublishesDirMoved
Verified-by: pkg/meta/redis_event_test.go::TestRedisRenamePublishesFileMoved
Verified-by: pkg/meta/redis_event_test.go::TestRedisRenameTopLevelDirExactPaths
Verified-by: pkg/meta/redis_event_test.go::TestEventUUIDGenerated
Verified-by: pkg/meta/redis_event_test.go::TestWritePublishesMtime
Verified-by: pkg/meta/redis_event_test.go::TestRenamePublishesS3MetaSnapshot
Verified-by: pkg/meta/redis_event_test.go::TestSetXattrEmitsNoEvent
Verified-by: pkg/meta/pool_defaults_test.go::TestOutboxDisabledZeroCost
Verified-by: pkg/meta/pool_clinch_test.go::TestRedisPoolClinch

## ADDED Requirements

### Requirement: No shared-client reads inside watch transaction callbacks

The `redisMeta` engine SHALL NOT perform reads through the shared client для эмиссии событий, и
прямые вызовы общего клиента/энжина (`rdb.*`/`en.*` — включая `m.rdb.Get`, `m.en.doGetAttr`,
`m.en.doReaddir`/`hscan`, `reconstructPath`, `snapshotWhitelistedXattrs`) SHALL NOT выполняться
внутри замыканий, передаваемых в `rdb.Watch` (txf-колбэки мутаций `doWrite`, `doMknod`,
`doUnlink`, `doRmdir`, `doRename`, `doFallocate`, `doBatchUnlink` и транзакции локов
`redis_lock.go`). Запрет SHALL проверяться AST-гвард тестом по `pkg/meta/redis*.go`, который
падает при появлении прямого запрещённого вызова внутри watch-замыкания (включая вложенные
лямбды); транзитивные вызовы пре-существующих `m.*`-хелперов вне forbidden-списка —
документированная слепая зона гварда. Исключения (пре-существующие, вне пути инцидента,
follow-up change отдельным циклом): резолвы регистра имени `resolveCase` — выполняются только
в CaseInsensi-режиме; транзитивные чтения ACL и счётчиков — `m.Access` в `doBatchUnlink`
(при родителе с access-ACL → `doGetFacl`/`getACL` → `rdb.Get`/`HGet`) и
`insertACL`/`incrCounter` в `doSetFacl`/`doStoreToken` (→ `rdb.IncrBy`/`TxPipelined`);
AST-гвард их сознательно не запрещает.

#### Scenario: AST guard passes on the fixed tree

- **WHEN** AST-гвард тест выполняется по `pkg/meta/redis*.go`
- **THEN** в замыканиях `Watch`/`txn` не найдено ни одного вызова общего клиента
  (`rdb.*` вне `tx.*`/`pipe.*`, `reconstructPath`, `doGetAttr`, `doReaddir`, `hscan`,
  `snapshotWhitelistedXattrs`) — тест зелёный

#### Scenario: AST guard fails on a nested-borrow regression

- **WHEN** в txf-замыкание `doWrite` добавлен вызов `m.rdb.Get` (или `reconstructPath`)
- **THEN** AST-гвард тест падает с указанием файла и строки нарушения

Verified-by: pkg/meta/redis_watch_guard_test.go::TestWatchGuardAST
