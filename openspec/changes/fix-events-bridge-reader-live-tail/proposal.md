# Proposal: fix-events-bridge-reader-live-tail

## Why

Полный событийный круг v3 против stage (задача 11.1 add-cfapi-events-consumer) был заблокирован
отчётом живой пробы 01.12 (17:30–19:20 МСК): подписчики WatchEvents получают только
WatchStarted+heartbeat, дренаж окна останавливается, стримы рвутся раз в 2–4 мин, в логе —
«reader error». Отчёт оказался неверифицируемым: мост на stage слеп — метрики
`juicefs_events_*` не видны в `/metrics` прокси, а штатная остановка reader'а логируется как
ошибка. Повторная живая верификация (01.12 вечер, ~20:35–20:55 МСК, образ
agio-v1.4.4_20261201b_8195aab0) показала: живой хвост reader'а ЗДОРОВ — 4/4 одиночные записи,
817/817 событий burst-проб 200 файлов (0 потерь), 15+ минут непрерывной доставки, ни одного
EOF, reader заблокирован в `XREAD` непрерывно (CLIENT LIST). Код моста байт-в-байт совпадает в
обоих stage-образах (дифф 9cecb7557..a854276b6 пуст). Фактические дефекты, найденные
диагностикой и сделавшие первичный диагноз невозможным:

1. **Метрики моста невидимы.** `newEventsMetrics` регистрирует семейства в
   `prometheus.DefaultRegisterer` (pkg/meta/events_bridge_metrics.go:107), а `/metrics`
   meta-proxy обслуживает отдельный registry из `wrapRegister` (cmd/mount.go: свежий
   `prometheus.NewRegistry()` + префикс/метки). Итог: на stage нет ни одной
   `juicefs_events_*` — весь дизайн наблюдаемости D-21 не работает в эксплуатации, stalled
   reader неотличим от здорового.
2. **Штатная отмена считается ошибкой.** Отмена блокирующего `XREAD` при закрытии последней
   подписки возвращает `context.Canceled` — не `redis.Nil` и не `net.Error` — и попадает в
   ветку ошибки reader'а: WARNING «events bridge: reader error» + инкремент
   `juicefs_events_reader_errors_total` (events_bridge_reader.go:69–79). Каждая нормальная
   остановка моста пишет ложную ошибку; «reader error» в логе stage 15:48:42Z — ровно истёкший
   `-timeout 600s` пробы владельца (15:38:44Z + 600с), а не отказ reader'а.
3. **Тихий цикл неотличим от зависания.** `isQuietXRead` по дизайну (отклонение 11) глотает
   таймауты блок-окна без лога и счётчика; перманентно таймаутящийся `XREAD` неотличим от
   здорового простоя ни по метрикам, ни по логам — гипотезы о «тихом застое» неверифицируемы
   remotely (чем сеанс диагностики и занялся бы вслепую).

## What Changes

- `EventsBridgeOptions.Registerer` (nil → `prometheus.DefaultRegisterer`, поведение тестов не
  меняется); `newEventsMetrics` регистрируется в переданный registerer. `cmd/meta_proxy.go`
  передаёт registerer с общими метками (`mp`, `vol_name`, …) поверх registry из `wrapRegister`
  — семейства `juicefs_events_*` появляются в выдаче `/metrics` рядом с `go_redis_pool_*`.
- Reader классифицирует отмену контекста как чистый выход: Debug-строка, без WARNING и без
  инкремента `juicefs_events_reader_errors_total`.
- Новый счётчик `juicefs_events_reader_idle_windows_total` (тихие блок-окна `XREAD`) — сигнал
  живости цикла: здоровый reader тикает каждые ≤5с, застой виден по замороженному счётчику.

## Non-goals

- Клиентская сторона (`pkg/cfprovider/**`, приложение) не трогается.
- Чарт/values agio-cloud не трогаются (обе стороны конвейера уже рендерят
  `--outbox-enabled --events-enabled --metrics`; компаньон `add-drive-meta-proxy-events-bridge`
  исполнен и задеплоен).
- Алгоритм reader'а (ленивый старт, `XREVRANGE` preload + `XREAD BLOCK 5000`, backoff 1с→30с,
  fan-out) не меняется: живой хвост доказан здоровым живьём; стратегия опроса остаётся.
- Протокол WatchEvents v1 и словарь sentinel-статусов D-18 не меняются.
- Формулировки об «EOF раз в 2–4 мин» в стороне клиента: ни один сеанс probe'а (15+ мин,
  6 циклов переподключений) не наблюдал серверного разрыва; оценка — среда клиента
  (Windows-NAT-класс, прецеденты в архиве моста), вне скоупа серверного change'а.

## Impact

- Спеки: `domain-events-delivery` — MODIFIED «Bridge observability without secrets»
  (счётчик тихих окон, видимость в `/metrics`, чистая отмена).
- Код: `pkg/meta/events_bridge.go`, `pkg/meta/events_bridge_metrics.go`,
  `pkg/meta/events_bridge_reader.go`, `cmd/meta_proxy.go`, `cmd/mount.go` (вынос общих меток),
  тесты `pkg/meta/events_bridge_test.go` (+2 новых), `pkg/meta/events_bridge_metrics_test.go`
  (при необходимости).
- Верификация: гейты + полный событийный круг по схеме 11.1 (два `clouddrive serve`) против
  stage с латентностью p50/p95 — результаты честно в tasks.md.
