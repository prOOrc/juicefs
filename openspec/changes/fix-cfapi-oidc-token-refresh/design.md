# Design

Related Requirements: domain-meta-proxy (MODIFIED «gRPC metadata client» — сокращено до
определения драйвера, пять прежних сценариев сохранены дословно, остальные прежние
предложения вынесены в отдельные требования без изменения смысла; ADDED — 37 требований:
прежние предложения «gRPC metadata client» (параметры кэша и heartbeat, параметры OIDC,
TLS, метаданные аутентификации, heartbeat, сопоставление статусов с errno, восстановление
соединения) и новая механика токена — проактивный refresh и его запас, токен вне окна,
ретраи, прежний токен
во время ретраев, постоянный отказ, отказ повторной отправки отвергнутого
refresh-токена, перечитывание кэша под блокировкой, приём ротированного набора, ожидание
блокировки, сохранение до использования, владение жизненным циклом, неблокирующая проба,
запрос не ждёт идущий refresh, принудительный refresh, отказ RPC без токена, немедленный
disconnect, запросы после разрыва, heartbeat и `Unauthenticated`, условия и политика
интерактивного входа, его параметры, единственность попытки, журнал событий и его
демпфер повторных переходов, словарь и диагностика без секретов, hook и доступ к
состоянию входа),
domain-cfapi-provider (ADDED — 8 требований: маркер `auth:` и его перевооружение,
политики стека serve и CLI, цикл подключения serve в состоянии «нужен вход», быстрый
отказ hub-команд CLI, причина после errno-слоёв, сохранение входа при первом старте без
кэша).
Соблюдаются без правок SoT-требования «OIDC authentication» (domain-meta-proxy
spec.md:52), «Маркер готовности sync root» (domain-cfapi-provider spec.md:78),
«Единственный экземпляр провайдера» (:70), «Формат и уровень маркеров» (:965),
«Использование существующих механизмов доступа» (:840). Строки кода — HEAD 311d27d4;
строки SDK — модуль `github.com/prOOrc/oidc-login@v0.0.0-20260804072428-dd6d8e9d3c41`
в GOMODCACHE (пути относительно `pkg/` модуля SDK).

## Architectural Context

Цепочка токена сегодня: любой RPC `grpcMeta` → `withAuth` (pkg/meta/grpc_client.go:542-589)
→ `authGroup.Do("token", …)` (:576-578) → `(*oidc.TokenManager).BearerToken`
(pkg/oidc/token_manager.go:89-95) → `GetToken` (:78-85) → `ensureManager` (:50-73,
стартует рефрешер SDK на :71) → `mgr.GetToken` (SDK sdk/sdk.go:214-235). Все ~100
точек вызова RPC идут через `withAuth`/`withSessionID` (:591-595; `withSessionID` —
псевдоним `withAuth`), включая heartbeat (:703), lifecycle
(`grpc_client_lifecycle.go:32,49,70,115`), стримы (`grpc_client_events.go:52`,
`grpc_client_dir_handler.go:36`) и STS-прокси (`grpc_client_sts.go:48`).

Что делает SDK (сверено по коду):

1. `sdk.New` (sdk/sdk.go:108-212) выполняет discovery и один раз читает файл кэша
   (`FindByKey`, :205-209) в закрытое поле `currentToken`. Повторного чтения нет.
2. `refresherLoop` (:349-377): тик 30 с, refresh только при
   `remaining <= 60s && remaining > 0` (:369); результат `refreshLocked` выбрасывается
   выражением `_, _ =` (:371). Ретрая нет, лога нет.
3. `getTokenLocked` (:221-235): токен валиден и осталось более 60 с — вернуть; в окне
   60 с — одна попытка refresh, при отказе вернуть старый; истёк — `authenticateLocked`.
4. `authenticateLocked` (:302-332): `Authentication.Do` с `AuthCodeBrowserOption`
   (`AuthenticationTimeout: 10 * time.Minute`, :309), при ошибке — повтор с
   `AuthCodeKeyboardOption` (чтение stdin). `Authentication.Do`
   (usecases/authentication/authentication.go:98-150) перед этим сам пробует refresh
   тем же refresh-токеном (:105-112) — отвергнутый refresh-токен тратится ещё раз.
5. `GetCachedToken` (:241-268), вопреки комментарию «non-blocking», при истёкшем токене
   сам делает сетевой refresh (:254) под мьютексом `Manager.mu`.
6. Тексты ошибок SDK содержат секреты: `verifyToken` форматирует токен целиком
   (`…token response: %#v`, oidc/client/client.go:72 и :108).
7. Репозиторий кэша (tokencache/repository/repository.go): файл
   `<Directory>/<sha256(key)>` с JSON `{access_token,id_token,refresh_token}`; чтение
   `os.ReadFile` (:68-79); запись `os.WriteFile`, не атомарная (:124-137);
   межпроцессная блокировка `Lock` — `gofrs/flock` на `<sha256>.lock` (:156-177),
   блокирующий вызов (`LockFileEx(LOCKFILE_EXCLUSIVE_LOCK)`, gofrs/flock v0.13.0
   flock_windows.go:37-68).

Восстановление инцидента по этой цепочке: 02:02:40 токен истёк → первый RPC после
истечения входит в `authenticateLocked` → refresh отвергнут → browser-auth на 10 минут
под `Manager.mu`; singleflight удерживает все остальные `withAuth`, включая heartbeat →
02:12:46 таймаут browser-auth → keyboard-фолбэк (stdin без терминала — ошибка) →
`BearerToken` возвращает пустую строку → RPC без токена → proxy `Unauthenticated` →
`markHubOffline` → следующий heartbeat: `CachedBearerToken()==""` →
`disconnect("oidc token expired or revoked")` в 02:12:51 (совпадает с трассой).

Тот же дефект на старте serve (наблюдение 19.12): `connectWithRetry`
(cmd/clouddrive.go:1883-1908) на каждой попытке создаёт новый стек, и каждая попытка
снова входит в `authenticateLocked` — «browser-auth 10 минут → `Unauthenticated` → пауза
2–30 с», в логе `attempt 1..N`, каждая попытка открывает новую вкладку браузера. Вместе
с RPC-путём это закрывается D5 (одна попытка входа на процесс), D11 (цикл подключения в
состоянии «нужен вход») и D12 (отвергнутый refresh-токен не отправляется повторно).

Что переиспользуется без изменений: `sdk.Manager` как держатель компонентов
(экспортированные поля `Authentication`, `TokenCacheRepository`, `Client`, `CacheConfig`,
`CacheKey`, sdk/sdk.go:70-93); машина состояний hub (`HubOnline` → `HubOfflineConnected`
→ `HubDisconnected`, grpc_client.go:474-538); singleflight `authGroup` (:143);
`grpcStatusToErrno` (:854-871: `Unauthenticated` → `EACCES`); «OIDC check» heartbeat
(:692-697); `withCloudDriveStack` (:1913-1924); каденс 2 → 30 с и условие выхода
`connectWithRetry` (:1883-1908; добавляется только классификация ошибки, D11);
логгер `utils.GetLogger("juicefs")` и перехват лога hook’ом logrus
(образец — pkg/cfprovider/backendpath_test.go:155-156).

Ограничение: SDK не патчится (`replace` в go.mod запрещён), поэтому всё делается в
обёртке поверх экспортированных компонентов SDK. `grpcMeta.Subject` (grpc_client.go:425-433)
в этой линии вызывающих не имеет — сохраняется как in-memory метод. Parity движков
Redis/SQL/KV не затронута: правки `pkg/meta` — только драйвер `grpcMeta` и его
клиентские интерсепторы, общий код движков и `base_test.go` не меняются.

## Component Map

| Слой | Файл | Изменение |
|---|---|---|
| oidc | `pkg/oidc/token_manager.go` | `TokenManager` (in-memory `cur`, `deps`, часы), `ErrLoginRequired`, `ErrTokenUnavailable`, `tokenRefresher`/`tokenStore`/`tokenLoginer`; `ensureManager` без `StartRefresher` SDK; `BearerToken(ctx) (string, error)`, `CachedBearerToken`, `Subject`, `ForceRefresh`, `SetInteractivePolicy`, `SetOnLoginRequired`, `Stop` |
| oidc | `pkg/oidc/token_refresh.go` (новый) | константы политики, разбор `sub`/`exp`/`iat`, `tokenState`, `refreshCriticalSection`, `lockCache`, `saveWithRetry`, `classifyRefreshError`, `sanitizeDescription`, строки `OIDC_TOKEN`, `refresherLoop` обёртки, `rejectedRefreshTokens` (D12) |
| oidc | `pkg/oidc/token_interactive.go` (новый) | `InteractivePolicy`, `interactiveGate`, `browserLogin`, `interactiveOrFail`, `loginFailureClass`, `markLoginRequired` и отчёт состояния hook’у, `shouldWarnLoginRequired` (D13) |
| meta | `pkg/meta/grpc_client.go` | `tokenProvider` (`BearerToken` возвращает ошибку, `ForceRefresh`); обработка ошибки в `withAuth`; клиентские интерсепторы в `newGRPCMeta`; ветка `Unauthenticated` в `doHeartbeat`; поля `authErr`, `lastForcedRefresh`; `disconnect` без изменений |
| meta | `pkg/meta/grpc_client_auth.go` (новый) | `DisconnectReasonLoginRequired`, `withAuthFailure`/`authFailureFromContext`, `authFailureUnaryInterceptor`, `authFailureStreamInterceptor`, `noteTokenFailure`, `handleUnauthenticatedBeat`, `IsLoginRequired`, `OIDCAuthError`, `SetOIDCInteractivePolicy`, `SetOnOIDCLoginRequired` |
| CLI | `cmd/clouddrive.go` | `cloudDriveStackOptions` (`serveStackOptions`, `cliStackOptions`), параметр `buildCloudDriveStack`/`connectWithRetry`, регистрация политики и hook’а, нормализация ошибки в `withCloudDriveStack`, `cloudDriveLoginRequiredMarker`, `loginRequiredAnnouncer` в `cloudDriveServe`, `connectWarnPolicy` в `connectWithRetry` (D11) |
| тесты | «Test Plan» | `pkg/oidc/token_refresh_test.go`, `token_interactive_test.go`, `token_manager_wiring_test.go` (новые); новые функции в `pkg/oidc/token_manager_test.go`, `pkg/meta/grpc_client_auth_test.go`, `pkg/meta/hub_state_test.go`; `cmd/clouddrive_auth_test.go` (новый) |

Не затрагиваются: `pkg/oidc/validator.go`, `pkg/oidc/interceptor.go` (серверная
валидация), `pkg/cfprovider/**`, `cmd/sts_refresher.go`, `cmd/flags.go`
(`offline-timeout`), `cmd/mount.go`, go.mod/go.sum.

## Execution Flow

**А. Нормальная работа 24/7.** Токен выдан в T0, время жизни 60 мин, запас 15 мин.
Фоновый цикл обёртки каждые 30 с проверяет in-memory токен; при `remaining <= 15 мин`
входит в критическую секцию: блокировка кэша → перечитывание → на диске тот же набор →
`Client.Refresh` → `Save` → in-memory обновлён → Info
`OIDC_TOKEN event=refresh_ok … source=refresh`. RPC всё это время получают валидный
токен: пока refresh идёт, `BearerToken` отдаёт прежний валидный токен без ожидания.
Ни один RPC не попадает в интерактивный вход.

