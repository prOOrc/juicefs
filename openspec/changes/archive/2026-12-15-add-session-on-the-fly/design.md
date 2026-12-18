# Design: add-session-on-the-fly

## Architectural Context

Сессии widening'а (change add-explicit-self-hydration) живут в `hydrationRegistry`
(pkg/cfprovider/hydration.go) и создаются ТОЛЬКО в `osStore.Hydrate` на время
явной гидратации (CfHydratePlaceholder). Платформенная pin-гидрация запиненных
файлов (cldflt U5) идёт тем же FETCH_DATA-путём (`handleFetchData`, fetch.go),
но МИМО `store.Hydrate`: self-fetch (initiator=self по ConnectionKey, fetch.go
`initiatorOf`) без сессии дробится фильтром на 4–36 КиБ джобы (~12 КиБ/с,
диагностика 26ddfe85). Widening-решение в handleFetchData — существующая точка
расширения: lookup сессии по (FileKey, offset), затем observe/widening/guard'ы.

Инфраструктура целиком готова кодером №2 (55f5927c): реестр, hydrationSession
(start/end/block, restarted-map, budget, effective), widening, порционная
доставка (readFetchPortioned, P = 8 МиБ), diagnostics. Change замыкает только
вход — создание сессии на лету.

## Component Map

- `handleFetchData` (pkg/cfprovider/fetch.go) — hook: после `lookup` промаха и
  при initiator=self вызывает `sessionOnTheFly`; существующий widening-блок и
  readFetch не меняются.
- `sessionOnTheFly` (fetch.go) — условия создания + один STANDARD/Lstat.
- `hydrationRegistry.addOnTheFly` (hydration.go) — регистрация с флагом onTheFly
  и дедупликацией гоночного создания.
- `watchOnTheFlyPin` (fetch.go) — асинхронная проверка pin после терминала
  джобы; вызывается на обоих путях терминала сессионной джобы (RESTART-ветка и
  post-finish рядом с FETCH-пробой).
- `onTheFlyPathOf` — локальный путь: NormalizedPath задания или индекс
  (inode → fs-путь → путь под sync root).
- `pinnedSizeOf` / `pinnedStillOf` — факты через `placeholderStore.StandardInfoOf`
  (PinState) и `StatOf` (S_p); реализации — osStore (cfapi/os) и fakeStore в
  тестах.

## Decisions & Rationale

### D1. Создание при первом self-fetch, pin-check до регистрации
Условия: initiator=self, `job.FileKey != 0`, путь раскрыт, PinState PINNED,
`0 <= off < S_p`. Диапазон `[off - off%W, S_p)`, block=W — RESTART отвечает и на
создающую джобу; платформа пере-запрашивает крупными порциями (SDK 26100:
RestartHydration без Min-полей — размер повторных запросов за платформой),
порционная доставка переиспользуется. Единственный синхронный STANDARD-запрос —
здесь (раз на файл); не pinned/не плейсхолдер — nil, прежнее поведение.
Альтернативы: явная гидратация движком из pin-обработчика — дублирует
store.Hydrate-путь и требует платформенных вызовов вне FETCH-потоков (гейт T2
add-explicit-self-hydration); ответ RESTART без сессии — неконтролируемый бюджет
рестартов.

### D2. Снятие — асинхронно после терминала джобы
Синхронная перепроверка pin на fetch-воркере при pendинг-FETCH блокируется на
локе фильтра (circular wait, инцидент 12.12 — синхронный I/O по гидрируемому
пути в пути ответа; FETCH-проба вынесена после ответа, fetch.go:200-207).
`watchOnTheFlyPin` — fire-and-forget горутина после `finish()` (и в RESTART-ветке
до раннего return): STANDARD-запрос. Снятие — только по ОПРЕДЕЛЁННОМУ ответу:
не-Pinned или определённое «не плейсхолдер» (StandardInfoOfPath-сентинел) →
`registry.remove`. Отказ запроса состояния (ошибка, путь не раскрыт) — сессия
остаётся до следующей проверки: активную гидрацию не рвём из-за отказавшего
запроса. Различение — `pinnedStillOf(path) (pinned, definite bool)`; результат
виден следующей джобе через обычный `lookup` (отдельный канал/atomic не нужен —
реестр потокобезопасен и является единственным источником сессий). Наблюдаемость:
Debug-маркер `on-the-fly pin-probe keep/dropped` на обоих исходах.

### D3. Жизненный цикл на флаге, публикация после установки
`hydrationSession.onTheFly` ставится ДО append в реестр — читатели lookup не
видят сессию без флага; watcher'ы (и только они) различают сессии-на-лету.
Сессии явной гидратации (osStore.Hydrate) флаг не получают и их lifecycle не
меняется.

### D4. Дедупликация гоночного создания
lookup и add не атомарны: два self-fetch одного файла могут пройти lookup
одновременно. `addOnTheFly` под мьютексом реестра возвращает существующую
сессию, покрывающую start кандидата (`cur.start <= start < cur.end`, в т.ч.
сессию явной гидратации, добавленную в окне гонки); неперекрывающийся диапазон
создаёт отдельную сессию (список сессий файла поддерживается реестром).

