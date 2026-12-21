# domain-outbox Delta

## MODIFIED Requirements

### Requirement: Event path reconstruction

The system SHALL reconstruct the full POSIX path for each event by walking up the parent chain (attribute lookup + directory entry scan) from the event's inode. When the parent or name cannot be resolved, the `path` field SHALL be empty rather than partial.

Реконструкция SHALL останавливаться на корне движка и SHALL NOT разрешать имена выше него: путь события — относительно корня движка (корень тома для не-chroot движка, subdir для chroot-движка; координатный контракт — требование «Event model»).

The path climb performed by `reconstructPath` in `redisMeta` SHALL resolve every ancestor of the entry, from the parent up to the session root (`m.root` or `RootInode`), using `doGetAttr` and `doReaddir`. The result of the climb SHALL be either canonical (every ancestor resolved up to the session root) or empty. A partial path — a suffix of the canonical path produced by a climb interrupted before the session root — SHALL NEVER be returned or published.

A climb read (`doGetAttr` or `doReaddir`) that fails with a transient error SHALL be retried. Retries SHALL be bounded: at most `climbRetryPerRead` retries per read and at most `climbRetryPerClimb` retries per climb, with a backoff (`climbRetryBackoff`, doubling for each next retry) before each retry. A read that fails with a not-found error (`syscall.ENOENT`) SHALL NOT be retried. Reads SHALL NOT be retried once the caller's context is done. A read that still fails after its retries SHALL interrupt the climb.

When the climb is interrupted — by a read error after retries, an ancestor that is not a directory, a zero grandparent, a name missing from the parent's entries, or an empty resolved name — `reconstructPath` SHALL return an empty string, and the mutation SHALL commit with an event whose `path` is empty (Requirement «Failed path reconstruction does not fail the mutation»).

An entry whose parent is the session root or `RootInode` SHALL resolve to `/name` without any climb read. An entry whose parent is `TrashInode` SHALL resolve to an empty path without any climb read and SHALL NOT be treated as an interrupted climb.

The climb and its retries SHALL run before the mutation's watch transaction; no climb read SHALL run inside a watch transaction callback (Requirement «No shared-client reads inside watch transaction callbacks»).

`doBatchUnlink` SHALL resolve the path of the parent directory once per batch and reuse it for every entry of the batch.

Verified-by: pkg/meta/redis_event_chroot_test.go::TestChrootedRenamePublishesSubdirBothPaths
Verified-by: pkg/meta/redis_event_climb_test.go::TestReconstructPathNeverReturnsPartialPath
Verified-by: pkg/meta/redis_event_climb_test.go::TestReconstructPathTransientGetAttrFailureIsRetried
Verified-by: pkg/meta/redis_event_climb_test.go::TestReconstructPathTransientReaddirFailureIsRetried
Verified-by: pkg/meta/redis_event_climb_test.go::TestReconstructPathRetryExhaustionIsEmpty
Verified-by: pkg/meta/redis_event_climb_test.go::TestReconstructPathNotFoundIsNotRetried
Verified-by: pkg/meta/redis_event_climb_test.go::TestReconstructPathRootAndTrashShortCircuit
Verified-by: pkg/meta/redis_event_climb_test.go::TestReconstructPathCancelledContextStopsRetries
Verified-by: pkg/meta/redis_event_climb_test.go::TestDoBatchUnlinkResolvesParentPathOnce
Verified-by: pkg/meta/redis_watch_guard_test.go::TestWatchGuardAST

#### Scenario: Unresolvable path yields empty path

Детерминированная форма инцидента: до подъёма запись директории-предка удалена из entries её родителя (например, параллельной мутацией), поэтому имя предка отсутствует в doReaddir родителя.
- **WHEN** выполняется мутация (doUnlink, doBatchUnlink или doRmdir) файла или директории, чей подъём прерывается до достижения m.root/RootInode
- **THEN** reconstructPath возвращает пустую строку, а не суффикс пути
- **AND** мутация коммитится
- **AND** опубликованное событие содержит пустой path

#### Scenario: Transient read failure is retried
- **WHEN** вызов doGetAttr (или doReaddir) в подъёме возвращает транзиентную ошибку, а его повтор завершается успешно
- **THEN** подъём продолжается, и reconstructPath возвращает канонический путь
- **AND** счётчик прерванных подъёмов не меняется, счётчик восстановлений после повтора увеличивается на 1