**Б. Транзиентный отказ IdP (сеть, 5xx).** Первая попытка в окне не удалась: Warn
`OIDC_TOKEN event=refresh_failed reason=http_503 attempt=1 next_in=15s expires_in=…`;
следующие попытки через 15 с, 30 с, 60 с, 120 с и далее каждые 120 с; RPC продолжают
получать прежний токен, пока осталось более 30 с. Успех в любой попытке — сброс счётчика,
Info `refresh_ok`. Если истекли и токен, и все попытки — `BearerToken` возвращает
`ErrTokenUnavailable`; запрос не уходит в сеть (локальный `Unauthenticated`), клиент
уходит в `HubOfflineConnected`; ближайший heartbeat видит пустой `CachedBearerToken` и
делает `disconnect("oidc token expired or revoked")` — прежняя причина и семантика.

**В. Refresh-токен отвергнут (инцидент 19.12).** `Client.Refresh` отвечает
`invalid_grant` → под блокировкой одно контрольное перечитывание (другой процесс мог уже
записать свежий набор) → Warn
`OIDC_TOKEN event=login_required reason=invalid_grant interactive=denied` → hook
`OnLoginRequired(true)` → serve печатает `[progress] auth: state=login_required`. В
работающем serve токен уже был получен в этом процессе — интерактивный вход не
запускается. Первый же RPC (или heartbeat, не позднее 12 с) получает `ErrLoginRequired` в
`withAuth` → `disconnect("oidc login required")` → Warn
`hub disconnected (oidc login required): wiping keys`, ключи стёрты; запрос отвечён
локально `Unauthenticated` (`EACCES`), следующие запросы — мгновенный отказ отменённым
контекстом (`EIO`). От отказа IdP до терминального состояния — секунды, а не 10 минут;
вкладки браузера нет.

**Г. Старт serve с непригодным кэшем (ранбук «перезапустить приложение и войти»).**
`cloudDriveServe` → `connectWithRetry` → `buildCloudDriveStack` → `metaCli.Load` →
`withAuth` → `BearerToken`: discovery → блокировка → перечитывание → refresh отклонён →
login required (hook печатает маркер) → процесс ещё не получал токен, и попытки входа в
нём ещё не было → browser-login (один раз, до 10 минут, callback `127.0.0.1:18080`
из `oidc-redirect-url`). Вход выполнен — набор сохранён в кэш, `Load` завершается, далее
`OK, <том> is ready`.

Вход не выполнен (таймаут 10 минут, занят порт callback) — `ErrLoginRequired`, `Load`
отвечает локальным `Unauthenticated`, `connectWithRetry` записывает Warn
`connecting to the volume (attempt N): load volume format: rpc error: code =
Unauthenticated desc = oidc: login required (timeout)` и повторяет с паузой 2–30 с (D11).
Пока причина та же: браузер повторно не открывается (шлюз D5), отвергнутый refresh-токен
в IdP не отправляется (D12), каждая попытка только перечитывает кэш и подхватывает токен,
записанный другим процессом (например, входом через приложение); Warn о попытке — не
чаще одного раза в 10 минут (остальные попытки — Debug), маркер уже выведен и не
повторяется; строка менеджера `OIDC_TOKEN event=login_required` пишется Warn один раз на
причину и далее не чаще раза в 10 минут (D13). Процесс serve живёт до завершения
приложением, маркер готовности не печатается (требование «Маркер готовности sync root»,
сценарий «Hub недоступен»).

**Д. Ротация другим процессом (движок + CLI).** CLI-процесс `clouddrive ls` стартовал,
когда до истечения оставалось 10 минут (в окне запаса): `BearerToken` входит в
критическую секцию, берёт блокировку, перечитывает — на диске набор, который только что
записал serve (`exp` позже, другой refresh-токен) → принимает его, refresh не вызывается,
Info `OIDC_TOKEN event=adopted source=cache`. Если CLI оказался первым — refresh делает
он и записывает набор, а serve на следующем тике принимает его с диска. Ровно один вызов
refresh на окно; refresh-токен не используется повторно.

**Е. Hub отверг локально валидный токен (отзыв, skew часов).** Heartbeat получает
`codes.Unauthenticated` на `FlushSession` → `handleUnauthenticatedBeat`: cached bearer
пуст → `disconnect("oidc token expired or revoked")` сразу; bearer есть →
`ForceRefresh` (не чаще раза в 2 минуты): успех — обычный исход неудачного такта
(`markHubOffline`, следующий такт переподключается с новым токеном); `ErrLoginRequired`
→ `disconnect("oidc login required")`; транзиентная ошибка — Warn менеджера
`OIDC_TOKEN event=refresh_failed`, `markHubOffline`, проверка offline-окна; повторное
отвержение в пределах 2 минут после успешного refresh →
`disconnect("oidc login required")`.

**Ж. CLI-команда с непригодным кэшем.** `clouddrive ls/hash/rm/dehydrate` и строка `Hub:`
в `status <путь> <META-URL>`: стек строится с `InteractiveOnlyWithoutCache`; в кэше есть
набор, refresh отклонён → `ErrLoginRequired` без вызова browser-login → команда
завершается ошибкой с текстом `oidc: login required (…)` и ненулевым кодом (dehydrate —
строка цели `error code=hub_unavailable`, причина в stderr); ни одна мутация не
выполняется. Кэш пуст (первый старт) — интерактивный вход сохранён (один раз).

## Invariants

- **I1.** Ни один запрос `grpcMeta` с настроенным OIDC не покидает процесс без
  заголовка `authorization`: нет валидного токена — локальный `Unauthenticated`.
- **I2.** После первого полученного в процессе токена интерактивный вход не запускается
  никогда; за время жизни процесса — не более одной попытки входа.
- **I3.** `CachedBearerToken` и `Subject` не выполняют ни discovery, ни сетевых вызовов,
  ни ожидания блокировок — только чтение in-memory состояния.
- **I4.** Каждый вызов `Client.Refresh` делается под блокировкой кэша после
  перечитывания файла; refresh-токен берётся у набора с самым поздним `exp` из пары
  (диск, память).
- **I5.** Обновлённый набор сохраняется в кэш (до 3 попыток) до возврата вызывающему;
  неудача сохранения — Warn, in-memory токен всё равно используется.
- **I6.** В состоянии login required refresh-токен больше не тратится: `BearerToken`
  возвращает `ErrLoginRequired` без I/O (sticky для экземпляра менеджера);
  refresh-токен, постоянно отвергнутый IdP, повторно не отправляется ни одним
  экземпляром менеджера этого процесса (D12).
- **I7.** В лог не попадают значения access-, ID- и refresh-токенов и сырые тексты
  ошибок SDK; причина — только из закрытого словаря (D8).
- **I8.** Блокировка кэша не удерживается во время discovery и интерактивного входа.
- **I9.** `HubDisconnected` остаётся терминальным до перемонтирования; disconnect при
  login required идёт через существующий `disconnect` (стирание ключей, `onWipe`).
- **I10.** Ветка `serviceCredential` в `withAuth`, режимы без OIDC и offline-семантика
  (`offline-timeout`, причины `offline for <d>` и `logout`) не меняются.
- **I11.** Формат маркеров `[progress] hydrate:`/`ingest:`/`queue:`, `OK, <том> is ready`,
  `walk complete:` и вывод `clouddrive status` не меняются; новый вид маркера один — `auth:`.
- **I12.** Файл кэша, его имя и формат JSON не меняются; go.mod/go.sum не меняются.
- **I13.** В состоянии «нужен вход» на старте serve процесс не завершается и не
  повторяет интерактивный вход; Warn о попытках подключения и Warn о повторных переходах
  в состояние с той же причиной — один раз на переход и далее не чаще одного раза в
  10 минут (D11, D13).

## Decisions & Rationale

### D1. Жизненным циклом токена владеет обёртка; `sdk.Manager` — держатель компонентов

Методы `GetToken`/`GetCachedToken`/`Authenticate` и `StartRefresher` SDK не вызываются
никогда: после истечения `getTokenLocked` неизбежно уходит в интерактивный вход
(sdk/sdk.go:234, :302-332), а точки внедрения в SDK нет. Обёртка держит собственную
копию токена и использует только экспортированные компоненты `sdk.Manager`
(sdk/sdk.go:70-93): `Client.Refresh` (неинтерактивный refresh с верификацией ID-токена,
oidc/client/client.go:47-60), `TokenCacheRepository` (`FindByKey`/`Save`/`Lock`),
`CacheConfig`/`CacheKey`, `Authentication` (разрешённый интерактивный вход). Собственное
поле `currentToken` SDK остаётся `nil` и нигде не читается.

```go
// Ошибки приобретения токена: текст стабильный и не содержит секретов.
var (
	// ErrLoginRequired терминальна: доступ возвращает только вход пользователя.
	ErrLoginRequired = errors.New("oidc: login required")
	// ErrTokenUnavailable транзиентна (сеть, таймаут, занятая блокировка).
	ErrTokenUnavailable = errors.New("oidc: token unavailable")
)

// tokenRefresher — неинтерактивная поверхность sdk.Manager.Client.
type tokenRefresher interface {
	Refresh(ctx context.Context, refreshToken string) (*sdk.TokenSet, error)
}

// tokenStore — поверхность общего кэша sdk.Manager.TokenCacheRepository.
type tokenStore interface {
	FindByKey(config tokencache.Config, key tokencache.Key) (*sdk.TokenSet, error)
	Save(config tokencache.Config, key tokencache.Key, tokenSet sdk.TokenSet) error
	Lock(config tokencache.Config, key tokencache.Key) (io.Closer, error)
}

// tokenLoginer — browser-flow authorization code поверх sdk.Manager.Authentication.
type tokenLoginer interface {
	Do(ctx context.Context) (*sdk.TokenSet, error)
}
```

```go
type TokenManager struct {
	cfg Config

	depsMu sync.Mutex
	deps   *tokenDeps // проводка ensureManager; тесты заполняют напрямую
	mgr    *sdk.Manager

	policy   atomic.Int32 // InteractivePolicy
	gotToken atomic.Bool  // токен был получен в этом процессе

	mu            sync.RWMutex // охраняет поля ниже
	cur           *sdk.TokenSet
	loginRequired bool
	loginReason   string
	failures      int       // подряд неудачных попыток refresh
	nextAttempt   time.Time // ранний момент следующей попытки
	authStateCb   func(bool)
	loginCancel   context.CancelFunc // отменяет идущий вход при Stop

	refreshMu sync.Mutex // сериализует критическую секцию refresh
	loginMu   sync.Mutex // сериализует интерактивный вход

	stop     chan struct{}
	stopOnce sync.Once
	now      func() time.Time // инъекция времени
}

type tokenDeps struct {
	refresher tokenRefresher
	store     tokenStore
	login     tokenLoginer
	cacheCfg  tokencache.Config
	cacheKey  tokencache.Key
}
```

