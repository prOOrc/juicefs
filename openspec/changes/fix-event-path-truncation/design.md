# Design: fix-event-path-truncation

## Architectural Context

- Outbox форка реализован в redisMeta: события изменений публикуются через XADD в pipeline транзакции мутации (watch/txn). Путь события вычисляется ДО транзакции: Requirement «No shared-client reads inside watch transaction callbacks» и AST-гвард TestWatchGuardAST (pkg/meta/redis_watch_guard_test.go) запрещают чтения общим клиентом внутри watch-замыканий.
- reconstructPath (pkg/meta/redis_event.go:197-281) выполняет climb от entry (parent, name) к корню сессии (m.root или RootInode). Шесть точек прерывания: ошибка doGetAttr; атрибут предка не директория; grandparent == 0; ошибка doReaddir; имя inode не найдено в readdir родителя; пустое имя. Сегодня при любом прерывании возвращается частичный путь — "/" + join(pathParts), без повторов.
- Вызовы reconstructPath: doWrite, doRename, doBatchUnlink, doUnlink, doRmdir. Все — вне watch-замыканий.
- Профиль инцидента: Rmr обходит дерево и удаляет листья батчами через doBatchUnlink из 50 горутин. Для каждого батча пути событий (evPaths) пре-вычисляются до транзакции (pkg/meta/redis.go:2089-2097) — сейчас по одному вызову reconstructPath на entry (V-гейт V2 снят: подъём per-entry подтверждён чтением кода).
- События эмитит только redisMeta: publishEvent и reconstructPath существуют только в redis*.go; sql.go и tkv.go события не эмитят (grep проверен).

## Component Map

Все новые имена — unexported, в pkg/meta/redis_event.go.

| Компонент | Файл | Роль | Изменение |
|---|---|---|---|
| `reconstructPath(ctx, parent, name) string` | pkg/meta/redis_event.go | Точка входа для пяти вызовов | Сигнатура прежняя; тело — обёртка: при ошибке подъёма `recordUnresolvedClimb` и возврат `""` |
| `climbDirPath(ctx, dir) (string, error)` | pkg/meta/redis_event.go | Подъём каталога до корня сессии с повторами | Новый; дословно переносит ранние возвраты для корня и TrashInode |
| `reconstructPathStrict(ctx, parent, name) (string, error)` | pkg/meta/redis_event.go | Путь entry = путь родителя + имя | Новый |
| `joinClimbPath(dirPath, name) string` | pkg/meta/redis_event.go | Склейка; `""` при пустом `dirPath` | Новый |
| `retryClimbRead(ctx, budget, op, ino, read) (attempts, err)` | pkg/meta/redis_event.go | Повтор одного чтения | Новый |
| `isClimbRetryable(ctx, err) bool` | pkg/meta/redis_event.go | Классификация ошибок чтения | Новый; маркер «не найдено» — `syscall.ENOENT` (V-гейт V4 снят) |
| `climbStage`, `climbStageCount`, `climbError`, `errPathUnresolved` | pkg/meta/redis_event.go | Стадии прерывания и тип ошибки | Новые |
| `recordUnresolvedClimb(parent, name, err) bool` | pkg/meta/redis_event.go | Счётчики, throttled WARN, DEBUG | Новый |
| `climbFailureCount(stage) uint64` | pkg/meta/redis_event.go | Доступ к счётчикам (тесты, опциональная метрика) | Новый |
| `climbReadFault` | pkg/meta/redis_event.go | Test seam: `func(op string, ino Ino, err error) error`, nil в проде | Новый |
| `doBatchUnlink` | pkg/meta/redis.go:2089-2097 | Пре-вычисление evPaths батча | Один вызов `climbDirPath` на батч |
| `doWrite`, `doRename`, `doUnlink`, `doRmdir` | pkg/meta/redis*.go | Вызывают `reconstructPath` | Без изменений |
| `TestWatchGuardAST` | pkg/meta/redis_watch_guard_test.go | AST-гвард по списку имён (`watchGuardForbiddenCalls`, V-гейт V3 снят) | Расширяется: climbDirPath, reconstructPathStrict, retryClimbRead добавляются в список |

Сигнатуры (контракт поверхности для кодера):

    var errPathUnresolved = errors.New("event path unresolved")

    type climbStage uint8
    // climbStageGetAttr, climbStageNotDirectory, climbStageNoGrandparent,
    // climbStageReaddir, climbStageNameNotFound, climbStageEmptyName, climbStageCount

    type climbError struct {
        stage    climbStage
        ino      Ino
        attempts int
        cause    error // nil для структурных стадий
    }
    // Error(), Unwrap() error, Is(target error) bool  — Is истинен для errPathUnresolved

    func isClimbRetryable(ctx context.Context, err error) bool
    func retryClimbRead(ctx context.Context, retriesLeft *int, op string, ino Ino, read func() error) (attempts int, err error)
    func joinClimbPath(dirPath, name string) string
    func (m *redisMeta) climbDirPath(ctx context.Context, dir Ino) (string, error)
    func (m *redisMeta) reconstructPathStrict(ctx context.Context, parent Ino, name string) (string, error)
    func (m *redisMeta) reconstructPath(ctx context.Context, parent Ino, name string) string
    func (m *redisMeta) recordUnresolvedClimb(parent Ino, name string, err error) (emitted bool)
    func climbFailureCount(stage climbStage) uint64

