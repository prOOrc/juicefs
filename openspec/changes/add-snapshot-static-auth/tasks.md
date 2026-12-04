# Tasks: add-snapshot-static-auth

## 1. Static resolver (pkg/meta)

- [ ] 1.1 `pkg/meta/snapshot_auth.go`: новый тип `StaticGatewayResolver` рядом с
      keymanager-resolver'ом — конструктор `NewStaticGatewayResolver(accessKey,
      secret string) (*StaticGatewayResolver, error)`; digest = sha256(secret) при
      конструировании; имплементирует `GatewayCredentialResolver`:
      `ResolveGatewayCredentials(ctx, accessKey)` — constant-time сравнение access
      key (subtle), при несовпадении — `errGatewayCredentialsRejected`; при
      совпадении — `&GatewayCredentials{SecretDigest: digest}`. Секрет после
      конструирования не хранится (нулинг входного слайса/строки не обязателен, но
      поле не заводить). Кэш не нужен. `GatewayCredentials.FacilityID`/`OwnerType` —
      нулевые (сервер их не использует).
- [ ] 1.2 Комментарий-контракты: `snapshot_auth.go:44` («the accepted revocation
      lag») и док-блок `:83-88` — переформулировать как свойства ТОЛЬКО
      keymanager-режима (static-режим: ревок ручной ротацией секрета деплоя).

## 2. Режим выбора (cmd/snapshot.go)

- [ ] 2.1 Новые env-константы `AGIO_SNAPSHOT_ACCESS_KEY` / `AGIO_SNAPSHOT_ACCESS_SECRET`
      рядом с keymanager-константами (`:70-78`).
- [ ] 2.2 `validateSnapshotEnv(getenv)` → модовая семантика: (а) заданы оба режима —
      ошибка «both static and keymanager credentials configured»; (б) задана
      статическая пара — keymanager-ключи не обязательны; (в) иначе — keymanager
      трио обязательна (текущее поведение). Ошибка называет только имена ключей.
- [ ] 2.3 Action (`:172-217`): ветка static — построить `StaticGatewayResolver`,
      keymanager client НЕ строить; `AGIO_FACILITY_ID` в static — опциональна
      (пустая допустима, попадает в лог accepted-walk'а как раньше). `km.Close()`
      в shutdown (`:303-306`) — только если km != nil.
- [ ] 2.4 Разворачивание `resolver GatewayCredentialResolver` в интерцептор
      (`:250`) — без изменений (интерфейс общий).

## 3. Тесты

- [ ] 3.1 `pkg/meta/snapshot_auth_test.go`: `TestStaticGatewayResolverAcceptsProvisionedPair`,
      `TestStaticGatewayResolverRejectsForeignAccessKey`,
      `TestStaticGatewayResolverRejectsWrongSecret` (+ constant-time smoke).
- [ ] 3.2 `cmd/snapshot_test.go`: `TestValidateSnapshotEnvModes` — static-only ok,
      keymanager-only ok, both → ошибка, none → ошибка с именем ключа; имена
      ключей не утекают со значениями (продлить существующий аудит).
- [ ] 3.3 `TestSnapshotNoCredentialLogging` (`:135`) — расширить: static-режим с
      заданными creds в env, аудит логов на отсутствие значений.

## 4. Спека и валидация

- [ ] 4.1 Дельта `specs/domain-meta-snapshot/spec.md` — Requirement
      «Gateway-key authentication» переписан (два режима, сценарий ≤60s удалён,
      manual rotation + config-conflict сценарии добавлены).
- [ ] 4.2 `openspec validate add-snapshot-static-auth --strict` — green.
- [ ] 4.3 Сборка: `go build ./pkg/meta/... ./cmd/...` + `go test ./pkg/meta/
      ./cmd/ -run 'Snapshot|Gateway'` green (полный `go build ./...` — известный
      pre-existing windows-only cfapi фейл, не блокер).
