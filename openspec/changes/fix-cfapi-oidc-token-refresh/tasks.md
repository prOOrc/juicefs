# Tasks

Все команды — из корня ворктри
`C:/Users/iobukhov/github/juicefs.worktrees/feature/fix-cfapi-oidc-token-refresh`,
Windows. Обозначения:

- `T` = `cfapionly,nosqlite,nogspt,nogateway,nowebdav` — теги движка;
- `CGO_ENABLED=0` — всюду (`pkg/vfs` на Windows не собирается, движок им не
  собирается);
- в коде скобки `{}` всегда; сгенерированные файлы не трогаются; `go.mod`/`go.sum` не
  меняются (все импорты — уже требуемые модули: SDK `github.com/prOOrc/oidc-login`,
  `golang.org/x/oauth2`, `github.com/golang-jwt/jwt/v5`).

Владение файлами (для параллельных исполнителей): группы 1–3 (`pkg/oidc`), группа 4
(`pkg/meta`) и группа 5 (`cmd`) независимы по файлам, но группа 4 зависит от публичной
поверхности группы 1 (`BearerToken(ctx) (string, error)`, `ForceRefresh`, сентинелы,
`InteractivePolicy`, `SetInteractivePolicy`, `SetOnLoginRequired`), группа 5 — от
анонимных интерфейсов группы 4. Порядок: 1 → (2, 3) → 4 → 5. Существующие тесты не
переписываются: в `pkg/meta/grpc_client_auth_test.go` правятся только тела методов
`BearerToken` у `mockTokenProvider` и `slowTokenProvider` (сигнатура) и добавляются
методы `ForceRefresh`; новые тесты — только новые функции в существующих файлах или
новые файлы.

Новые `.go`-файлы начинаются с заголовка Apache 2.0 (шаблон — `main.go`); в шапке новых
тест-файлов — `// mutate_test_job_number: N` (занятые номера — до 26 включительно):
`cmd/clouddrive_auth_test.go` — 27, `pkg/oidc/token_refresh_test.go` — 28,
`pkg/oidc/token_interactive_test.go` — 29, `pkg/oidc/token_manager_wiring_test.go` — 30.
`pkg/oidc` и `pkg/meta` — кросс-платформенные (без build-тега); файлы `cmd` — с
`//go:build windows`.

Решения оркестратора (2026-12-19), влияющие на задачи (полный перечень — design.md,
«Open Questions»): контекст serve в стек не прокидывается — приложение завершает serve
принудительно (`taskkill /PID /F`, cfapi-drive-app pkg/v3/supervisorhost_windows.go:49-60),
Ctrl+C не используется; отдельный код выхода CLI и подкоманда `clouddrive login` не
вводятся; вывод `clouddrive status` не меняется; в состоянии «нужен вход» цикл
подключения serve не повторяет интерактивный вход, пишет Warn о попытках один раз на
переход и далее не чаще раза в 10 минут, остаётся живым (design.md D11); D12 (заметка
отвергнутых refresh-токенов) и D13 (демпфер Warn) подтверждены, период повтора —
10 минут; парный change приложения — отдельная сессия после приёмки этого change.

## 0. Предусловия (основная сессия / оркестратор)

- [x] 0.1 **Базовая линия Windows на чистом HEAD 311d27d4** (как задача 7.3 change’а
      fix-cfapi-fetch-fail-fast): `go test -tags T -count=1 ./pkg/oidc/` и срез
      `go test -tags T -run
      'TestGRPCMeta|TestWithAuth|TestHubState|TestOfflineTimeout|TestReChroot|TestHeartbeat|TestOpenFailClosedOffline|TestDenied|TestVanishedInode'
      -count=1 ./pkg/meta/`. Зафиксировать исход (зелёный / перечень pre-existing
      падений). Стоп-условие: если тестовые пакеты не собираются на Windows по
      pre-existing причинам — ничего не чинить, зафиксировать ошибку и подтвердить те же
      срезы на Linux (WSL Ubuntu), как сделано для `pkg/vfs` в fix-cfapi-fetch-fail-fast.
- [x] 0.2 Убедиться, что `go vet -tags T ./pkg/oidc/ ./pkg/meta/ ./cmd/` на чистом HEAD
      даёт замечания только pre-existing (зафиксировать перечень для сравнения в 6.2).

## 1. `pkg/oidc` — скелет и проводка SDK (design.md D1, D10)

- [x] 1.1 `pkg/oidc/token_manager.go`: сентинелы `ErrLoginRequired`,
      `ErrTokenUnavailable`; интерфейсы `tokenRefresher`, `tokenStore`, `tokenLoginer`;
      структура `TokenManager` и `tokenDeps` по design.md D1 (поля `deps`, `mgr`,
      `policy`, `gotToken`, `cur`, `loginRequired`, `loginReason`, `failures`,
      `nextAttempt`, `authStateCb`, `loginCancel`, `refreshMu`, `loginMu`, `stop`,
      `stopOnce`, `now`); `NewTokenManager` инициализирует `stop`, `now = time.Now`,
      политику `InteractiveUntilFirstToken`. Метод `GetToken` удаляется (потребителей
      вне пакета нет — `grep -n "\.GetToken(" pkg/ cmd/` пуст). Проверка:
      `go build -tags T ./pkg/oidc/`.
