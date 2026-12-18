# Design: add-snapshot-serve

## 1. Context

Платформа agio (change `add-consolidation-scan-sources`, design D8 **ревизия 2 от 04.12**) консолидирует
drive-реестр из центрального региона; полный обход meta facility через WAN (vk → HK, RTT
170–220 мс) стоит 10–50 минут. Решение владельца: сервер снимка дерева — команда ЭТОГО форка
`juicefs snapshot` рядом с meta Redis facility. meta-proxy отклонён (mount critical path,
платформо-связанный), отдельный платформенный сервис отклонён (лишний образ/деплой в HK;
meta-креды в транзите). Auth — статические gateway-ключи (тот же credential-механизм, что у
S3-gateway; worker платформы уже держит ключи facility). Это изменение — change-of-record
серверной стороны; клиентская сторона — agio-platform (задачи 4R того же change'а).

## 2. Goals / Non-Goals

- **Goals:** полный, self-validating gRPC-стрим среза дерева meta facility удалённому worker'у;
  auth теми же gateway-ключами (fail-closed через platform keymanager); предсказуемая нагрузка на
  meta (лимиты конкурентности/одновременных walk'ов); наблюдаемость без утечки кредов; нулевое
  влияние на монтирования и meta-proxy.
- **Non-Goals:** point-in-time снапшот (обход живого дерева, как консолидационный walk платформы);
  фильтрация скоупов на сервере (корни присылает клиент); кэширование tree-walks; TLS-терминация
  LB (предусмотрен и собственный TLS); Windows/специфичные платформы.

## 3. Архитектура

`cmd/snapshot.go` (команда, каркас `cmd/meta_proxy.go`: CLI, TLS, graceful stop, метрики) →
gRPC-сервер → `TreeSnapshotServer` (обход + стрим, pkg/meta) + auth-интерсептор (keymanager
резолвер). Обход — `meta.NewClient` → `Load(true)` → `Lookup` корня → конкурентный `Readdir`
(wantattr=1) по образцу `dumpDir`; стрим — буферизованный канал (4096) → один sender → батчи
(1024) → `WalkSummary` по фактическим счётчикам. Proto-зеркало — `pkg/meta/snapshot_pb/`
(конвенция зеркал: отдельный каталог, `go_package "./pb"`, шапка «copy of agio-platform's»).

## 4. Decisions

### D1. Команда и каркас — по образцу meta-proxy

`snapshot META-URL ADDRESS`, Category SERVICE; meta.NewClient → Load(true) БЕЗ fs/маунта;
TLS обязателен (`serverTLSConfig`, plaintext не предусмотрен — в отличие от meta-proxy, где TLS
опционален: снапшот торчит наружу региона и переносит креды gateway-ключей); keepalive
enforcement MinTime 10s (клиент платформы пингует 30s/10s — иначе GOAWAY too_many_pings);
health; graceful stop: перестать принимать → отменить in-flight (walk 1–4 мин не тянуть в grace
period) → GracefulStop → CloseSessions. Отклонено: reuse MetaProxyServer-движков (chroot-сессии
не нужны, ходим напрямую в meta). Форма команды — плоская (прецедент gateway/webdav/meta-proxy);
вариант с подкомандой `serve` отклонён при ревью ревизии 04.12.

### D2. Протокол и обход — self-validating стрим

Wire-контракт — копия agio-platform `metasnapshot/v1/snapshot.proto` ревизии 2
(`WalkRequest{roots=1, facility_id=2}`; полное имя метода — контракт, поля additive-only).
Обход: Lookup корня каждого root (facility-level путь сегментами от RootInode), конкурентный
спуск — воркеры `--walk-concurrency` (16, clamp ≤ 64; WAN RTT был неявным rate limiter'ом —
локальный обход без лимитов даёт тысячи Readdir/s на meta, M4 платформенного дизайна), Readdir с
wantattr=1 (в этом форке нет limit-параметра), entries → буфер 4096 → один sender → батчи 1024 →
`WalkSummary` по фактически отправленным счётчикам. mtime = `Attr.Mtime*1e6 + Mtimensec/1000`
(floor µs). Пустые каталоги — entries. Конкурентная схема — по образцу `dumpDir` (батчи,N
воркеров), но вместо JSON-дампа — канал стрима. ctx стрима гасит обход. Сверка счётчиков
серверная (sender единственный шлёт) + клиентская (платформа сверяет с полученным) — тихое
усечение стрима невозможно.

### D3. Auth — gateway-ключи через keymanager, fail-closed

`x-access-key`/`x-access-secret` metadata → резолв `ResolveS3GatewayCredentials`
(pkg/meta/keymanager_client.go; env `AGIO_KEYMANAGER_ADDR` / `AGIO_KEYMANAGER_NODE_CREDENTIAL` /
`AGIO_FACILITY_ID` — тот же контракт, что gateway platform-режим). Механизм — как в minio-резолвере
gateway: LRU-кэш 4096 (positive 60s / negative 10s), RPC timeout 10s, fail-closed (ошибка
keymanager = отказ). Проверки: статус active, facility binding, constant-time сверка секрета
(sha256-дайджесты). Unauthenticated ДО любых действий. Отклонено: service-identity токен
(x-service-credential) — статический bearer, заменённый владельцем ключами; local IAM (не
platform-режим). Секрет в metadata поверх TLS — та же экспозиция, что SigV4-заголовки gateway.
Ревок-лаг ≤ 60s (positive-кэш) — приемлемо для консолидационного контура.

### D4. Наблюдаемость

`--metrics` (wrapRegister+exposeMetrics паттерн) — семейства `snapshot_*` (см. delta spec, без
префикса juicefs_); лог walk: walk-id (UUID), facility_id, число roots. Креды/пароль meta не
логируются ни одним путём (incl. ошибки — оборачивать без `%v` сырых response'ов).

## 5. Конфигурация

Флаги команды: `META-URL ADDRESS` (позиционные), `--tls-cert`/`--tls-key` (обязательны),
`--metrics`, `--walk-concurrency` (16, clamp ≤ 64), `--max-walks` (8), `--shutdown-timeout`
(15s). Env: `AGIO_KEYMANAGER_ADDR`, `AGIO_KEYMANAGER_NODE_CREDENTIAL`, `AGIO_FACILITY_ID`
(как gateway). Константы: батч 1024, буфер 4096, positive/negative TTL кэша ключей 60s/10s,
RPC timeout 10s.

## 6. Risks / Mitigations

| # | Риск | Митигация |
|---|---|---|
| R1 | Всплеск Readdir/s на meta (локальный обход без WAN-лимитера) | `--walk-concurrency` clamp ≤ 64 + `--max-walks` + буфер стрима |
| R2 | protoregistry-конфликты proto-зеркал | отдельный каталог snapshot_pb, уникальные имена файла/message (урок authz-конфликта платформы) |
| R3 | Тихое усечение стрима | self-validating summary: серверная сверка + клиентская сверка платформы; расхождение = failed walk |
| R4 | Ревок ключа с лагом кэша 60s | приемлемо (консолидационный контур); negative-кэш 10s не продлевает жизнь невалидных |
| R5 | Креды в логах/ошибках | мasked-логирование, оборачивание ошибок без сырых response'ов, тест «логи без кредов» |
| R6 | Скеw walk-семантики с platform-walk | wire-контракт копией proto; паритет проверяет платформа (тест 4.16 + stage 6.8); изменения протокола = fork release, additive-only |

## 7. Допущения

- **A1.** Корни — facility-level пути в пространстве имён meta (companies prefix / поддеревья);
  сервер не интерпретирует их семантику.
- **A2.** Keymanager доступен с площадки деплоя (прецедент: gateway platform-режима в HK).
- **A3.** Readdir одного каталога помещает его детей в память (батч-выдача форка); сверхширокие
  каталоги ограничены числом детей каталога, не размером дерева.
- **A4.** grpc-go/prometheus/uuid уже в go.mod форка; новые зависимости не добавляются.

## 8. Решения владельца

- Сервер снимка — в форке, отдельной командой (НЕ meta-proxy, НЕ платформенный сервис) — 04.12.
- Auth — статические gateway-ключи (вместо bearer-токена) — 04.12.
- Полная замена: платформенный сервер agio-platform (bearer + allowlist) удалён из репо
  платформы — 04.12.
