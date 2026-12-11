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

- [x] 8.1 Воспроизвести последовательность гонки pa-2.5 ×20 + негативы
      (новый plain, правка плейсхолдера, Move-Item -Force) + информационный
      Fix-2 прогон. РЕЗУЛЬТАТ (11.12 20:15-20:27, движок dd74ad51, стенд
      racefix-probe-20261211, свежий root+state-dir против stage, walk 5711
      файлов 5.6с): **ФИКС ВАЛИДИРОВАН, ЦЕЛЕВАЯ ГОНКА НЕ ВОСПРОИЗВЕЛАСЬ.** Все
      ~37 rm двух прогонов вне 10с-окна донеслись (outcome=propagated + backend
      Unlink успех): pa-1/2/3 чистого потока + оба параллельных каденса; ни
      одной зомби-выгрузки после rm (ни «uploading as new file», ни
      «uploaded … in sync» в пост-rm фазе ни у одного файла). Инцидент
      харнесса: первый прогон (20:13, serve упал на потерянном слове
      «clouddrive» — команда починена) был остановлен TaskStop'ом, но его
      bash-цикл ПЕРЕЖИЛ остановку и доработал параллельно (waitsub увидел
      живые выгрузки второго serve) — «воскрешения»/«вторые удаления» в
      логах = printf/rm второго цикла на тех же файлах; фазово-слепые грепы
      скрипта дали ложные FAIL-колонки, финальный анализ — по временны́м
      окнам. pa-8 (единственное подавление): rm второго цикла на upload+9с
      (waitsub совпал со stale-строкой первого цикла) → внутрь 10с-окна за
      0.9с до истечения → outcome=suppressed — класс R1 (остаток Fix 2),
      искусственно вызван интерференцией двух циклов, M1 отработал правдиво;
      backend сохранил pa-8 (ожидаемо для R1, reconcile дорезолвит). pa-3/pa-20:
      задачи воркера после удаления → open-fail («cannot find») → шум в логе,
      backend чист (документированный остаток). Негативы: neg-new.txt 23Б в
      backend (правка донеслась), neg-mv.txt 14Б (Move-Item -Force ✓), смоук ✓.
- [x] 8.2 Найти в логе строки гейта по суффиксам: гейт-строки в живом прогоне
      не стреляли (0) — в наблюдавшихся интерливингах задачи при rm гибли в
      open-fail либо classify уходил в timeout→known-skip (волновой B-фикс);
      гейт — вторая линия обороны, покрыт юнит-матрицей G1-G11/J1.
- [x] 8.3 Исход: **есть сходимость удалений** (фикс работает — зомби-механика
      не воспроизводится, донесение 100% вне окна); ветки «расхождение в нс» и
      «known не выполняется» не потребовались (гейт в живом прогоне не
      оценивался — нс-точность backend проверится при первом живом срабатывании
      гейта; юнит-тесты G1/G2 закрепляют сравнение на выровненных по 100нс
      NTFS значениях).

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