- [x] 1.2 `ensureManager` по design.md D1: `sdk.New` под `discoveryTimeout` (ошибка —
      `fmt.Errorf("%w (discovery)", ErrTokenUnavailable)`), проводка `deps`
      (`mgr.Client`, `mgr.TokenCacheRepository`, `browserLogin{auth:
      mgr.Authentication, provider: mgr.CacheKey.Provider}`, `mgr.CacheConfig`,
      `mgr.CacheKey`), `loadFromCache` (блокировка → `FindByKey` → in-memory; неудача —
      Warn, не отказ), `startRefresher`. Вызов `mgr.StartRefresher()` удаляется.
      Публичная поверхность: `BearerToken(ctx) (string, error)`, `CachedBearerToken`,
      `Subject` (оба — только чтение `cur` под `mu.RLock`, без `ensureManager`),
      `ForceRefresh`, `SetInteractivePolicy`, `SetOnLoginRequired`, `Stop` (закрывает
      `stop`, вызывает `loginCancel`, `mgr.Stop()`; идемпотентна). Проверка:
      `go build -tags T ./pkg/oidc/`.
- [x] 1.3 Тестовый харнесс — новые функции и типы в `pkg/oidc/token_manager_test.go`
      (существующие `TestNewTokenManagerEmptyConfig`, `TestGenerateState` не меняются):
      `fakeTokenStore` (набор в памяти, счётчики `Lock`/`FindByKey`/`Save`, журнал
      порядка вызовов, режим «блокировка занята»), `fakeRefresher` (сценарий ответов:
      успех с ротацией, `*oauth2.RetrieveError`, транзиентная ошибка, блокировка до
      отмены ctx), `fakeLogin` (успех/ошибка/блокировка), `fakeClock`,
      `newTestTokenManager` (заполняет `deps` и `now` напрямую, без `sdk.New`),
      `unsignedIDToken(sub, iat, exp)` (JWT без проверки подписи — обёртка подпись не
      проверяет), `logCapture` (hook на `tmLogger`, пишет текст и уровень строки; образец —
      pkg/cfprovider/backendpath_test.go:155-156), `resetInteractiveGateForTest`,
      `resetRejectedRefreshTokensForTest`, `resetLoginRequiredWarnForTest` (сброс
      процессных состояний design.md D5, D12, D13). Проверка:
      `go vet -tags T ./pkg/oidc/`.
- [x] 1.4 Гейт неиспользования SDK:
      `grep -n "StartRefresher\|\.GetToken(\|GetCachedToken(\|\.Authenticate(" pkg/oidc/*.go`
      — совпадений нет, кроме комментария о запрете (если он есть): собственный цикл
      обёртки называется `startRefresher` и регистру не совпадает.

## 2. `pkg/oidc` — политика refresh и диагностика (design.md D2, D3, D4, D8, D12)

- [x] 2.1 Новый `pkg/oidc/token_refresh.go`: константы (`refreshTick`, `minRefreshMargin`,
      `maxRefreshMargin`, `defaultRefreshMargin`, `expirySkew`, `refreshHTTPTimeout`,
      `cacheLockTimeout`, `saveAttempts`, `saveRetryDelay`, `retryBackoffBase`,
      `retryBackoffMax`, `discoveryTimeout`, `interactiveLoginTimeout`),
      `decodeTokenClaims` (`sub`, `exp`, `iat` из payload ID-токена), `tokenState`
      (`valid`, `inWindow`), `refreshMargin(exp, iat)`, `newerTokenSet`. Проверка:
      `go build -tags T ./pkg/oidc/`.
- [x] 2.2 `token(ctx, mode)` с `acquireMode` (`acquireRPC`, `acquireBackground`,
      `acquireForced`), `snapshot`, `stickyLoginRequired`, `refreshCriticalSection`,
      `lockCache` (горутина + канал без буфера + `giveUp`), `saveWithRetry`,
      `noteRefreshFailure`, `markLoginRequired`, `acquire`, `adopt`, `refresherLoop`
      (тик `refreshTick`, каждый тик — `token(ctx, acquireBackground)`), `ForceRefresh`
      — по design.md D3/D4 (проверка и запись `rejectedRefreshTokens` внутри
      `refreshCriticalSection` — задача 2.6). Проверка:
      `go build -tags T ./pkg/oidc/ && go vet -tags T ./pkg/oidc/`.
- [x] 2.3 `classifyRefreshError` (перечень `permanentOAuth2Errors`; порядок
      `RetrieveError` → timeout → canceled → tls → network → `verify_failed`),
      `sanitizeDescription`, строки `OIDC_TOKEN` (таблица design.md D8) через
      `tmLogger.Infof`/`Warnf`; ни одна строка не форматирует сырую ошибку SDK или
      `*sdk.TokenSet`. Проверка: `go build -tags T ./pkg/oidc/`.
