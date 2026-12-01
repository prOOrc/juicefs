## MODIFIED Requirements

### Requirement: Working directory ensure on company mounts

When a mount is started with `--sts-enabled` (the company addressed by `--subdir`) and the platform's
`GetSTSCredentials` response carries a `working_dir`, the client SHALL
idempotently ensure the delivered directory exists inside the mounted volume
(`mkdir -p` semantics: an existing directory is success). A denied or failed
ensure SHALL be reported as a warning and SHALL NOT abort the mount; absence
of the field SHALL preserve the current behavior. The client SHALL NOT derive
or hardcode any path naming convention of its own: the only source of the
path is the platform response.

Verified-by: cmd/mount_test.go::TestEnsureWorkingDir_CreatesDeliveredPath
Verified-by: cmd/mount_test.go::TestEnsureWorkingDir_ExistingDirIsSuccess
Verified-by: cmd/mount_test.go::TestEnsureWorkingDir_DeniedIsWarningOnly
Verified-by: cmd/mount_test.go::TestEnsureWorkingDir_NoFieldNoBehavior

#### Scenario: Fresh volume self-provisions on first mount

- **WHEN** the first company mount starts on a fresh volume and the platform delivers `working_dir`
- **THEN** the client creates the delivered directory tree (both levels) and subsequent user writes under it succeed through the normal authz path

#### Scenario: Ensure failure never blocks the mount

- **WHEN** the ensure mkdir is denied or fails for any reason
- **THEN** the mount completes with a warning in the log and the storage remains usable for operations the user is authorized for

## ADDED Requirements

### Requirement: STS request is addressed by the mount path

The STS credential client SHALL address each request by the mount root
instead of a company identifier: `platformSTSProvider` SHALL send
`StsCredentialsRequest{path}` where `path` equals the cleaned absolute mount
root (`path.Clean("/" + --subdir)`, e.g. `/companies/<code>`) and SHALL NOT
carry any company identifier. The mount SHALL refuse to start with
`--sts-enabled` when `--subdir` is empty (fail-fast before the session
starts: without a path the platform cannot resolve the company), and the
mount command SHALL NOT provide a `--company-id` flag.

Verified-by: cmd/sts_refresher_test.go::TestPlatformSTSProvider_SendsMountRootPath
Verified-by: cmd/mount_test.go::TestMount_STSEnabledRequiresSubdir
Verified-by: cmd/mount_unix_test.go::TestMountFlags_NoCompanyIDFlag

#### Scenario: Request carries the mount root path

- **WHEN** движок запущен с `--sts-enabled` и `--subdir companies/acme`
- **THEN** `platformSTSProvider` шлёт `StsCredentialsRequest` с `path` = `/companies/acme` и без какого-либо идентификатора компании

#### Scenario: STS without subdir fails fast

- **WHEN** движок запущен с `--sts-enabled` без `--subdir`
- **THEN** маунт завершается ошибкой до старта сессии, сообщая, что `--subdir` обязателен при `--sts-enabled`

#### Scenario: Company-id flag is not offered

- **WHEN** команда mount вызывается с `--company-id`
- **THEN** флаг не распознаётся (unknown flag) — mount-команда его не объявляет
