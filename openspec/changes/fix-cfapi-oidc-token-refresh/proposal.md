# Proposal: fix-cfapi-oidc-token-refresh

## Why

На стенде 19.12.2026 (02:02–02:13) движок V3 (`juicefs-cfapi clouddrive serve`) после
истечения 60-минутного OIDC-токена завис на десять минут вместо обновить токен или
честно отказаться: с 02:02:46 все гидрации висели без первого байта, в 02:12:51 в логе
появилось `hub disconnected (oidc token expired or revoked): wiping keys`
(pkg/meta/grpc_client.go:533), дальше все backend-операции отвечали EIO. Причина
отказа refresh-токена в кэше осталась неизвестной — логов у рефреша нет. Требование
владельца: «работа как часы» в режиме 24/7.

Причины по коду (HEAD 311d27d4; SDK — модуль `github.com/prOOrc/oidc-login`
`v0.0.0-20260804072428-dd6d8e9d3c41` в GOMODCACHE, пути ниже — относительно `pkg/` модуля):

1. **Политика рефреша SDK.** `refresherLoop` (sdk/sdk.go:349-377) тикает раз в 30 с и
   пытается обновить токен только в окне `60s >= remaining > 0` (:369); ошибка
   `refreshLocked` выбрасывается выражением `_, _ =` (:371) — без лога и без ретрая.
   Одной транзиентной ошибки (сеть, 5xx IdP) достаточно, чтобы окно было упущено.
2. **Интерактивный вход внутри RPC.** После истечения `getTokenLocked` (:221-235)
   уходит в `authenticateLocked` (:302-332): сначала повторный refresh тем же
   refresh-токеном, затем browser-auth с `AuthenticationTimeout: 10 * time.Minute`
   (:309), затем keyboard-фолбэк с чтением stdin (authentication/authcode/keyboard.go:47).
   Вызов идёт из обычного RPC-пути через `BearerToken` (pkg/oidc/token_manager.go:78-95 →
   pkg/meta/grpc_client.go:576-578). Десять минут — это таймаут browser-auth: 02:02:46 +
   10 мин = 02:12:46, и ближайший такт heartbeat даёт disconnect в 02:12:51 (трасса).
3. **singleflight растягивает ожидание на все RPC.** `authGroup.Do("token", …)`
   (pkg/meta/grpc_client.go:576) удерживает каждый вызывающий `withAuth`, пока идёт
   единый приобретательный поток, включая heartbeat (:703) — во время висяка нет и
   сердцебиений.
4. **Кэш не перечитывается.** `sdk.New` читает файл кэша один раз при старте
   (sdk/sdk.go:205-209) в закрытое поле `currentToken`; процесс не знает о ротации
   токена другим процессом (движок и CLI-процессы `status`/`hydrate`/`dehydrate` делят
   один файл `oidc-cache-dir`).
5. **«Неблокирующая» проба блокирует.** `CachedBearerToken` (pkg/oidc/token_manager.go:101-111)
   вызывает `GetCachedToken`, который при истёкшем токене сам делает сетевой refresh
   под мьютексом SDK (sdk/sdk.go:247-268) и расходует refresh-токен — из горутины
   heartbeat.
6. **Ошибки SDK несут секреты.** `verifyToken` форматирует целый токен в текст ошибки
   (`…token response: %#v`, oidc/client/client.go:72 и :108) — логировать текст ошибки
   SDK нельзя.

## What Changes

- **Обёртка владеет жизненным циклом токена.** `pkg/oidc.TokenManager` держит
  собственную in-memory копию токена и использует `sdk.Manager` только как держатель
  компонентов: `Client` (неинтерактивный refresh), `TokenCacheRepository`, `CacheConfig`,
  `CacheKey`, `Authentication` (только разрешённый интерактивный вход). Методы
  `GetToken`/`GetCachedToken`/`Authenticate` и рефрешер SDK (`StartRefresher`) не
  вызываются; SDK не патчится, `replace` в go.mod не добавляется.
- **Проактивный refresh с запасом.** Фоновый цикл обёртки (тик 30 с) начинает
  обновление токена не позднее чем за запас до `exp` ID-токена: запас равен четверти времени
  жизни токена, ограничен 2–15 минутами (для 60-минутного токена — 15 минут; при
  отсутствии `iat` — 10 минут).
