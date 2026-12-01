# Design: fix-redis-pool-clinch

## Architectural Context

Мета-слой `redisMeta` (pkg/meta/redis.go) исполняет каждую мутацию как WATCH-транзакцию:
`txn()` (redis.go:1164) → `txLock` по fnv32(keys[0]) (`baseMeta.txlocks [1024]sync.Mutex`,
base.go:53,705) → петля maxRetry=50 → `m.rdb.Watch(ctx, replaceErrno(txf), keys...)`
(redis.go:1197). txf-замыкания мутаций (`doWrite`, `doMknod`, `doUnlink`, `doRmdir`,
`doRename`, `doFallocate`, `doBatchUnlink`) публикуют outbox-события через
`publish*ToPipe` (pkg/meta/redis_event.go), которые вызывают `reconstructPath`
(redis_event.go:186+) и `snapshotWhitelistedXattrs` (redis_event.go:70) — чтения общим
клиентом (`m.en = m`, redis.go:307; `rdb.Get` redis.go:1089, `hscan` redis.go:4145) пока
watch-конн заимствован из пула. При PoolSize=10×GOMAXPROCS (дефолт go-redis v9.18;
URL-default `readTimeout=30s` → PoolTimeout=31s, redis.go:133) и конкурентных мутациях
глубоких путей (prod: ~12 уровней → ~2D вторичных заимствований на запись) пул клинчует:
доказано prod-инцидентом sigma 01.12.2026 и census-ом 14 flush-дампов (71 горутина
`reconstructPath` внутри watch-колбэков; 20 в nested `waitTurn`; 838 в `errno→debug.Stack`).
Консервация клинча: вечная EIO-петля `sliceWriter.prepareID` (pkg/vfs/writer.go:101-128,
идентична baseline) и `errno()` c `debug.Stack` на unexpected-ветке (pkg/meta/utils.go:156-172).

## Component Map

| Компонент | Файл | Роль в change |
|---|---|---|
| `txn` + `replaceErrno` | pkg/meta/redis.go:1153-1252 | точка входа watch-транзакций; не меняется, гвардится AST-тестом |
| `publish*ToPipe` ×8 | pkg/meta/redis_event.go:37-166 | становятся чистыми: принимают готовый path/xattrs, без чтений |
| `reconstructPath` | pkg/meta/redis_event.go:186+ | вызывается только ДО `m.txn(...)` под гейтом |
| `snapshotWhitelistedXattrs` | pkg/meta/redis_event.go:70 | вычисляется до транзакции (Moved-события) |
| `handleLuaResult` / `doLookup` | pkg/meta/redis.go:927-1058 | fallback только для script-ошибок |
| `sliceWriter.prepareID` | pkg/vfs/writer.go:101-128 | бюджет ретраев EIO |
| `errno` | pkg/meta/utils.go:156-172 | дешёвое логирование unexpected-ветки |
| pool config | pkg/meta/redis.go:192-236 | явные дефолты PoolSize/PoolTimeout |
| AST-гвард тест | pkg/meta/ (новый) | запрет общих вызовов в watch-замыканиях |
| репро/zero-cost тесты | pkg/meta/ (новые) | регресс-гварды клинча |

## Execution Flow

**После фикса (doWrite):**
```
Write → commitThread → rm.Write
  ├─ (outbox включён) evPath := reconstructPath(ctx, inode, 0, "")   // до txn, вне watch
  ├─ m.txn(ctx, func(tx *redis.Tx) error {
  │     tx.TxPipelined(... RPush/Set/IncrBy ...,
  │        m.publishFileWrittenToPipe(evPath, inode, size, attr))    // чистая, XADD в pipe
  │  }, m.inodeKey(inode))
  └─ (outbox выключен) evPath не вычисляется; publish*ToPipe — no-op без чтений
```