Публичная поверхность (вместо `GetToken`; единственный потребитель сигнатуры
`BearerToken` — pkg/meta/grpc_client.go:576-578):

```go
func (m *TokenManager) BearerToken(ctx context.Context) (string, error) // "Bearer <ID-токен>"
func (m *TokenManager) CachedBearerToken(ctx context.Context) string    // только in-memory
func (m *TokenManager) Subject(ctx context.Context) string              // только in-memory
func (m *TokenManager) ForceRefresh(ctx context.Context) error          // D7
func (m *TokenManager) SetInteractivePolicy(p InteractivePolicy)
func (m *TokenManager) SetOnLoginRequired(cb func(loginRequired bool))
func (m *TokenManager) Stop()                                           // останавливает цикл и вход
```

Проводка в `ensureManager` — без `mgr.StartRefresher()`:

```go
	mgr, err := sdk.New(dctx, sdk.Config{ /* прежние поля cfg */ })
	if err != nil {
		return nil, fmt.Errorf("%w (discovery)", ErrTokenUnavailable)
	}
	m.mgr = mgr
	m.deps = &tokenDeps{
		refresher: mgr.Client,
		store:     mgr.TokenCacheRepository,
		login:     &browserLogin{auth: mgr.Authentication, provider: mgr.CacheKey.Provider},
		cacheCfg:  mgr.CacheConfig,
		cacheKey:  mgr.CacheKey,
	}
	m.loadFromCache(dctx) // одна блокировка-чтение; неудача — Warn, не отказ
	m.startRefresher()    // собственный цикл обёртки
```

Альтернативы: (а) обернуть `mgr.GetToken` снаружи — отклонена: после истечения он
неизбежно уходит в интерактивный вход, шва нет; (б) `replace` на форк SDK — запрещено;
(в) реализовать OAuth-refresh в форке без SDK — отклонена: дублирование верификации
ID-токена (JWKS, `aud`, `iss`) и риск расхождения с прокси.

Риск: зависимость от экспортированных полей SDK (`CacheConfig`, `CacheKey`) —
закрепляется wiring-тестом на httptest-провайдере (`token_manager_wiring_test.go`).

### D2. Токен: bearer — ID-токен, срок — `exp`, запас — четверть жизни

Bearer — ID-токен (`tok.IDToken`, pkg/oidc/token_manager.go:91-92); его и валидирует
прокси (требование «OIDC authentication»). Срок берётся из `exp` ID-токена разбором
payload локально, без проверки подписи (доверие — на стороне прокси, как и прежде у
`DecodeWithoutVerify`). Для расчёта запаса нужен `iat`, а `jwt.Claims` SDK его не отдаёт
(pkg/jwt/decode.go:21-35) — payload разбирается в обёртке (`base64.RawURLEncoding` →
JSON → `sub`, `exp`, `iat`).

| Понятие | Правило |
|---|---|
| валиден | `IDToken != ""`, `exp` разбирается, `exp - now > expirySkew` (30 с) |
| окно refresh | `exp - now <= refreshMargin` |
| `refreshMargin` | `(exp - iat) / 4`, зажат в `[2 мин, 15 мин]`; при отсутствующем или нестандартном `iat` (`iat >= exp`) — 10 мин |

Для стенда (60-минутный токен) запас равен 15 минутам: refresh начинается через 45 минут
после выдачи, у транзиентных отказов есть 15 минут на ретраи. Альтернатива «фиксированные
5 минут» отклонена: мало попыток при 60-минутном токене (требование владельца — большой
запас); «фиксированные 15 минут» отклонена: для короткоживущих токенов окно покрывало бы
всю жизнь токена и каждый вызов `BearerToken` делал бы refresh.

### D3. Политика: проактивный refresh, ретраи с паузой, старый токен до истечения

```go
const (
	refreshTick             = 30 * time.Second  // каденс фонового цикла
	minRefreshMargin        = 2 * time.Minute    // D2
	maxRefreshMargin        = 15 * time.Minute
	defaultRefreshMargin    = 10 * time.Minute   // без iat
	expirySkew              = 30 * time.Second   // «валиден» = осталось больше skew
	refreshHTTPTimeout      = 20 * time.Second   // один вызов Client.Refresh
	cacheLockTimeout        = 30 * time.Second   // ожидание блокировки кэша
	saveAttempts            = 3                  // попытки Save
	saveRetryDelay          = 100 * time.Millisecond
	retryBackoffBase        = 15 * time.Second   // пауза после n-й неудачи:
	retryBackoffMax         = 2 * time.Minute    // min(15s << (n-1), 2m)
	discoveryTimeout        = 15 * time.Second   // как прежде (token_manager.go:55)
	interactiveLoginTimeout = 10 * time.Minute   // как AuthenticationTimeout SDK
)
```

Попытками управляет один календарь `nextAttempt`: неудача — `now + backoff(n)`, успех —
`now + refreshTick`. Календарь общий для RPC-пути и фонового цикла, поэтому частота
обращений к IdP не зависит от числа RPC.

```go
type acquireMode int

const (
	acquireRPC         acquireMode = iota // из withAuth: не ждёт идущий refresh, пока токен валиден
	acquireBackground                     // фоновый цикл: ждёт
	acquireForced                         // ForceRefresh: игнорирует валидность и календарь
)

func (m *TokenManager) token(ctx context.Context, mode acquireMode) (*sdk.TokenSet, error) {
	if err := m.stickyLoginRequired(); err != nil { // I6: без I/O
		return nil, err
	}
	cur, st := m.snapshot()
	if st.valid && !st.inWindow && mode != acquireForced {
		return cur, nil
	}
	deps, err := m.ensureManager(ctx) // discovery ≤ 15 с; ошибка — ErrTokenUnavailable
	if err != nil {
		return nil, err
	}
	if st.valid && mode == acquireRPC {
		if !m.refreshMu.TryLock() {
			return cur, nil // refresh уже идёт: RPC продолжает с валидным токеном
		}
	} else {
		m.refreshMu.Lock()
	}
	defer m.refreshMu.Unlock()

	cur, st = m.snapshot() // пере-проверка: предыдущий владелец мог уже обновить
	if err := m.stickyLoginRequired(); err != nil {
		return nil, err
	}
	if st.valid && !st.inWindow && mode != acquireForced {
		return cur, nil
	}
	if mode != acquireForced && m.now().Before(m.nextAttemptLocked()) {
		if st.valid {
			return cur, nil
		}
		return nil, fmt.Errorf("%w (backoff)", ErrTokenUnavailable)
	}
	tok, err := m.refreshCriticalSection(ctx, deps, mode == acquireForced)
	if err == nil {
		return tok, nil
	}
	if mode == acquireRPC && errors.Is(err, ErrTokenUnavailable) {
		if cur, st := m.snapshot(); st.valid {
			return cur, nil // транзиентный отказ и lock-timeout не рвут RPC
		}
	}
	if mode != acquireRPC || !errors.Is(err, ErrLoginRequired) {
		return nil, err
	}
	return m.interactiveOrFail(ctx, deps, err) // D5
}
```

Постоянными считаются только клиентские ошибки RFC 6749 §5.2 — повтор того же
refresh-токена не может удаться (включая `invalid_grant` для отозванного, истёкшего или
повторно использованного токена):

```go
var permanentOAuth2Errors = map[string]bool{
	"invalid_request": true, "invalid_client": true, "invalid_grant": true,
	"unauthorized_client": true, "unsupported_grant_type": true, "invalid_scope": true,
}

// classifyRefreshError возвращает причину из закрытого словаря. Текст err в лог не идёт.
func classifyRefreshError(err error) (reason string, permanent bool) {
	var re *oauth2.RetrieveError // golang.org/x/oauth2 v0.36.0: ErrorCode, Response
	if errors.As(err, &re) {
		switch {
		case re.ErrorCode != "" && permanentOAuth2Errors[re.ErrorCode]:
			return re.ErrorCode, true
		case re.ErrorCode != "":
			return "oauth2_" + re.ErrorCode, false // temporarily_unavailable, server_error, прочие
		case re.Response != nil:
			return fmt.Sprintf("http_%d", re.Response.StatusCode), false
		}
		return "oauth2_error", false
	}
	var ne net.Error
	var ua x509.UnknownAuthorityError
	var op *net.OpError
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return "timeout", false
	case errors.Is(err, context.Canceled):
		return "canceled", false
	case errors.As(err, &ua): // x509-ошибки приходят внутри *net.OpError — проверяются раньше него
		return "tls", false
	case errors.As(err, &op):
		return "network", false
	}
	return "verify_failed", false // HTTP прошёл, SDK не принял набор (verifyToken)
}
```

Неудачная попытка: `failures++`, `nextAttempt = now + backoff`, Warn; прежний токен
подаётся, пока валиден. Постоянный отказ: состояние login required (sticky), Warn, hook.
RPC-путь при транзиентном отказе и тайм-ауте блокировки получает прежний валидный токен
вместо отказа (решение оркестратора по ревью 2026-12-19: отказ при валидном токене давал
локальный `Unauthenticated` на обычных вызовах, второй вызов IdP в обход backoff на
heartbeat и ложный цикл «hub unreachable»/«back online» с hook-флаппингом). Календарь
попыток от этого не меняется: отказ всё равно записан и `nextAttempt` отодвинут.
Альтернатива «ретрайить и `invalid_grant`» отклонена: каждый повтор тратит refresh-токен
и при включённом reuse detection усугубляет отзыв цепочки.

### D4. Межпроцессная координация: блокировка репозитория SDK + перечитывание

```go
func (m *TokenManager) refreshCriticalSection(ctx context.Context, deps *tokenDeps, force bool) (*sdk.TokenSet, error) {
	unlock, err := m.lockCache(ctx) // ≤ min(30 с, ctx); иначе ErrTokenUnavailable (lock_timeout)
	if err != nil {
		return nil, err
	}
	defer unlock()

	disk, derr := deps.store.FindByKey(deps.cacheCfg, deps.cacheKey)
	if derr != nil {
		disk = nil // файла нет или JSON не читается: на диске ничего новее нет
	}
	base := newerTokenSet(disk, m.current()) // по exp ID-токена; при равенстве — диск
	switch {
	case base == nil:
		return nil, m.markLoginRequired("no_token") // в кэше и в памяти набора нет
	case base.RefreshToken == "":
		return nil, m.markLoginRequired("no_refresh_token")
	}
	if bs := tokenState(base, m.now()); !force && bs.valid && !bs.inWindow {
		m.adopt(base) // ротировал другой процесс: refresh не тратится
		return base, nil
	}
	fp := sha256.Sum256([]byte(base.RefreshToken)) // D12: отпечаток refresh-токена
	if reason, ok := rejectedRefreshTokens.Load(fp); ok {
		return nil, m.markLoginRequired(reason.(string)) // этот токен IdP уже отверг в этом процессе
	}

	rctx, cancel := context.WithTimeout(ctx, refreshHTTPTimeout)
	defer cancel()
	tok, rerr := deps.refresher.Refresh(rctx, base.RefreshToken)
	if rerr != nil {
		reason, permanent := classifyRefreshError(rerr)
		if permanent {
			// Писатель, не берущий блокировку, мог записать свежий набор за время запроса.
			if again, aerr := deps.store.FindByKey(deps.cacheCfg, deps.cacheKey); aerr == nil &&
				again.IDToken != base.IDToken && tokenState(again, m.now()).valid {
				m.adopt(again)
				return again, nil
			}
			rejectedRefreshTokens.Store(fp, reason) // D12
			return nil, m.markLoginRequired(reason)
		}
		return nil, m.noteRefreshFailure(reason, base)
	}
	m.saveWithRetry(ctx, deps, tok) // ≤ 3 попыток; неудача — Warn save_failed
	return m.acquire(tok), nil
}
```