- **Ретраи с нарастающей паузой до истечения.** Транзиентный отказ (сеть, таймаут, 5xx,
  429, `temporarily_unavailable`) повторяется через 15 с, 30 с, 60 с и далее каждые
  120 с; пока прежний токен валиден (осталось более 30 с), он продолжает подаваться в RPC.
- **Постоянный отказ = «нужен вход».** Отказ IdP из перечня клиентских ошибок RFC 6749
  §5.2 (`invalid_grant`, `invalid_client`, `unauthorized_client`, `invalid_request`,
  `unsupported_grant_type`, `invalid_scope`) переводит менеджер в терминальное состояние
  login required: refresh-токен больше не тратится, `BearerToken` возвращает
  `oidc.ErrLoginRequired`.
- **Перечитывание кэша под межпроцессной блокировкой.** Перед каждым вызовом refresh
  менеджер берёт блокировку репозитория SDK (`Repository.Lock`, flock на
  `<oidc-cache-dir>/<sha256>.lock`, ожидание до 30 с), перечитывает файл кэша и, если
  другой процесс уже ротировал токен (на диске более поздний `exp`), принимает его без
  собственного refresh. Обновлённый набор сохраняется в кэш (до 3 попыток) до
  использования.
- **Никакого интерактивного входа в RPC-пути работающего процесса.** Browser-login
  запускается не более одного раза за время жизни процесса и только когда процесс ещё
  не получил токен (первый старт без кэша; на старте — также при непригодном кэше).
  Keyboard-фолбэк SDK не используется. `CachedBearerToken` и `Subject` становятся
  чисто in-memory (без discovery, сети и блокировок).
- **Быстрый отказ RPC без валидного токена.** Когда OIDC настроен и токен недоступен,
  запрос не покидает процесс: клиентские интерсепторы отвечают `codes.Unauthenticated`
  локально. `ErrLoginRequired` у клиента с установленной сессией немедленно переводит
  его в `HubDisconnected` с причиной `oidc login required` (без 10-минутного ожидания и
  без окна offline-timeout).
- **Heartbeat получает `Unauthenticated` от hub.** Токен истёк локально — disconnect
  сразу (причина прежняя, `oidc token expired or revoked`); локально валидный токен
  отвергнут — один принудительный refresh (не чаще раза в 2 минуты); его постоянный
  отказ или повторное отвержение свежевыпущенного токена — disconnect
  `oidc login required`.
- **Диагностика без секретов.** Строки `OIDC_TOKEN event=… reason=…`: неудачи refresh и
  переход в login required — Warn, успех — Info; причина — из закрытого словаря
  (`invalid_grant`, `http_503`, `timeout`, `network`, `verify_failed`, `lock_timeout`,
  …). Сырые тексты ошибок SDK в лог не попадают; значения access-, ID- и refresh-токенов
  — тоже.
- **Видимость для приложения.** `clouddrive serve` печатает маркер
  `[progress] auth: state=login_required` (INFO, один раз на переход в состояние) — при
  определении состояния на старте и при disconnect в работающем процессе; процесс serve
  продолжает жить до завершения приложением (прежняя терминальная семантика
  `HubDisconnected`; приложение завершает serve принудительно). Hub-команды
  CLI (`ls`, `hash`, `rm`, `dehydrate`, строка `Hub:` в `status <путь> <META-URL>`) при
  непригодном кэше завершаются без интерактивного входа с ошибкой, содержащей
  `oidc: login required`, и ненулевым кодом выхода.
- **Цикл подключения serve в состоянии «нужен вход».** Тот же дефект наблюдается на
  старте serve: `connectWithRetry` (cmd/clouddrive.go:1883-1908) повторял «browser-auth
  10 минут → `Unauthenticated` → пауза 2–30 с», каждая попытка открывала новую вкладку
  браузера. Теперь интерактивный вход выполняется не более одного раза за процесс; пока
  вход не выполнен, цикл продолжает попытки с прежней паузой 2–30 с без новых вкладок,
  Warn о попытках пишет один раз на переход в состояние и далее не чаще раза в
  10 минут, маркер готовности не печатает, процесс живёт. Отвергнутый IdP refresh-токен
  повторно в IdP не отправляется ни одним экземпляром менеджера этого процесса.

## Capabilities

### New Capabilities

Новых capability нет: поведение относится к существующим `domain-meta-proxy`
(gRPC-клиент `grpcMeta`) и `domain-cfapi-provider` (провайдер и подкоманды `clouddrive`).

### Modified Capabilities