**Ошибочный путь**: reconstructPath фейл → путь `""` → событие с omitempty-пути (или
отсутствие события при выключенном outbox); мутация коммитится штатно — как прежде.
`prepareID`: NewSlice EIO → backoff 100ms→2s (экспонента, джиттер) → бюджет 120s →
`s.err = syscall.EIO` (существующая ветка «slice failed»), flush завершается без
5-минутного ожидания.

## Invariants

1. Внутри замыканий `rdb.Watch`/`txn` — только операции по конну транзакции (`tx.*`,
   `pipe.*`); никаких `rdb.*`-чтений общего клиента, включая вложенные лямбды.
2. Событие добавляется в pipeline той же транзакции, что и мутация (transactional outbox).
3. JSON событий байт-совместим с прежним (поля, omitempty, uuid/mtime/xattrs).
4. Выключенный outbox = ноль дополнительных чтений общим клиентом на мутации.
5. Фейл вычисления пути события никогда не фейлит мутацию.
6. `prepareID` завершается за конечное время (≤ бюджет) при EIO; errno-конверсии
   (`utils.go`) возвращают те же значения, что прежде.
7. Парity SQL/KV не затрагивается: изменения локальны в redis-пути (outbox — Redis-only)
   и в движко-агностичных `pkg/vfs`/`errno` (общих для всех движков).

## Decisions & Rationale

**D1. Путь события вычисляется до транзакции (не после COMMIT).**
Альтернатива «publish после TxPipelined» отклонена: (а) для `doUnlink`/`doRmdir`/`doRename`
старый путь после коммита не восстановить — entry удалён; (б) теряется гарантия
transactional outbox (краш между COMMIT и publish = потерянное событие). Вынос до txn
сохраняет атомарность; смысловое изменение одно — снапшот пути берётся чуть раньше
(гонка с параллельным rename предка даёт stale-путь; изоляции и прежде не было — чтения
шли по другому конну вне WATCH-набора). Бонус: путь считается один на `txn()`, а не на
каждый из ≤50 ретраев. Гейт `m.outbox != nil && m.outbox.Enabled()` проверяется до
реконструкции (сегодня он внутри `publishEventToPipe`, redis_event.go:38, — после).
`publish*ToPipe` получают готовый path/xattrs параметрами (8 сигнатур в
redis_event.go:37-166 меняются на чистые).

**D2. `prepareID`: экспоненциальный backoff + временной бюджет.**
Было: `Sleep(100ms)` фиксированный, выход только при `st != 0 && st != EIO` (writer.go:104-123)
— вечная петля при клинче пула (pool timeout → `errno()` → EIO). Стало: backoff 100ms ×2
с джиттером, cap 2s; бюджет 120s; исчерпание → `s.err = syscall.EIO` (существующая ветка),
`flush` перестаёт ждать 5 минут, commitThread завершается. **Бюджет 120s утверждён
владельцем 01.12** (vs 60s — минималистский вариант, и 180s — живучесть-вариант): переживает
штатные рестарты/флапы redis с запасом ×2 и втрое уступает 5-минутному wait'у flush, чтобы
ошибка записи всплывала раньше накопления pending. Выход по ctx не добавляется: callers
передают `meta.Background()` (writer.go:139 flushData), реальную границу даёт бюджет.

