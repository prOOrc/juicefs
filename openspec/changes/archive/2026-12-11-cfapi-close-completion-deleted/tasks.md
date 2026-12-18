# Tasks — cfapi-close-completion-deleted

Порядок применения: **C → A → B** (A и B правят один файл `ingest.go` — одному
кодеру последовательно). Гейты Go — tagged (cfapionly,nosqlite,nogspt,nogateway,
nowebdav, CGO_ENABLED=0; полный build без тегов падает пре-существенно — cgofuse).
Фактура для добора explorer'ом — design.md (8 пунктов) до задач раздела 2.

## 1. Тесты (pkg/cfprovider/ingest_test.go, journal_test.go)

- [x] 1.1 Матрица роутинга: Deleted × {запись известна, неизвестна} × {файл
      отсутствует, существует, stat-error}.
- [x] 1.2 Выгрузка в полёте: активная → cancel + OpDelete, без SetInSync и recreate;
      pending OpUpload → заменён; REMOVED до и после колбэка → OpUpload не остаётся.
- [x] 1.3 Паритет: Deleted под супрессией self-event, в read-only, offline — зеркало
      ingest_test.go:1513-1619 и :991.
- [x] 1.4 Watcher-job с `Flags=0` не входит в ветку (:906, :1383 проходят без правок).
- [x] 1.5 Windows-only probe: что возвращает `os.Stat` для delete-pending файла.

## 2. Реализация (pkg/cfprovider/ingest.go)

- [x] 2.1 Выделить «ядро удаления» из `notifyDeletePath` чистым переносом;
      :1513-1619 без изменений.
- [x] 2.2 Ветка в `ingestRouter` по design D2 (до classifyNotifyClose).
- [x] 2.3 Cancel активной выгрузки и гарантии журнала (design D3).
- [x] 2.4 Лог: одна строка на обработку (path, FileID, источник известности,
      результат Stat, решение); Warn для «флаг есть, файл жив».
- [x] 2.5 Поправить устаревший комментарий ingest.go:1374-1377 (обещает
      NOTIFY_FILE_DELETED).

## 3. Верификация

- [x] 3.1 Tagged-гейты: build, vet, test целевых пакетов.
- [x] 3.2 Стенд: N раз `rm` через 0.5–4с после создания; в логе нет «cannot find;
      skipped», объекта в backend нет в пределах окна retry без рестарта.
      Результат (11.12 17:48, стенд b3-circle-20261211, движок ca05a074, два serve
      против stage): **ЧАСТИЧНО — канонический кейс закрыт, найдена новая гонка**.
      (а) rm в debounce-окне plain-файлов (0.5/1/1.5с): backend ЧИСТ ✓, но зомби
      «cannot find» от 0x0-close watcher-пути остались — задокументированный design'ом
      остаток («для plain-файлов окно создал+удалил до debounce по-прежнему теряется
      молча»); (б) rm ПОСЛЕ завершения выгрузки in-sync плейсхолдера (2.5/4с): ветка
      сработала (flags=0x1 → handleCloseCompletionDeleted → «delete propagated
      ino=…»), НО удаление ПОДАВЛЕНО self-event окном («applier mutation window»,
      deletePlaceholderCore), заряженным зомби-заданием от предшествующего 0x0-close
      (rm-открытие приходит с flags=0x0 на ~5.6с РАНЬШЕ 0x1-close; зомби
      пере-выгрузил файл и создал recreate-окно; настоящий 0x1-close и NOTIFY_DELETE
      прибыли в окно и были съедены) — backend сохранил оба файла; (в) rm в середине
      АКТИВНОЙ выгрузки (40МБ pa-big): активная выгрузка снята, backend чист ✓ —
      канонический кейс дефекта №1 закрыт. ФИКС-НАПРАВЛЕНИЕ follow-up (вердикт
      архитектора): 0x1-close — авторитетный сигнал удаления фильтра, ядро удаления
      в ветке не должно подавляться self-event окном; альтернативно — не ставить
      задание выгрузки по 0x0-close исчезнувшего файла (stat-gate для gone).

## Definition of Done

- Тесты раздела 1 зелёные на tagged-гейтах.
- На стенде `rm` незавершённого не оставляет объект в backend и не даёт
  задания-зомби (3.2).
- `openspec validate cfapi-close-completion-deleted --strict` — без структурных
  ошибок.