- `domain-meta-proxy`: дельта `MODIFIED` требования «gRPC metadata client» — текст
  требования сокращён до определения драйвера (лимит 500 символов на текст требования);
  все пять прежних сценариев сохранены в MODIFIED-блоке дословно (имена без изменений),
  добавлен шестой — «Driver creation». Остальные прежние предложения вынесены без
  изменения смысла в отдельные требования (тексты переведены с английского, сценарии
  новые): параметры кэша и heartbeat, параметры OIDC, TLS, метаданные аутентификации
  (уточнение: без валидного токена запрос не покидает процесс), heartbeat
  (`Unauthenticated` — отдельным требованием), сопоставление статусов с errno,
  восстановление соединения. Предложение о сбросе дескриптора DirHandler при `EBADF`
  удалено из текста требования с причиной (решение оркестратора 2026-12-19: кодом HEAD не
  подтверждено — `grpcDirHandler.List` возвращает errno, не сбрасывая дескриптор,
  pkg/meta/grpc_client_dir_handler.go:42-56; тестов нет). Плюс `ADDED` — 37 требований: проактивный refresh и его запас,
  токен вне окна, ретраи с паузой, прежний токен во время ретраев, постоянный отказ,
  отказ повторной отправки отвергнутого refresh-токена, перечитывание кэша под
  блокировкой, приём ротированного набора, ожидание блокировки, сохранение до
  использования, владение жизненным циклом, неблокирующая проба, запрос не ждёт идущий
  refresh, принудительный refresh, отказ RPC без токена, немедленный disconnect, запросы
  после разрыва, heartbeat и `Unauthenticated`, условия и политика интерактивного входа,
  его параметры, единственность интерактивной попытки, журнал событий, демпфер
  повторных переходов, словарь причин, диагностика без секретов, hook и доступ к
  состоянию входа.
- `domain-cfapi-provider`: дельта только `ADDED` (8 требований): маркер
  `[progress] auth: state=login_required` в serve и его перевооружение, политики
  интерактивного входа стека serve и hub-команд CLI, цикл подключения serve в состоянии
  «нужен вход», быстрый отказ hub-команд CLI с `oidc: login required`, причина после
  errno-слоёв, сохранение интерактивного входа при первом старте без кэша. Существующие
  требования не меняются: «Маркер готовности sync root», «Единственный экземпляр
  провайдера», «Формат и уровень маркеров» и «Использование существующих механизмов
  доступа» соблюдаются без правок.

## Impact

- Код:
  - `pkg/oidc/token_manager.go` — структура `TokenManager`, проводка компонентов SDK в
    `ensureManager` (без `StartRefresher`), новая сигнатура
    `BearerToken(ctx) (string, error)`, in-memory `CachedBearerToken`/`Subject`,
    `Stop`.
  - `pkg/oidc/token_refresh.go` (новый) — константы политики, разбор `sub`/`exp`/`iat`
    ID-токена, критическая секция «блокировка → перечитывание → refresh → save»,
    заметка отвергнутых refresh-токенов, классификация отказов, строки `OIDC_TOKEN`.
  - `pkg/oidc/token_interactive.go` (новый) — `InteractivePolicy`, шлюз «одна попытка на
    процесс», browser-login через `Authentication.Do`, отчёт о состоянии, демпфер Warn о
    повторных переходах.
  - `pkg/meta/grpc_client.go` — интерфейс `tokenProvider` (`BearerToken` возвращает
    ошибку, добавлен `ForceRefresh`), обработка ошибки в `withAuth`, клиентские
    интерсепторы в `newGRPCMeta`, обработка `Unauthenticated` в `doHeartbeat`.
  - `pkg/meta/grpc_client_auth.go` (новый) — маркер отказа в контексте, интерсепторы,
    `IsLoginRequired`, `DisconnectReasonLoginRequired`, пробросы политики и hook в
    менеджер токена.
  - `cmd/clouddrive.go` — `cloudDriveStackOptions` (политика интерактивного входа и hook
    для serve), параметр `buildCloudDriveStack`/`connectWithRetry`, нормализация ошибки
    в `withCloudDriveStack`, объявление маркера в `cloudDriveServe`, `connectWarnPolicy`
    в `connectWithRetry` (классификация ошибки и уровень записи; каданс без изменений).
  - Тесты: `pkg/oidc/token_refresh_test.go`, `pkg/oidc/token_interactive_test.go`,
    `pkg/oidc/token_manager_wiring_test.go` (новые), новые функции в
    `pkg/oidc/token_manager_test.go`, `pkg/meta/grpc_client_auth_test.go`,
    `pkg/meta/hub_state_test.go`; `cmd/clouddrive_auth_test.go` (новый).