**D3. `errno()`: throttle + дешёвый unexpected-лог.**
Было: `logger.Errorf("error: %s\n%s", err, debug.Stack())` на каждое unexpected-заведение
(utils.go:172) — 838 running-горутин в дампе 07:44, CPU-шторм на 1 ядре, удержание txLock
конна до ~38 мин (Little's law: λ≈0.12/с × 276 горутин). Стало: unexpected-ветка логирует
сообщение **без** стека, throttle по тексту ошибки (одна строка на ключ в 10s; map+mutex),
полный стек — только при debug-уровне логгера. Конверсии (Canceled→EINTR,
DeadlineExceeded→ETIMEDOUT, Errno, converters) не меняются. Попутно `handleLuaResult`
(redis.go:927-985): pool timeout и context-ошибки возвращаются как есть (без сброса
sha-кэша, без fallback `HGet`/`Get`, без EAGAIN-рекурсии `doLookup`) — fallback только
для script-ошибок; это устраняет удвоение очереди пула (×121 lookup-фейл в инциденте).

**D4. Явные дефолты пула.**
`PoolSize = max(10×GOMAXPROCS, 64)`, `PoolTimeout = 5s`, `ReadTimeout = 10s` — применяются
когда URL-параметры `pool_size`/`pool_timeout`/`read-timeout` не заданы (today проходят как
zero-value → go-redis defaults: PoolSize=10×GOMAXPROCS, PoolTimeout=ReadTimeout+1s=31s,
redis.go:233-236; ReadTimeout default 30s, redis.go:133). Обоснование: мета-слой I/O-bound
(redis при 38 ops/s спокойно держит сотни коннов; 172 клиентов на prod), 64 конна исключают
клинч ≥10 публичующих txn; PoolTimeout 5s — fail fast вместо 31s-сталла (после D1 удержание
конна — миллисекунды, очередь >5s = реальная перегрузка); **ReadTimeout 10s — решение
владельца 01.12 (вердикт архитектора)**: worst-case удержание конна одной читающей операцией
снижается втрое, запас ×250 к наблюдаемому slowlog (≤38ms), покрывает BGSAVE-столлы;
блокирующие команды (XREADGROUP BLOCK у outbox-консьюмера) несут собственный таймаут и от
дефолта не зависят. Явные значения в URL приоритетнее (как сегодня).

**D5. AST-гвард тест.**
Тест парсит `pkg/meta/redis*.go` (`go/parser`), находит FuncLit-аргументы вызовов
`m.rdb.Watch`/`m.txn` и рекурсивно по вложенным лямбдам запрещает selector-вызовы
`rdb.*` (не `tx.*`/`pipe.*`), `m.en.*`, и свободные вызовы `reconstructPath`,
`snapshotWhitelistedXattrs`, `doGetAttr`, `doReaddir`, `hscan`; нарушение — фейл с
файлом:строкой. Гвард не знает о будущих файлах — покрывает `redis*.go` glob; ложных
срабатываний нет, т.к. легитимные вызовы внутри txn — только `tx.`/`pipe.`-селекторы.
Forbidden-список сознательно НЕ включает `resolveCase` (CaseInsensi-резолв через
`doReaddir` общего клиента, base.go:1356; вызовы внутри замыканий doMknod/doUnlink/
doRmdir/doRename — пре-существующий остаток того же класса, follow-up change отдельным
циклом; на CaseSensitive-томах ветка не выполняется — гвард не сломает текущее дерево).
Гвард ловит прямые вызовы: цепочки селекторов с `rdb`/`en` и методы forbidden-списка по
имени метода независимо от receiver'а (проверка `Sel.Name` в ветке SelectorExpr; ложных
срабатываний нет — у `tx`/`pipe` таких методов нет). Документированные слепые зоны:
алиасинг (`r := m.rdb; r.Get(...)` — осознанный алиас до замыкания, не случайная
регрессия) и транзитивные пре-существующие `m.*`-хелперы (`m.Access` в `doBatchUnlink`
при ACL-родителе; `insertACL`/`incrCounter` в `doSetFacl`/`doStoreToken`) — фиксируются
как follow-up.

**D6. Репро и zero-cost тесты.**
Репро (условие: доступный redis из тестового env, как остальные meta-тесты): `pool_size=2`,
`pool_timeout=300ms` через URL; дерево глубины ≥12 (≥20 entry на уровень); 8 горутин ×
циклы Write/Mknod/Unlink/Rename; ассерты — все мутации успешны, в ответах нет
«connection pool timeout» (с багом фейлы появляются за секунды). Zero-cost: go-redis hook
(`AddHook`) со счётчиком команд — при `Enabled()==false` после `doWrite` дельта счётчика
не содержит `GET`/`HSCAN`, не принадлежащих самой мутации. Плюс тест бюджета `prepareID`
(мок-мета с вечным EIO: возврат ≤ бюджета, `s.err` выставлен) и throttle-тест `errno()`
(1000 одинаковых ошибок → ≤N строк лога). Экспорт `PoolStats()` в метрики — вне change
(non-goals), репро-тест использует `PoolStats().Timeouts` только как доп. ассерт при
доступности.