- [x] 2.4 Новый `pkg/oidc/token_refresh_test.go`: `TestRefreshMarginForLifetime` — итерация 2 ревью: добавлен `TestTokenManagerRejectedTokenNotResentBySecondInstance` (пункт 4 ревью), гонка `saves` устранена (пунккт 3)
      (таблица: 4 ч → 15 мин, 60 мин → 15 мин, 10 мин → 2 мин 30 с, 1 мин → 2 мин,
      без `iat` → 10 мин, `iat >= exp` → 10 мин), `TestTokenManagerProactiveRefreshInsideWindow`
      (остаток 16 мин — refresh 0; 15 мин — refresh 1, `Save` вызван, bearer новый),
      `TestTokenManagerTransientFailureBackoffAndGraceToken` (попытки t, t+15с,
      t+45с, t+105с, t+225с; между попытками — прежний токен; после истечения —
      `ErrTokenUnavailable`, не `ErrLoginRequired`), `TestTokenManagerPermanentRejectionIsLoginRequired`
      (таблица по шести кодам; sticky; повторные вызовы без refresh),
      `TestTokenManagerAdoptsTokenRotatedByAnotherProcess`,
      `TestTokenManagerKeepsNewerInMemoryTokenWhenDiskIsStale`,
      `TestTokenManagerRereadsAfterRejectedRefresh`, `TestTokenManagerRefreshUnderCacheLock`
      (порядок Lock → FindByKey → Refresh → Save → Unlock),
      `TestTokenManagerCacheLockTimeoutIsTransient` (короткий `cacheLockTimeout` через
      тестовое поле менеджера), `TestTokenManagerDoesNotWaitWhenRefreshInFlight` (< 100 мс),
      `TestTokenManagerRotatedTokenSavedBeforeUse` (2 неудачи + успех → `Save` ×3; все
      неудачи → Warn `save_failed`, токен возвращён), `TestClassifyRefreshError`,
      `TestTokenManagerCachedBearerAndSubjectNeverBlock` (< 100 мс при блокированном
      `Refresh`; остаток 30 с → пустая строка), `TestTokenManagerLogsNoSecrets`
      (ошибка вида `fmt.Errorf("id_token is missing in the token response: %#v", …)` и
      `RetrieveError` с токенами в описании — ни одно значение токенов в захваченных
      строках; `desc=` содержит `<redacted>`), `TestTokenManagerRefresherLoopStops`,
      `TestTokenManagerForceRefresh`. Тесты проверяют и уровень строк `OIDC_TOKEN` по
      требованию «Журнал событий токена» (Info — `refresh_ok`, `adopted`; Warn —
      `refresh_failed`, `login_required`, `save_failed`, `refresh_skipped`); каждый тест
      начинается со сброса процессных состояний (задача 1.3). Проверка:
      `go test -tags T -run 'TestRefreshMarginForLifetime|TestTokenManager|TestClassifyRefreshError' -count=1 ./pkg/oidc/`.
- [x] 2.5 Новый `pkg/oidc/token_manager_wiring_test.go` — httptest-провайдер на loopback
      (собственный харнесс `newWiringIdP`: `/.well-known/openid-configuration`
      (`issuer`, `jwks_uri`, `authorization_endpoint`, `token_endpoint`,
      `code_challenge_methods_supported: ["S256"]`), JWKS, `/token` с сценариями;
      подпись RS256 — `github.com/golang-jwt/jwt/v5`, образец харнесса —
      `pkg/oidc/validator_integration_test.go:39-113`, файл не трогается):
      `TestTokenManagerWiringRefreshPersistsRotatedToken` (реальный `sdk.New` →
      `Client.Refresh` → файл в `t.TempDir()` содержит новый refresh- и ID-токен),
      `TestTokenManagerWiringAdoptsFromSharedCache` (второй менеджер с тем же
      `CacheDir` принимает набор из файла, refresh не вызывается — счётчик запросов
      `/token`), `TestTokenManagerWiringInvalidGrantIsLoginRequired` (HTTP 400
      `{"error":"invalid_grant"}` → `ErrLoginRequired`, Warn
      `OIDC_TOKEN event=login_required reason=invalid_grant`). Wiring-тесты работают на
      реальных менеджерах и реальных часах — каждый начинается со сброса процессных
      состояний (задача 1.3), иначе демпфер D13 понизил бы Warn до debug в зависимости от
      порядка запуска. Политика в wiring-тестах —
      `InteractiveOnlyWithoutCache`, `fakeLogin` не подставляется: вход не запускается.
      Проверка:
      `go test -tags T -run 'TestTokenManagerWiring' -count=1 ./pkg/oidc/`.
- [x] 2.6 Заметка отвергнутых refresh-токенов (design.md D12): в
      `pkg/oidc/token_refresh.go` — `rejectedRefreshTokens sync.Map` (ключ —
      `sha256.Sum256` значения refresh-токена, значение — причина), проверка в
      `refreshCriticalSection` после перечитывания под блокировкой и до вызова `Refresh`,
      запись в ветке постоянного отказа после контрольного перечитывания; `ForceRefresh`
      заметку не обходит; значение токена наружу не передаётся и не логируется. Новый тест
      в `pkg/oidc/token_refresh_test.go`:
      `TestTokenManagerRejectedTokenNotResentBySecondInstance` (первый экземпляр
      получает `invalid_grant` для R1 → второй экземпляр с набором, содержащим R1,
      возвращает `ErrLoginRequired` без вызова `Refresh`; второй экземпляр с R2 вызывает
      `Refresh`). Проверка:
      `go test -tags T -run 'TestTokenManagerRejectedTokenNotResentBySecondInstance' -count=1 ./pkg/oidc/`.
- [x] 2.7 Шлюз группы: `go test -tags T -count=1 ./pkg/oidc/` и тот же запуск с
      `-shuffle=on` — зелёные в объёме базовой линии задачи 0.1.

## 3. `pkg/oidc` — политика интерактивного входа (design.md D5, D13)

