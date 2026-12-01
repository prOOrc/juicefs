## MODIFIED Requirements

### Requirement: Redis stream writing

Each event SHALL be appended to the configured Redis stream (default name `juicefs:outbox`) as a single field `data` containing the JSON payload. The pipeline SHALL follow the append with `XTRIM MAXLEN` carrying the configured trim length only when the configured trim length is greater than zero, bounding the stream to the configured maximum length. При `TrimMaxLen <= 0` команда усечения SHALL NOT ставиться в конвейер, и длина потока SHALL оставаться равной числу опубликованных записей. Справка флага `--trim-max-len` SHALL оставаться дословно `Maximum length of the Redis stream (0 to disable trimming)`. The dead-letter stream name SHALL be `<stream>:dead`.

#### Scenario: Stream is bounded after each write

- **WHEN** an event is added to the stream with a trim length greater than zero
- **THEN** the same pipeline SHALL also trim the stream to the configured maximum length

#### Scenario: TrimMaxLen=0 — поток не усекается

- **WHEN** outbox с `TrimMaxLen = 0` публикует 5 событий в поток, уже содержащий 5 записей
- **THEN** `XLEN` потока равно 10
- **AND** в конвейере публикации нет команды `XTRIM`

#### Scenario: TrimMaxLen=0 — пакетная публикация

- **WHEN** outbox с `TrimMaxLen = 0` публикует события пакетным вариантом
- **THEN** длина потока равна числу опубликованных записей

#### Scenario: TrimMaxLen=2 — усечение как раньше

- **WHEN** outbox с `TrimMaxLen = 2` публикует 5 событий
- **THEN** `XLEN` потока равно 2

#### Scenario: Справка не меняется

- **WHEN** прочитан usage флага `--trim-max-len` команды `juicefs outbox`
- **THEN** он дословно равен `Maximum length of the Redis stream (0 to disable trimming)`

Verified-by: pkg/meta/redis_outbox_test.go::TestOutboxTrimMaxLenZeroKeepsStream
Verified-by: pkg/meta/redis_outbox_test.go::TestOutboxTrimMaxLenZeroBatchKeepsStream
Verified-by: pkg/meta/redis_outbox_test.go::TestOutboxTrimMaxLenPositiveTrims
Verified-by: cmd/outbox_test.go::TestOutboxTrimMaxLenUsageUnchanged
