# Proposal: fix-cfapi-backend-path-case

## Why

Единственная точка провайдера, где теряется регистр backend-путей, — `fsPathOf`
(provider.go:737-792, git-археология: вербатим-версия 0af291fc понижена 1493ed39
27.11 по мотивировке пробы U2 «регистр NormalizedPath фильтр не гарантирует»):
результат строится из `low := strings.ToLower(cleaned)` и возвращается как путь.
Через неё проходят все входы фильтра/watcher'а — выгрузка, mkdir, rename пишут
lower-пути в backend (регистрозависимый том JuiceFS) и в индекс; FETCH_PLACEHOLDERS
переписывает уже верные byIno-записи на mixed-case при каждом браузе; идемпотентный
ENOENT в обеих точках удаления маскирует промахи как «outcome=propagated».

Живое проявление 13.12 на регистрозависимом прод-томе vector: reconcile-удаления
прошли по 122 lowercase-путям в пустоту (фантом, верифицирован mac-сессией 4
проверками — backend цел 100%), гидрации mixed-case файлов падают NoSuchKey-классом
(«path not resolved (index miss)», «backend entry probe failed»), M1-материал
(UPPERCASE-пути) негидрируем через клиент. Это P1 аудита 06.12 (F-07-смежное:
«коллизия ключа ToLower(имя)»; корень шире — значение пути, не только ключ).

Решение владельца 13.12: GO на фикс-цикл (предпосылка M1-сеанса).

## What Changes

- `fsPathOf` сохраняет регистр хвоста пути (сопоставление корня остаётся
  case-insensitive — фильтр не гарантирует регистр; относительная ветка уже
  verbatim); результат строится из `cleaned`, не из `low`.
- Новый помощник `backendPathOf`: канонизация пути «существующей записи» через
  индекс (LookupPath по lower-ключу → byIno verbatim); применяется только в роли
  существующей записи (удаления, old-rename, проба, FETCH-каталог, редактирование)
  и запрещена в роли нового имени (новый файл, new-rename, mkdir) — иначе
  case-only rename схлопывается.
- Исполнение журнала: путь для backend берётся по Ino записи из индекса
  (лечит legacy-записи с lower-путями после приведения).
- ENOENT при удалении остаётся идемпотентным успехом, но получает наблюдаемость:
  маркер `backend=absent` в записи исхода + WARN с inode и путём; H1 — при ENOENT
  листинг родителя: единственный регистровый вариант с совпавшей идентичностью →
  удаление по нему (`backend=deleted-case`), неоднозначность → отказ
  (`backend=ambiguous`).
- One-shot приведение регистра индекса при старте (до журнала/сверки/наблюдателей):
  обход листинга backend сверху вниз по известным индексу каталогам, маркер в
  state-dir; полевые state-dir'ы самолечатся без операционного пере-синка.
- Строгий регистрозависимый тест-двойник backend и негатив-тесты регистра
  (T0-T12); TestFSPathOf переписан с lower-контракта на verbatim-контракт.

### Capabilities

- `domain-cfapi-provider` — ADDED ×4 («Backend Path Case Preservation»,
  «Mount Root Matching Case-Insensitivity», «Deletion ENOENT Observability»,
  «Index Case Repair At Startup»); MODIFIED — нет (существующие требования
  регистр пути не нормативируют; противоречий нет — skip с причиной в design).

### Impact

Код: pkg/cfprovider — provider.go (fsPathOf, backendPathOf), ingest.go (точки
classify/delete/rename/mkdir, :3240-усилитель `prev != task.fsPath`), fetch.go
(проба), placeholders.go (FETCH_PLACEHOLDERS dir-канонизация), journal.go
(исполнение по Ino, маркер ENOENT), cmd/clouddrive.go (one-shot слот в старте),
index.go (без изменений схемы: byIno verbatim, byPath lower); тесты — strict
двойник, негативы регистра, TestFSPathOf. pkg/cfapi — без изменений. Generated
и go.mod не затрагиваются. 445 существующих тестов остаются зелёными (ключевые
lower-контракты — ключи задач/супрессий/журнала — сохраняются).

## Related Requirements

Прямых BRD/SRS-требований на регистр путей в specs/index.md нет — требование
рождено инцидентом 13.12 (фантом-удаления) и P1 аудита 06.12. Домен
cfapi-провайдера учреждён ADR-005 (specs/decisions).

## Non-goals

- Ключи заданий выгрузки, супрессий, stuck, журнала и локальных lookup-карт
  остаются в нижнем регистре (норматив :1031 «Ключ задания выгрузки» не меняется).
- Локальные NTFS-операции остаются case-insensitive.
- F-07 (ключ коалисера по имени → коллизия одноимённых файлов разных каталогов,
  ingest.go:891-895) — отдельный follow-up.
- Коллизия «новый локальный файл против неизвестной индексу записи, отличной
  регистром» — отдельный follow-up.
- Регистр pb.WatchEvent со стороны хаба — вне репо (риск зафиксирован).
- Массовая ремедиация backend (lowercase-«близнецы», если создавались в окно
  бага) — рунбук владельца/mac (аудит листинга meta).
- Backend-вызовы в classify (R2), generated-файлы, go.mod.
- Ветка относительного входа fsPathOf (:746-755) — уже verbatim, не трогается.
