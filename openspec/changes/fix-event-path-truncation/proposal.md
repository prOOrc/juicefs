# Proposal

## Why

Инцидент на проде agio-platform (том beta-archive): платформенное удаление 128k объектов — Rmr в meta-движке, doBatchUnlink в 50 горутинах, пути событий вычисляются до транзакции (pkg/meta/redis.go:2089-2097) — оставило значительную часть событий DirDeleted/FileDeleted в платформенном консюмере с УСЕЧЁННЫМИ путями (`03_sales/01_bidding/...`, `tailormade/03_sales/...` — без префикса companies). Писатель — HK gateway, сессия от корня тома (пустой subdir). Консюмер такие события скипает; для чужих мутаций событие теряется безвозвратно.

Причина в форке: reconstructPath (pkg/meta/redis_event.go:197-281) поднимается от entry к корню сессии и при любом из шести прерываний — ошибка doGetAttr, предок не директория, grandparent == 0, ошибка doReaddir, имя не найдено в readdir, пустое имя — возвращает ЧАСТИЧНЫЙ путь: суффикс полного пути, неотличимый от канонического. Ретраев нет, поэтому транзиентные ошибки чтения под нагрузкой сразу дают усечение.

SoT уже требует иного: openspec/specs/domain-outbox/spec.md, Requirement «Event path reconstruction» — "When the parent or name cannot be resolved, the `path` field SHALL be empty rather than partial" и сценарий «Unresolvable path yields empty path». Код нарушает спеку; Verified-by требования (TestChrootedRenamePublishesSubdirBothPaths) случай прерванного подъёма не покрывает. Change приводит код к спеке и устраняет причину усечений: платформа получает либо канонический путь, либо честно пустой.

## What Changes

- reconstructPath становится fail-closed: подъём, прерванный до m.root/RootInode, даёт пустой путь; частичный путь не возвращается никогда. Подъём выносится в climbDirPath и reconstructPathStrict, возвращающие (path, error) со стадией прерывания; сигнатура reconstructPath для вызовов doWrite, doRename, doBatchUnlink, doUnlink, doRmdir не меняется.
- Транзиентные ошибки doGetAttr/doReaddir внутри подъёма повторяются ограниченно: не более одного повтора на чтение и не более двух повторов на подъём, с паузой перед каждым повтором. Параметры — именованные константы пакета, новые флаги не вводятся.
- doBatchUnlink вычисляет путь родителя один раз на батч, а не на каждый entry: меньше чтений Redis (источник транзиентных ошибок под нагрузкой) и ограниченная стоимость повторов.
- Наблюдаемость: счётчики прерванных подъёмов по стадиям, WARN-запись с root/parent/name/стадией/числом попыток/причиной с тротлингом по стадии, счётчик восстановлений после повтора.
- Тесты: детерминированные тесты подъёма через тестовый seam climbReadFault, Verified-by у каждого сценария delta spec.

## Capabilities

### Modified Capabilities
- `domain-outbox` — Requirement «Event path reconstruction»: устойчивый подъём с bounded retry, пустой путь при неудаче, никогда частичный; путь родителя один раз на батч.

### New Capabilities
- Нет новых capability-файлов; в `domain-outbox` добавляется Requirement «Unresolved path climb observability».

## Non-goals

- Контракт конверта события: новые поля не добавляются; пустой путь по-прежнему опускается на wire (omitempty).
- Пайплайн XADD внутри транзакции мутации (Requirement «Redis stream writing») не меняется.
- AST-гвард pkg/meta/redis_watch_guard_test.go::TestWatchGuardAST не ослабляется: подъём и повторы остаются вне watch-замыканий; список запрещённых имён расширяется новыми climb-хелперами (усиление).
- Requirement «Failed path reconstruction does not fail the mutation» не меняется: пустой путь не роняет мутацию.
- Requirement «Event model» не меняется: путь остаётся относительным корню сессии писателя, subdir опускается при корне = корень тома.
- Платформенная компенсация на стороне agio-platform отменена владельцем (propose отозван revert-коммитом); change чинит первопричину в форке. Консюмер платформы уже трактует пустой путь как легитимный скип (сценарий «Empty event path is skipped» её SoT) — теперь пустой означает честное «путь неизвестен».
- Consumer-side rebase chrooted-координат — отдельный workstream: ветка fix/outbox-rebase-volume-path, коммит 4441c0afc (не в agio-drive-v2), processMessage в pkg/meta/redis_outbox.go, volumeEventPath в pkg/meta/events_bridge_reader.go:170-181. Он чинит другое (chrooted писатели с непустым subdir), для пустого subdir — NO-OP; ортогонален и вливается отдельно.
- Эмиссия событий в sql.go/tkv.go и паритетные изменения семантики Redis/SQL/KV, включая base_test.go, — вне скоупа (обоснование в design.md, D9).
- Источник пути из обхода Rmr (передача префикса пути в doBatchUnlink/doRmdir вместо подъёма) — кандидат на отдельный change.
- Новые CLI-флаги и настройки для параметров повтора.
- Prometheus-метрика прерванных подъёмов — опциональна, за V-гейтом M1 в design.md; в обязательный объём не входит.

## Related Requirements

- ADR-002 «Outbox: события по дочерним объектам при move/rename/delete директории» (draft, specs/decisions/ADR-002-outbox-child-events.md). Change не меняет состав событий, который требует ADR: дочерние события при удалении директории по-прежнему эмитятся. Change гарантирует свойство поля path этих событий — канонический путь либо пустой; усечённые пути делали дочерние события непригодными для консюмера.
- BRD/SRS по outbox-инциденту отсутствуют, поэтому раздел содержит только ссылку на ADR. Создание BRD/SRS в change не входит и выполняется только по явному запросу.

## Impact

- Код: pkg/meta/redis_event.go (подъём, повторы, наблюдаемость), pkg/meta/redis.go (doBatchUnlink), новый pkg/meta/redis_event_climb_test.go; pkg/meta/redis_watch_guard_test.go (расширение списка имён гварда).
- Спеки: openspec/specs/domain-outbox/spec.md — одно MODIFIED и одно ADDED требование применяются при архивации.
- Консюмеры outbox: события, которые раньше могли нести ложный частичный путь, теперь несут пустой path (поле опущено). Отсутствие path означает «путь неизвестен», а не «путь равен корню».
- Производительность: добавленная задержка только при ошибках чтения — не более двух повторных чтений и 60 мс пауз на подъём. doBatchUnlink делает один подъём на батч вместо одного на entry, то есть читает Redis меньше, чем сейчас.
- Логи: объём WARN ограничен тротлингом; по-событийная диагностика — на уровне DEBUG.
- Целевая ветка agio-drive-v2; line-ссылки — по ревизии 17bdf416d.
