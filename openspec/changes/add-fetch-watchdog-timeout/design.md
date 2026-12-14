# Design: add-fetch-watchdog-timeout

## Architectural Context

Fetch watchdog — таймер `time.AfterFunc` на весь fetch-job в `handleFetchData`
(pkg/cfprovider/fetch.go:209): взведение :235, предупреждение :240. Длительность —
константа `fetchWatchdogTimeout = 60 * time.Second` (:73), других использований
нет. Конфигурация провайдера — builder-опции с дефолтами в `New`
(pkg/cfprovider/provider.go:280, блок дефолтов :295-303; тайм-поля
stateQueryTimeout/ingestStopWait уже есть). CLI: флаг `--hydration-workers` на
родителе `clouddrive` (cmd/clouddrive.go:176-184), цепочка в serve-экшене
(cmd/clouddrive.go:787). DurationFlag-идиома: cmd/flags.go:83 (case
*cli.DurationFlag), примеры cmd/config.go:103, cmd/meta_proxy.go:123.

Ограничения: builder-опции возвращают `*Provider`; `handleFetchData` получает
готовый `Provider` — сигнатуры не меняются.

## Goals / Non-Goals

Goals:
- таймаут задаётся снаружи без изменения дефолтного поведения;
- способ задания идентичен числу воркеров: константа-дефолт, опция, флаг,
  цепочка;
- эффективное значение проверяемо на стенде по логу старта.

Non-Goals: см. proposal.md.

## Decisions

### D1. `d <= 0` даёт дефолт, без ошибки
Канала ошибки в builder нет; прецедент `WithFetchWorkers` (:360) нормализует
молча. «0 = выключено» отклонено: зависший fetch без прогресса занимал бы слот
воркера бессрочно и менял семантику отказов.

### D2. Дефолт остаётся 60 с и экспортируется
Все существующие пути построения (включая buildCloudDriveStack,
cmd/clouddrive.go:885) не меняются. Значение закрепляется тестом.

### D3. Флаг на родителе `clouddrive`, рядом с `--hydration-workers`
Явный `Value: cfprovider.DefaultFetchWatchdogTimeout` по аналогии. Прокидывание
только в serve-цепочке :787.

### D4. Потокобезопасность: опции только до `Start`, без мьютекса
Сеттер вызывается в цепочке сразу после `New` (cmd/clouddrive.go:787) до старта
goroutine воркеров; создание goroutine даёт happens-before. Контракт «опции до
Start» фиксируется в doc-комментарии сеттера.

### D5. Токен `fetch-watchdog` в предупреждении сохраняется
По нему ищутся убийства fetch в логах и считается тест.

### D6. Лог эффективного значения при старте
Одна строка Info при старте провайдера; подстрока для grep: `fetch watchdog
timeout`. Токен `fetch-watchdog` строка НЕ содержит (не мешать счётчику
предупреждений в тестах).

### D7. Без верхней/нижней границы в библиотеке
`--fetch-watchdog-timeout 15` парсится как 15 наносекунд. Защита: usage-текст
требует единицу и приводит пример; лог старта (D6) показывает эффективное
значение.

## Changes

Контракты (не реализация):

```go
// pkg/cfprovider/provider.go — рядом с DefaultFetchWorkers (:49-53)
const DefaultFetchWatchdogTimeout = 60 * time.Second

// поле Provider — рядом с stateQueryTimeout / ingestStopWait
fetchWatchdogTimeout time.Duration

// опция — рядом с WithFetchWorkers (:360)
func (p *Provider) WithFetchWatchdogTimeout(d time.Duration) *Provider
```

- pkg/cfprovider/provider.go: константа переезжает из fetch.go:73 (экспорт +
  doc-комментарий); поле; дефолт в `New`; сеттер (`d <= 0` → дефолт).
- pkg/cfprovider/fetch.go: :235 и :240 читают значение провайдера.
- cmd/clouddrive.go: DurationFlag рядом с --hydration-workers (:176-184,
  остальные атрибуты как у соседа); цепочка :787 —
  `.WithFetchWatchdogTimeout(c.Duration("fetch-watchdog-timeout"))`.
- buildCloudDriveStack (:885) не меняется.

## Testing

| Тест | Что проверяет |
|---|---|
| `TestDefaultFetchWatchdogTimeoutValue` | `DefaultFetchWatchdogTimeout == 60 * time.Second` |
| `TestNewUsesDefaultFetchWatchdogTimeout` | провайдер из `newFetchTestProvider` (fetch_test.go:131) имеет дефолт |
| `TestWithFetchWatchdogTimeout` | таблица: `0`/`-1s` → дефолт; `90s`/`15m` принимаются |
| `TestFetchWatchdogKillsStalledFetch` | настроенные `50ms` убивают stalled fetch; завершение ≤5с; ровно одно предупреждение (baseline-подстрока `fetch-watchdog`, паттерн events_stream_test.go:424; `Eventually` — замыкание таймера в отдельной goroutine) |
| `cmd/clouddrive_flag_test.go::TestFetchWatchdogTimeoutFlagRegistered` | родитель `clouddrive` содержит DurationFlag `--fetch-watchdog-timeout` с дефолтом 60s |

Stalled fake: если фейк fetch_test.go:131 не умеет «не отдавать данные» —
обернуть reader блокирующим (отпускание по ctx.Done()/каналу релиза; релиз в
cleanup). Тесты последовательные, без `t.Parallel()` (глобальный логгер).

## Invariants

- I1. Провайдер без опции ведёт себя как раньше: 60 с.
- I2. После `New` и сеттера `p.fetchWatchdogTimeout > 0`.
- I3. Все построения Provider идут через `New`; сеттеры до `Start`.
- I4. Значение зафиксировано до старта воркеров.

## Risks / Mitigations

| Риск | Митигация |
|---|---|
| Таймер остаётся лимитом на весь job: при 15m файл крупнее ~0.9–1.8 ГБ всё ещё убивается | значение поднимается флагом; follow-up — inactivity-watchdog (сброс по прогрессу) |
| Зависший fetch держит воркер весь таймаут | природа не меняется, масштаб задаётся значением; для стенда принято владельцем |
| `15` без единицы = 15ns | usage-текст (D7) + лог старта (D6) |
| Нестабильный тест на глобальном логгере | последовательные тесты, baseline, `Eventually` |

## Migration Plan

Миграции нет: дефолт и существующие вызовы `clouddrive serve` не меняются.

## Open Questions

- Точка лога старта (D6): первая существующая из — строка лога параметров
  fetch-пула, `Start`, serve-экшен после чтения флагов. Уточняется кодером по
  месту. **Решено кодером**: лог в `startFetchPool` (fetch.go, сразу после
  существующего Debugf параметров пула) —
  `logger.Infof("hydration pool: workers=%d, fetch watchdog timeout %s", ...)`:
  подстрока `fetch watchdog timeout` есть, токен `fetch-watchdog` отсутствует,
  пишется один раз при реальном старте пула.
- Исход гейта G1 4.4 (`clouddrive serve x --fetch-watchdog-timeout nope`):
  **явная ошибка парсинга** («Incorrect Usage. invalid value ... parse error»,
  rc=1) — urfave/cli валидирует флаги и после позиции subcommand через
  parent-chain/reorderOptions; молчаливого игнорирования нет. Позиция «до
  serve» подтверждена обоими путями (4.3 и 4.4).
- Race-детектор на хосте непрогоняем (преждесуществующий checkptr-крэш
  pkg/win/sid.go:334 при init pkg/vfs до тестов); гонобезопасность оценена
  анализом (D4).
