# Tasks — cfapi-delete-dir-defer

Решения владельца 11.12 ночь: ACK — «успех + отложенное донесение» (да);
чужие записи — оставлять (воскрешение допустимо). Базовая линия P-DIR — до
apply (основная сессия). Гейты — tagged; сьюты cfapi + cfprovider.

## 1. Реализация

- [ ] 1.1 pkg/cfapi/status.go (:64-83): константа StatusDirectoryNotEmpty
      (0xC0000101) + маппинг ENOTEMPTY; табличный тест.
- [ ] 1.2 ingest.go propagateDelete (:1187-1209): ветка ENOTEMPTY —
      journalAdd(OpDelete{Path, Ino, IsDir:true}) ДО ACK, idx не снимается;
      новый исход deleteDeferred в deletePlaceholderCore (:1321-1327, маппинг
      M1 не трогается); notifyDeletePath ACK STATUS_SUCCESS; маркер
      delete_dir_deferred (path, known_children).
- [ ] 1.3 journal.go: проверка идентичности (Ino) перед исполнением и перед
      декомпозицией отложенного каталога; терминальность при отсутствии
      известных детей — Warn delete_dir_foreign_left не позднее 5 попыток
      (гвард foreign entries :797-798 сохраняется).
- [ ] 1.4 Сверить идемпотентность дубликатов OpDelete (guard B / skip-гейт /
      live-путь): HasPending + дедуп + ENOENT-успех.

## 2. Тесты

- [ ] 2.1 StatusFromErrno(ENOTEMPTY) → 0xC0000101.
- [ ] 2.2 Фейковый Rmdir с ENOTEMPTY: запись в журнале до ACK, индекс
      сохранён, ACK STATUS_SUCCESS, маркер deferred.
- [ ] 2.3 Успех Rmdir и чужая ошибка — поведение без изменений (ACK по
      прежним правилам).
- [ ] 2.4 Известные дети декомпозируются (дети в голову, родитель в хвост).
- [ ] 2.5 Нет известных детей: терминально за 5 попыток, чужие записи целы.
- [ ] 2.6 Переиспользованный путь: операция снята, записи не удалялись.
- [ ] 2.7 Дубликат OpDelete (guard B после live-ветки): одна запись/одно
      исполнение.

## 3. Верификация

- [ ] 3.1 Tagged-гейты: build, vet, сьюты cfapi + cfprovider.
- [ ] 3.2 Стенд P-DIR (после apply, основная сессия): каталог 30 плейсхолдеров
      + подкаталог; rm -rf / Remove-Item -Recurse / Explorer (корзина,
      Shift+Delete) — код возврата 0, диалога нет, локально каталога нет,
      маркер deferred, backend-префикс пуст за интервал бэкоффа, журнал пуст,
      reconcile не воскрешает.
- [ ] 3.3 Стенд P-DIR-F: чужой файл в backend-каталоге, rm -rf — локально
      удалён, чужой файл цел, терминальный Warn без цикла.

## Definition of Done

- Тесты 2.1-2.7 зелёные на tagged-гейтах.
- На стенде P-DIR/P-DIR-F без ошибок пользователю; донесение по бэкоффу.
- `openspec validate cfapi-delete-dir-defer --strict` — без структурных ошибок.

## Известные замечания validate

- WARNING >500-симв — пре-существующий класс SoT (эскалация при архивации).
