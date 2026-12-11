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
- [ ] 3.2 Стенд: N раз `rm` через 0.5–4с после создания; в логе нет «cannot find;
      skipped», объекта в backend нет в пределах окна retry без рестарта.

## Definition of Done

- Тесты раздела 1 зелёные на tagged-гейтах.
- На стенде `rm` незавершённого не оставляет объект в backend и не даёт
  задания-зомби (3.2).
- `openspec validate cfapi-close-completion-deleted --strict` — без структурных
  ошибок.