### D5. Путь задания — NormalizedPath или индекс
`job.Path` (прод: полный путь sync root — тот же путь, что у STANDARD-запроса
FETCH-пробы probeFetchMismatch) или `idx.Path(FileID)` → `localJoin`. Второй
ступени readFetch (ResolveIno с подъёмом по родителям) нет: meta-I/O на пути
создания лишний; проверка при нераскрытом пути оставляет сессию.

## Execution Flow

```
FETCH_DATA (initiator=self, pinned mov, session=off)
  lookup(FileKey, off) = nil
  sessionOnTheFly:
    path = job.Path | idx.Path(FileID) → localJoin
    StandardInfoOf(path).PinState == PINNED?  StatOf(path) → S_p
    registry.addOnTheFly(FileKey, off-off%W, S_p, W)   // dedup под mu
  widening(off, len): RESTART_HYDRATION                 // guard'ы те же
    → logFetchJob(restarted) → watchOnTheFlyPin (async) → return
  … платформа пере-запрашивает порциями …
  сессионная джоба > P → readFetchPortioned (C4)
  finish() → watchOnTheFlyPin (async)
      StandardInfoOf: не-Pinned → registry.remove → следующая джоба — монолит
```

## Invariants

- I1. На пути ответа джобы нет синхронных запросов состояния плейсхолдера
  (STANDARD/Lstat) — только асинхронно после терминала.
- I1a. Снятие сессии-на-лету — только по ОПРЕДЕЛЁННОМУ ответу проверки
  (не-Pinned / «не плейсхолдер»); отказ запроса сессию не снимает (D2).
- I2. Сессии-на-лету живут в том же реестре и проходят тот же widening с теми же
  guard'ами, что сессии явной гидратации; у сессии-на-лету всегда стоит флаг
  onTheFly (публикация после установки).
- I3. Файл не pinned → сессии нет (создание отклонено или снята watcher'ом);
  foreign/self различие действует только на создание.
- I4. Гоночное двойное создание не оставляет двух сессий с общим start.
- I5. FETCH_JOB-диагностика (26ddfe85) не меняется.

## Integration Points

- `hydrationRegistry` — общий с osStore.Hydrate экземпляр (Provider.hydration =
  osStore.sessions, provider.go New); сессии-на-лету и сессии явной гидратации
  сосуществуют в одном списке файла.
- `placeholderStore.StandardInfoOf/StatOf` — те же источники фактов, что у
  osStore.Hydrate (sizeOf/onDiskOf) и osStore.PlaceholderFacts; в тестах —
  fakeStore (инвариант «Движок проверяется без CfAPI»).
- FETCH-проба (probeFetchMismatch) — соседняя fire-and-forget горутина после
  finish(); watcher добавляется рядом, модель та же.

## Risks / Trade-offs

| Риск | Митигация |
|---|---|
| Синхронный I/O состояния на пути ответа (circular wait, инцидент 12.12) | pin-check один раз при создании (до регистрации сессии); снятие — только асинхронно (D2); I1 |
| Unpin между джобами: одна джоба получает RESTART от уже снятой логически сессии | неизбежное окно асинхронного снятия (D2); следующая джоба — монолит; спека фиксирует семантику «снята к следующей джобе» |
| «Вечные» onTheFly-сессии без fetch'ей (файл гидратирован/удалён, джоб нет — re-check не-trigger'ится) | известное ограничение: запись — десятки байт в map реестра, на lookup других файлов не влияет; снятие при следующей джобе файла. TTL/sweep по реестру — НЕ в объёме (Non-goals), follow-up по данным стенда |
| Дедуп addOnTheFly по candidate-start (не по пересечению): (а) короткая явная сессия может заслонить создание широкой on-the-fly — self-fetch'и между её end и следующей W-границей остаются монолитом ДО первого fetch'а вне её диапазона (там сессия создаётся); (б) перекрывающиеся on-the-fly-сессии при позднем candidateStart — один offset может получить RESTART от каждой сессии (guard «один на offset» посессионный) | оба следствия bounded: монолитные fetch'и не ломают корректность, посессионные бюджеты ограничивают RESTART'ы. Follow-up при симптомах на стенде: дедуп по пересечению диапазонов и/или глобальный RESTART-журнал файла — отдельное изменение |
| Путь не раскрыт (job.Path пуст, индекс-промах) | создание отклоняется; существующая сессия остаётся до проверки с раскрытым путём (D5) |
| Отказ STANDARD-запроса в watcher-пробе трактовать как unpin | запрещено: снятие только по определённому ответу (pinned, definite) — при отказе сессия остаётся (D2); тест TestFetchOnTheFlyWatchErrorKeepsSession |
| Watcher-горутины на каждую сессионную джобу | fire-and-forget вне воркер-пула (как FETCH-проба); работа ограничена одним STANDARD-запросом |

## Migration Plan

Безконфигурная замыкающая логика на существующем пути — миграции и флагов нет.
Откат — реверс hook'а (lookup-промах → прежний монолит).

## Open Questions

- Замер на стенде (после T8 add-explicit-self-hydration): скорость self-path
  запиненного mov с сессиями-на-лету (цель — джобы W-блочные после первого
  RESTART, никаких len=4096 chains).
- Нужен ли TTL/sweep реестра — по данным стенда (см. Risks).
