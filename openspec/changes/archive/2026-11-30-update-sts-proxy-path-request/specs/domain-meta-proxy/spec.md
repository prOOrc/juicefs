## ADDED Requirements

### Requirement: STS credential pass-through

The server SHALL serve `StsProxyService.GetSTSCredentials` as a pass-through
to the platform KeyManager's `GetSTSCredentials`: the forwarded request SHALL
carry `user_id` taken exclusively from the authenticated OIDC session (the
same extraction the authz interceptor relies on), `volume_name` taken from
the server's configured volume name, and `path` forwarded unchanged from the
engine request. The proxy SHALL NOT resolve companies, SHALL NOT alter or
validate the path beyond pass-through, and SHALL NOT forward any
client-supplied company identifier. When the KeyManager is not configured,
the RPC SHALL fail with `FailedPrecondition`; without an authenticated
session — with `Unauthenticated`. The response fields (access key, secret
key, session token, expiration, optional working directory) SHALL be
forwarded to the engine unchanged.

Verified-by: pkg/meta/grpc_server_sts_test.go::TestProxySTS_ForwardsPathAndVolumeName
Verified-by: pkg/meta/grpc_server_sts_test.go::TestProxySTS_Unauthenticated
Verified-by: pkg/meta/grpc_server_sts_test.go::TestProxySTS_KeyManagerNotConfigured

#### Scenario: Path is forwarded unchanged

- **WHEN** движок присылает `StsCredentialsRequest` с `path` = `/companies/acme`
- **THEN** в `KeyManagerService.GetSTSCredentials` уходят тот же `path`, `user_id` из OIDC-сессии и `volume_name` сервера, без изменений пути

#### Scenario: Unauthenticated request is rejected

- **WHEN** запрос приходит без валидной OIDC-сессии
- **THEN** RPC отвечает `Unauthenticated` до обращения к KeyManager

#### Scenario: KeyManager not configured

- **WHEN** прокси запущен без конфигурации KeyManager и получает STS-запрос
- **THEN** RPC отвечает `FailedPrecondition`