- Состояние: формат и имя файла кэша (`{access_token,id_token,refresh_token}`, имя
  sha256) не меняются; появляется (`<sha256>.lock`) либо переиспользуется lock-файл
  репозитория SDK. Схема метаданных, gRPC-контракты, state-dir провайдера не меняются.
  go.mod/go.sum не меняются (используются уже требуемые пакеты SDK, `golang.org/x/oauth2`).
- Остальные потребители `grpc://…?oidc-*` (`juicefs mount`, fsck/gc и прочие команды с
  grpc-метой): получают ту же политику без правок в своих командах — интерактивный вход
  на старте сохранён, в работающем процессе истёкший/отозванный токен больше не
  блокирует RPC на 10 минут.
- Приложение (worktree `cfapi-drive-app`, ветка feature/implement-cfapi-drive-app; факты
  сверены по его коду): новый маркер `[progress] auth: state=login_required` и текст
  ошибки CLI — входные сигналы для экрана «требуется вход». Текущее приложение вид
  `auth:` не получает как событие (`LinePatterns`, `pkg/v3/engine.go:277-285`) и строку
  игнорирует (`pkg/v3/progress.go:229-231`) — нужна парная правка приложения: вид `auth:`
  в `LinePatterns`, разбор в `applyMarker`, состояние и действие. serve останавливается
  приложением принудительно (`taskkill /PID /F`, `pkg/v3/supervisorhost_windows.go:49-60`),
  Ctrl+C не используется. До парного change поведение приложения не меняется: ненулевой
  код выхода и прежние строки остаются на месте.
- Стенд (Windows): стенд заблокирован с 19.12 02:15 до интерактивного входа владельца
  (refresh-токен в кэше отвергнут Hydra `invalid_grant`) — известная блокировка, не
  дефект change'а; стенд-гейты G1–G6 выполняются после входа на новой сборке движка
  (tasks.md, группа 8).

## Non-goals

- НЕ патчить `github.com/prOOrc/oidc-login` и НЕ добавлять `replace` в go.mod; НЕ
  заменять SDK собственной реализацией OAuth/JOSE.
- НЕ менять формат и имя файла кэша токенов и НЕ вводить собственную атомарную запись
  файла (запись остаётся `Repository.Save` SDK под блокировкой).
- НЕ менять время жизни токенов и настройки Hydra (ротация refresh-токенов, reuse
  detection, refresh TTL) и прокси-сторону (`juicefs meta-proxy`, интерсепторы
  валидации — capability `domain-meta-proxy`, требование «OIDC authentication»).
- НЕ завершать процесс `serve` при переходе в login required и НЕ менять
  supervision-контракт (argv + stdout-маркеры + завершение процесса): `HubDisconnected`
  остаётся терминальным до перемонтирования, процесс живёт до завершения приложением
  (приложение завершает его принудительно; Ctrl+C не используется).
- НЕ прокидывать контекст serve в стек ради отмены интерактивного входа на старте и НЕ
  менять каденс попыток подключения serve (2–30 с): приложение завершает serve
  принудительно (решение оркестратора), а каденс закреплён требованием «Маркер
  готовности sync root» и задаёт скорость подхвата токена, записанного другим процессом.
- НЕ менять семантику offline-режима: `offline-timeout`, причины `offline for <d>` и
  `logout`, `WipeKeys`, порядок hook’ов `onWipe`/`onReconnect`/`onAuthzChange` — без
  изменений; disconnect при login required идёт тем же методом `disconnect`.
- НЕ вводить отдельную подкоманду входа (`clouddrive login`), IPC, state-файлы движка и
  новые CLI-флаги или параметры META-URL: константы политики фиксированы в `pkg/oidc`
  (подкоманда — возможный follow-up; в этом change не вводится — решение оркестратора).
- НЕ менять вывод `clouddrive status` (в том числе не добавлять строку `Auth:`) и формат
  существующих маркеров `[progress] hydrate:`/`ingest:`/`queue:`, `OK, <том> is ready`,
  `walk complete:`; новый вид маркера только один — `auth:`.
- НЕ менять hub_unavailable-контракт дегидратации (change add-cfapi-dehydrate-primitive):
  строка цели `error code=hub_unavailable` остаётся, причина `oidc: login required` — в
  stderr.