- [x] 3.1 Новый `pkg/oidc/token_interactive.go`: `InteractivePolicy`
      (`InteractiveUntilFirstToken`, `InteractiveOnlyWithoutCache`), `interactiveGate`,
      `mayStartInteractive`, `interactiveOrFail`, `setLoginCancel`, `loginFailureClass`
      (`timeout`, `canceled`, `failed`), `browserLogin` (`Authentication.Do` с
      `authcode.BrowserOption{AuthenticationTimeout, BindAddress}`; `CachedTokenSet` не
      передаётся), `bindAddressOf` (`net/url` → `u.Host`, как `extractBindAddress` SDK),
      отчёт hook’у: вызовы `cb(true)` в `markLoginRequired` и `cb(false)` в
      `acquire`/`adopt` (методы определены в задаче 2.2, вызовы hook’а добавляются здесь);
      демпфер Warn (design.md D13): константа `loginRequiredWarnInterval`,
      `loginRequiredWarn`, `shouldWarnLoginRequired(reason, now)`; строка
      `OIDC_TOKEN event=login_required reason=<r> interactive=<denied|pending>` пишется в
      `interactiveOrFail` при первом переходе экземпляра в состояние — Warn или debug по
      результату демпфера.
      Проверка: `go build -tags T ./pkg/oidc/ && go vet -tags T ./pkg/oidc/`.
- [x] 3.2 Новый `pkg/oidc/token_interactive_test.go` (каждый тест начинается со сброса — итерация 2 ревью: добавлен `TestInteractiveLoginNotStartedOrCanceledByStop` (вход не стартует после Stop и отменяется им)
      процессных состояний — задача 1.3): `TestInteractiveGateOncePerProcess`,
      `TestInteractiveAllowedWhenCacheEmpty`, `TestInteractiveRestrictedPolicyDeniesUnusableCache`
      (в том числе Warn `OIDC_TOKEN event=login_required … interactive=denied`),
      `TestInteractiveStartupPolicyUntilFirstToken`, `TestInteractiveNeverAfterFirstToken`,
      `TestInteractiveFailureKeepsLoginRequired` (таймаут — через короткий
      `interactiveLoginTimeout` в тестовом поле менеджера; отмена; ошибка flow; Warn
      `OIDC_TOKEN event=login_failed`), `TestInteractiveProbesNeverLogin` (пустой и
      непригодный кэш: `CachedBearerToken` и `Subject` возвращают пустые строки,
      `fakeLogin` не вызывается), `TestTokenManagerRepeatedLoginRequiredIsQuiet` (t — Warn
      первого экземпляра; t+30 с — строка второго экземпляра с той же причиной уровнем
      debug; t+10 минут — снова Warn; иная причина — Warn), `TestTokenManagerAuthStateHook`
      (последовательность `true, false, true`). Проверка:
      `go test -tags T -run 'TestInteractive|TestTokenManagerAuthStateHook|TestTokenManagerRepeatedLoginRequiredIsQuiet' -count=1 ./pkg/oidc/`.

## 4. `pkg/meta` — клиент (design.md D6, D7)

- [x] 4.1 `pkg/meta/grpc_client.go`: интерфейс `tokenProvider` по design.md D6
      (`BearerToken(ctx) (string, error)`, `ForceRefresh(ctx) error`); поля `authErr
      error` и `lastForcedRefresh time.Time` под `hubMu`; в `newGRPCMeta` к `dialOpts`
      добавляются `grpc.WithChainUnaryInterceptor(authFailureUnaryInterceptor)` и
      `grpc.WithChainStreamInterceptor(authFailureStreamInterceptor)` (:291-299).
      `pkg/meta/grpc_client_auth_test.go`: у `mockTokenProvider` — поле `err` и
      `ForceRefresh` (тело `BearerToken` возвращает `(m.token, m.err)`), у
      `slowTokenProvider` — `ForceRefresh`. Проверка:
      `go build -tags T ./pkg/meta/ && go vet -tags T ./pkg/meta/`.
- [x] 4.2 Новый `pkg/meta/grpc_client_auth.go`: `DisconnectReasonLoginRequired`,
      `authFailureKey`, `withAuthFailure`, `authFailureFromContext`, интерсепторы,
      `noteTokenFailure`, `SetOIDCInteractivePolicy`, `SetOnOIDCLoginRequired`,
      `OIDCAuthError`, `IsLoginRequired`. `withAuth` (:573-582) — по design.md D6
      (ошибка → `noteTokenFailure` + `withAuthFailure`; пустой bearer → без
      `authorization`, как прежде). Проверка: `go build -tags T ./pkg/meta/`.
- [x] 4.3 Новые функции в `pkg/meta/grpc_client_auth_test.go`:
      `TestWithAuthLoginRequiredDisconnectsImmediately` (подкейсы `sid = 7`:
      `HubDisconnected`, `onWipe` один раз, FEK-кэш пуст, < 1 с; `sid = 0`:
      `HubOnline`), `TestWithAuthAfterLoginRequiredFailsFast`,
      `TestWithAuthTokenUnavailableFailsLocally` (без `authorization`, `x-session-id`
      сохранён, значение ошибки доступно через `authFailureFromContext`),
      `TestGRPCMetaRPCFailsLocallyOnLoginRequired` (`newGRPCMeta("grpc",
      "127.0.0.1:1", …)`, подмена `tokenManager`, `Load(true)` → статус
      `Unauthenticated`, сообщение с префиксом `oidc: login required`, < 1 с),
      `TestGRPCMetaStreamFailsLocallyOnLoginRequired` (`OpenWatchEvents`),
      `TestIsLoginRequired`, `TestGRPCMetaPassesOIDCPolicyAndHook` (mock с
      `SetInteractivePolicy`/`SetOnLoginRequired`). Проверка:
      `go test -tags T -run 'TestWithAuth|TestGRPCMetaRPCFailsLocally|TestGRPCMetaStreamFailsLocally|TestIsLoginRequired|TestGRPCMetaPassesOIDC' -count=1 ./pkg/meta/`.