Ожидание блокировки — в горутине, чтобы отказ от ожидания не оставлял захваченную
блокировку (канал без буфера: после закрытия `giveUp` отправка невозможна, горутина
сразу освобождает блокировку):

```go
func (m *TokenManager) lockCache(ctx context.Context) (func(), error) {
	deps := m.deps
	type acquired struct {
		closer io.Closer
		err    error
	}
	giveUp := make(chan struct{})
	ch := make(chan acquired) // без буфера — обязательно
	go func() {
		closer, err := deps.store.Lock(deps.cacheCfg, deps.cacheKey)
		select {
		case ch <- acquired{closer, err}:
		case <-giveUp:
			if closer != nil {
				_ = closer.Close()
			}
		}
	}()
	timer := time.NewTimer(cacheLockTimeout)
	defer timer.Stop()
	select {
	case a := <-ch:
		if a.err != nil {
			return nil, a.err
		}
		return func() { _ = a.closer.Close() }, nil
	case <-ctx.Done():
		close(giveUp)
		return nil, ctx.Err()
	case <-timer.C:
		close(giveUp)
		return nil, errCacheLockTimeout
	}
}
```

`saveWithRetry` — до `saveAttempts` вызовов `store.Save` с паузой `saveRetryDelay`;
исчерпание — Warn `OIDC_TOKEN event=save_failed attempts=3`, набор всё равно
используется в памяти (I5).

Альтернативы: (а) собственный lock-файл — отклонена: имя `<sha256>` в SDK не
экспортируется (`computeChecksum`, repository.go:207-215), дублирование gob-кодирования
ключа даёт риск расхождения имён; (б) CAS по содержимому или mtime — отклонена: запись
SDK не атомарна (repository.go:133), гонки неизбежны. Windows: `gofrs/flock` →
`LockFileEx` (flock v0.13.0 flock_windows.go:37-68); lock-файл из каталога кэша не
удаляется (как и у CLI самого SDK).

Правило «побеждает набор с более поздним `exp`» защищает от двух ошибок: потратить устаревший
refresh-токен с диска, когда наша запись `Save` когда-то не удалась, и потратить
собственный refresh-токен, когда его уже ротировал другой процесс.

### D5. Политика интерактивного входа: одна попытка на процесс, только browser-flow

```go
// InteractivePolicy определяет, когда разрешён browser-login.
type InteractivePolicy int32

const (
	// InteractiveUntilFirstToken: пока процесс не получил первый токен — первый старт
	// без кэша и непригодный кэш на старте (serve, mount и прочие потребители grpc-меты).
	InteractiveUntilFirstToken InteractivePolicy = iota
	// InteractiveOnlyWithoutCache: только если в кэше нет набора токенов; непригодный
	// кэш даёт ErrLoginRequired (hub-команды CLI clouddrive).
	InteractiveOnlyWithoutCache
)

// interactiveGate разрешает одну интерактивную попытку за время жизни процесса.
var interactiveGate atomic.Bool
```

Правила (I2):

1. Вход запускается только из `BearerToken` (не из `CachedBearerToken`/`Subject`) и только
   после того, как неинтерактивное приобретение вернуло `ErrLoginRequired`.
2. `interactiveGate.CompareAndSwap(false, true)` — одна попытка на процесс независимо от
   числа экземпляров `TokenManager`: цикл `connectWithRetry` создаёт новый стек на каждую
   попытку, и без шлюза каждая попытка открывала бы вкладку браузера (наблюдение 19.12).
   Тем же шлюзом закрывается требование «в состоянии login_required цикл подключения не
   запускает новых интерактивных входов» — отдельный флаг в `cmd` не нужен (D11).
3. Режим по умолчанию `InteractiveUntilFirstToken`: `gotToken` — поле экземпляра и
   становится `true` при первом же приобретении токена этим экземпляром (refresh,
   adoption, вход) — с этого момента вход этим экземпляром запрещён. Процессная гарантия
   — «не более одной попытки входа» (шлюз из п. 2, ≤1 попытка на экземпляр/процесс);
   формулировка спеки «после первого токена в процессе — никогда» держится на паре
   «шлюз + gotToken»: единственная попытка либо приносит токен, либо тратится на отказ.
4. `InteractiveOnlyWithoutCache`: вход разрешён только при причине `no_token` (в кэше и в
   памяти набора нет — первый старт без кэша); непригодный кэш сразу даёт `ErrLoginRequired`.

```go
func (m *TokenManager) mayStartInteractive() bool {
	switch InteractivePolicy(m.policy.Load()) {
	case InteractiveOnlyWithoutCache:
		return m.loginRequiredReason() == "no_token" // первый старт без кэша
	default:
		return !m.gotToken.Load() // стартовый режим: пока процесс не получил токен
	}
}

func (m *TokenManager) interactiveOrFail(ctx context.Context, deps *tokenDeps, cause error) (*sdk.TokenSet, error) {
	select {
	case <-m.stop:
		return nil, cause // процесс остановлен: вход не начинается
	default:
	}
	if !m.mayStartInteractive() {
		return nil, cause
	}
	m.loginMu.Lock()
	defer m.loginMu.Unlock()
	if cur, st := m.snapshot(); st.valid { // другая горутина процесса уже вошла
		return cur, nil
	}
	if !interactiveGate.CompareAndSwap(false, true) {
		return nil, cause
	}
	select {
	case <-m.stop:
		return nil, cause // Stop пришёл, пока открывался шлюз
	default:
	}
	lctx, cancel := context.WithTimeout(ctx, interactiveLoginTimeout)
	go func() { // Stop() отменяет вход и при гонке с открытием шлюза
		select {
		case <-m.stop:
			cancel()
		case <-lctx.Done():
		}
	}()
	m.setLoginCancel(cancel) // Stop() отменяет идущий вход
	defer func() { m.setLoginCancel(nil); cancel() }()
	tok, err := deps.login.Do(lctx)
	if err != nil {
		m.logWarn("login_failed", loginFailureClass(err)) // timeout | canceled | failed
		return nil, fmt.Errorf("%w (%s)", ErrLoginRequired, loginFailureClass(err))
	}
	m.saveWithRetry(ctx, deps, tok)
	return m.acquire(tok), nil
}
```

Вход — browser-flow SDK без keyboard-фолбэка (`authenticateLocked` SDK использует оба;
keyboard читает stdin — в супервизируемом процессе это неограниченное ожидание):

```go
// browserLogin — authorization-code flow в браузере поверх sdk.Manager.Authentication;
// keyboard-фолбэк authenticateLocked SDK (sdk/sdk.go:315-327) не используется.
type browserLogin struct {
	auth     *authentication.Authentication
	provider sdkoidc.Provider // mgr.CacheKey.Provider
}

func (l *browserLogin) Do(ctx context.Context) (*sdk.TokenSet, error) {
	out, err := l.auth.Do(ctx, authentication.Input{
		Provider:        l.provider,
		TLSClientConfig: tlsclientconfig.Config{},
		GrantOptionSet: authentication.GrantOptionSet{
			AuthCodeBrowserOption: &authcode.BrowserOption{
				AuthenticationTimeout: interactiveLoginTimeout,
				BindAddress:           bindAddressOf(l.provider.RedirectURL), // host:port из oidc-redirect-url
			},
		},
	})
	if err != nil {
		return nil, err
	}
	tok := out.TokenSet
	return &tok, nil
}
```

`CachedTokenSet` в `Input` не передаётся: refresh уже выполнен и отвергнут, повторно
refresh-токен не тратится (SDK при непустом `CachedTokenSet` сам делает refresh,
authentication.go:105-112). `bindAddressOf` повторяет закрытую `extractBindAddress`
SDK (sdk/sdk.go:381-393): `net/url` → `u.Host`; порт callback (`127.0.0.1:18080` на
стенде) задаёт `oidc-redirect-url`.

Отчёт состояния: hook `SetOnLoginRequired` вызывается вне мьютексов — `true` при входе
в состояние login required (до попытки входа), `false` после каждого успешного
приобретения токена (refresh, adoption, вход).

Альтернативы: (а) «serve строго неинтерактивен, вход — только отдельной подкомандой
`clouddrive login`» — отклонена как единственное решение: ломает существующий первый
старт (вход выполняет сам движок) и требует одновременного change приложения;
подкоманда остаётся кандидатом на follow-up (решение оркестратора, вопрос 3: в этом
change не вводится); (б) «интерактив только при пустом кэше для всех команд» —
отклонена: тогда serve после рестарта с истёкшим refresh-токеном не смог бы выполнить
вход (ранбук владельца — перезапустить приложение и войти); (в) повторные попытки входа
по таймеру — отклонена: шторм вкладок браузера в отсутствие пользователя; решение о
повторной попытке — за приложением (рестарт serve).

Режим по умолчанию `InteractiveUntilFirstToken` для serve подтверждён оркестратором:
первый старт приложения рассчитывает на интерактивный вход самого serve (браузер
открывает движок) и на собственный вход в UI (`OIDCService.Login`, cfapi-drive-app
pkg/v3/oidc.go:84); CLI-команда, открывающая браузер, приложением не используется.

### D6. RPC без валидного токена: локальный `Unauthenticated`, немедленный disconnect

```go
// tokenProvider — минимальный интерфейс withAuth, OIDC-check heartbeat и Shutdown.
// Реализация — *oidc.TokenManager.
type tokenProvider interface {
	// BearerToken возвращает "Bearer <ID-токен>" или ошибку: oidc.ErrLoginRequired
	// терминальна, oidc.ErrTokenUnavailable транзиентна.
	BearerToken(ctx context.Context) (string, error)
	// CachedBearerToken не блокирует: без refresh и без ожидания мьютексов.
	CachedBearerToken(ctx context.Context) string
	// ForceRefresh обновляет токен сейчас, игнорируя валидность и календарь попыток.
	ForceRefresh(ctx context.Context) error
	// Subject — 'sub' in-memory ID-токена (неблокирующе).
	Subject(ctx context.Context) string
	Stop()
}
```

`withAuth` (замена блока grpc_client.go:573-582; метаданные при пустом токене меняются
только добавлением значения в контекст — `TestWithAuthEmptyToken` остаётся зелёным):

```go
	if m.tokenManager != nil {
		bearer, err, _ := m.authGroup.Do("token", func() (interface{}, error) {
			return m.tokenManager.BearerToken(ctx)
		})
		switch {
		case err != nil:
			m.noteTokenFailure(err)
			ctx = withAuthFailure(ctx, err) // I1: запрос не уйдёт без токена
		default:
			m.authErr = nil // успех сбрасывает последнюю ошибку приобретения (решение по ревью)
			if token, ok := bearer.(string); ok && token != "" {
				md["authorization"] = []string{bearer}
			}
		}
	}
```

