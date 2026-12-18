# Proposal: fix-cfapi-self-event-identity

## Why

Супрессия собственных событий провайдера сегодня — blanket-окно 10 с по пути
(`selfEventSuppressWindow`, ingest.go:914): любой сигнал по пути в окне глотается,
безотносительно того, чьё это событие. Класс R1 (зафиксирован в
archive/2026-12-11-cfapi-not-a-cloud-file-known-skip/design.md:120-127 как отложенный
«Fix 2»): мутация применителя заряжает окно, затем пользователь реально удаляет или
правит тот же путь в пределах окна — оба сигнала съедены (удаление доезжает только
через reconciliation-walk ≤24 ч, правка — через walk/checkFreshness; same-size
правка в reconcileDir не подхватывается вовсе). Хронология 11.12 показывает и
обратное направление: зомби-задание от 0x0-close заряжает recreate-окно, в котором
съедается настоящее удаление пользователя (archive/2026-12-11-cfapi-close-completion-deleted/tasks.md:38-51).

Носитель идентичности уже в системе: FileIdentity плейсхолдера — inode backend
(8 байт LE, design D6), NOTIFY-джобы несут `FileID` (callbacks.go:124/136/146),
а классификатор close и так выполняет единственный STANDARD-запрос, ответ которого
содержит identity-хвост (cfapi/identity.go:60-84) — сегодня он отбрасывается
(ingest.go:991-996). Identity-супрессия добавляется без второго Cf*-вызова и без
обращения к backend (R2 цел); единственное допущение — один `os.Lstat` живости
пути для removal-сигнала при живой записи.

Решение владельца 13.12: GO на конвейер (ранее «watcher-супрессия-по-идентичности —
отдельный change при необходимости», roadmap-drive-v3.md:524).

## What Changes

- Реестр собственных мутаций в памяти (ключ `lower(fsPath)`, TTL = окно самособытий):
  запись объявляется до syscall мутации (по образцу `markSelfRename`), завершается
  после неё — в тех же точках, где перевставляется окно; хранит идентичности
  удалённого/размещённого объекта, признак завершения, признак размещённого живого
  объекта и счётчик ожидаемых эхо `REMOVED`.
- Гейт `selfMutationGate` решает первым в трёх точках потребления
  (classifyNotifyClose, handleLocalRemoved, deletePlaceholderCore): echo
  (совпадение идентичности / счётчик / живость) — подавить; real (чужая
  идентичность, отсутствие пути при размещённом объекте, сентинел «не
  плейсхолдер») — обработать как пользовательский; undecided — окно по пути
  как раньше. Окно 10 с остаётся фолбэком без изменений.
- Идентичность сигнала close извлекается из `FileID` задания (нулевой I/O) или
  из уже выполняемого STANDARD-запроса классификатора (второго запроса нет).
- Причина супрессии (`identity`/`liveness`/`pending`/`window`) — в строке лога
  исхода `suppressed` (значения `deleteOutcome` не меняются).
- Точки постановки: все удаляющие/размещающие мутации применителя и провайдера
  (список в tasks 4.2-4.3) объявляют и завершают записи.

### Capabilities

- `domain-cfapi-provider` — ADDED ×3 («Self-Mutation Identity Registry»,
  «Self-Mutation Signal Arbitration», «Self-Mutation Arbitration Identity Source»),
  MODIFIED ×1 («Распространение удалений, переименований и создания каталогов»)
- `domain-cfapi-events-consumer` — MODIFIED ×1 («Инварианты применителя»)

### Impact

Код: pkg/cfprovider — ingest.go (реестр, гейт, три точки потребления, reason в логе),
provider.go (поле реестра), identity.go (классификатор возвращает identity), events_apply.go
(факты мутаций → settle в rearm), events_conflict.go, events_walk.go, freshness.go,
placeholders.go (объявление/завершение записей); тесты. pkg/cfapi — без изменений
(identity-аксессоры уже существуют). Generated-файлы и go.mod не затрагиваются.

## Related Requirements

Прямых BRD/SRS-требований на супрессию самособытий в specs/index.md нет — требование
рождено волнами наблюдаемости v3 (классы F-04/F-05/R1, зомби 0x0/0x1 11.12). Домен
cfapi-провайдера учреждён ADR-005 (specs/decisions).

## Non-goals

- Правка того же объекта в окне (Q1): `FileID` эха и правки совпадает — различает
  только версия; остаётся на окне как раньше, данные правок защищены
  L2/close-sign-post (v3.0.19/20). Дискриминатор версии — отдельный change при
  необходимости.
- Реестр пар rename (`selfRenameUntil`), `finalizeIngest`, `skipKnownUnchanged`,
  stuck-реестр, cooldown «занято» — не трогаются.
- Обёртка `CfGetPlaceholderIdentity`, вторые запросы к фильтру, обращения к backend
  в классификаторе — запрещены (бюджет I/O, R2).
- Длительность окна 10 с и persisted-состояние реестра (только память, sqlite не
  затрагивается) — не меняются.
- `routeWatcherDirEvent` и dir-события — вне скоупа.
- Generated-файлы (genqlient/wire_gen), go.mod.
