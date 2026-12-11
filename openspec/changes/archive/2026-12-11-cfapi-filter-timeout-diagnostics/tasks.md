# Tasks — cfapi-filter-timeout-diagnostics

Порядок применения: **C → A → B** (первым — даёт наблюдаемость для verify A/B).
Гейты — tagged (cfapionly,nosqlite,nogspt,nogateway,nowebdav, CGO_ENABLED=0).
Поведение не меняется — только логи и классы ошибок.

## 1. Реализация

- [x] 1.1 `pkg/cfapi/errorclass.go` (новый; не consts.go/callbacks.go — классы
      и классификатор выделены в отдельный файл: consts.go — транскрипция
      заголовка, классификатор — не константа заголовка): тип `FilterErrorClass`
      со `String()` и классификаторы `ClassifyFilterError` (ошибка → класс:
      context.DeadlineExceeded/Canceled, io.EOF, errno через `StatusFromErrno`),
      `ClassifyFilterStatus` (NTSTATUS → класс), `ClassifyCancelFlags`
      (CF_CALLBACK_CANCEL_FLAGS → класс). Тест — `pkg/cfapi/errorclass_test.go`.
      **Отклонение от design D1 (факт 16 explorer'а):** семейства таймаутов
      NTSTATUS в cfapi.h НЕТ — сверено по заголовку SDK (NuGet 10.0.26100.7175,
      как в consts.go) и по установленному на машине сборки SDK 10.0.26100.0:
      единственные «таймаутные» константы семейства — cancel-флаги
      `CallbackCancelFlagIOTimeout 0x1` / `CallbackCancelFlagIOAborted 0x2`
      (consts.go:57-60). Классификатор построен на cancel-флагах +
      sentinel'ах контекста (context.Canceled/DeadlineExceeded) + статусных
      классах status.go (StatusCloudFileRequestCanceled, StatusEndOfFile,
      StatusInternalError) и errno-таблице StatusFromErrno. Провайдерский
      сентинел `errStateQueryTimeout` (pkg/cfprovider) классифицируется как
      timeout обёрткой `filterErrorClassOf` на стороне провайдера — pkg/cfapi
      его не видит (классы — SoT в cfapi, зависимость в сторону провайдера).
- [x] 1.2 `pkg/cfprovider/fetch.go`: таймлайн FETCH — получение колбэка
      (существующая строка задания дополнена initiator/conn), старт воркера с
      ожиданием очереди (штамп `FetchDataJob.QueuedAt` в
      `Dispatcher.OnFetchData`, воркер логирует время от постановки в канал до
      взятия), открытие backend с длительностью (`readFetch`), чтение backend
      (порции/длительность, ошибки — с классом), ответ TRANSFER с
      длительностью и байтами, итог — существующая строка
      «FETCH_DATA done ... dur=...» сохранена. `pkg/cfapi/dispatcher.go`:
      `OnCancelFetchData` логирует cancel-флаги с классом
      (`ClassifyCancelFlags`) — единственная точка, где флаги видны (воркеру
      доходит только булев `job.Cancel`).
- [x] 1.3 Идентичность инициатора FETCH (задача 1.3): ProcessInfo в заданиях
      НЕТ (thunk'и не маршаллят CFProcessInfo, `ConnectFlagRequireProcessInfo`
      НЕ подключается — вне скоупа), self-детект по совпадению ConnectionKey:
      снимок ключа СВОЕГО подключения в `Provider.ownConnKey` (Start,
      `p.conn.Key`; запись до запуска пулов — чтение воркерами без гонок),
      `initiatorOf` помечает FETCH-лог `initiator=self|foreign` + `conn=%d`.
- [x] 1.4 Late result таймаувшегося state-query
      (`pkg/cfprovider/ingest.go` `boundedSyncState`): после
      `errStateQueryTimeout` фоновая горутина-сборщик (не в wg, роутер и
      воркеры пула не блокирует) читает буфер канала (cap 1, единственный
      читатель после таймаута) и логирует реальную длительность (от старта
      запроса до позднего результата) и результат; потолок ожидания —
      `stateQueryLateResultWait` 30 c («no late result within»). Тест —
      `TestStateQueryLateResultLogged`.
- [x] 1.5 Единый таймлайн по path/FileID: все новые строки несут path и/или
      FileID (FETCH — fileID+path, classify-решения — fsPath+класс ошибки
      через `filterErrorClassOf`, поздний результат — локальный путь,
      ожидание per-path mutex — ключ пути); дополнительного коррелятора нет.
      Ожидание per-path mutex > 1 c — Warn в `uploadPathLock` с ключом пути
      (`uploadLockWaitWarn`). Тесты таймлайна —
      `pkg/cfprovider/timeline_test.go`.

## 2. Верификация

- [ ] 2.1 Tagged-гейты: build, vet, test целевых пакетов.
- [x] 2.2 Стенд — три пробы, снимающие гипотезы H1–H4 (design.md): (а) PowerShell
      append на дегидратированном плейсхолдере продюсера; (б) Get-Content на
      плейсхолдере консумера после FETCH-гидрации (регрессия 11.12); (в) повторное
      чтение того же файла. Результаты пронумерованы и записаны — питают верификацию
      A (3.2) и B (3.2). Результат (11.12, стенд b3-circle-20261211): диагностика
      живая — таймлайн FETCH в логах (backend open 31-36мс, read 23/23 за 49мс),
      initiator=self conn=… в каждой точке, late-result захвачен живьём («late
      result after 3s (isPlaceholder=false, inSync=false, err=open …)» в трейсе
      pa-2.5), lock-warn не срабатывал (конкуренции не было). Гипотезы: H3-смежное
      свидетельство — state-query таймаут возник под конкуренцией per-path busy-retry
      (attempt 1/2/3 sharing violation) в трейсе гонки A 3.2(б); полная
      адъюдикация H1/H4 требует целевых проб — к верификации A/B не блокировала.

## Definition of Done

- Тесты раздела 1 зелёные на tagged-гейтах.
- Три пробы 2.2 исполнены, гипотезы H1–H4 подтверждены/опровергнуты с логами.
- `openspec validate cfapi-filter-timeout-diagnostics --strict` — без структурных
  ошибок.
