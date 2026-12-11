# Tasks — cfapi-not-a-cloud-file-known-skip

Предусловие: в дереве есть код change'а cfapi-ingest-sync-guard
(boundedSyncState ingest.go:715-757, известность knownPlaceholder :1069-1076,
ветка «таймаут + известный файл» runIngest :1543-1557). Гейты Go — на Windows
plain `go test` (все файлы pkg/cfapi и pkg/cfprovider несут //go:build windows);
для всего пакета — `make test.pkg` (Makefile:145-146).

## 1. Класс ошибки (pkg/cfapi/errorclass.go)

- [x] 1.1 Класс FilterErrorNotAPlaceholder: ClassifyFilterError распознаёт
      *HRESULTError с кодом 0x80070178 через cfapi.IsNotAPlaceholder — отдельный
      класс вместо FilterErrorInternal.
- [x] 1.2 grep -n "FilterError" по pkg/ — все потребители класса с новым
      значением ведут себя как раньше, кроме diagnostics-логов.
- [x] 1.3 pkg/cfapi/errorclass_test.go:60: фикстура на *HRESULTError остаётся с
      кодом, отличным от 0x80070178; новые E1 (тот код → новый класс) и E2
      (тот же код через %w-обёртку → новый класс).

## 2. Гейт в runIngest (pkg/cfprovider/ingest.go)

- [x] 2.1 Хелпер sameAsBackendEntry (design п. 3 — строго: size, секунды,
      наносекунды, !IsDir с обеих сторон).
- [x] 2.2 Функция гейта: F.Stat() открытого дескриптора, backend.Stat пути
      (способ journal.go:738-746), лог с обеими сторонами и тремя суффиксами
      (`-> skip (no upload)` / `-> upload (plain; changed)` /
      `-> upload (plain; backend stat failed)`), поля ino, path, local_size,
      local_mtime, backend_size, backend_mtime, backend_ino.
- [x] 2.3 Вызов в определённой ветке runIngest (:1558-1564) при
      IsNotAPlaceholder и known от knownPlaceholder; skip = return nil, как
      ветка «таймаут + известный файл» (:1543-1557).
- [x] 2.4 При skip: нет чтения/выгрузки содержимого, нет записи в индекс, нет
      createEntry/финализации, нет markSelfEvent.

## 3. Тесты гейта (pkg/cfprovider/ingest_test.go)

- [x] 3.1 G1/G2: skip при known по пути и по иноде; индекс строится РЕАЛЬНОЙ
        последовательностью (выгрузка → finalize → idx.Put), не ручным
        idx.Put; счётчик выгрузок 0, плейсхолдер не создан, маркер
        `-> skip (no upload)` в логе.
- [x] 3.2 G3 (размер) / G4 (секунды mtime) / G5 (наносекунды) / G11
      (backend-каталог): plain-выгрузка, маркера skip нет.
- [x] 3.3 G6 (backend.Stat «не найдено») / G7 (транспортная ошибка) / G8
      (F.Stat ошибка): plain-выгрузка, ошибка в строке гейта.
- [x] 3.4 G9: unknown — plain-выгрузка, backend.Stat не вызывался.
- [x] 3.5 G10: прочий HRESULT + known — вердикт как до change'а.

## 4. Роутер (без правок кода)

- [x] 4.1 R1: classifyNotifyClose при NOT_A_CLOUD_FILE + known ставит задачу
      как раньше; backend.Stat классификатором не вызывался.

## 5. Журнальный реплей (без правок journal.go)

- [x] 5.1 J1: executeUploadOp (journal.go:682-690) доходит до гейта — skip,
      операция завершена, повторно не ставится.

## 6. Исход удаления (M1, pkg/cfprovider/ingest.go)

- [x] 6.1 Сопоставить каждый выход deletePlaceholderCore (:1182-1220) исходу по
      design п. 6 (not-applicable / suppressed / propagated / ошибка отдельной
      строкой).
- [x] 6.2 Строка :1047 печатает фактический исход (outcome=…), лживое
      «delete propagated» при подавлении исчезает.
- [x] 6.3 Тесты M1–M4 по четырём исходам (перехват лога — по паттерну пакета).

## 7. Проверки

- [x] 7.1 go build ./...
- [x] 7.2 go vet ./...
- [x] 7.3 go test -count=1 ./pkg/cfapi/... ./pkg/cfprovider/...
- [x] 7.4 make test.pkg
- [x] 7.5 Существующие тесты изменены только в pkg/cfapi/errorclass_test.go
      (фикстура :60) — TestClassifyQueryErrorAsPlain, TestIngestSelfEventSuppression,
      таймаут-тесты, identity_test — без правок.

## 8. Проба (основная сессия, Windows-стенд)

- [ ] 8.1 Воспроизвести последовательность гонки pa-2.5 ×20 + негативы
      (новый plain, правка плейсхолдера, Move-Item -Force) + информационный
      Fix-2 прогон.
- [ ] 8.2 Найти в логе строки гейта по суффиксам.
- [ ] 8.3 Исход: есть skip (фикс работает) / расхождение только в
      наносекундах (backend не хранит нс — решение отдельно) / строк гейта нет
      (known не выполняется — вернуться к риску 1).

## Definition of Done

- go build ./..., go vet ./..., go test -count=1 ./pkg/cfapi/...
  ./pkg/cfprovider/..., make test.pkg — зелёные на Windows.
- Индекс и его формат не изменены (indexRecord без новых полей).
- Генерируемые файлы, go.mod, pkg/di не изменены.
- openspec validate cfapi-not-a-cloud-file-known-skip --strict — без
  структурных ошибок.

## Известные замечания validate

- 2 WARNING >500-симв (оба ADDED-требования несут трёхусловную семантику
  гейта/контракт исходов длиннее 500). Класс пре-существующих варнингов SoT —
  эскалация владельцу при архивации (не чинить в этом change'е).
