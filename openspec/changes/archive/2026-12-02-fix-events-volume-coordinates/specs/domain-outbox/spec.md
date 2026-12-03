## MODIFIED Requirements

### Requirement: Event model

The system SHALL define exactly seven filesystem event types (`FileCreated`, `FileDeleted`,
`FileMoved`, `FileWritten`, `DirCreated`, `DirDeleted`, `DirMoved`) and serialize each as a
`JuiceFsEvent` JSON object with fields `type`, `timestamp`, `volume`, `uid`, `gid`, `subdir`
(omitted when empty), `inode`, `parent`, `name`, `path` (omitted when empty), `old_path`
(omitted when empty, set for move events), `size` (omitted when zero, set for write events),
`mode` (omitted when zero, set for create events), plus extension fields: `uuid` (string, RFC 4122,
omitted when empty), `mtime` (int64, Unix nanoseconds, omitted when zero), `xattrs`
(map[string]string, omitted when empty).

Поле `xattrs` SHALL содержать только ключи из whitelist-константы (текущий состав: единственный
ключ `s3-meta`); полный дамп xattr inode в событии запрещён.

Координаты путей события: `path` и `old_path` записываются относительно корня движка писателя;
`subdir` — объёмно-абсолютный префикс корня движка писателя в канонической форме (начинается с
«/», без завершающего слэша; опускается, когда корень движка — корень тома). Консумер стрима
SHALL восстанавливать объёмный путь конкатенацией `subdir` и `path` (`old_path`) с нормализацией
результата и SHALL NOT трактовать `path` как объёмно-абсолютный при непустом `subdir`.
Standalone outbox-consumer SHALL передавать `subdir`, `path`, `old_path` в sink без изменений.
Движок, корень которого установлен пулом meta-proxy, SHALL публиковать непустой `subdir`.

#### Scenario: Move event carries both paths

- **WHEN** a file or directory is renamed/moved
- **THEN** the emitted event SHALL have type `FileMoved`/`DirMoved`, `path` set to the new full path and `old_path` set to the previous full path

#### Scenario: Move event carries both paths and metadata snapshot

- **WHEN** консюмер разбирает событие `FileMoved`/`DirMoved`, эмитированное при включённом outbox
  и наличии у inode xattr `s3-meta`
- **THEN** JSON содержит `path` и `old_path`, а также `xattrs` с ключом `s3-meta` и исходным
  значением

#### Scenario: Legacy JSON unmarshals with zero extension fields

- **WHEN** консюмер разбирает JSON события без полей `uuid`/`mtime`/`xattrs` (событие, записанное
  до этого change)
- **THEN** unmarshal завершается успешно, поля расширения принимают нулевые значения, обработка
  продолжается

#### Scenario: Extended JSON is ignored by old consumers

- **WHEN** потребитель, собранный до этого change, получает JSON с полями `uuid`/`mtime`/`xattrs`
- **THEN** неизвестные поля игнорируются (поведение encoding/json), обработка не прерывается

#### Scenario: Chrooted writer publishes its subdir

- **WHEN** движок с корнем «/sub» создаёт каталог «/sub/a»
- **THEN** событие DirCreated несёт `subdir` = «/sub» и `path` = «/a»
- **AND** событие не содержит компонентов пути выше корня движка

#### Scenario: Engine root forms normalize to canonical subdir

- **WHEN** корень движка задан как «sub», «/sub» или «/sub/»
- **THEN** события несут `subdir` = «/sub»
- **WHEN** корень движка задан как «/» или пуст
- **THEN** события опускают `subdir` и несут объёмно-абсолютный `path`

Verified-by: pkg/meta/redis_event_test.go::TestEventJSONBackwardCompatibility
Verified-by: pkg/meta/redis_event_chroot_test.go::TestChrootedMkdirPublishesSubdir
Verified-by: pkg/meta/redis_event_chroot_test.go::TestChrootedRenamePublishesSubdirBothPaths
Verified-by: pkg/meta/redis_event_chroot_test.go::TestChrootedCreatePublishesSubdir
Verified-by: pkg/meta/redis_event_chroot_test.go::TestChrootSubdirCanonicalForm
Verified-by: pkg/meta/redis_event_chroot_test.go::TestRootWriterOmitsSubdir

### Requirement: Event path reconstruction

The system SHALL reconstruct the full POSIX path for each event by walking up the parent chain (attribute lookup + directory entry scan) from the event's inode. When the parent or name cannot be resolved, the `path` field SHALL be empty rather than partial.

Реконструкция SHALL останавливаться на корне движка и SHALL NOT разрешать имена выше него: путь
события — относительно корня движка (корень тома для не-chroot движка, subdir для chroot-движка;
координатный контракт — требование «Event model»).

#### Scenario: Unresolvable path yields empty path

- **WHEN** an ancestor attribute or directory entry cannot be read during reconstruction
- **THEN** the event SHALL still be published with an empty `path` field

#### Scenario: Chrooted engine path is relative to its root

- **WHEN** движок с корнем «/sub» переименовывает «/sub/a/b» в «/sub/a/c»
- **THEN** событие DirMoved несёт `subdir` = «/sub», `old_path` = «/a/b», `path` = «/a/c»

Verified-by: pkg/meta/redis_event_chroot_test.go::TestChrootedRenamePublishesSubdirBothPaths