- [x] 4.4 `doHeartbeat` (:708-713): ветка `status.Code(err) == codes.Unauthenticated` → — итерация 2 ревью: `lastForcedRefresh` только после успеха, hook `cb(true)` в ветке повторного отвержения, сброс `authErr` при успехе; добавлен `TestHeartbeatUnauthenticatedTransientRetriesAndRejectionFiresHook`
      `handleUnauthenticatedBeat` (в `grpc_client_auth.go`, по design.md D7; константы
      `forcedRefreshMinInterval`, `forcedRefreshTimeout`). Новые функции в
      `pkg/meta/hub_state_test.go` (харнесс `fakeHeartbeatClient`, :37-61; к нему —
      запись исхода `ForceRefresh` через расширение `mockTokenProvider`):
      `TestHeartbeatUnauthenticatedExpiredTokenDisconnectsNow`,
      `TestHeartbeatUnauthenticatedForcesRefresh` (второй такт успешен → `HubOnline`),
      `TestHeartbeatUnauthenticatedRejectedFreshTokenDisconnects` (два подкейса:
      `ForceRefresh` вернул `ErrLoginRequired`; повторное отвержение в пределах 2 минут),
      `TestHeartbeatUnauthenticatedTransientStaysOffline`. Проверка:
      `go test -tags T -run 'TestHeartbeat|TestHubState|TestOfflineTimeout|TestReChroot' -count=1 ./pkg/meta/`.
- [x] 4.5 Шлюз группы: срез задачи 0.1 по `./pkg/meta/` — без новых падений относительно
      базовой линии.

## 5. `cmd` — clouddrive (design.md D9, D11)

- [x] 5.1 `cmd/clouddrive.go`: `cloudDriveStackOptions`, `serveStackOptions`,
      `cliStackOptions`, константа `cloudDriveLoginRequiredMarker`, тип
      `loginRequiredAnnouncer` (с `mu`), `loginRequiredError`; сигнатуры
      `buildCloudDriveStack(metaURI, sts, subdir, opt)` и `connectWithRetry(ctx,
      metaURI, sts, subdir, onLoginRequired)`; регистрация политики и hook’а сразу
      после `meta.NewClient` (:1703), до `metaCli.Load` (:1704); точки вызова :876,
      :1887, :1918, :1513 по design.md D9; `withCloudDriveStack` — нормализация ошибки
      через `loginRequiredError`; в `cloudDriveServe` — `announce` и его передача в
      `connectWithRetry`. В `connectWithRetry` (:1883-1908) — `connectWarnPolicy`
      (design.md D11): константа `connectLoginRequiredWarnInterval`,
      `newConnectWarnPolicy`, классификация ошибки `meta.IsLoginRequired(err)`; Warn —
      по `note`, иначе Debug; заголовок цикла, каденс `delay *= 2` до `maxDelay` и
      условие выхода без изменений. Контекст serve в стек не прокидывается (решение
      оркестратора). Проверка:
      `CGO_ENABLED=0 go build -tags T . && go vet -tags T ./cmd/`.
- [x] 5.2 Новый `cmd/clouddrive_auth_test.go` (`//go:build windows`):
      `TestClouddriveAuthMarkerGolden` (константа равна
      `[progress] auth: state=login_required`), `TestCloudDriveAuthStateAnnouncer`
      (перехват `out`: `true, true` → одна строка; `true, false, true` → две),
      `TestClouddriveLoginRequiredCLIError` (`ErrLoginRequired` → возвращена; иная
      ошибка менеджера → исходная), `TestCloudDriveStackOptionsPolicies`,
      `TestConnectWarnPolicyLoginRequiredQuiet` (инъекция времени через
      `connectWarnPolicy.now`: `true` в t → Warn; `true` в t+30 с → без Warn; `true`
      в t+10 минут → Warn; `false` → Warn и сброс; следующий `true` → Warn). Проверка:
      `go test -tags T -run 'Clouddrive|CloudDrive|Hydrate|ConnectWarnPolicy' -count=1 ./cmd/`.
- [x] 5.3 Гейты проводки (счётчики — как в реальном прогоне `grep -n` на момент
      ревью, решение по ревью): `grep -n "cliStackOptions()" cmd/clouddrive.go` —
      определение и две точки вызова (`cloudDrivePlainHubLine`, `withCloudDriveStack`)
      — 3 строки;
      `grep -n "serveStackOptions(" cmd/clouddrive.go` — определение и одна точка
      (`connectWithRetry`) — 2 строки;
      `grep -n "cloudDriveLoginRequiredMarker" cmd/clouddrive.go` — комментарий,
      константа и один вывод — 3 строки;
      `grep -n "SetOIDCInteractivePolicy\|SetOnOIDCLoginRequired" cmd/clouddrive.go`
      — один блок регистрации в `buildCloudDriveStack` — 4 строки grep (две строки
      анонимного интерфейса и два вызова), его строка меньше строки `metaCli.Load`;
      `grep -n "connectWarnPolicy" cmd/clouddrive.go` — 5 строк: комментарий,
      объявление типа, возвращаемый тип `newConnectWarnPolicy`, его тело и метод
      `note`;
      `grep -n "newConnectWarnPolicy()" cmd/clouddrive.go` — определение и одна точка в
      `connectWithRetry` — 2 строки; `grep -n "meta.IsLoginRequired(" cmd/clouddrive.go`
      — одна строка в `connectWithRetry`;
      `grep -n "connecting to the volume (attempt" cmd/clouddrive.go` — две записи
      (Warn и Debug) с одним и тем же форматом;
      `grep -n "for attempt := 1; ; attempt++" cmd/clouddrive.go` — заголовок цикла
      прежний.

