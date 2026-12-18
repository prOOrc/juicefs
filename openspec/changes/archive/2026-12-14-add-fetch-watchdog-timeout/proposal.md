# Proposal: add-fetch-watchdog-timeout

## Why

Гидрация объектов крупнее ~100 МБ невозможна: fetch-watchdog жёстко задан
константой 60 с (`pkg/cfprovider/fetch.go:73`; единственные использования —
таймер `time.AfterFunc` в pkg/cfprovider/fetch.go:235 и предупреждение в
pkg/cfprovider/fetch.go:240). Таймер общий на весь fetch-job, а не на период
отсутствия прогресса: при пер-потоке 1–2 МБ/с job длиннее 60–120 МБ
гарантированно убивается и уходит в терминальный retry-churn (наблюдение
14.12 на prod home-john-doe: mov'ы 260506/260512 — «no terminal answer within
1m0s (last phase=read)», failed растёт, done стоит). Причина медленного
пер-коннекта к VK S3 выясняется отдельно (mac-замер: бакет отдаёт ~10 МБ/с
sustained — не полка сервера); владелец подтвердил компенсирующий рычаг —
таймаут 15 минут на стенде.

Число fetch-workers уже конфигурируемо: `DefaultFetchWorkers`
(pkg/cfprovider/provider.go:49-53), опция `WithFetchWorkers`
(pkg/cfprovider/provider.go:360), флаг `--hydration-workers`
(cmd/clouddrive.go:176-184), прокидывание в serve-экшене
(cmd/clouddrive.go:787). Таймаут watchdog — последний жёстко зашитый параметр
fetch-пула.

## What Changes

- Константа `fetchWatchdogTimeout` заменяется экспортируемым
  `DefaultFetchWatchdogTimeout = 60 * time.Second` рядом с `DefaultFetchWorkers`
  (pkg/cfprovider/provider.go:49-53); значение по умолчанию не меняется.
- В `Provider` появляется поле `fetchWatchdogTimeout time.Duration`: дефолт в
  `New` (pkg/cfprovider/provider.go:280, блок дефолтов :295-303); опция
  `WithFetchWatchdogTimeout(d time.Duration)` рядом с `WithFetchWorkers` (:360);
  `d <= 0` даёт дефолт.
- `handleFetchData` (pkg/cfprovider/fetch.go:209) использует значение
  провайдера в таймере (:235) и в тексте предупреждения (:240); сигнатура не
  меняется.
- Команда `clouddrive` получает флаг `--fetch-watchdog-timeout`
  (cli.DurationFlag) рядом с `--hydration-workers` (cmd/clouddrive.go:176-184);
  serve-экшен прокидывает через `WithFetchWatchdogTimeout(c.Duration(...))` в
  цепочке cmd/clouddrive.go:787.
- Провайдер логирует эффективное значение таймаута при старте.
- Тесты: дефолт, нормализация сеттера, срабатывание watchdog на настроенном
  коротком значении.

## Non-goals

- Не менять значение по умолчанию (60 с) и семантику watchdog: таймер остаётся
  лимитом на весь job, а не на период отсутствия прогресса
  (inactivity-watchdog — отдельный change).
- Не добавлять режим отключения watchdog: `0` означает дефолт.
- Не менять политику retry и терминальных статусов.
- Не трогать `buildCloudDriveStack` (cmd/clouddrive.go:885): он получает дефолт
  через `New`.
- Не устранять причину медленного пер-коннекта к VK S3.
- Не прокидывать ключи из приложения agio-drive (change `add-engine-tuning-args`
  зависит от этого).
- Не настраивать стенд: запись ключей в config.toml и сборка стендового движка —
  вне этого change.

## Related Requirements

- `domain-cfapi-provider` «Гидратация по требованию» (spec.md:201) —
  `handleFetchData` исполняет fetch-гидрацию; таймаут ограничивает её длительность.
- `domain-cfapi-provider` «Коммит FETCH-гидрации» (spec.md:1243) — терминальный
  коммит гидрации не изменяется.
- `domain-cfapi-provider` «Диагностика таймаутов фильтра и FETCH» (spec.md:591) —
  лог-токен `fetch-watchdog` сохраняется как диагностический якорь.

## Capabilities

- `domain-cfapi-provider`: дельта specs/domain-cfapi-provider/spec.md —
  `## ADDED Requirements` (1 требование «Конфигурируемый таймаут
  fetch-watchdog»). Существующие требования не изменяются.

## Impact

- Код: pkg/cfprovider/fetch.go, pkg/cfprovider/provider.go, cmd/clouddrive.go;
  тесты pkg/cfprovider/fetch_test.go, pkg/cfprovider/provider_test.go.
- Совместимость: поведение без флага не меняется (60 с); новый argv-контракт
  `clouddrive --fetch-watchdog-timeout <dur> serve ...` потребляется change
  `add-engine-tuning-args` (приложение v3).
- Сборка/релиз: рецепт не меняется; стендовый движок собирается существующей
  командой с тегом `cfapionly`.