```go
// DisconnectReasonLoginRequired — причина disconnect при отвергнутом refresh-токене.
const DisconnectReasonLoginRequired = "oidc login required"

// noteTokenFailure запоминает ошибку и сразу разрывает сессию при login required.
func (m *grpcMeta) noteTokenFailure(err error) {
	m.hubMu.Lock()
	m.authErr = err
	m.hubMu.Unlock()
	if errors.Is(err, oidc.ErrLoginRequired) && m.sid != 0 && m.HubState() != HubDisconnected {
		m.disconnect(DisconnectReasonLoginRequired)
	}
}
```

Условие `m.sid != 0`: до `NewSession` (старт serve, первая фаза CLI-команд) клиент ещё не
подключён — «hub disconnected» о нём не пишется, запрос просто отвечает локальным
отказом, и `connectWithRetry` печатает причину в своей строке.

Клиентские интерсепторы в `newGRPCMeta` (dial options, grpc_client.go:291-299) —
короткое замыкание до сети; все ~100 точек вызова RPC получают отказ без правок:

```go
type authFailureKey struct{}

func withAuthFailure(ctx context.Context, err error) context.Context {
	return context.WithValue(ctx, authFailureKey{}, err)
}

func authFailureFromContext(ctx context.Context) error {
	err, _ := ctx.Value(authFailureKey{}).(error)
	return err
}

func authFailureUnaryInterceptor(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	if err := authFailureFromContext(ctx); err != nil {
		return status.Error(codes.Unauthenticated, err.Error()) // сеть не трогается
	}
	return invoker(ctx, method, req, reply, cc, opts...)
}

func authFailureStreamInterceptor(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	if err := authFailureFromContext(ctx); err != nil {
		return nil, status.Error(codes.Unauthenticated, err.Error())
	}
	return streamer(ctx, desc, cc, method, opts...)
}
```

Сигнатуры — по grpc v1.80.0 (`interceptor.go:43`, `:63`). Пробросы политики и hook’а в
менеджер токена и доступ к последней ошибке:

```go
func (m *grpcMeta) SetOIDCInteractivePolicy(p oidc.InteractivePolicy) {
	if tp, ok := m.tokenManager.(interface{ SetInteractivePolicy(oidc.InteractivePolicy) }); ok {
		tp.SetInteractivePolicy(p)
	}
}

func (m *grpcMeta) SetOnOIDCLoginRequired(cb func(bool)) {
	if tp, ok := m.tokenManager.(interface{ SetOnLoginRequired(func(bool)) }); ok {
		tp.SetOnLoginRequired(cb)
	}
}

// OIDCAuthError возвращает последнюю ошибку приобретения токена (nil — успешна).
func (m *grpcMeta) OIDCAuthError() error {
	m.hubMu.Lock()
	defer m.hubMu.Unlock()
	return m.authErr
}

// IsLoginRequired сообщает, что err — отказ «нужен вход»: сентинел или локальный
// Unauthenticated с тем же текстом.
func IsLoginRequired(err error) bool {
	if errors.Is(err, oidc.ErrLoginRequired) {
		return true
	}
	if se, ok := status.FromError(err); ok {
		return se.Code() == codes.Unauthenticated && strings.HasPrefix(se.Message(), oidc.ErrLoginRequired.Error())
	}
	return false
}
```

Альтернативы: (а) отменённый контекст, как при `HubDisconnected` (:550-554) — отклонена
для момента обнаружения: вызывающий получил бы `context.Canceled` (`EIO`) без причины, и
`connectWithRetry` не смог бы показать «нужен вход»; после `disconnect` действует
прежнее правило отменённого контекста (I9); (б) слать запрос без токена и ждать ответа
прокси — отклонена: лишний раунд, а при недоступном hub — таймаут вместо мгновенного
отказа; (в) править ~100 точек вызова — отклонена: интерсептор даёт тот же результат без
правок.

### D7. Heartbeat получает `Unauthenticated` от hub: принудительный refresh с лимитом

Сегодня неуспешный такт heartbeat любого рода уходит в `markHubOffline` (:708-713), и
отвергнутый токен обнаруживается только на следующем такте через пустой
`CachedBearerToken` — либо вовсе через `offline-timeout` (15 минут), если токен локально
ещё валиден (отзыв, skew часов). `FlushSession` — чистый сигнал: это не FEK-запрос, и
ответ `Unauthenticated` на него означает проблему токена (для `Open` на томах с
шифрованием по plaintext-каналу прокси тоже отвечает `Unauthenticated` — требование
«Plaintext FEK delivery requires TLS», domain-meta-proxy spec.md:277; поэтому data-path
RPC в этой ветке не анализируются).

```go
const (
	forcedRefreshMinInterval = 2 * time.Minute
	forcedRefreshTimeout     = 25 * time.Second
)

// doHeartbeat, ветка ошибки (после logger.Debugf("Heartbeat error: %v", err)):
	if err != nil {
		logger.Debugf("Heartbeat error: %v", err)
		if status.Code(err) == codes.Unauthenticated {
			m.handleUnauthenticatedBeat()
			return
		}
		m.markHubOffline()
		m.checkOfflineTimeout()
		return
	}

func (m *grpcMeta) handleUnauthenticatedBeat() {
	if m.HubState() == HubDisconnected {
		return // withAuth уже разорвал сессию (login required)
	}
	if m.tokenManager == nil {
		m.markHubOffline()
		m.checkOfflineTimeout()
		return
	}
	if m.tokenManager.CachedBearerToken(context.Background()) == "" {
		m.disconnect("oidc token expired or revoked") // прежняя причина, сразу
		return
	}
	m.hubMu.Lock()
	recent := !m.lastForcedRefresh.IsZero() && time.Since(m.lastForcedRefresh) < forcedRefreshMinInterval
	m.hubMu.Unlock()
	if recent {
		if cb := m.onLoginRequired; cb != nil {
			cb(true) // маркер serve: hook менеджера здесь молчит (токен в менеджере валиден)
		}
		m.disconnect(DisconnectReasonLoginRequired) // свежевыпущенный токен снова отвергнут
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), forcedRefreshTimeout)
	defer cancel()
	if err := m.tokenManager.ForceRefresh(ctx); err == nil {
		m.hubMu.Lock()
		m.lastForcedRefresh = time.Now() // лимит — только от успешного refresh
		m.hubMu.Unlock()
	} else if errors.Is(err, oidc.ErrLoginRequired) {
		m.disconnect(DisconnectReasonLoginRequired)
		return
	} else {
		// Причина уже записана менеджером Warn-строкой OIDC_TOKEN event=refresh_failed (D8).
		logger.Debugf("OIDC: hub rejected the bearer token, forced refresh did not succeed: %v", err)
	}
	m.markHubOffline() // неудачный такт: переподключение на следующем такте с новым токеном
	m.checkOfflineTimeout()
}
```

Уровень debug сохраняет прежнее правило «ошибка heartbeat записывается только на
debug» (требование «Heartbeat gRPC-клиента»): Warn о причине уже записан менеджером
(D8). Текст `err` безопасен и в debug: ошибки менеджера строятся только из сентинел и
словаря причин. Лимит `forcedRefreshMinInterval` не даёт крутить refresh на каждом такте
при конфигурационном расхождении (другой `client_id` у прокси) и отсчитывается только от
успешного `ForceRefresh` (решение по ревью): транзиентная неудача лимит не ставит —
следующее отвержение повторяет попытку, а не отключает клиента без выпуска нового токена.
Повторное отвержение свежевыпущенного токена объявляется hook'ом клиента: hook менеджера
в этой ветке молчит (его собственный токен валиден), маркер serve обязан появиться и здесь.

### D8. Диагностика без секретов

Формат — префикс `OIDC_TOKEN`, key=value без кавычек и путей:

| Событие | Уровень | Строка |
|---|---|---|
| refresh удался | Info | `OIDC_TOKEN event=refresh_ok source=refresh expires_in=<d>` |
| принят чужой набор | Info | `OIDC_TOKEN event=adopted source=cache expires_in=<d>` |
| вход удался | Info | `OIDC_TOKEN event=login_ok expires_in=<d>` |
| refresh не удался | Warn | `OIDC_TOKEN event=refresh_failed reason=<r> attempt=<n> next_in=<d> expires_in=<d>` |
| блокировка не получена | Warn | `OIDC_TOKEN event=refresh_skipped reason=lock_timeout` |
| нужен вход | Warn | `OIDC_TOKEN event=login_required reason=<r> interactive=denied` либо `interactive=pending` |
| вход не удался | Warn | `OIDC_TOKEN event=login_failed reason=<timeout, canceled или failed>` |
| запись в кэш не удалась | Warn | `OIDC_TOKEN event=save_failed attempts=3` |

Словарь причин `<r>` (закрытый): `invalid_request`, `invalid_client`, `invalid_grant`,
`unauthorized_client`, `unsupported_grant_type`, `invalid_scope`, `oauth2_<код>`
(`temporarily_unavailable`, `server_error`, прочие коды RFC 6749), `oauth2_error`,
`http_<статус>`, `timeout`, `canceled`, `network`, `tls`, `verify_failed`, `no_token`,
`no_refresh_token`, `lock_timeout`, `backoff`, `discovery`. Поле `desc=` добавляется
только для `*oauth2.RetrieveError` с непустым `ErrorDescription` и только после
`sanitizeDescription`: печатный ASCII, не более 120 символов, серии из 24 и более
«токеноподобных» символов (`[A-Za-z0-9_./+=-]`) заменяются на `<redacted>`.

Запреты (I7): текст ошибки SDK никогда не форматируется в лог (`%v`/`%s` от ошибки
`Refresh`/`Do`); набор токенов (`*sdk.TokenSet`) никогда не логируется.

Альтернатива «логировать как есть» отклонена: `verifyToken` вставляет в текст ошибки
весь токен (client.go:72, :108). Альтернатива «не логировать `desc=` вовсе» отклонена:
без описания `invalid_grant` не отличить истёкший refresh-токен от повторно
использованного — а именно это неизвестно по инциденту 19.12.

### D9. Видимость для приложения: маркер serve и ошибка CLI

```go
// cloudDriveStackOptions — как стек hub аутентифицируется (D5, D9).
type cloudDriveStackOptions struct {
	InteractivePolicy oidc.InteractivePolicy
	OnLoginRequired   func(loginRequired bool) // nil — без hook
}

func serveStackOptions(onLoginRequired func(bool)) cloudDriveStackOptions {
	return cloudDriveStackOptions{InteractivePolicy: oidc.InteractiveUntilFirstToken, OnLoginRequired: onLoginRequired}
}

func cliStackOptions() cloudDriveStackOptions {
	return cloudDriveStackOptions{InteractivePolicy: oidc.InteractiveOnlyWithoutCache}
}
```