Параметры — package-level значения с production-величинами; переопределяются только тестами пакета с восстановлением через t.Cleanup:

    climbRetryPerRead  = 1                          // повторов на одно чтение
    climbRetryPerClimb = 2                          // повторов на подъём, общих для всех чтений
    climbRetryBackoff  = 20 * time.Millisecond      // удваивается перед каждым следующим повтором; full jitter
    climbWarnInterval  = 10 * time.Second

## Execution Flow

    Rmr (до 50 горутин)
    └─ doBatchUnlink(ctx, parent, batch)                         pkg/meta/redis.go
       ├─ climbDirPath(ctx, parent)        до watch/txn; единственный подъём на батч
       │    ├─ parent == m.root | RootInode → ("/", nil)
       │    ├─ parent == TrashInode         → ("", nil)            легитимный пустой путь, неудачей не считается
       │    └─ цикл до корня сессии:
       │         doGetAttr(cur)             через retryClimbRead
       │           ошибка после повтора     → ("", climbError{climbStageGetAttr})
       │           не директория            → ("", climbError{climbStageNotDirectory})
       │           grandparent == 0         → ("", climbError{climbStageNoGrandparent})
       │         doReaddir(attr.Parent)     через retryClimbRead
       │           ошибка после повтора     → ("", climbError{climbStageReaddir})
       │           имя cur не найдено       → ("", climbError{climbStageNameNotFound})
       ├─ dirErr != nil → recordUnresolvedClimb (счётчик стадии, throttled WARN, DEBUG) → dirPath = ""
       ├─ evPaths[i] = joinClimbPath(dirPath, batch[i].name)    "" при dirPath == ""
       └─ txn/watch → publishEvent(..., evPaths[i]) → XADD в pipeline   без изменений

Одиночные мутации (doWrite, doRename, doUnlink, doRmdir): reconstructPath → reconstructPathStrict → climbDirPath; при ошибке recordUnresolvedClimb и "". doRmdir и doUnlink в Rmr выполняются, пока все предки удаляемого объекта существуют, поэтому их подъём упирается только в транзиентные ошибки чтения.

retryClimbRead: попытка → успех: возврат; ошибка → `climbReadFault` (если задан) может подменить ошибку → isClimbRetryable ложно или лимит (на чтение или на подъём) исчерпан: возврат ошибки; иначе пауза с jitter, прерываемая ctx.Done(), и следующая попытка. Повторные попытки выполняются с тем же ctx, что и первая.

## Invariants

1. reconstructPath возвращает либо путь, начинающийся с "/", подъём которого дошёл до корня сессии, либо пустую строку. Суффикс канонического пути не возвращается никогда — частичный путь невозможно получить в принципе, а не только в текущих вызовах.
2. Пустой путь не роняет мутацию: событие публикуется с пустым path (поле опущено на wire).
3. Ни одно чтение общего клиента не выполняется внутри watch-замыкания; подъём и все повторы — до txn.
4. Повторы ограничены: не более climbRetryPerRead на чтение и climbRetryPerClimb на подъём; без повторов на `syscall.ENOENT` и при отменённом ctx вызывающего.
5. Добавленная задержка на подъём не превышает двух повторных чтений и 60 мс пауз.
6. Контракт конверта и пайплайн XADD не меняются.
7. Легитимный пустой путь (родитель — TrashInode) и путь /name (родитель — корень) не считаются прерванным подъёмом.
8. Сигнатуры пяти вызовов reconstructPath не меняются.
9. Парные поля события rename (старый и новый путь) нормализуются независимо: каждое каноническое или пустое.

## Decisions & Rationale

### D1. Fail-closed в единой точке
Частичный путь — следствие того, что точки прерывания возвращают накопленный суффикс. Ошибки возврата из climb-хелперов убирают это по построению: обёртка reconstructPath — единственное место, где ошибка превращается в "". Пять вызовов не меняются.

### D2. `(string, error)` вместо `(path, ok)`
Ошибка несёт стадию, inode, число попыток и причину — это же полезные данные записи WARN. `ok` эквивалентен `err == nil`; ошибки проверки через errors.Is(err, errPathUnresolved) и errors.As → *climbError.

