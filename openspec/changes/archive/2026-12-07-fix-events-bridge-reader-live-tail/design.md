# Design: fix-events-bridge-reader-live-tail

## Context: диагностика 01.12 вечер (живой stage, образ agio-v1.4.4_20261201b_8195aab0)

| # | Факт | Как добыт |
|---|------|-----------|
| F1 | Reader жив и заблокирован в `XREAD` непрерывно: ровно 1 клиент `cmd=xread` в `CLIENT LIST` во всех посекундных сэмплах (25×1с) | redis DB3 sigma-meta-redis через port-forward |
| F2 | Одиночные записи доставляются живым хвостом: 4/4 (латентность ~1с), пути фильтра поддерева корректны | events-probe -new-session -chroot companies/home-john-doe + запись через grpc://-маунт |
| F3 | Sustained-нагрузка доставляется без потерь: burst 200 файлов (~3 мин непрерывной записи через FUSE) → 817 кадров/817 событий, 200/200 файлов, 0 пропусков | events-probe + счёт по json-кадрам |
| F4 | Стримы подписки стабильны: 15+ минут без единого EOF/Unavailable (проба с `-timeout 1500s` жива) | events-probe stderr/stdout |
| F5 | Код моста идентичен в обоих stage-образах (20261201a_228ef757d и 20261201b_8195aab0) | `git diff 9cecb7557..a854276b6 -- pkg/meta/events_bridge*.go pkg/meta/redis_outbox.go pkg/meta/redis_event.go` пуст |
| F6 | `juicefs_events_*` ОТСУТСТВУЮТ в `/metrics` прокси (39 семейств juicefs_*, среди них `go_redis_pool_*` есть, events нет) | curl :9567/metrics |
| F7 | Причина F6: `wrapRegister` (cmd/mount.go) создаёт свежий `prometheus.NewRegistry()` и оборачивает его префиксом/метками; endpoint обслуживает только его; `newEventsMetrics` регистрируется в `prometheus.DefaultRegisterer` | код |
| F8 | «reader error» в логе 15:48:42Z = отмена контекста: `-timeout 600s` пробы владельца истёк (reader start 15:38:44Z + 600с = 15:48:44Z); `context.Canceled` не проходит `isQuietXRead` → ветка ошибки (events_bridge_reader.go:69–79) | логи пода + таймлайны пробы 11.1 |
| F9 | Живой круг против stage по схеме 11.1 на момент propose не воспроизвёл отказ; перезапуски-циклы (EOF-имитация: 6×100с с resume-курсором) — см. tasks.md §5 | scripts, events-probe |

Вывод: серверный reader не является источником отчёта 11.1 (премисса «чинить надо reader моста»
опровергнута живьём); реальный разрыв — наблюдаемость (F6–F7) и честность классификации (F8),
без которых отчёт был неверифицируем. Оценка «EOF раз в 2–4 мин» — среда клиента (их сеть;
наши сеансы из той же точки Terminuación к тем же хостам — F4).

## Decisions

### D1: Инъекция registerer вместо переноса имён

`EventsBridgeOptions.Registerer prometheus.Registerer` (nil → `prometheus.DefaultRegisterer`).
Имена семейств сохраняют префикс `juicefs_events_` (D-21), поэтому cmd передаёт
`prometheus.WrapRegistererWith(commonLabels, registry)` — только метки, БЕЗ префиксного
обёртывания (иначе задвоение `juicefs_juicefs_events_*`). Общие метки (`mp`, `vol_name`,
`juicefs_version`, `instance`, custom-labels) выносятся из `wrapRegister` (cmd/mount.go) в
хелпер, используемый обеими точками — набор меток один в один с `go_redis_pool_*`.

### D2: Отмена — не ошибка

В ветке не-тихой ошибки reader'а перед Warn/счётчиком — проверка
`ctx.Err() != nil || errors.Is(err, context.Canceled)`: чистый выход (Debug «reader stopped»),
без `juicefs_reader_errors_total`, без WARNING. Ветвь предзагрузки не трогается: отмена preload
возможна только из `Close`/`unsubscribe`, подписчику честно возвращается Unavailable.

### D3: Счётчик тихих окон как сигнал живости

`juicefs_events_reader_idle_windows_total` (Counter, Help про liveness): инкремент в тихой
ветке `isQuietXRead`. Здоровый reader на тихом стриме тикает ≥1/5с; зависший — счётчик
заморожен. Деталей ошибки в логах по-прежнему нет (I8); классификация форм (timeout vs прочее)
не вводится — YAGNI, ветка ошибки и так счётная и видимая после D1.

### D4: Тесты точно на причину

- `TestEventsBridgeReaderCancelSilent`: подписка → отмена посреди блокирующего `XREAD`
  (unsubscribe) → в captured логе нет WARNING об ошибке reader'а, `reader_errors_total == 0`,
  `idle_windows_total` инкрементировался в тихих окнах до отмены.
- `TestEventsBridgeMetricsExposeThroughRegisterer`: `NewEventsBridge` с
  `Registerer = WrapRegistererWith(метки, новый registry)` → `registry.Gather()` содержит
  `juicefs_events_subscriptions` и `juicefs_events_reader_idle_windows_total` с метками
  `mp`/`vol_name`.
- Расширение `TestEventsBridgeMetrics`: idle-счётчик в матрице семейств.
- cmd: хелпер общих меток покрывается юнит-тестом (набор меток = тот же, что у wrapRegister).

### D5: Верификация живьём (после зелёных гейтов, вне peak)

Схема 11.1 против stage: два `clouddrive serve` (продюсер без флага, потребитель с
`--events-subscription`) на `grpc://vector-stage.meta.drive.agio.services:443?tls=1&oidc-…`,
disposable-подкаталог, полный круг семи типов, resume рестартом потребителя, латентность
p50/p95. Плюс контрольный events-probe: `juicefs_events_*` в `/metrics` после скрейпа.
Событийная чистота: токены не логируются, подкаталог убирается.

## Risks / Trade-offs

- Двойная регистрация при двух мостах в одном процессе — уже решено soft-register с
  `AlreadyRegisteredError` (существующее поведение сохраняется).
- DefaultRegisterer по умолчанию: тесты продолжают видеть семейства; прод-путь получает их
  через cmd — рассинхрон «реестр по умолчанию vs endpoint» исключается тестом D4 (cmd-хелпер).
- Счётчик тихих окон добавляет один Counter на скрейп — кардинальность не растёт (без меток
  сверх общих).

## Migration / Ops

Без миграций. Роллаут — обычный пайплайн образа; рестарт подов переподключает клиентов
(ADR-005). После деплоя `/metrics` прокси впервые показывает `juicefs_events_*` — мониторинг
сигнала живости reader'а (idle_windows растёт) включается существующим scrape'ом.