Сигнатуры: `buildCloudDriveStack(metaURI string, sts *stsNodeOptions, subdir string,
opt cloudDriveStackOptions)` и `connectWithRetry(ctx context.Context, metaURI string,
sts *stsNodeOptions, subdir string, onLoginRequired func(bool))`. Точки вызова:
`cloudDrivePlainHubLine` (:876) и `withCloudDriveStack` (:1918) — `cliStackOptions()`;
`connectWithRetry` (:1887) — `serveStackOptions(onLoginRequired)`; `cloudDriveServe`
(:1513) — `connectWithRetry(ctx, …, announce.handle)`. Регистрация в
`buildCloudDriveStack` сразу после `metaCli := meta.NewClient(metaURI, metaConf)`
(:1703) и до первого RPC (`metaCli.Load`, :1704):

```go
	if gm, ok := metaCli.(interface {
		SetOIDCInteractivePolicy(oidc.InteractivePolicy)
		SetOnOIDCLoginRequired(func(bool))
	}); ok {
		gm.SetOIDCInteractivePolicy(opt.InteractivePolicy)
		gm.SetOnOIDCLoginRequired(opt.OnLoginRequired)
	}
```

Маркер serve — семейство `[progress] <kind>: key=value` (pkg/cfprovider/progress.go:132-139,
уровень INFO — :213-221):

```go
const cloudDriveLoginRequiredMarker = "[progress] auth: state=login_required"

// loginRequiredAnnouncer печатает маркер по фронту: один раз на переход в состояние
// «нужен вход»; успешное приобретение токена перевооружает объявление.
type loginRequiredAnnouncer struct {
	mu            sync.Mutex
	loginRequired bool
	out           func(line string) // logger.Info в serve; перехват в тестах
}

func (a *loginRequiredAnnouncer) handle(loginRequired bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if loginRequired == a.loginRequired {
		return
	}
	a.loginRequired = loginRequired
	if loginRequired {
		a.out(cloudDriveLoginRequiredMarker)
	}
}
```

В `cloudDriveServe` (перед `connectWithRetry`, :1513):

```go
	announce := &loginRequiredAnnouncer{out: func(line string) { logger.Info(line) }}
	stack, err := connectWithRetry(ctx, metaURI, stsNodeOptionsFrom(c), c.String("subdir"), announce.handle)
```

Ошибка CLI — errno-слои `pkg/fs`/`pkg/vfs` превращают `Unauthenticated` в `EACCES` и
теряют причину; `withCloudDriveStack` восстанавливает её по последней ошибке менеджера:

```go
	stack, err := buildCloudDriveStack(metaURI, stsNodeOptionsFrom(c), c.String("subdir"), cliStackOptions())
	if err != nil {
		return err // текст уже содержит «oidc: login required (…)» / «oidc: token unavailable (…)»
	}
	defer stack.Close()
	if err := fn(stack); err != nil {
		var authErr error
		if gm, ok := stack.metaCli.(interface{ OIDCAuthError() error }); ok {
			authErr = gm.OIDCAuthError()
		}
		return loginRequiredError(err, authErr)
	}
	return nil
```

```go
// loginRequiredError возвращает явный текст «нужен вход», когда последняя ошибка
// менеджера токена — ErrLoginRequired; иначе — исходную ошибку.
func loginRequiredError(err, authErr error) error {
	if errors.Is(authErr, oidc.ErrLoginRequired) {
		return authErr
	}
	return err
}
```

Для `dehydrate` это означает прежний строковый контракт `error code=hub_unavailable`
и причину `oidc: login required (…)` в stderr (cmd/clouddrive.go:1482-1484); для
`status <путь> <META-URL>` plain-файла — `Hub: … not checked (hub listing failed
oidc: login required (…))` (:878). Вывод `status` не меняется.

Отдельный код выхода CLI для login required не вводится (решение оркестратора, вопрос 2):
ненулевой код 1 и стабильный текст. Для парного change приложения договорённость та же;
при его разработке учесть, что stderr CLI в приложении иногда теряется (наблюдение
оркестратора) — состояние «нужен вход» надёжнее брать из маркера serve и кода выхода.

Альтернативы: (а) строка `Auth:` в `clouddrive status` — отклонена: `status` без
META-URL не знает эмитента и каталога кэша, а с META-URL превращал бы локальную команду
в сетевую; вывод `status` закреплён change’ом fix-cfapi-write-meta-create («остаётся
прежним»); (б) завершение serve кодом выхода — отклонена: меняет supervision-контракт и
терминальную семантику `HubDisconnected`; (в) периодический маркер состояния —
отклонена: десятки тысяч строк в сутки в терминальном состоянии.

### D10. Жизненный цикл обёртки

`ensureManager` запускает `refresherLoop` обёртки (тик `refreshTick`; каждый тик —
`token(ctx, acquireBackground)` с контекстом `refreshTick - 5s`); `Stop()` закрывает
`stop`, отменяет идущий интерактивный вход (`loginCancel`) и вызывает `mgr.Stop()`
(закрывает канал `stop` SDK — для симметрии, рефрешер SDK не запускался). `Stop`
идемпотентна (`stopOnce`); `grpcMeta.Shutdown` вызывает её без изменений
(grpc_client.go:379-382). SDK-рефрешер не запускается никогда — конфликт двух циклов
исключён (требование владельца, пункт 4). `Stop()` — путь остановки внутри процесса;
контекст serve в стек не прокидывается: приложение завершает serve принудительно (D11).

### D11. Цикл подключения serve в состоянии «нужен вход»: без повторного входа и без спама Warn

Требование оркестратора (наблюдение 19.12 на старте serve: в логе `attempt 1..N`, каждая
попытка открывала новую вкладку браузера, Warn каждые 30 с): (а) новых интерактивных
входов нет; (б) Warn о попытках — один раз на переход в состояние, далее не чаще раза в
5–10 минут или молча; (в) процесс живёт по сценарию «Hub недоступен» требования «Маркер
готовности sync root» и печатает маркер один раз.

Пункт (а) закрывает шлюз D5: каждая попытка создаёт новый `TokenManager`, но
`interactiveGate` процессный — со второй попытки `BearerToken` возвращает
`ErrLoginRequired` без входа. Процессная гарантия по входу — «не более одной попытки на
процесс» (шлюз D5, ≤1 попытка на экземпляр/процесс); «без входа после первого токена»
даёт `gotToken` экземпляра (решение по ревью: гарантия спеки держится на паре
«шлюз + gotToken», а не на процессном поле). Пункт (в) обеспечивают прежние каденс 2 → 30 с и условие
выхода цикла (успех или отмена ctx) и объявитель D9 (повторные `true` от новых
экземпляров менеджера подавляются). Пункт (б) — единственное изменение в
`connectWithRetry` (cmd/clouddrive.go:1883-1908):

```go
// connectLoginRequiredWarnInterval — минимальная пауза между Warn о неудачных попытках
// подключения, пока причина — «нужен вход» (D11).
const connectLoginRequiredWarnInterval = 10 * time.Minute

// connectWarnPolicy решает, записывать ли неудачную попытку подключения уровнем Warn.
// Причина «нужен вход»: Warn один раз на переход в состояние и далее не чаще одного раза
// в interval; иная причина — Warn на каждой попытке (прежнее поведение).
type connectWarnPolicy struct {
	interval          time.Duration
	now               func() time.Time
	loginRequired     bool
	lastLoginRequired time.Time
}

func newConnectWarnPolicy() connectWarnPolicy {
	return connectWarnPolicy{interval: connectLoginRequiredWarnInterval, now: time.Now}
}

// note возвращает true, если неудачную попытку нужно записать уровнем Warn.
func (p *connectWarnPolicy) note(loginRequired bool) bool {
	if !loginRequired {
		p.loginRequired = false
		return true
	}
	if !p.loginRequired || p.now().Sub(p.lastLoginRequired) >= p.interval {
		p.loginRequired = true
		p.lastLoginRequired = p.now()
		return true
	}
	return false
}
```

```go
func connectWithRetry(ctx context.Context, metaURI string, sts *stsNodeOptions, subdir string, onLoginRequired func(bool)) (*cloudDriveStack, error) {
	const maxDelay = 30 * time.Second
	delay := 2 * time.Second
	warnPolicy := newConnectWarnPolicy()
	for attempt := 1; ; attempt++ {
		stack, err := buildCloudDriveStack(metaURI, sts, subdir, serveStackOptions(onLoginRequired))
		if err == nil {
			if attempt > 1 {
				logger.Infof("volume %s connected after %d attempts", stack.format.Name, attempt)
			}
			return stack, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Формат Warn-строки прежний: по ней ищут причину отказа в логе стенда.
		if warnPolicy.note(meta.IsLoginRequired(err)) {
			logger.Warnf("connecting to the volume (attempt %d): %v; retrying in %s", attempt, err, delay)
		} else {
			logger.Debugf("connecting to the volume (attempt %d): %v; retrying in %s", attempt, err, delay)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
		delay *= 2
		if delay > maxDelay {
			delay = maxDelay
		}
	}
}
```

`meta.IsLoginRequired(err)` (D6) распознаёт отказ через обёртку `buildCloudDriveStack`
(`fmt.Errorf("load volume format: %w", err)`, cmd/clouddrive.go:1707): `status.FromError`
раскрывает цепочку `%w`. Ошибка с иным статусом (недоступный hub) возвращает циклу
прежнее поведение — Warn на каждой попытке.

Альтернативы: (а) замедлить каденс попыток в состоянии «нужен вход» — отклонена: каденс
2–30 с закреплён требованием «Маркер готовности sync root» и задаёт скорость подхвата
токена, записанного другим процессом; (б) полное молчание после первого Warn —
отклонена: состояние длится часами, редкая строка в INFO+-логе показывает, что serve
ждёт входа; 10 минут — верхняя граница из требования оркестратора; (в) прокинуть
контекст serve в стек, чтобы прерывать интерактивный вход первой попытки, — отклонена
оркестратором (вопрос 5): приложение завершает serve принудительно (`taskkill /PID /F` →
`windows.TerminateProcess`, cfapi-drive-app pkg/v3/supervisorhost_windows.go:49-60;
`forceKill` в pkg/jfs/terminate_windows.go:33-42; `StopMode: jfs.StopForce`,
pkg/v3/engine.go:288), Ctrl+C не используется.

### D12. Отвергнутый refresh-токен не отправляется повторно в том же процессе

Sticky-состояние I6 действует в пределах экземпляра `TokenManager`, а цикл
`connectWithRetry` (D11) создаёт новый экземпляр на каждую попытку: без процессной
заметки каждая попытка (до двух в минуту, часами) отправляла бы в IdP один и тот же
отвергнутый refresh-токен — вопреки требованию владельца о защите от reuse-detection.
Заметка процессная, как и `interactiveGate`:

```go
// rejectedRefreshTokens запоминает refresh-токены, постоянно отвергнутые IdP в этом
// процессе: ключ — sha256 значения токена, значение — причина из словаря D8. Значение
// токена в заметке не хранится и не логируется.
var rejectedRefreshTokens sync.Map // map[[sha256.Size]byte]string
```

