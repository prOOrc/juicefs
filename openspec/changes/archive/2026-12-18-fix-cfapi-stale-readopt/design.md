# Design

Related Requirements: domain-cfapi-provider (walk-классификация D6.5, инвариант
«Локальные файлы не перезаписываются», персеквест-классификация выгрузки),
fix-cfapi-followups A1 (identity-first), removeGhost (D15) — паттерн безопасного
удаления с подавлением собственного события.

## Контекст

Реставрация тома выполнялась через prod s3-gateway в обход клиентских движков — все
переписанные пути получили новые серверные иноды. Локальный стенд нёс записи старой
эры: плоские каталоги (Mkdir без placeholder-регистрации) и дефидрированные
плейсхолдеры со старыми инодами. Свежий state-dir (индекс пуст) + walk:

- путь есть на диске, нет в индексе → STANDARD-запрос идентичности → identityPlain
  (плоский каталог) / identityForeign (наш формат, инод ≠ hub) → conflict-skip →
  поддерево не обходится никогда (самохила нет);
- параллельно реплей журнала (pending-опы старой эры) на тех же путях →
  boundedSyncState таймаут (запись занята/висит) → unknown → «uploading as new file».

## Решение

### 1. classifyOccupied — stale-readopt

Точка: ветка `kind != identityOwn`. Замена `classifyIdentity` на `StandardInfoOf` +
`classifyIdentityInfo` — нужны носители, которые старый вызов отбрасывал: сам формат
identity (`len(FileIdentityBytes()) == 8`) и локальный инод. Второго STANDARD-запроса
нет — тот же единственный ответ.

- **Каталог** (`e.IsDir`), kind ∈ {identityPlain, identityForeign при нашем
  8-байтном формате} → усыновление без мутации диска: `idx.Put(e.Inode, rel)`,
  `skipped++/adopted++`, спуск (`res.subdirs`). Обоснование: каталог не несёт
  контента; дети классифицируются поштучно — пользовательские файлы внутри остаются
  под защитой conflict-skip; на будущих обходах известный-инод путь идёт по быстрому
  known-index (без STANDARD-запроса). Merge-семантика безопасна для reconciliation:
  удаления бэкенда — только для индексных записей без дискового файла, а все
  созданные/усыновлённые дети диск имеют.
- **Файл**, kind == identityForeign при нашем 8-байтном формате, `localIno != e.Inode`,
  атрибут-положительный (`StateOf` → isPlaceholder — дефидрирован, локального
  контента нет) → recreate: `markSelfEvent(lower(rel))` → `remover.Remove` (отказ кроме
  NotNotExist → откат в conflict, создание поверх не выполняется) → `createEntry` +
  `applyCreateResult` (индекс/журнал/счётчики как в to-create). Только при
  `allowCreate` (EEXIST-переклассификация recreate не повторяет — без зацикливания).
- Полные (гидратированные) файлы, истинно чужие записи, unknown — прежний
  conflict-skip. Инвариант «локальный файл пользователя не перезаписывается и не
  удаляется» сохранён: recreate допустим только при НАШЕМ 8-байтном формате и
  атрибут-положительной записи (виртуализационные атрибуты на пользовательском файле
  не встречаются — U20-класс у нас трактуется по STANDARD-ответу).

### 2. runIngest — запрет выгрузки дефидрированного источника

Точка: ветка `errStateQueryTimeout` неизвестной записи (фолбэк
`isPlaceholder, inSync, modified = false,false,0` → выгрузка). Перед фолбэком:
`p.store.StateOf(task.local)` — дешёвый os.Stat (STDRA-запрос без фильтрового
state-query, который уже висел — U19; повторного зависания нет). isPlaceholder == true
→ задание снимается (`return nil`) с Warn-маркером `[stale_readopt]`. Фолбэк остаётся
для атрибут-отрицательных источников (реальный файл — легитимный new-file upload).
Восстановление пути — ответственность walk-reatopt (п.1).

## Тест-план

1. Юнит (подменный store, без cldapi): таблица classifyOccupied — adopt plain-dir,
   adopt foreign-dir, recreate stale-dehydrated file, attr-negative conflict,
   plain-file conflict, unknown conflict, EEXIST без зацикливания; walk-тест
   merge-семантики (уссыновлённый каталог обходится, hub-дети создаются, соседние
   ветки достраиваются).
2. Юнит runIngest: таймаут + атрибут-положительный источник → задание снято, backend
   не тронут; атрибут-отрицательный → прежний фолбэк (контент в backend).
3. Живой стенд: деплой → walk → 18 файлов материализуются, Err22-открытия уходят;
   матрица гидрации T1/T2/T3/T4 (см. tasks).