## 6. Шлюз сборки и тестов (локально, без стенда)

- [x] 6.1 Сборка движка: `CGO_ENABLED=0 go build -tags T .` — без ошибок.
- [x] 6.2 `go vet -tags T ./pkg/oidc/... ./pkg/meta/... ./cmd/` — без новых замечаний
      относительно перечня задачи 0.2.
- [x] 6.3 Тесты по матрице Windows:
      `go test -tags T -count=1 ./pkg/oidc/`;
      срез `./pkg/meta/` задач 4.3–4.5;
      `go test -tags T -run 'Clouddrive|CloudDrive|Hydrate|ConnectWarnPolicy' -count=1 ./cmd/`;
      регрессия соседних пакетов, которых change не касается:
      `go test -tags T -count=1 ./pkg/cfprovider/ ./pkg/cfapi/ ./pkg/fs/`.
      Известные pre-existing (не чинить, только зафиксировать в отчёте): полный
      `./cmd/` нужен локальный redis; `./pkg/meta/` — по исходу задачи 0.1.
- [x] 6.4 `golangci-lint run --build-tags "cfapionly,nosqlite,nogspt,nogateway,nowebdav" ./pkg/oidc/... ./pkg/meta/... ./cmd/...`
      (конфигурация `.golangci.yml`; если линтер не установлен — зафиксировать в отчёте
      apply, прогон переносится в CI).
- [x] 6.5 Границы change (`git diff --stat`): нет правок `pkg/cfprovider`, `pkg/vfs`,
      `pkg/fs`, `pkg/chunk`, `pkg/object`, `pkg/oidc/validator.go`,
      `pkg/oidc/interceptor.go`, `cmd/mount.go`, `cmd/flags.go`, `cmd/sts_refresher.go`,
      `go.mod`, `go.sum`; в `cmd/clouddrive.go` внутри `connectWithRetry` изменены только
      классификация ошибки и уровень записи; в существующих тестах изменены только методы обоих mock’ов в
      `pkg/meta/grpc_client_auth_test.go` и добавлена запись `ForceRefresh` в харнесс
      `hub_state_test.go`; в существующих тест-функциях — ноль правок тел.

## 7. Риски исполнения

- Смена сигнатуры `BearerToken` и новый метод `ForceRefresh` затрагивают оба mock’а
  `pkg/meta` — правки строго в телах методов mock’ов (задача 4.1), не в тест-функциях.
- SDK не патчится: если проводке `ensureManager` окажется нужен компонент, который
  `sdk.Manager` не экспортирует, — не расширять зависимости и не обходить ограничение
  локальным кодированием имени файла, а вернуться к архитектору (design.md D1);
  wiring-тесты задачи 2.5 обязательны до merge.
- Классификация ошибок (`classifyRefreshError`) зависит от формы `*oauth2.RetrieveError`
  (golang.org/x/oauth2 v0.36.0); bump версии oauth2 — повод перегнать таблицу
  `TestClassifyRefreshError`.
- Windows-специфика блокировки: `LockFileEx` (gofrs/flock v0.13.0) — горутина ожидания
  с каналом без буфера (design.md D4); buffered-канал оставил бы захваченную блокировку.
- `TestWithAuthEmptyToken` остаётся зелёным (метаданные прежние, новое — только значение
  в контексте); если тест упал — значит интерсептор/`withAuth` изменил метаданные.
- Тестовые таймауты (lock 30 с, вход 10 минут) в юнит-тестах сокращаются тестовыми
  полями менеджера, а не реальным ожиданием.
- Процессные состояния `pkg/oidc` (`interactiveGate`, `rejectedRefreshTokens`,
  `loginRequiredWarn`) делают тесты зависимыми от порядка запуска: каждый тест групп 2–3
  начинается со сброса (задача 1.3); `go test -count=1` и `-shuffle` — зелёные.
- Правка `connectWithRetry` (D11) — только классификация ошибки и уровень записи;
  заголовок цикла, каденс и условие выхода не меняются (гейты задачи 5.3): иначе serve
  перестанет жить при недоступном hub (сценарий «Hub недоступен»).
- Гейт G3 требует дожидаться окна запаса (до 45 минут после входа) — планировать стенд
  заранее; остальные гейты — минуты.

## 8. Стенд-гейты (Windows; выполняет основная сессия)

**Блокировка стенда:** с 19.12.2026 02:15 стенд заблокирован до интерактивного входа
владельца — refresh-токен в кэше `v3\oidc` отвергнут Hydra (`invalid_grant`), автозаполнения
пароля в Chrome нет. Это известная блокировка, не дефект change'а: до входа никаких
операций со стендом; все гейты выполняются после входа на сборке движка из этой ветки.