Точки в `refreshCriticalSection` (D4, код в разделе D4): проверка — после перечитывания
под блокировкой и до вызова `Refresh`; запись — в ветке постоянного отказа после
контрольного перечитывания. `ForceRefresh` заметку не обходит (D7): повторная отправка
отвергнутого токена недопустима и по heartbeat.

Почему безопасно: клиентские ошибки RFC 6749 §5.2 детерминированы для той же пары
(клиент, refresh-токен); новый набор после входа или ротации другим процессом несёт
другой refresh-токен — другой отпечаток. Отказ IdP, ошибочно оформленный как клиентская
ошибка, удерживает процесс в login required для этого токена до рестарта — тот же выход,
что у sticky-состояния I6. CLI-команды — короткоживущие процессы, заметка для них пуста.
Тестовый сброс — `resetRejectedRefreshTokensForTest()` в харнессе (как
`resetInteractiveGateForTest`), тесты группы 2 начинаются со сброса.

Альтернативы: (а) без заметки — отклонена (см. выше); (б) заметка по одной причине, без
отпечатка токена — отклонена: заблокировала бы новый токен; (в) заметка в `cmd` —
отклонена: у `cmd` нет доступа к значению refresh-токена, выносить его наружу нельзя.

### D13. Повторный переход в «нужен вход» не пишет Warn из каждого нового экземпляра

Та же причина, что у D11 и D12: цикл `connectWithRetry` создаёт новый `TokenManager` на
каждую попытку, и Warn-строка `OIDC_TOKEN event=login_required` появлялась бы каждые
30 секунд — спам, от которого избавляет D11 для строки `connecting to the volume`.
Демпфер процессный, с ключом «причина» (словарь D8 закрыт, ключей единицы):

```go
// loginRequiredWarnInterval — минимальная пауза между Warn-строками о переходе в
// «нужен вход» с одной и той же причиной в этом процессе (D13).
const loginRequiredWarnInterval = 10 * time.Minute

var loginRequiredWarn = struct {
	mu   sync.Mutex
	last map[string]time.Time // причина → момент последней Warn-строки
}{last: map[string]time.Time{}}

// shouldWarnLoginRequired сообщает, писать ли переход в «нужен вход» уровнем Warn;
// повторный переход с той же причиной в пределах интервала пишется уровнем debug.
func shouldWarnLoginRequired(reason string, now time.Time) bool {
	loginRequiredWarn.mu.Lock()
	defer loginRequiredWarn.mu.Unlock()
	if t, ok := loginRequiredWarn.last[reason]; ok && now.Sub(t) < loginRequiredWarnInterval {
		return false
	}
	loginRequiredWarn.last[reason] = now
	return true
}
```

Строка `OIDC_TOKEN event=login_required reason=<r> interactive=<denied|pending>`
пишется в `markLoginRequired` при первом переходе экземпляра в состояние — из любого
пути (RPC, фоновый цикл, `ForceRefresh`), поэтому постоянный отказ, первым увиденный
не из RPC, тоже попадает в журнал событий токена (решение по ревью: строка, пишемая
только в `interactiveOrFail`, теряла журнал и `desc=`, а гейт G3 падал в части
прогонов). Значение `denied` — если вход этим экземпляром запущен не будет (политика
или шлюз), иначе `pending` — до вызова входа. Шлюз для строки проверяется чтением
`interactiveGate.Load()` без CAS: если попытка входа в процессе уже была, строка
сразу пишется со значением `denied`. Уровень — Warn, если
`shouldWarnLoginRequired(reason, m.now())` вернул `true`, иначе debug; строка пишется
до hook'а (порядок flow В). Sticky-повторы в том же экземпляре не логируются. Тестовый
сброс — `resetLoginRequiredWarnForTest()`.

Альтернативы: (а) убрать Warn у `login_required` целиком — отклонена: для
короткоживущих CLI-процессов и первой попытки serve это единственная строка с причиной;
(б) передавать демпфер из `cmd` через hook — отклонена: hook уже занят маркером, а
состояние лога — ответственность менеджера.

## Integration Points

- **`pkg/oidc` → SDK:** импортируются уже входящие в go.mod пакеты модуля
  `github.com/prOOrc/oidc-login` — `pkg/sdk` (как прежде), `pkg/tokencache`,
  `pkg/usecases/authentication`, `pkg/usecases/authentication/authcode`,
  `pkg/tlsclientconfig`, `pkg/oidc` (алиас `sdkoidc`); go.mod/go.sum не меняются.
  Классификация ошибок — `golang.org/x/oauth2` (`RetrieveError`, прямая зависимость).
- **`pkg/meta` → `pkg/oidc`:** интерфейс `tokenProvider` (новая сигнатура
  `BearerToken`, метод `ForceRefresh`); утверждения типов для `SetInteractivePolicy`/
  `SetOnLoginRequired`; сентинелы `ErrLoginRequired`/`ErrTokenUnavailable`.
- **`cmd` → `pkg/meta`/`pkg/oidc`:** `cloudDriveStackOptions`, анонимные интерфейсы
  `SetOIDCInteractivePolicy`/`SetOnOIDCLoginRequired`/`OIDCAuthError`, функция
  `meta.IsLoginRequired` (D11).
- **change add-meta-proxy-service-identity (неархивирован):** ветка `serviceCredential`
  в `withAuth` (grpc_client.go:567-571) не меняется; режим service identity идёт до
  блока OIDC и интерсепторами не затрагивается (маркер отказа в контекст ставится только
  при `tokenManager != nil`).
- **change fix-cfapi-write-meta-create:** вывод `status` не меняется; строка `Hub:`
  plain-файла получает причину через текст ошибки листинга.
- **change add-cfapi-dehydrate-primitive:** fatal-код `hub_unavailable` сохраняется.
- **change’ы `add-fetch-worker-release-antihang`, `add-fetch-priority-lanes`,
  `add-fetch-aggregator`, `fix-cfapi-fetch-fail-fast`, `fix-cfapi-replay-idempotency`:**
  `pkg/cfprovider` не затрагивается; форматы `[progress] hydrate:`/`ingest:`/`queue:` не
  меняются.
- **`juicefs mount` и прочие команды с `grpc://…?oidc-*`:** правок в командах нет;
  действуют режим по умолчанию `InteractiveUntilFirstToken` и общие правила D3–D8, D12.
- **Приложение agio-drive (worktree `cfapi-drive-app`, ветка feature/implement-cfapi-drive-app;
  факты сверены по его коду):**
  - маркеры `[progress] hydrate:`/`ingest:`/`queue:` объявлены в `pkg/v3/engine.go:34-48`
    и перечислены в `LinePatterns` супервизора (`pkg/v3/engine.go:277-285`); событие
    `EvMarker` строится только для строк, совпавших с `LinePatterns`
    (`pkg/jfs/supervisor.go:142-143, :498`, `pkg/jfs/events.go:18`); вида `auth:` в списке
    нет — текущее приложение строку `[progress] auth: …` не получает как событие;
  - `ProgressTracker.applyMarker` (`pkg/v3/progress.go:203-236`) классифицирует строку
    через `strings.Contains` в фиксированном порядке (`:210`, `:219-228`), неизвестная
    строка игнорируется (`default: return false`, `:229-231`) — новый вид маркера для
    текущего приложения безопасен;
  - serve останавливается приложением принудительно: `taskkill /PID <pid> /F`, запасной
    `windows.TerminateProcess` (`pkg/v3/supervisorhost_windows.go:49-60`); `forceKill` в
    `pkg/jfs/terminate_windows.go:33-42`; `StopMode: jfs.StopForce`
    (`pkg/v3/engine.go:288`); Ctrl+C не используется;
  - первый старт рассчитывает на интерактивный вход самого serve и на собственный вход
    в UI (`OIDCService.Login`, `pkg/v3/oidc.go:84`); CLI-команду, открывающую браузер,
    приложение не использует.
  - **Нужен парный change приложения:** добавить вид `auth:` в `LinePatterns` и разбор в
    `applyMarker` → состояние «нужен вход» и действие (экран «требуется вход», рестарт
    serve после входа). До парного change поведение приложения прежнее: ненулевой код
    выхода CLI и прежние строки остаются на месте.

## Risks / Trade-offs

- [Запись кэша SDK не атомарна (repository.go:133)] → читатели форка всегда читают под
  блокировкой; чужой читатель без блокировки (CLI SDK, компонент приложения) в окне
  записи получит ошибку JSON и поведёт себя как при пустом кэше. Окно — микросекунды;
  атомарная запись требует своего имени файла — отклонено (D4).
- [`verifyToken` SDK падает после успешного обмена (JWKS, skew): ротированный
  refresh-токен теряется] → следующий refresh даст `invalid_grant` → login required с
  Warn `verify_failed` и затем `reason=invalid_grant`; SDK не патчится — остаточный
  риск принят, наблюдаем на стенде (G1).
- [Тексты ошибок SDK содержат токены (client.go:72, :108)] → запрет логировать сырые
  ошибки (D8), закреплён `TestTokenManagerLogsNoSecrets`.
- [Занятая блокировка кэша (AV, чужой долгий refresh) свыше 30 с] → транзиентный отказ
  без траты refresh-токена, Warn `lock_timeout`; валидный токен продолжает подаваться.
- [Одна попытка входа на процесс: неудача из-за занятого порта callback или краткого
  сбоя IdP требует рестарта serve] → принято: повтор входа — решение приложения
  (рестарт serve, решение оркестратора по вопросу 5); наблюдаем G5.
- [Skew часов клиента больше запаса (15 минут)] → heartbeat-механизм D7 обновляет токен
  после отказа hub; при постоянном skew — короткий провал раз в жизнь токена (≤ 12 с).
- [Бесконсольные потребители OIDC (render-узлы): одна попытка входа ждёт callback до
  10 минут] → прежде такое ожидание повторялось на каждом RPC; для headless предназначен
  `service-credential-env`; перевод render-узлов — отдельная задача владельцу, вне
  change (решение оркестратора, вопрос 7).
- [Запас 15 минут учащает refresh (раз в 45 минут вместо 59)] → больше ротаций, каждая
  под блокировкой с перечитыванием; принято ради окна ретраев.
- [Интерактивный вход на старте serve нельзя прервать изнутри: `Load` не принимает
  контекст] → на практике не требуется: приложение завершает serve принудительно
  (`taskkill /PID /F` → `TerminateProcess`, cfapi-drive-app
  pkg/v3/supervisorhost_windows.go:49-60, pkg/jfs/terminate_windows.go:33-42), Ctrl+C не
  используется; контекст serve в стек не прокидывается (решение оркестратора, вопрос 5);
  `Stop()` отменяет вход при остановке внутри процесса.
- [Состояние «нужен вход» на старте serve длится часами: до двух попыток подключения в
  минуту] → процесс жив, вход не повторяется, Warn — раз в 10 минут (D11), отвергнутый
  refresh-токен в IdP не отправляется (D12); каждая попытка выполняет discovery — та же
  частота, что и прежде при недоступном hub.
- [IdP оформил временный сбой как клиентскую ошибку RFC 6749 §5.2 (несовместимый IdP)] →
  заметка D12 удерживает процесс в login required для этого refresh-токена до рестарта;
  выход тот же, что у sticky-состояния I6: рестарт serve приложением.