## Risks / Trade-offs

- **Stale path события** при rename предка между предвычислением и EXEC — принимается:
  окно существовало и прежде (чтения вне транзакции), события ключуются по inode.
- **`prepareID`-бюджет 120s** превращает затяжной (>2 мин) недоступный redis в EIO на
  слайсах вместо вечного ожидания — клиенты увидят ошибку и ретраят; прежде процесс
  накапливал мёртвые горутины бесконечно.
- **PoolSize 64** на каждом процессе с redis-метой (маунты, gateway) — до 64 коннов/процесс
  при burst'ах; redis prod держит 172 клиентов штатно, буфер достаточен; idle-конны
  закрываются по ConnMaxIdleTime (30m дефолт).
- **AST-гвард может требовать сопровождения** при рефакторинге txn-механики — цена
  регресс-защиты от класса бага, положившего прод.
- **CaseInsensi-остаток**: `resolveCase` внутри watch-колбэков (base.go:1356 →
  `doReaddir` общего клиента) — тот же класс nested borrow, но ветка живёт только в
  CaseInsensi-режиме; вне change (follow-up), гвардом не запрещён сознательно. Микро-дельта
  того же семейства: предвычисленный Path события несёт запрошенное имя, а не
  case-резолвнутое, в углу CaseInsensi (JSON-поля Parent/Name не меняются).
- **Транзитивные общие чтения в txf-замыканиях (пре-существующие, вне пути инцидента)**:
  `m.Access` в `doBatchUnlink` (при родителе с access-ACL → `doGetFacl`/`getACL` →
  `rdb.Get`/`HGet`) и `insertACL`/`incrCounter` в `doSetFacl`/`doStoreToken` (→
  `rdb.IncrBy`/`TxPipelined`) — тот же класс nested borrow, но одиночные редкие чтения (не
  per-level реконструкция); вне change (follow-up), транзитивные `m.*`-хелперы —
  документированная слепая зона AST-гварда.
- **Гоночное окно xattr-снапшота doRename**: если source-entry исчезает между
  предвычислением (`HGet` + резолв `srcIno`) и txn, `srcIno=0` → событие Moved эмитируется
  без `xattrs` (снимок nil), хотя мутация коммитится; прежний код снимал xattr внутри
  успешного замыкания всегда. Одно событие, узкое окно — семейство принятого
  stale-path риска D1.

## Integration Points

- `pkg/gateway` (`putObjectAtDestination`, `copyObjectAtDestination`) — вызывающий,
  не меняется; после фикса его мета-вызовы перестают зависеть от клинча пула.
- outbox-консьюмер (`juicefs outbox`, `consumeLoop`) — не меняется; события
  переименованных/удалённых путей сохраняют прежнюю форму (приёмка T6-сценариями
  domain-outbox при stage-верификации).
- minio-форк, Meta Proxy (grpc_server.go) — не затрагиваются.
- Существующие тесты `pkg/meta/redis_event_test.go` (7 Verified-by в domain-outbox) —
  должны остаться зелёными без правок: их ассерты на JSON/события не зависят от момента
  вычисления пути.

## Open Questions

_(все решены владельцем 01.12 — до apply)_

1. ✅ Бюджет `prepareID` = **120s** (см. D2).
2. ✅ `ReadTimeout` default = **10s** (см. D4).
3. ✅ Экспорт `PoolStats()` в prometheus — **отложен отдельным change** перед
   stage-soak/канари (non-goals подтверждены); репро-тест использует ассерты по
   ошибкам/счётчику команд, от PoolStats не зависит; для канари-мониторинга до того —
   Loki-алерты по логам «pool timeout».