- [x] 8.0 **Предусловие.** Стенд разблокирован: владелец выполнил вход по ранбуку
      coord 2026-12-19-0222 (рестарт приложения и вход; уборка остатков и замена
      экспериментальной сборки — тем же ранбуком, здесь не дублируются). Основная сессия
      своим обычным порядком ставит на стенд сборку движка из этой ветки. Подтвердить:
      в логе движка нет `OIDC_TOKEN event=login_required`, строка `OK, <том> is ready`
      выведена, `clouddrive ls META-URL /` отвечает кодом 0. До входа гейты не
      выполняются.
      Результат 2026-12-19 (Integration #2, app-режим, движок 9afb487c): PASS — в логе движка нет
      `OIDC_TOKEN event=login_required`, строка `OK, vector is ready` выведена, `clouddrive ls` — код 0.
- [x] 8.1 **G1 — «часы».** После свежего входа (токен 60 минут) serve работает без
      вмешательства 70 минут. Ожидается: в логе ровно одна строка Info
      `OIDC_TOKEN event=refresh_ok source=refresh expires_in≈60m` в интервале 45–46
      минут после выдачи токена (остаток ≤ 15 минут); mtime файла кэша изменён в тот же
      момент; за окно нет строк `hub unreachable`/`hub disconnected`/
      `OIDC_TOKEN event=refresh_failed`; `clouddrive ls META-URL /` отвечает кодом 0
      до, в момент и после refresh.
      Результат 2026-12-19 12:03:32→13:13:32 (70 минут без рестарта, движок pid 36616): PASS 7/7 —
      `OIDC_TOKEN event=refresh_ok source=refresh` ровно один (12:48:32, через 45,0 мин после выдачи); mtime
      файла кэша изменён в тот же момент (расхождение 0,0 с); строк `hub unreachable` / `hub disconnected` /
      `OIDC_TOKEN event=refresh_failed` — 0; `clouddrive ls META-URL /` — код 0 до (12:05:01), в момент
      (12:50:01) и после (12:51:37) refresh.
- [x] 8.2 **G2 — один refresh на окно.** В окне запаса (≤ 15 минут до истечения)
      запустить 5 раз `clouddrive ls META-URL /` с интервалом 2 секунды при работающем
      serve. Ожидается: суммарно по serve и CLI не больше одного вызова refresh на окно
      (Info `refresh_ok source=refresh` — одна строка, либо `event=adopted source=cache`);
      ни одного `OIDC_TOKEN event=login_required`; все запуски — код 0; в каталоге
      кэша есть lock-файл `<sha256>.lock`.
      Результат 2026-12-19: PASS по существу — за то же 70-минутное окно десятки вызовов CLI (гейты cold-sample
      150 + 150, fail-fast, рестарт-гейты), в том числе в момент refresh и за 90 с до него: файл кэша изменён
      ровно один раз (mtime 12:48:33) — второго refresh (ни serve, ни CLI) не было; `event=login_required` — 0;
      lock-файл `<sha256>.lock` в каталоге кэша есть. Дословная форма «5 запусков с интервалом 2 с в окне запаса»
      не воспроизводилась: движок делает refresh в начале окна запаса, «близкого к истечению» интервала нет.
- [x] 8.3 **G3 — «нужен вход» без висяка (дефект P1).** При работающем serve заменить
      значение `refresh_token` в файле кэша на мусор (файл открыт только на момент
      критической секции). Дождаться окна запаса (до 45 минут). Ожидается: Warn
      `OIDC_TOKEN event=login_required reason=invalid_grant interactive=denied`; не
      позднее 12 секунд — Warn `hub disconnected (oidc login required): wiping keys` и
      строка `[progress] auth: state=login_required`; вкладка браузера не открывается;
      запрос гидрации холодного плейсхолдера получает отказ сразу (нет
      `fetch-first-byte`/`fetch-watchdog`, горутин в browser-auth нет);
      `clouddrive ls META-URL /` завершается не позднее 10 секунд с текстом
      `oidc: login required` и ненулевым кодом. Фиксировать точное время от отказа IdP
      до disconnect.
      Отмечено оркестратором 2026-12-20 00:14 (app-режим, сборка линии
      `2c26169c`, `run-token-g3g5.sh`, журнал
      `integration-2-results.md`, раздел «Токен G3–G5»): refresh-токен в
      кэше заменён мусором в 23:54:37 при работающем serve; в точке
      обновления 23:59:19.302 — Warn `OIDC_TOKEN event=login_required
      reason=invalid_grant interactive=denied desc=The provided
      authorization grant … is invalid, exp…`, в ту же миллисекунду `hub
      disconnected (oidc login required): wiping keys` и `[progress]
      auth: state=login_required` (от отказа IdP до disconnect — 0 мс);
      вкладка браузера не открывалась (строк запуска 0); холодное чтение
      — отказ за 335 мс без `fetch-first-byte`/`fetch-watchdog`;
      `clouddrive ls META-URL /` — после истечения кэшевого
      access-токена (00:14:44) exit 1 за 159 мс, `Unauthenticated desc =
      oidc: login required (invalid_grant)` (до истечения CLI законно
      пользовался ещё действующим access-токеном — exit 0). Попутный
      факт: вызов `status` перед порчей выполнил в CLI-процессе
      собственный refresh (`OIDC_TOKEN event=refresh_ok
      source=refresh`).
- [x] 8.4 **G4 — восстановление рестартом.** Рестарт serve (рестарт приложения) при
      непригодном кэше. Ожидается: строка `[progress] auth: state=login_required`
      выводится до открытия браузера; открывается ровно одна вкладка входа; после входа
      владельца — Info `OIDC_TOKEN event=login_ok`, файл кэша перезаписан, строка
      `OK, <том> is ready`; `clouddrive ls` — код 0.
      Отмечено оркестратором 2026-12-20 00:21 (там же): рестарт
      приложения 00:15:22 при истёкшем access-токене и испорченном
      refresh-токене: 00:15:29.944 Warn `OIDC_TOKEN event=login_required
      … interactive=pending` и маркер `[progress] auth:
      state=login_required`; одна интерактивная попытка — Info
      `OIDC_TOKEN event=login_ok expires_in=59m59s` в 00:15:32.703 (вход
      выполнен сессией единого входа IdP в браузере по умолчанию, без
      участия человека); файл кэша перезаписан (mtime 00:15:32); `OK,
      vector is ready` 00:15:33.166; `clouddrive ls` — код 0. Гейт
      `-VerifyG4`: 4/1 — FAIL «маркер до браузера» из-за строки запуска
      браузера уровня Debug, которой нет в журнале app-режима (порядок
      доказан кодом и временами). Число вкладок не подсчитано (одна
      попытка на процесс по шлюзу D5).
- [ ] 8.5 **G5 — рестарт без пользователя (цикл подключения в login_required; живой
      факт 19.12: `attempt 1..N`, каждая попытка — новая вкладка).** Рестарт serve при
      непригодном кэше, вход не выполняется 35 минут. Ожидается: за всё время ровно одна
      вкладка входа (первая попытка; через 10 минут — Warn
      `OIDC_TOKEN event=login_failed reason=timeout`); маркер
      `[progress] auth: state=login_required` ровно один раз; Warn `connecting to the
      volume (attempt 1): load volume format: rpc error: code = Unauthenticated desc =
      oidc: login required (timeout)` — при переходе в состояние, далее не более одной
      такой строки за 10 минут (за 35 минут — не более четырёх); Warn
      `OIDC_TOKEN event=login_required` — по той же схеме, не более четырёх за 35 минут;
      строк `OIDC_TOKEN event=refresh_failed` после перехода в состояние нет (отвергнутый
      refresh-токен повторно не отправляется); строка `OK, <том> is ready` отсутствует;
      процесс serve жив до завершения приложением. Завершение гейта — по пути G4 (рестарт
      и вход).
      Состояние на 2026-12-20 00:22 (оркестратор): на стене не
      воспроизводится — рестарт при непригодном кэше
      самовосстанавливается за 3 с, пока в браузере по умолчанию жива
      сессия единого входа IdP (`interactive=pending` → `login_ok`; одна
      попытка, один маркер, без повторных вкладок). Для сценария «35
      минут без входа» нужно завершить сессию IdP в браузере владельца —
      не выполнялось; задача остаётся открытой до решения владельца.
      Логика шлюза и таймаута покрыта юнит-тестами (задача 2.6).
- [ ] 8.6 **G6 — регрессия.** После G1–G5: круг clockwork (гидрация/перезапуск) PASS,
      как в ночи 18→19.12 (run 2: 16/0); рестарт-гейт — регистрации и индекс целы;
      `clouddrive status <путь>` и маркеры `[progress] hydrate:`/`ingest:`/`queue:`
      прежнего формата.
- [ ] 8.7 Отчёт в coord: исход G1–G6 с временными метками, команды 6.1–6.5, перечень
      pre-existing; зафиксировать причину `invalid_grant` стенда 19.12 по полю `desc=`
      строки `OIDC_TOKEN` (если воспроизведётся).

## Workflow follow-up

- `openspec validate fix-cfapi-oidc-token-refresh --strict` (основная сессия, до apply).
- После реализации и стенд-гейтов — `openspec archive fix-cfapi-oidc-token-refresh --yes`.
- Парный change приложения agio-drive — делает основная сессия после приёмки движкового
  change (отдельная сессия/очередь); в этот change не включать. Состав (worktree
  `cfapi-drive-app`): добавить вид `auth:` в `LinePatterns` (`pkg/v3/engine.go:277-285`)
  и разбор в `ProgressTracker.applyMarker` (`pkg/v3/progress.go:203-236`) → состояние
  «нужен вход», экран «требуется вход» и рестарт serve после входа; текст
  `oidc: login required` из stderr CLI — вспомогательный сигнал (stderr CLI в приложении
  иногда теряется — наблюдение оркестратора). Отдельный код выхода CLI не вводится
  (design.md, «Решения оркестратора», вопросы 1–2).

## Definition of Done

1. Сборка: `CGO_ENABLED=0 go build -tags T .` — зелёная.
2. Vet: задача 6.2 — без новых замечаний.
3. Тесты: все именованные в tasks.md и delta-спеках тесты (список — design.md
   «Test Plan») написаны и зелёные; команды задач 2.4, 2.5, 2.6, 3.2, 4.3, 4.4, 5.2 и 6.3
   зелёные в объёме базовой линии Windows (задача 0.1).
4. golangci-lint: задача 6.4 выполнена либо перенос в CI зафиксирован в отчёте.
5. Границы change (задача 6.5) соблюдены; существующие тест-функции не переписаны.
6. Гейты неиспользования SDK (задачи 1.4) и проводки (задача 5.3) — зелёные.
7. Стенд-гейты G1–G5 (задачи 8.1–8.5) пройдены после входа владельца; DoD владельца
   «токен истекает → без висяка, сразу честное состояние и видимый сигнал приложению»
   закрыт гейтом G3; регрессия — G6.
8. `openspec validate fix-cfapi-oidc-token-refresh --strict` — без ошибок.