- НЕ заводить отдельный код выхода для login required в CLI (ненулевой код 1 и
  стабильный текст ошибки — решение оркестратора; договорённость для парного change
  приложения та же: stderr CLI в приложении иногда теряется).
- НЕ вводить маркеры для прочих причин disconnect (токен истёк после транзиентного сбоя
  IdP, offline-timeout): в логе достаточно Warn `hub disconnected (…)`.
- НЕ трогать STS-рефрешер (`cmd/sts_refresher.go`), подписку событий
  (`grpc_client_events.go`), `pkg/cfprovider` (кроме отсутствия правок), рендер-узловый
  путь `service-credential-env` (перевод render-узлов на `service-credential-env` —
  отдельная задача владельцу, решение оркестратора).
- НЕ диагностировать в этом change, почему refresh-токен стенда стал невалиден 19.12
  (логов не было): change вводит диагностику (`OIDC_TOKEN`), причина выясняется на
  стенде после входа.
- Инсталлятор, релиз, рецепты сборки — вне change. Приложение agio-drive — вне change:
  нужен парный change приложения (вид `auth:` в `LinePatterns`, разбор в `applyMarker`,
  состояние «нужен вход» и действие).

## Related Requirements

BRD для agio Drive отсутствует — зафиксировано в `specs/index.md` («Замечания»:
бизнес-контекст живёт в архитектурном плане v13, changes ссылаются на SRS-001 и ADR
напрямую). SRS-001 (шифрование) к обновлению токена отношения не имеет; соблюдается
инвариант NFR-SEC-3 — при disconnect ключи стираются (`WipeKeys`, grpc_client.go:534).

| Requirement | Якорь | Связь |
|---|---|---|
| ADR-005 Windows-транспорт V3 — провайдер Cloud Files API | specs/decisions/ADR-005-cfapi-provider-windows-transport.md (решение В2: hub-доступ — OIDC; «Следствия»: readiness-контракт переиспользуется для supervisor’а) | Устойчивость hub-доступа: токен обновляется до истечения, отказ входа наблюдаем приложением; readiness-контракт `OK, <том> is ready` не меняется |
| OIDC authentication | openspec/specs/domain-meta-proxy/spec.md:52 | Серверная валидация bearer не меняется; клиент никогда не шлёт запрос без валидного токена — ответ прокси `Unauthenticated` сохраняет смысл |
| gRPC metadata client | spec.md:229 | MODIFIED: сокращено до определения драйвера, пять прежних сценариев сохранены дословно; bearer и локальный `Unauthenticated`, heartbeat и `Unauthenticated` — отдельными требованиями; остальные прежние предложения вынесены отдельными требованиями без изменения смысла; предложение о сбросе дескриптора при `EBADF` удалено (кодом не подтверждено — решение оркестратора) |
| Использование существующих механизмов доступа | openspec/specs/domain-cfapi-provider/spec.md:840 | Доступ к метаданным — по-прежнему `meta.NewClient` с `oidc-*`; новый код получения учётных данных объектного хранилища не появляется |
| Маркер готовности sync root | spec.md:78 | Пока нужен вход, маркер `OK, <том> is ready` не выводится, заселение повторяется с задержкой 2–30 с — не меняется; цикл подключения serve в этом состоянии живёт по сценарию «Hub недоступен» (spec.md:92) |
| Формат и уровень маркеров | spec.md:965 | Новый вид `auth:` подчиняется общему правилу: INFO, одна строка, фиксированный порядок ключей |
| drive-sts-client | openspec/specs/drive-sts-client/spec.md:4 | `GetSTSCredentials` ходит с OIDC-токеном по тому же `withAuth`; при login required отвечает локальным `Unauthenticated` — без висяков STS-рефрешера |

Неархивированные change’ы этой ветки, чьи контракты соблюдаются без правок:
`fix-cfapi-write-meta-create` (вывод `status` для плейсхолдеров и `status` без пути
прежний; для plain-файла строка `Hub:` получает причину через текст ошибки листинга),
`add-cfapi-dehydrate-primitive` (fatal-код `hub_unavailable` при недоступном hub),
`add-meta-proxy-service-identity` (ветка `serviceCredential` в `withAuth` — без
изменений), `add-fetch-worker-release-antihang`, `add-fetch-priority-lanes`,
`add-fetch-aggregator`, `fix-cfapi-fetch-fail-fast`, `fix-cfapi-replay-idempotency`
(`pkg/cfprovider` не затрагивается).