#### Scenario: Retry exhaustion yields empty path
- **WHEN** чтение возвращает транзиентную ошибку и при повторе, и лимит повторов на чтение исчерпан
- **THEN** подъём прерывается, и reconstructPath возвращает пустую строку
- **AND** мутация коммитится, событие публикуется с пустым path
- **AND** счётчик стадии чтения (climbStageGetAttr или climbStageReaddir) увеличивается на 1

#### Scenario: Not-found read is not retried
- **WHEN** doGetAttr возвращает syscall.ENOENT
- **THEN** чтение выполняется ровно один раз, повторов нет
- **AND** reconstructPath возвращает пустую строку, счётчик climbStageGetAttr увеличивается на 1

#### Scenario: Interrupted climb never yields partial path
- **WHEN** подъём прерывается по структурной причине: предок не директория, grandparent == 0, имя inode отсутствует в entries родителя, разрешённое имя пусто
- **THEN** reconstructPath возвращает пустую строку в каждом из четырёх случаев

#### Scenario: Entry directly under the session root
- **WHEN** родитель entry равен m.root или RootInode
- **THEN** путь равен /name, обращения к doGetAttr и doReaddir отсутствуют

#### Scenario: Entry under TrashInode
- **WHEN** родитель entry равен TrashInode
- **THEN** путь пуст, обращения к doGetAttr и doReaddir отсутствуют, счётчики прерванных подъёмов не меняются

#### Scenario: Cancelled context stops retries
- **WHEN** чтение завершается ошибкой, а контекст вызывающей мутации уже отменён
- **THEN** повторов нет (выполняется ровно одно чтение), reconstructPath возвращает пустую строку

#### Scenario: Batch unlink resolves the parent path once
- **WHEN** doBatchUnlink вызывается для батча из N entries с общим родителем parent
- **THEN** подъём для parent выполняется один раз: число обращений к doGetAttr и doReaddir не зависит от N
- **AND** каждое опубликованное событие батча содержит путь <путь parent>/<name>

#### Scenario: Chrooted engine path is relative to its root

- **WHEN** движок с корнем «/sub» переименовывает «/sub/a/b» в «/sub/a/c»
- **THEN** событие DirMoved несёт `subdir` = «/sub», `old_path` = «/a/b», `path` = «/a/c»

#### Scenario: Climb retries stay outside watch callbacks
- **WHEN** подъём выполняет повторы чтений
- **THEN** все обращения к общему клиенту Redis выполняются до входа в watch-транзакцию мутации; TestWatchGuardAST проходит

## ADDED Requirements

### Requirement: Unresolved path climb observability

When the path climb is interrupted before the session root, `redisMeta` SHALL increment the failure counter of the stage where the climb stopped and SHALL emit a WARN log record carrying the session root inode, the parent inode, the entry name, the stage, the number of read attempts and the underlying error.

WARN records SHALL be rate-limited to at most one record per stage per `climbWarnInterval`. Records suppressed by the rate limit SHALL be counted per stage, and the count SHALL be reported in the next emitted record for that stage. Every interrupted climb, emitted or suppressed, SHALL be logged at DEBUG level.

When a climb read succeeds after a retry, `redisMeta` SHALL increment the retry-recovery counter.

Entries whose parent is `TrashInode` and entries directly under the session root SHALL NOT be counted as interrupted climbs.

Verified-by: pkg/meta/redis_event_climb_test.go::TestReconstructPathFailureCountersPerStage
Verified-by: pkg/meta/redis_event_climb_test.go::TestReconstructPathFailureWarnThrottled
Verified-by: pkg/meta/redis_event_climb_test.go::TestReconstructPathTransientGetAttrFailureIsRetried

#### Scenario: Failure is counted per stage
- **WHEN** подъём прерывается на стадии climbStageReaddir
- **THEN** счётчик climbStageReaddir увеличивается на 1, счётчики остальных стадий не меняются

#### Scenario: Warn is rate-limited per stage
- **WHEN** два подъёма прерываются на одной и той же стадии в пределах climbWarnInterval
- **THEN** WARN-запись выдаётся только для первого
- **AND** счётчик подавленных записей этой стадии равен 1 и попадает в следующую выданную запись
- **AND** прерывание на другой стадии выдаёт собственную WARN-запись

#### Scenario: Retry recovery is counted
- **WHEN** чтение завершается ошибкой, а повтор — успешно
- **THEN** счётчик восстановлений после повтора увеличивается на 1, счётчики прерванных подъёмов не меняются
