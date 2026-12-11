# Design: cfapi-not-a-cloud-file-known-skip

## Механика гонки (трасса pa-2.5, 11.12 17:48, движок ca05a074)

```
15.955  rm-открытие переводит in-sync плейсхолдер в delete-transition: фильтр
        отцепляет файл от виртуализации → CfGetPlaceholderInfo отвечает
        ERROR_NOT_A_CLOUD_FILE (0x80070178) → classifyNotifyClose definitive-ветка
        «no placeholder record → plain → upload» ×4 + watcher-upload ×4
17.956  воркер: тот же ответ → «uploading as new file» → выгрузка 10 байт
18.218  «uploaded 10 bytes, in sync» → finalizeIngest → markSelfEvent (:1810)
        — ОКНО ЗАРЯЖЕНО до 28.2; remove+recreate плейсхолдера
18.604  PowerShell закрывает rm-дескриптор: callback flags=0x0 + NOTIFY_DELETE;
        busy-ретраи placeholderSyncState (os.Open без FILE_SHARE_DELETE) держат
        файл ~3с → реальное удаление завершается только в 21.605
21.605  0x1-close + NOTIFY_DELETE попадают в окно → deletePlaceholderCore
        подавлен (:1198) → StatusSuccess, журнал не пишется → backend сохранил
        файл; Infof «delete propagated» напечатан ложно (:1047)
```

Зомби уничтожает сходимость: удаление пользователя донеслось бы ядром ветки A
(cfapi-close-completion-deleted), но не дошло — окно, заряженное собственным
эхом повторной выгрузки, съело оба сигнала.

## Решение

### 1. Точка гейта — runIngest (R2)

Все постановщики задач выгрузки сходятся в runIngest, включая журнальный реплей.
Гейт в одной точке покрывает их все. Классификатор classifyNotifyClose не
меняется: решение принимается на том же дескрипторе, из которого шла бы выгрузка
(классификатор смотрит на другой дескриптор — две точки могли бы разойтись), а
роутер не получает нового RPC. Skip-задача, прошедшая коалисер, безвредна:
выгрузки нет.

Skip выходит той же веткой, что и «таймаут + известный файл» в runIngest
(ingest.go:1543-1557): return nil без выгрузки, финализации и окна подавления,
с той же служебной обработкой задачи.

### 2. Класс ошибки

Существующее: cfapi.IsNotAPlaceholder(err) — errors.As на *HRESULTError, код
0x80070178 (pkg/cfapi/identity.go:41-58; тест identity_test.go:86 закрепляет
биты). Ошибка доходит до классификаторов не завёрнутой (*HRESULTError из
hresult(), cfapi.go:75-79; boundedSyncState возвращает сырой err, ingest.go:731-733).

