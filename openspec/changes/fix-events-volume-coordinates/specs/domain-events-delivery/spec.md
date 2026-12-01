## MODIFIED Requirements

### Requirement: Delivery scoped to the session subtree

Мост SHALL доставлять только события по путям внутри поддерева сеанса, приводя путь к системе координат сеанса (относительно корня маунта). Путь вне поддерева SHALL NOT раскрываться клиенту.

Записи outbox несут пути (`path`, `old_path`) в системе координат писателя — относительно его
`subdir` (координатный контракт — domain-outbox). Мост SHALL до применения предикатов поддерева
и авторизации приводить `path` и `old_path` каждой записи к объёмным координатам: при непустом
`subdir` — присоединением `subdir` как объёмно-абсолютного префикса к пути писателя с
нормализацией; при пустом `subdir` путь SHALL использоваться без изменений. Пустой путь SHALL
оставаться пустым. Предикаты поддерева и авторизации SHALL вычисляться только над объёмными
координатами. Шаблон кадра, отправляемого подписчику, SHALL строиться из объёмных координат
записи, а не из путей писателя.

#### Scenario: Event inside

- **WHEN** опубликовано событие по пути `/u/1/docs/a.txt`, поддерево сеанса `/u/1`
- **THEN** подписка получает событие с `path = /docs/a.txt`

#### Scenario: Event outside

- **WHEN** опубликовано событие по пути `/u/2/docs/a.txt`, поддерево сеанса `/u/1`
- **THEN** подписка не получает события

#### Scenario: Move out of the subtree synthesizes a deletion

- **WHEN** каталог `/u/1/docs` перенесён в `/u/2/docs`
- **THEN** подписка получает `WATCH_EVENT_TYPE_DIR_DELETED` с `path = /docs`, `old_path = ""`, `parent = 0`, `name = ""`
- **AND** путь `/u/2/docs` отсутствует во всех кадрах

#### Scenario: Move into the subtree synthesizes a creation

- **WHEN** файл `/u/2/a.txt` перенесён в `/u/1/docs/a.txt`
- **THEN** подписка получает `WATCH_EVENT_TYPE_FILE_CREATED` с `path = /docs/a.txt`, `old_path = ""`, `parent` и `name` нового расположения

#### Scenario: Move with both sides outside is dropped

- **WHEN** файл `/u/2/a.txt` перенесён в `/u/3/a.txt`
- **THEN** подписка не получает события

#### Scenario: Mount root moved away

- **WHEN** каталог `/u/1` (корень маунта) перенесён в `/u/9`
- **THEN** подписка получает `WATCH_EVENT_TYPE_DIR_DELETED` с `path = /`

#### Scenario: Empty path dropped

- **WHEN** запись outbox имеет пустой `path`, либо перенос имеет пустой `old_path`
- **THEN** запись не доставляется ни одной подпиской

#### Scenario: Other volume dropped

- **WHEN** мосту задан том `V` и запись имеет `volume != V`
- **THEN** запись не доставляется ни одной подпиской

#### Scenario: Writer subdir rebased to volume coordinates

- **WHEN** запись outbox содержит `subdir` = «/u/1» и `path` = «/docs/a.txt» (писатель с корнем «/u/1»)
- **THEN** мост трактует путь как объёмный «/u/1/docs/a.txt» до предикатов поддерева и авторизации
- **AND** подписчик сеанса с корнем «/u/1» получает событие с путём «/docs/a.txt»

#### Scenario: Writer subdir outside the session subtree

- **WHEN** запись outbox содержит `subdir` = «/u/2» и `path` = «/docs/a.txt»
- **AND** подписчик имеет корень «/u/1»
- **THEN** событие отбрасывается как вне поддерева
- **AND** клиенту ничего не отправляется, путь «/u/2/docs/a.txt» не раскрывается

#### Scenario: Writer subdir on a move

- **WHEN** запись перемещения содержит `subdir` = «/u/1», `old_path` = «/a.txt», `path` = «/docs/a.txt»
- **THEN** мост классифицирует перемещение по объёмным координатам «/u/1/a.txt» → «/u/1/docs/a.txt» так же, как запись с объёмными `old_path`/`path` от писателя в корне тома

#### Scenario: Writer subdir with empty path

- **WHEN** запись содержит `subdir` = «/u/1» и пустой `path`
- **THEN** путь остаётся пустым и запись отбрасывается по сценарию «Empty path dropped»

#### Scenario: Volume-root writer unchanged

- **WHEN** запись содержит пустой `subdir` и `path` = «/u/1/docs/a.txt»
- **THEN** мост использует путь без изменений

Verified-by: pkg/meta/events_bridge_filter_test.go::TestEventsBridgeFilterInsideSubtree
Verified-by: pkg/meta/events_bridge_filter_test.go::TestEventsBridgeFilterOutsideSubtree
Verified-by: pkg/meta/events_bridge_filter_test.go::TestEventsBridgeFilterMoveOutSynthesizesDelete
Verified-by: pkg/meta/events_bridge_filter_test.go::TestEventsBridgeFilterMoveInSynthesizesCreate
Verified-by: pkg/meta/events_bridge_filter_test.go::TestEventsBridgeFilterMoveBothOutsideDropped
Verified-by: pkg/meta/events_bridge_filter_test.go::TestEventsBridgeFilterMountRootMovedAway
Verified-by: pkg/meta/events_bridge_filter_test.go::TestEventsBridgeFilterEmptyPathDropped
Verified-by: pkg/meta/events_bridge_filter_test.go::TestEventsBridgeFilterOtherVolumeDropped
Verified-by: pkg/meta/events_bridge_filter_test.go::TestEventsBridgeFilterNoOutsidePathLeak
Verified-by: pkg/meta/events_bridge_reader_test.go::TestVolumeEventPath
Verified-by: pkg/meta/events_bridge_reader_test.go::TestDecodeRebasesWriterSubdir
Verified-by: pkg/meta/events_bridge_server_test.go::TestWatchEventsChrootedWriterCoordinates