### D3. Повтор на чтение, а не на подъём
Повторяется только неудачное чтение; уже разрешённые предки не перечитываются. Общий лимит на подъём ограничивает добавленную задержку независимо от глубины.

### D4. Параметры — константы, без флага outbox и без CLI-флага
Это исправление корректности, а не режим: оператор не должен включать честность путей. Добавленная задержка ограничена инвариантом 5, поэтому отключать повторы при деградации Redis не нужно. Флаг потребовал бы проводки через CLI в MetaConfig и документации без пользы. Величины: по одному повтору на чтение достаточно против спорадических ошибок; два подряд отказа одного чтения — устойчивая деградация, там честный пустой путь уместнее ожидания.

### D5. Классификация ошибок
isClimbRetryable истинен для любой ошибки чтения, кроме `syscall.ENOENT` (маркер «не найдено», который doGetAttr/doReaddir возвращают для несуществующей записи) и кроме случая, когда ctx вызывающего уже завершён (ctx.Err() != nil) либо ошибка — context.Canceled. context.DeadlineExceeded, полученный от самого чтения при живом ctx, считается транзиентным и повторяется.

### D6. Повторные попытки — с тем же ctx
Тот же контекст, что и первая попытка: граница та же, в которой система уже работает для каждой meta-операции. Отдельный таймаут попытки не вводится (V-гейт V6: при ReadTimeout клиента ≥ 30 с ограничить повторную попытку context.WithTimeout(ctx, m.Timeout()) — проверить при реализации).

### D7. Наблюдаемость: счётчики, throttled WARN, DEBUG
Rmr на 128k объектов при систематической проблеме дал бы 128k WARN-строк, поэтому WARN ограничен одной записью на стадию за climbWarnInterval со счётчиком подавленных. По-событийная диагностика — DEBUG. Счётчики — atomic, безопасны для 50 горутин. Метрика Prometheus — опциональна (V-гейт M1).

### D8. Один подъём на батч в doBatchUnlink
Все entries батча имеют общего родителя, поэтому путь родителя вычисляется один раз. Это убирает избыточные чтения предков (HGETALL одних и тех же хэшей по числу entries), снижает нагрузку, вызывающую транзиентные ошибки, и делает стоимость повторов пренебрежимой. Глобальный кэш inode → путь не вводится: путь устаревает после rename предка и даёт ложный, а не пустой путь.

### D9. Скоуп паритета: только Redis
Семантика, общая для трёх движков (атрибуты, entries, readdir, контракт base_test.go), не меняется. Изменяется только вычисление пути события outbox — функции publishEvent/reconstructPath существуют только в redis*.go. Изменение не требует и не должно получать паритет в sql.go/tkv.go.

### D10. Test seam climbReadFault
Package-level переменная, nil в проде. Вызывается в retryClimbRead после каждой реальной попытки чтения и может подменить её ошибку. Даёт детерминированные тесты «ошибка, затем успех» независимо от таймингов Redis и от способа развертывания Redis в тестах. Тесты, задающие seam, не используют t.Parallel().

## Integration Points

- Вызовы: doWrite, doRename, doBatchUnlink, doUnlink, doRmdir → reconstructPath; сигнатуры и места вызовов (до txn) не меняются.
- Outbox stream: контракт конверта без изменений; меняется только значение path — канонический путь или пустое поле.
- Платформенный консюмер (agio-platform): отсутствие path означает «путь неизвестен»; платформа уже обрабатывает пустой путь как легитимный скип (сценарий «Empty event path is skipped» её SoT domain-drive). Обработка этого исхода — вне скоупа change.
- Логи: logger.Warnf с полями root, parent, name, stage, ino, attempts, suppressed, err; logger.Debugf по событию.
- Метрики (опционально, V-гейт M1): счётчики climbFailureCount по стадиям и счётчик восстановлений.
- AST-гвард TestWatchGuardAST: список `watchGuardForbiddenCalls` расширяется climbDirPath, reconstructPathStrict, retryClimbRead (гвард сопоставляет по имени метода независимо от ресивера и по свободным вызовам тех же имён).

## Open Questions

1. ReadTimeout клиента Redis в newRedisMeta и значение m.Timeout() (V6): если ReadTimeout >= 30 с, повторную попытку ограничить context.WithTimeout(ctx, m.Timeout()).
2. Наличие панели метрик в pkg/meta (M1): есть — экспортировать счётчики; нет — логи и счётчики для тестов достаточны.
3. Доминирующая стадия и класс ошибок в проде не зафиксированы. После выката — снять по новым счётчикам и логам; при преобладании climbStageNameNotFound разбирать порядок Rmr (структурная причина, повторами не лечится).
4. Передача префикса пути из обхода Rmr в doBatchUnlink/doRmdir вместо подъёма — отдельный change (follow-up).