Новое: класс FilterErrorNotAPlaceholder в pkg/cfapi/errorclass.go. Ошибка с этим
кодом перестаёт получать FilterErrorInternal (errorclass_test.go:60 — фиксстура
на *HRESULTError остаётся с кодом, отличным от 0x80070178). Все остальные
потребители класса сохраняют прежнее поведение (сверить grep'ом по FilterError).

### 3. Критерий неизменённости

Носителя «последнего выгруженного size/mtime» в провайдере нет (индекс хранит
только ino→path, index.go:42-45). Эталон — запись backend: после выгрузки
backend содержит размер и mtime локальной записи на момент выгрузки
(uploadedEntry несёт Size/MtimeSec/MtimeNsec из дескриптора, ingest.go:1903-1912).

```go
func sameAsBackendEntry(fi os.FileInfo, be BackendEntry) bool {
    if be.IsDir || fi.IsDir() {
        return false
    }
    mt := fi.ModTime()
    return fi.Size() == be.Size &&
        mt.Unix() == be.MtimeSec &&
        uint32(mt.Nanosecond()) == be.MtimeNsec
}
```

Сравнение строгое, без допуска (допуск мог бы дать ложный skip для правки того
же размера в пределах допуска). Инод backend только логируется против FileID
задачи, условием не является (равенство инод на всех путях фактурой не
подтверждено).

### 4. Псевдокод ветки

```go
// в определённой ветке runIngest, при cfapi.IsNotAPlaceholder(err)
if _, known := p.knownPlaceholder(task.fileID, task.fsPath); known && p.skipKnownUnchanged(f, task.fsPath) {
    return nil // тот же выход, что у ветки «таймаут + известный файл»
}
// далее прежний путь: выгрузка как plain-файл
```

skipKnownUnchanged:
1. `fi, err := F.Stat()` открытого дескриптора; при ошибке — лог
   `-> upload (plain; backend stat failed)`, false.
2. `be, err := backend.Stat(fsPath)` — тем же способом, что в identity-гарте
   executeDeleteOp (journal.go:738-746); при ошибке, включая «не найдено» — тот
   же суффикс, false. Гейт не имеет права превращать неопределённость в
   невыгруженные изменения.
3. лог с обеими сторонами сравнения (ino, path, local_size, local_mtime,
   backend_size, backend_mtime RFC3339Nano, backend_ino);
   sameAsBackendEntry → `-> skip (no upload)`; иначе `-> upload (plain; changed)`.

Индекс при skip не пишется и не чистится: запись остаётся, дубли-задачи
гейтятся, удаление файла пользователем остаётся «известным» (в трассе
knownIdx-ветка сработала при живой записи — подавление ядром индекс не снимает).

### 5. Что не меняется

- Индекс: ни записи, ни удаления при skip.
- Wire: новых провайдеров нет, используются зависимости runIngest.
- journal.go, index.go, placeholders.go, pkg/cfapi/identity.go — без правок.

### 6. Исход удаления (M1)

Исход вычисляется одной переменной (deleteOutcome) и печатается в строке :1047.
Сопоставление фактических выходов deletePlaceholderCore (ingest.go:1182-1220):

| Выход ядра | outcome |
|---|---|
| readOnly / этап-1 (ibackend==nil) / sync root «/» | `not-applicable` |
| selfEventSuppressed → return до propagateDelete | `suppressed` |
| propagateDelete вернула 0 (включая идемпотентный ENOENT) | `propagated` |
| permanentJournalErrno / прочий errno (StatusFromErrno) | отдельная строка с err; outcome-строки нет |

### 7. Остаточные классы

- **R1** — мутация применителя/финализации, затем реальное удаление того же
  пути в пределах окна 10 с: оба сигнала съедены, backend расходится до
  reconcile. Fix 2 отложен (направление: реестр собственных удалений в
  identity-форме, fileID удалённого объекта).
- **R2** — NOT_A_CLOUD_FILE в delete-transition при уже удалённой записи
  (гейт не действует; unknown → прежний путь).

## Альтернативы

- R1 (backend.Stat в классификаторе): отклонён — воркер всё равно нужен
  (queueUpload и реплей идут мимо роутера), плюс RPC в горячем пути роутера и
  вторая точка решения.
- R3 (skip в роутере по известности без сверки): отклонён — запись-призрак
  (rename-over, потерянное удаление) навсегда заблокировала бы выгрузку нового
  plain-файла.
- Skip по известности без сверки содержимого: отклонён по той же причине
  (таблица решений первого вердикта).
- Гейт по job.FileID в классификаторе: отклонён — watcher-задачи не несут
  FileID.
- Stat-gate как единственная защита: отклонён — в трассе файл существовал в
  момент классификации и выгрузки.
- Допуск по mtime, настройка TTL окна, no-op на уровне finalize, обобщение
  гейта на все definitive-отказы, отсроченная верификация подавленных удалений
  (удаляет единственную копию backend при неудачном recreate) — отклонены.

## Риски

1. «Known» в момент гонки — критично; подтверждено трассой (knownIdx сработал
   при живой записи). Тесты G1/G2 строят индекс реальной последовательностью
   (выгрузка → finalize), а не ручным idx.Put.
2. Skip оставляет файл plain до следующего изменения — включая ретрай после
   неудачного createEntry. Прецедент: правило «таймаут + известный файл»
   (cfapi-ingest-sync-guard) тоже завершает задачу без финализации. Данные
   backend в безопасности.
3. Точность mtime backend: если backend не сохранит наносекунды, гейт не
   сработает (без регрессии — fallback прежний). Исход читается по пробе:
   skip есть / расхождение только в наносекундах / строк гейта нет.
4. Ложный skip возможен только при изменении с тем же размером и mtime в
   наносекундах (то же допущение, что у size+modtime-синхронизации).
5. Один backend.Stat на известный файл в воркере; роутер не затронут.

## Тесты

Матрица — tasks.md, разделы 1–6. Все тесты pkg/cfapi и pkg/cfprovider несут
//go:build windows — прогон на Windows plain go test.
