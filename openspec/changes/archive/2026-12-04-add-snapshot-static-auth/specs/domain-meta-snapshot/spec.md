# Delta: domain-meta-snapshot

## MODIFIED Requirements

### Requirement: Gateway-key authentication

Каждый Walk-запрос SHALL нести `x-access-key` и `x-access-secret` в gRPC metadata.
Сервис SHALL работать в одном из двух режимов аутентификации, выбираемых
конфигурацией деплоя при старте:

1. **Static mode** (env `AGIO_SNAPSHOT_ACCESS_KEY` + `AGIO_SNAPSHOT_ACCESS_SECRET`):
   сервис SHALL валидировать предъявленную пару против провижиненной статической
   пары — access key constant-time и SHA-256 digest секрета constant-time. Ревок и
   ротация ключа = **ручная доставка новой пары в секрет деплоя + рестарт сервиса**;
   до рестарта сервис SHALL продолжать принимать предыдущую пару. Секрет после
   старта SHALL NOT храниться в памяти в открытом виде (только digest).
2. **Keymanager mode** (env `AGIO_KEYMANAGER_ADDR` / `AGIO_KEYMANAGER_NODE_CREDENTIAL`
   / `AGIO_FACILITY_ID`): резолв access key через platform keymanager
   (`ResolveS3GatewayCredentials`) с process-local кэшем (≤ 4096 записей, positive
   TTL 60s, negative TTL 10s) и RPC timeout 10s. Резолв SHALL быть fail-closed:
   недоступность keymanager SHALL отклонять запрос так же, как отозванный ключ.
   Сервис SHALL проверять статус ключа (active), binding facility и сверять секрет
   constant-time.

Заданные одновременно оба режима SHALL считаться ошибкой конфигурации: сервис SHALL
NOT стартовать. Если статическая пара не задана — keymanager трио обязательна (как
сейчас). `AGIO_FACILITY_ID` в static mode опциональна и используется только для
логов. При любом несовпадении пары — `Unauthenticated` ДО любых действий (никакого
обхода, никакого обращения к meta). Ключи, секреты и пароль meta SHALL NOT попадать
в логи, метрики, трейсы или ошибки ни на одном уровне.

Verified-by: pkg/meta/snapshot_auth_test.go::TestStaticGatewayResolverAcceptsProvisionedPair
Verified-by: pkg/meta/snapshot_auth_test.go::TestStaticGatewayResolverRejectsForeignAccessKey
Verified-by: pkg/meta/snapshot_auth_test.go::TestGatewayCredentialResolverFailClosed
Verified-by: pkg/meta/snapshot_auth_test.go::TestGatewayCredentialResolverAcceptsActiveFacilityKey
Verified-by: cmd/snapshot_test.go::TestValidateSnapshotEnvModes
Verified-by: cmd/snapshot_test.go::TestSnapshotNoCredentialLogging

#### Scenario: Invalid key is rejected fail-closed
- **WHEN** access key не распознан (static mode: не равен провижиненному;
  keymanager mode: не резолвится или keymanager недоступен)
- **THEN** Walk завершается `Unauthenticated` и обход не начинается

#### Scenario: Wrong secret is rejected
- **WHEN** `x-access-secret` не совпадает (constant-time) с ожидаемым digest
  (провижиненной пары в static mode, резолва в keymanager mode)
- **THEN** Walk завершается `Unauthenticated`

#### Scenario: Revocation propagates within the cache window
- **WHEN** (keymanager mode) платформа ревокует активный ключ facility
- **THEN** новые Walk с этим ключом завершаются Unauthenticated в пределах
  positive-кэша (≤ 60s)

#### Scenario: Static mode revocation is manual rotation
- **WHEN** платформа ревокует или ротирует ключ facility (static mode)
- **THEN** предыдущая пара принимается сервисом до рестарта с новым секретом
  деплоя; после рестарта принимается только новая пара

#### Scenario: Static mode accepts the provisioned pair
- **WHEN** Walk несёт `x-access-key`/`x-access-secret`, равные провижиненной env-паре
- **THEN** аутентификация проходит и обход начинается

#### Scenario: Both modes configured is a startup failure
- **WHEN** заданы статическая пара и keymanager node credential одновременно
- **THEN** команда завершается ошибкой конфигурации, gRPC-сервер не поднимается

#### Scenario: No mode configured is a startup failure
- **WHEN** статическая пара и keymanager трио отсутствуют
- **THEN** команда завершается ошибкой конфигурации с именем недостающего ключа env

#### Scenario: No credentials in logs
- **WHEN** выполняется любой walk (успешный или отклонённый) в любом режиме
- **THEN** логи содержат walk-id, facility_id и число roots и не содержат access
  key, секрета или пароля meta
