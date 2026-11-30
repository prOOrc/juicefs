## MODIFIED Requirements

### Requirement: Working directory ensure on company mounts

The client SHALL idempotently ensure a `working_dir` delivered in the
`GetSTSCredentials` response exists inside the mounted volume
(`mkdir -p` semantics) when started with `--sts-enabled` (the company
addressed by `--subdir`). A denied or failed ensure SHALL be a warning and
SHALL NOT abort the mount; absence of the field SHALL preserve current
behavior. The client SHALL NOT derive or hardcode path naming: the only
source of the path is the platform response.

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
(`path.Clean("/" + --subdir)`, e.g. `/companies/<code>`), never by a company
identifier; an empty `--subdir` SHALL fail fast.

Verified-by: cmd/sts_refresher_test.go::TestPlatformSTSProvider_SendsMountRootPath
Verified-by: cmd/mount_test.go::TestMount_STSEnabledRequiresSubdir
Verified-by: cmd/clouddrive_test.go::TestCloudDriveServe_STSIgnoresCompanyID

#### Scenario: Request carries the mount root path

- **WHEN** движок запущен с `--sts-enabled` и `--subdir companies/acme`
- **THEN** `platformSTSProvider` шлёт `StsCredentialsRequest` с `path` = `/companies/acme` и без какого-либо идентификатора компании

#### Scenario: STS without subdir fails fast

- **WHEN** движок запущен с `--sts-enabled` без `--subdir`
- **THEN** маунт завершается ошибкой до старта сессии, сообщая, что `--subdir` обязателен при `--sts-enabled`

#### Scenario: clouddrive serve игнорирует --company-id

- **WHEN** `clouddrive serve` запущен с `--sts-enabled --subdir companies/acme --company-id <любое значение>`
- **THEN** старт продолжается (warning в журнале), запрос несёт `path` = `/companies/acme`, значение `--company-id` не отправляется
- **AND** флаг `--company-id` остаётся зарегистрированным на `clouddrive serve` для совместимости argv приложения; `mount`-команда флаг не предоставляет (как на линии `agio-drive-v2`)