- [Ротация refresh-токенов Hydra (reuse detection) в конфигурации agio-cloud не найдена —
  параметр неизвестен] → допущение: решение безопасно при любом значении (refresh под
  блокировкой, отказ при постоянной ошибке); интерпретация G2 от параметра не зависит.
- [`./pkg/meta/` и `./pkg/oidc/` под тегами движка на Windows не входят в известную
  базовую линию] → задача 0.1 фиксирует базовую линию на чистом HEAD со стоп-условием
  (как задача 3.4 change’а fix-cfapi-fetch-fail-fast).
- [Маркер и текст ошибки — новый контракт приложения] → до парного change поведение
  приложения прежнее; формат зафиксирован золотым тестом.

## Migration Plan

- Развёртывание: замена бинарного движка; новых флагов, параметров META-URL и миграций
  состояния нет. В `oidc-cache-dir` появляется (или переиспользуется) lock-файл
  `<sha256>.lock`; формат и имя файла кэша прежние — вход, выполненный прежней версией,
  действителен для новой.
- Откат: прежний бинарник игнорирует механику обновления, читает тот же файл кэша и
  возвращается к поведению SDK (окно 60 с, интерактивный вход в RPC). Lock-файл можно
  оставить.
- Эксплуатация: при `OIDC_TOKEN event=login_required` приложение показывает «требуется
  вход» и перезапускает serve — вход выполняется на старте (ранбук владельца). Показ
  состояния и рестарт — парный change приложения; до него состояние видно в логе движка
  (маркер `[progress] auth: state=login_required`) и в ошибке CLI.

## Test Plan

Имена тестов совпадают со строками Verified-by delta-спек и с tasks.md. Все юнит-тесты
без сети: фейковое хранилище, фейковый refresh, фейковый вход, инъекция времени
(`TokenManager.now`, `connectWarnPolicy.now`), перехват лога hook’ом logrus
(`logCapture` пишет уровень строки — его проверяют тесты требований «Журнал событий
токена» и «Повторный переход в «нужен вход» не спамит Warn»). Wiring-тесты —
httptest-провайдер на loopback (discovery, JWKS, token endpoint; подпись RS256
`github.com/golang-jwt/jwt/v5`). Тесты групп 2 и 3 начинаются со сброса процессных
состояний `interactiveGate`, `rejectedRefreshTokens` и `loginRequiredWarn`
(`resetInteractiveGateForTest`, `resetRejectedRefreshTokensForTest`,
`resetLoginRequiredWarnForTest`).

| Слой | Файл | Тесты |
|---|---|---|
| oidc | `pkg/oidc/token_refresh_test.go` | `TestRefreshMarginForLifetime`, `TestTokenManagerProactiveRefreshInsideWindow`, `TestTokenManagerTransientFailureBackoffAndGraceToken`, `TestTokenManagerPermanentRejectionIsLoginRequired`, `TestTokenManagerRejectedTokenNotResentBySecondInstance`, `TestTokenManagerAdoptsTokenRotatedByAnotherProcess`, `TestTokenManagerKeepsNewerInMemoryTokenWhenDiskIsStale`, `TestTokenManagerRereadsAfterRejectedRefresh`, `TestTokenManagerRefreshUnderCacheLock`, `TestTokenManagerCacheLockTimeoutIsTransient`, `TestTokenManagerDoesNotWaitWhenRefreshInFlight`, `TestTokenManagerRotatedTokenSavedBeforeUse`, `TestClassifyRefreshError`, `TestTokenManagerCachedBearerAndSubjectNeverBlock`, `TestTokenManagerLogsNoSecrets`, `TestTokenManagerRefresherLoopStops`, `TestTokenManagerForceRefresh`, `TestTokenManagerRejectedTokenNotResentBySecondInstance` (token_refresh_test.go), `TestInteractiveLoginNotStartedOrCanceledByStop` (token_interactive_test.go) |
| oidc | `pkg/oidc/token_interactive_test.go` | `TestInteractiveGateOncePerProcess`, `TestInteractiveAllowedWhenCacheEmpty`, `TestInteractiveRestrictedPolicyDeniesUnusableCache`, `TestInteractiveStartupPolicyUntilFirstToken`, `TestInteractiveNeverAfterFirstToken`, `TestInteractiveFailureKeepsLoginRequired`, `TestInteractiveProbesNeverLogin`, `TestTokenManagerRepeatedLoginRequiredIsQuiet`, `TestTokenManagerAuthStateHook` |
| oidc | `pkg/oidc/token_manager_wiring_test.go` | `TestTokenManagerWiringRefreshPersistsRotatedToken`, `TestTokenManagerWiringAdoptsFromSharedCache`, `TestTokenManagerWiringInvalidGrantIsLoginRequired` |
| meta | `pkg/meta/grpc_client_auth_test.go` (новые функции) | `TestWithAuthLoginRequiredDisconnectsImmediately`, `TestWithAuthTokenUnavailableFailsLocally`, `TestWithAuthAfterLoginRequiredFailsFast`, `TestGRPCMetaRPCFailsLocallyOnLoginRequired`, `TestGRPCMetaStreamFailsLocallyOnLoginRequired`, `TestIsLoginRequired`, `TestGRPCMetaPassesOIDCPolicyAndHook` |
| meta | `pkg/meta/hub_state_test.go` (новые функции) | `TestHeartbeatUnauthenticatedExpiredTokenDisconnectsNow`, `TestHeartbeatUnauthenticatedForcesRefresh`, `TestHeartbeatUnauthenticatedRejectedFreshTokenDisconnects`, `TestHeartbeatUnauthenticatedTransientStaysOffline`, `TestHeartbeatUnauthenticatedTransientRetriesAndRejectionFiresHook` |
| cmd | `cmd/clouddrive_auth_test.go` (`//go:build windows`) | `TestClouddriveAuthMarkerGolden`, `TestCloudDriveAuthStateAnnouncer`, `TestClouddriveLoginRequiredCLIError`, `TestCloudDriveStackOptionsPolicies`, `TestConnectWarnPolicyLoginRequiredQuiet` |

Матрица запуска на Windows — в tasks.md «Definition of Done»; базовая линия пакетов
`./pkg/oidc/` и `./pkg/meta/` — задача 0.1.

## Open Questions

Вопросов, блокирующих реализацию, нет. Вопросы 1–9 заданы оркестратору; по всем девяти
решения получены 2026-12-19 (нумерация ответов оркестратора не совпадает с нумерацией
вопросов — строки таблицы следуют вопросам; вопрос 8 подтверждён в дефолте). Все решения
учтены в design.md, proposal.md и tasks.md.

### Решения оркестратора

| № | Вопрос | Решение | Где учтено |
|---|---|---|---|
| 1 | Потребление маркера приложением | Формат сохранён: `[progress] auth: state=login_required` в выводе serve (INFO), `oidc: login required` в stderr CLI. Текущее приложение вид `auth:` не разбирает и строку игнорирует; нужен парный change приложения — разбор `auth:` → состояние «нужен вход» + действие | D9, Integration Points, tasks.md «Workflow follow-up» |
| 2 | Отдельный код выхода CLI для login required | Не вводится: код 1 + стабильный текст; для парного change учтено, что stderr CLI в приложении иногда теряется | D9, Non-goals |
| 3 | Подкоманда `clouddrive login` | В этом change не вводится (non-goal; возможный follow-up) | D5, Non-goals |
| 4 | Таймаут входа 10 минут и запас 15 минут | Подтверждены | D3, D5 |
| 5 | Остановка serve приложением | Контекст serve в стек не прокидывается; `Stop()` — только для остановки внутри процесса; неудача входа из-за занятого порта callback лечится рестартом serve приложением | D10, D11, Risks |
| 6 | Ротация refresh-токенов Hydra (reuse detection) | В конфигурации agio-cloud не найдена — неизвестна; решение безопасно в обоих случаях; остаётся допущением | Risks |
| 7 | Бесконсольные потребители OIDC (render-узлы) | Вне change: отдельная задача владельцу — перевод на `service-credential-env` | Risks, Non-goals |
| 8 | Маркеры для прочих причин disconnect (токен истёк после транзиентного сбоя IdP, offline-timeout) | Дефолт верен: не вводятся, в логе Warn `hub disconnected (…)` | Non-goals |
| 9 | Интерактивный вход CLI при пустом кэше | Приложение на CLI-команду, открывающую браузер, не полагается: первый старт — вход самого serve и `OIDCService.Login` в UI; режим по умолчанию D5 подтверждён | D5 |

Дополнительно по живому факту старта serve (цикл `connectWithRetry`: browser-auth 10
минут → `Unauthenticated` → пауза 2–30 с, каждая попытка — новая вкладка) оркестратор
потребовал: в состоянии `login_required` цикл (а) не запускает новых интерактивных
входов, (б) пишет Warn «connecting to the volume (attempt N)» один раз на переход в
состояние (далее не чаще раза в 5–10 минут или молча), (в) остаётся живым по сценарию
«Hub недоступен» и печатает маркер один раз — решение D11 (пункты а и в закрывают шлюз
D5 и объявитель D9).

### Решения по вопросам архитектора (2026-12-19)

| № | Вопрос | Решение | Где учтено |
|---|---|---|---|
| 1 | D12 — заметка отвергнутых refresh-токенов; D13 — демпфер Warn `OIDC_TOKEN event=login_required` | Подтверждены; период повтора Warn — 10 минут | D12, D13; требования «Отвергнутый refresh-токен не отправляется повторно» и «Повторный переход в «нужен вход» не спамит Warn»; tasks.md, задачи 2.6 и 3.1–3.2 |
| 2 | Реструктуризация требования «gRPC metadata client» | Сохранена. MODIFIED-блок содержит все пять прежних сценариев дословно (имена без изменений) и шестой сценарий «Driver creation»; сокращается текст требования, сценарии не режутся | delta-спека domain-meta-proxy (MODIFIED-блок — 6 сценариев), proposal.md |
| 3 | Предложение SoT о сбросе дескриптора DirHandler при `EBADF` | Удалено из текста требования: кодом не подтверждено (`grpcDirHandler.List`, pkg/meta/grpc_client_dir_handler.go:42-56), тестов нет | Purpose delta-спеки domain-meta-proxy, proposal.md |
| 4 | Маркеры для прочих причин disconnect | Дефолт верен: не вводятся | Non-goals |
| 5 | Парный change приложения | Делает основная сессия после приёмки движкового change, в отдельной сессии; в этот change не включать | tasks.md «Workflow follow-up» |

Почему пять прежних сценариев остаются в MODIFIED-блоке, а тексты — в ADDED-требованиях:
MODIFIED-блок заменяет требование целиком, и archive отказывается отбрасывать сценарии
текущей спецификации. Поэтому сценарии «Default connection stays plaintext», «TLS
connection with custom CA», «Unreadable CA file fails client creation», «Concurrent
token requests are coalesced» и «Denied Lookup surfaces as EACCES» перенесены дословно,
а требования «TLS gRPC-клиента», «Метаданные аутентификации исходящих запросов» и
«Сопоставление статусов gRPC с errno» получили собственные сценарии (прежние названия в
них не дублируются).

Открытых вопросов нет.
