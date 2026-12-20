# Tasks: fix-cfapi-backoff-after-interrupted-hydration

Обозначения: `[НОВЫЙ]` — тип, функция или тест, которых в репозитории нет.
Строки — по дереву `3f9a122b`. Новый `.go`-файл не создаётся: тесты полос
добавляются в существующий `pkg/cfprovider/fetch_lanes_antihang_test.go`
(рядом с тестами backoff; AGENTS.md «extend an existing test rather than
scattering new cases»), тест диспетчера — в существующий
`pkg/cfapi/dispatcher_cancel_test.go` (`// mutate_test_job_number: 60`), поэтому
новый номер `mutate_test_job_number` не требуется. Комментарии — на русском,
как вокруг; фигурные скобки всегда.

Коммиты: код и тесты — ОДИН коммит (группы 1-3), откатывается revert'ом;
артефакты change и правка docs — отдельные. Владение файлами (для
параллельных исполнителей): `pkg/cfapi/dispatcher.go` — задачи 1.1-1.3;
`pkg/cfprovider/fetch_lanes.go` — задачи 1.4-1.6б; `pkg/cfprovider/fetch.go` —
задача 1.7; `pkg/cfprovider/fetch_lanes_antihang_test.go` — задачи 2.1-2.12;
`pkg/cfapi/dispatcher_cancel_test.go` — задача 2.13; `pkg/cfprovider/fetch_lanes_test.go` —
по ревью, помощник `(*fakeLaneClock).set` (задача 2.16). Файлы `fetch_run.go`,
`fetch_diagnostics.go`, `avstall.go`, `fetch_wholefile*.go`,
`fetch_aggregator.go`, `hydration.go`, `provider.go`, `pkg/cfapi/callbacks.go`,
`errorclass.go`, `consts.go`, `cmd/` не правятся.

Порядок для «красного-до»: задачи 1.1-1.5, 1.7 и 1.6а (скелет, сигнатура и
коммутация) → группа 2 (тесты; прогон DET — красные по списку задачи 2.14) →
задача 1.6б (ветка нейтрализации) → DET зелёный.

Команды проверки (общие):

```text
BUILD : CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .
VET   : go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...
TEST  : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/
DET   : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'FetchLanes|ConsumerGone|FetchBackoff|FetchOutcome|FetchBroken|DispatcherCancel|ContainFetchCancel|DispatcherFetchCancelObserver|FetchRejectedTerminal|FetchSuccessTerminalNoBackoff|NeutralOutcomeKeepsExistingPause' -count=1 ./pkg/cfapi/ ./pkg/cfprovider/
RACE  : go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -race -gcflags=all=-d=checkptr=0 -run 'ConsumerGone|TimeoutCancelDoesNotMark|FetchLanesBackoff|FetchBackoffRecordTexts|DispatcherCancel|ContainFetchCancel|FetchRejectedTerminal|FetchLanesStartStop100|DispatcherFetchCancelObserver|RejectedSeriesWithoutMark|NeutralOutcomeKeepsExistingPause' -count=3 ./pkg/cfapi/ ./pkg/cfprovider/
GOFMT : gofmt -l pkg/cfapi/dispatcher.go pkg/cfapi/dispatcher_cancel_test.go pkg/cfprovider/fetch.go pkg/cfprovider/fetch_lanes.go pkg/cfprovider/fetch_lanes_antihang_test.go pkg/cfprovider/fetch_lanes_test.go
LINT  : golangci-lint run --build-tags cfapionly,nosqlite,nogspt,nogateway,nowebdav --new-from-rev=<база change> ./pkg/cfapi/... ./pkg/cfprovider/...
```

## Group 1. Код (design.md «Эскизы кода», решения D1-D10)

- [x] 1.1 `pkg/cfapi/dispatcher.go` — в `Dispatcher` (:131-154) поле
      `onFetchCancel func(hit *FetchDataJob, cancel *CancelFetchDataJob)`
      `[НОВЫЙ]` с комментарием (наблюдатель отмены, отнесённой к заданию —
      адресованной либо найденной по вложенности диапазона отмены; только
      уведомление, политики и I/O нет; nil — наблюдателя нет; чтение и запись
      под `d.mu`); метод `SetOnFetchCancel(fn)` `[НОВЫЙ]` — присваивание под
      `d.mu`, nil снимает наблюдателя. Проверка: BUILD, VET.
      Результат: коммит 09a8d8c1 — поле `onFetchCancel` и
      `SetOnFetchCancel` (чтение и запись под `d.mu`, nil снимает
      наблюдателя); BUILD, VET зелёные; ревью: снапшот наблюдателя под
      замком корректен и при конкурентном `SetOnFetchCancel(nil)`.
- [x] 1.2 `pkg/cfapi/dispatcher.go` — `OnFetchData` (:255-277): строку
      `job.QueuedAt = time.Now()` (:261) перенести внутрь первой критической
      секции — после `d.addActiveLocked(job)`, до `d.mu.Unlock()`; комментарий
      к строке дополнить (design.md D9: задание уже видно адресации отмены,
      возраст читается наблюдателем под тем же замком). Остальное тело без
      изменений. Проверка: BUILD, VET, TEST (`TestDispatcherQueueNoWorkers`,
      `TestDispatcherCancelBeforeFetch` — без правок).
      Результат: 09a8d8c1 — `job.QueuedAt` присваивается в первой
      критической секции после `addActiveLocked`; окна «в реестре, но
      QueuedAt нулевой» нет (ревью, п. 3); `TestDispatcherQueueNoWorkers`,
      `TestDispatcherCancelBeforeFetch` без правок зелёные.
- [x] 1.3 `pkg/cfapi/dispatcher.go` — чистая функция
      `containFetchCancel(candidates []*FetchDataJob, job *CancelFetchDataJob) *FetchDataJob`
      `[НОВЫЙ]` рядом с `matchCancelFetchData` (:288-326): первое в порядке
      регистрации активное задание, чей обязательный диапазон содержит
      диапазон отмены; `Length <= 0` или отрицательный `FileOffset` — nil
      (design.md D6). `OnCancelFetchData` (:339-357): в критической секции
      после `matchCancelFetchData` — `owner := hit`; при `owner == nil &&
      match == cancelMatchStale` — `owner = containFetchCancel(candidates,
      job)`; прочитать `observe := d.onFetchCancel`; после `d.mu.Unlock()`,
      записи `CANCEL_FETCH_DATA` (текст без изменений) и до `return nil` —
      `if owner != nil && observe != nil { observe(owner, job) }`. Флаг
      `Cancel` ставится по-прежнему только при `hit != nil`. Комментарий
      блока: вызов вне `d.mu`, порядок `l.mu` → `d.mu` уже есть через
      `fetchLanesOnDrop`, обратное вложение запрещено (design.md D2, D6, I8,
      I9). Проверка: BUILD, VET, TEST (`TestDispatcherCancelLogFields`,
      `TestDispatcherCancelWideRangeIsNotAddress` — без правок).
      Результат: 09a8d8c1 — `containFetchCancel`, атрибуция владельца
      (только при `match=stale`), вызов наблюдателя вне `d.mu` после
      записи `CANCEL_FETCH_DATA`; мутации (вложенность при любом match,
      флаг по вложенности, наблюдатель не вызывается, наблюдателю
      передаётся `hit`) убиты `TestDispatcherFetchCancelObserver` и
      `TestContainFetchCancel`; `TestDispatcherCancelLogFields`,
      `TestDispatcherCancelWideRangeIsNotAddress` без правок.
- [x] 1.4 `pkg/cfprovider/fetch_lanes.go` — после блока констант backoff
      (:102-108): константы `fetchFilterIOTimeout`, `fetchConsumerGoneMaxAge`,
      `fetchConsumerGoneTTL` `[НОВЫЙ]` с комментарием блока (design.md D3,
      D4); чистый предикат `consumerGoneCancel(age time.Duration, flags uint32) bool`
      `[НОВЫЙ]`; чистые тексты `fetchBackoffMarkText(fileID uint64, age time.Duration, flags uint32) string`
      и `fetchBackoffNeutralizedText(fileID uint64, since time.Duration) string`
      `[НОВЫЙ]` — дословные тексты design.md «Integration Points». Проверка:
      BUILD, VET, DET (`TestConsumerGoneCancel`, `TestFetchBackoffRecordTexts`
      после 2.1).
      Результат: 09a8d8c1 — `fetchFilterIOTimeout`,
      `fetchConsumerGoneMaxAge` (45 с), `fetchConsumerGoneTTL` (2 мин),
      `consumerGoneCancel`, `fetchBackoffMarkText`,
      `fetchBackoffNeutralizedText`; `TestConsumerGoneCancel`,
      `TestFetchBackoffRecordTexts` зелёные (мутации возраст / флаг /
      граница / константы / тексты — убиты).
- [x] 1.5 `pkg/cfprovider/fetch_lanes.go` — в `fetchLanes` (:312-336) поле
      `consumerGone map[uint64]time.Time` `[НОВЫЙ]` рядом с `backoff` (под
      `l.mu`); инициализация в `newFetchLanes` (:353-361); методы
      `noteConsumerGone(fileID uint64, age time.Duration, flags uint32)` `[НОВЫЙ]`
      (запись отметки под `l.mu`, Debug-запись вне секции) и
      `consumerGoneLocked(now time.Time, fileID uint64, queuedAt time.Time) bool`
      `[НОВЫЙ]` (живая отметка + `queuedAt` не позже неё; нулевой `queuedAt` —
      false). Проверка: BUILD, VET, DET (`TestFetchLanesConsumerGoneObserver`
      после 2.2).
      Результат: 09a8d8c1 — поле `consumerGone`, инициализация в
      `newFetchLanes`, `noteConsumerGone` (обновление момента отметки),
      `consumerGoneLocked`.
- [x] 1.6а `pkg/cfprovider/fetch_lanes.go` — `noteOutcome` (:684-738): только
      сигнатура `noteOutcome(fileID uint64, out fetchOutcome, queuedAt ...time.Time)`
      (неиспользуемый параметр допустим; существующие вызовы тестов без
      третьего аргумента не меняются); тело без изменений. Часть скелета для
      «красного-до»: без неё не компилируется вызов из задачи 1.7. Проверка:
      BUILD, VET.
      Результат: 09a8d8c1 — сигнатура `noteOutcome(fileID, out, queuedAt
      ...time.Time)`; прежние вызовы тестов — двумя аргументами.
- [x] 1.6б Тот же файл — разбор аргумента `queuedAt` в переменную `queued`
      и ветка нейтрализации: в ветке
      `fetchOutcomeAbandoned, fetchOutcomeRejected` первым условием — при
      `out == fetchOutcomeRejected && l.consumerGoneLocked(now, fileID, queued)`
      исход нейтрален: запись `backoff` не трогается, `break`; после
      разблокировки — Debug-запись `fetchBackoffNeutralizedText`; в TTL-цикл
      добавить чистку `consumerGone` по `fetchConsumerGoneTTL`. Формула серии,
      ветка Abandoned, ветка OK, TTL backoff, `signal` — без изменений.
      Комментарий функции и комментарий блока констант backoff (:92-101)
      дополнить исключением. Проверка: BUILD, VET, DET, TEST.
      Результат: 09a8d8c1 — ветка нейтрализации Rejected (запись `backoff`
      не трогается), TTL-чистка отметок; мутации отключения ветки, границ
      `QueuedAt`, нулевого `QueuedAt`, TTL — убиты тестами 2.4–2.10, 2.15.
- [x] 1.7 `pkg/cfprovider/fetch.go` — новый метод
      `fetchLanesOnCancel(lanes *fetchLanes) func(*cfapi.FetchDataJob, *cfapi.CancelFetchDataJob)`
      `[НОВЫЙ]` рядом с `fetchLanesOnDrop` (:221-237): no-op при
      `p.fetchLanesPtr.Load() != lanes`, при `FileID == 0` и нулевом
      `QueuedAt`; `age := time.Since(hit.QueuedAt)`; предикат
      `consumerGoneCancel(age, cancel.Flags)`; `lanes.noteConsumerGone(...)`.
      В `startFetchPool` после `lanes.onDrop = p.fetchLanesOnDrop(d)` (:152) —
      `d.SetOnFetchCancel(p.fetchLanesOnCancel(lanes))` (только ветка полос).
      В `noteFetchOutcome` (:451-458) передать `job.QueuedAt` третьим
      аргументом `noteOutcome`. Проверка: BUILD, VET, DET
      (`TestFetchLanesConsumerGoneRegisteredAtStart` после 2.12), RACE.
      Результат: 09a8d8c1 — `fetchLanesOnCancel` (no-op для снятого
      планировщика, `FileID == 0`, нулевого `QueuedAt`), регистрация
      `d.SetOnFetchCancel` в `startFetchPool` только в ветке полос,
      `noteFetchOutcome` передаёт `job.QueuedAt`;
      `TestFetchLanesConsumerGoneRegisteredAtStart` зелёный (мутации
      регистрации, no-op, передачи `QueuedAt` — убиты).

## Group 2. Тесты (детали — design.md «Testing»)

Хелперы существующие: `newTestLanes`, `acquireAsync`, `acquireSync`,
`assertBlockedAcquire` (fetch_lanes_test.go:61-119), `fetchJob`
(fetch_test.go:124-133), `cfapiRequestKeyOf` (fetch_lanes_antihang_test.go:116-118),
`newFetchTestProvider`, `waitFor` (fetch_test.go:137-164),
`avRejectStore` (avstall_test.go:396-412), `stalledFetchBackend`
(fetch_test.go:1211-1222), `logCapture` (provider_test.go:38-70; уровень
Debug, восстановление `logger.Hooks`/`logger.Level` в `t.Cleanup` — как в
avstall_test.go:438-445). fileID/ino новых тестов — 91 (серия и отметка на
фейковых часах), 92, 93 и 94 (три файла `TestFetchLanesConsumerGoneRegisteredAtStart`),
95 (наблюдатель), 96 и 97 (сквозной путь), 98 (тест 2.3 — назначен при
реализации), 99 (по ревью: задачи 2.15, 2.17) — вне занятых в файлах значений.

- [x] 2.1 `pkg/cfprovider/fetch_lanes_antihang_test.go`:
      `TestConsumerGoneCancel` — таблица предиката `consumerGoneCancel`
      (истина: 3,4 с/`0x0`, 10 с/`0x2`, `fetchConsumerGoneMaxAge`−1 нс/`0x0`;
      ложь: `fetchConsumerGoneMaxAge`/`0x0`, 60 с/`0x0`, 60 с/`0x1`,
      3 с/`0x1`, 3 с/`0x1|0x2`, −1 с/`0x0`) и литералы констант
      (`fetchConsumerGoneMaxAge == 45*time.Second`,
      `fetchConsumerGoneTTL == 2*time.Minute`);
      `TestFetchBackoffRecordTexts` — золотые строки двух записей
      (`…mark set (cancel age=3375ms flags=0x0)`; `…neutralized (consumer gone
      mark set 8.05s ago)`). Проверка: DET.
      Результат: 09a8d8c1 — `TestConsumerGoneCancel`,
      `TestFetchBackoffRecordTexts` (таблица предиката, литералы констант,
      золотые строки записей); DET зелёный.
- [x] 2.2 Тот же файл: `TestFetchLanesConsumerGoneObserver` — подтесты (а)-(е)
      по design.md «Testing»: молодая отмена `0x0` и `0x2` ставит отметку и
      пишет одну Debug-запись; 60 с с `0x0`/`0x1`, 3 с с `0x1`, `FileID == 0`,
      нулевой `QueuedAt`, снятый планировщик (`p.fetchLanesPtr.Store(nil)`) —
      отметки и записи нет. Проверка: DET, RACE.
      Результат: 09a8d8c1 — `TestFetchLanesConsumerGoneObserver`, подтесты
      (а)–(е); DET зелёный.
- [x] 2.3 Тот же файл: `TestFetchLanesTimeoutCancelDoesNotMark` — через
      наблюдатель отмена 60 с с флагами `0x0` и `0x1` отметки не ставит; затем
      пять `noteOutcome(fileID, fetchOutcomeRejected, queuedAt)` →
      `attempts == 5`, паузы 2/4/8/60/120 с (сценарий 17.12 без изменений).
      Проверка: DET, RACE.
      Результат: 09a8d8c1 — `TestFetchLanesTimeoutCancelDoesNotMark`
      (fileID 98); DET зелёный.
- [x] 2.4 Тот же файл: `TestFetchLanesConsumerGoneNeutralizesRejectedSeries` —
      таймлайн W5ka на фейковых часах (design.md «Testing»): отметка → OK →
      пять Rejected (задания поставлены до отметки) → записи `backoff` нет,
      Debug `rejected outcome neutralized` ×5, `consumer gone mark set` ×1;
      LOW-джоба повторного открытия (`fetchJob(91, 187346944, 36<<20)`,
      `admit(job, 36<<20, true, false)`) берётся `acquireSync` сразу.
      Проверка: DET, RACE.
      Результат: 09a8d8c1 —
      `TestFetchLanesConsumerGoneNeutralizesRejectedSeries` (таймлайн W5ka
      на фиктивных часах); DET зелёный.
- [x] 2.5 Тот же файл: `TestFetchLanesRejectedSeriesWithoutMarkControl` — та
      же серия без отметки: `attempts == 5`, `until − lastFailure == 120 с`;
      LOW-джоба файла блокирована при `until − 1 с` и взята при `until + 2 с`
      (по `tick`). Проверка: DET.
      Результат: 09a8d8c1 —
      `TestFetchLanesRejectedSeriesWithoutMarkControl` (запись часов —
      через хелпер `set`, задача 2.16); DET зелёный.
- [x] 2.6 Тот же файл: `TestFetchLanesConsumerGoneOnlyBeforeMark` — Rejected с
      `queuedAt == moment отметки` нейтрален; `queuedAt` на 1 нс позже →
      `attempts == 1`, пауза 2 с; нулевой `queuedAt` → учитывается.
      Проверка: DET.
      Результат: 09a8d8c1 — `TestFetchLanesConsumerGoneOnlyBeforeMark`;
      DET зелёный.
- [x] 2.7 Тот же файл: `TestFetchLanesAbandonedSeriesUnchangedByMark` — пять
      Abandoned при живой отметке → 2/4/8/60/120 с. Проверка: DET.
      Результат: 09a8d8c1 —
      `TestFetchLanesAbandonedSeriesUnchangedByMark`; DET зелёный.
- [x] 2.8 Тот же файл: `TestFetchLanesOKClearsPauseUnderMark` — два Abandoned,
      отметка, OK → запись паузы удалена, отметка сохранена; Rejected
      задания до отметки записи не создаёт. Проверка: DET.
      Результат: 09a8d8c1 — `TestFetchLanesOKClearsPauseUnderMark`; DET
      зелёный.
- [x] 2.9 Тот же файл: `TestFetchLanesHighLaneNotHeldAfterMark` — после
      нейтрализованной серии явная джоба 4 МиБ (`admit(job, 4<<20, true, false, true)`
      → HIGH) берётся сразу. Проверка: DET.
      Результат: 09a8d8c1 — `TestFetchLanesHighLaneNotHeldAfterMark`; DET
      зелёный.
- [x] 2.10 Тот же файл: `TestFetchLanesConsumerGoneMarkTTL` — Rejected задания
      до отметки при `m + fetchConsumerGoneTTL − 1 с` нейтрален; при
      `m + fetchConsumerGoneTTL + 1 с` — `attempts == 1`, пауза 2 с, запись
      отметки удалена. Проверка: DET.
      Результат: 09a8d8c1 — `TestFetchLanesConsumerGoneMarkTTL`; DET
      зелёный.
- [x] 2.11 Тот же файл: `TestFetchRejectedTerminalNeutralizedAfterConsumerGone`
      — сквозной путь: `avRejectStore` (offset 65536 → `0x8007018e`), отметка
      наблюдателем, `job.QueuedAt = time.Now().Add(-3 * time.Second)`,
      `handleFetchData` → Warn `FETCH_JOB … phase=completed … hresult=0x8007018e`,
      записи паузы нет, Debug-запись нейтрализации ×1; контроль без отметки —
      запись есть, `attempts == 1`. Проверка: DET, RACE.
      Результат: 09a8d8c1 —
      `TestFetchRejectedTerminalNeutralizedAfterConsumerGone` (по ревью —
      с проверкой `phase=completed … hresult=0x8007018e`); DET зелёный.
- [x] 2.12 Тот же файл: `TestFetchLanesConsumerGoneRegisteredAtStart` — по
      образцу `TestFetchLanesLegacyMode` (fetch_lanes_test.go:943-981) с
      `WithFetchLanes(true, …)` и `stalledFetchBackend`: `Start`, джоба
      стоит в чтении, адресованная отмена через `d.OnCancelFetchData` ставит
      отметку (проверка под `l.mu`), флаг `Cancel` поставлен; второй файл —
      отмена остатком порционной доставки (`FileOffset: 8<<10, Length:
      56<<10` внутри задания `[0, 64<<10)`): отметка есть, флаг `Cancel` не
      поставлен; третий — `Flags: CallbackCancelFlagIOTimeout` → отметки
      нет; `close(release)`, `Stop`. Вторая половина — legacy (без
      `WithFetchLanes`): `p.fetchLanesPtr.Load() == nil`, та же отмена без
      паники, `Stop`. Проверка: DET, RACE.
      Результат: 09a8d8c1 — `TestFetchLanesConsumerGoneRegisteredAtStart`
      (файлы 92, 93, 94); DET зелёный.
- [x] 2.13 `pkg/cfapi/dispatcher_cancel_test.go`:
      `TestContainFetchCancel` — таблица чистой функции (строго внутри →
      задание; равен диапазону → задание; охватывает два задания → nil;
      `Length <= 0` → nil; отрицательный `FileOffset` → nil; пустой список →
      nil; из двух содержащих — первое по регистрации);
      `TestDispatcherFetchCancelObserver` — наблюдатель вызван с тем же
      заданием-владельцем для `match=range` и `match=request-key` (флаг
      `Cancel` уже поставлен); для `match=stale` с диапазоном, вложенным в
      активное задание, — с этим заданием, флаг не поставлен; не вызван для
      `none`, `unaddressed`, `echo`, `stale` вне диапазонов заданий (образцы —
      `lateEchoJobs`, `TestDispatcherCancelSameRangeEcho`); после
      `SetOnFetchCancel(nil)` и без наблюдателя — не вызывается, паники нет.
      Подтест «гонка постановки и отмены»: горутины в цикле вызывают
      `OnFetchData`/`OnCancelFetchData` при живом наблюдателе, читающем
      `QueuedAt` задания-владельца (под `-race`). Проверка: `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'DispatcherCancel|ContainFetchCancel|DispatcherFetchCancelObserver' -count=1 ./pkg/cfapi/`,
      RACE.
      Результат: 09a8d8c1 — `TestContainFetchCancel` (по ревью —
      осмысленный кейс отрицательного смещения) и
      `TestDispatcherFetchCancelObserver` (с подтестом гонки под `-race`
      ×5 — чисто); DET по дополненному паттерну зелёный.
- [x] 2.14 Красный-до/зелёный-после. На дереве с задачами 1.1-1.5, 1.6а, 1.7 и
      группой 2, но БЕЗ задачи 1.6б, DET: красные — 2.4 («запись backoff[91] с
      attempts=5; acquireSync не вернул джобу за 3 с»), 2.6 («нейтральных
      исходов нет: attempts=1 после первого исхода»), 2.8 (вторая половина:
      «Rejected после OK создал запись»), 2.9 («джоба HIGH удержана»), 2.10
      (первая половина: «исход до истечения срока учтён»), 2.11 («отметка
      стоит, запись паузы появилась»); зелёные и в этом состоянии (якоря
      неизменности) — 2.3, 2.5, 2.7. До скелета: 2.1, 2.2 не компилируются
      (нет `consumerGoneCancel`, `noteConsumerGone`, `fetchLanesOnCancel`),
      2.13 не компилируется до 1.1 и 1.3, 2.12 красный до 1.7 («отметки нет —
      наблюдатель не зарегистрирован»). После задачи 1.6б — DET, RACE, TEST
      зелёные (детали — в отчёте задачи). По ревью: 2.15 и 2.17 также красные без
      задачи 1.6б (мутация отключения ветки нейтрализации).
      Результат (дерево со скелетом 1.1–1.5, 1.6а, 1.7 без 1.6б): ровно 6
      красных — дословные строки в сообщении коммита 09a8d8c1; якоря 2.3,
      2.5, 2.7 и все тесты `pkg/cfapi` зелёные; после 1.6б — DET, RACE,
      TEST зелёные. Ревью воспроизвело красное мутацией отключения ветки
      нейтрализации (по второму проходу красные также 2.15 и 2.17).
- [x] 2.15 (по ревью, MINOR-1) `TestFetchLanesNeutralOutcomeKeepsExistingPause` —
      нейтральный исход не удлиняет и не снимает существующую серию: два
      Abandoned (attempts=2, пауза 4 с) → отметка → Rejected с `queuedAt` до
      отметки: запись на месте, `attempts == 2`, `until` прежний; LOW-джобы
      файла удержаны до `until` и взяты после. Мутации «нейтральный исход
      удаляет запись» и «наращивает attempts у существующей записи» — красные.
      По второму проходу: перед отметкой часы сдвигаются на 1 с (`clock.set`)
      — проверка `lastFailure` осмысленна (мутация «сдвигает только
      `lastFailure`» убивается).
      Результат: 09a8d8c1 (по ревью) + follow-up 29a661db (сдвиг часов
      перед отметкой): мутации «серия снимается», «удлиняется»,
      «сдвигается until», «сдвигается только lastFailure» убиты; DET, RACE
      зелёные.
- [x] 2.16 (по ревью, MINOR-2/MINOR-4) test-infra: `(*fakeLaneClock).set(l, now)`
      в `pkg/cfprovider/fetch_lanes_test.go` — запись времени часов под `l.mu`
      (припаркованный `acquire` читает `now`); переведены
      `TestFetchLanesBackoffHoldsAndResets` (две строки присваивания —
      пре-существующая DATA RACE, видна под `-race` на чистой базе e4c13966) и
      `TestFetchLanesRejectedSeriesWithoutMarkControl` (две строки); по второму
      проходу — `TestFetchLanesLowSlotsAndReserve` (:260, та же гонка часов,
      вне диффа первого прохода; всего пять строк присваивания).
      Результат: 09a8d8c1 (хелпер `(*fakeLaneClock).set`, четыре строки) +
      29a661db (пятая строка — `TestFetchLanesLowSlotsAndReserve`); RACE
      ×20 по пяти тестам часов — 0 DATA RACE; пре-существующая гонка на
      чистой базе e4c13966 подтверждалась ревью.
- [x] 2.17 (по ревью, наблюдение A) `TestFetchLanesConsumerGoneMarkRefresh` — повторная
      отмена обновляет момент отметки: дважды `noteConsumerGone` — момент равен
      второму; нейтральность считается от него (design.md D4).
      Результат: 09a8d8c1 — `TestFetchLanesConsumerGoneMarkRefresh`;
      мутация «момент отметки не обновляется» убита; DET, RACE зелёные.

## Group 3. Сверка

- [x] 3.1 `git diff e4c13966 --stat -- pkg/ cmd/` (линия после merge итерации 5
      av-scan-stall; дерево `3f9a122b` + только её коммиты) — изменены только:
      `pkg/cfapi/dispatcher.go`, `pkg/cfapi/dispatcher_cancel_test.go`,
      `pkg/cfprovider/fetch.go`, `pkg/cfprovider/fetch_lanes.go`,
      `pkg/cfprovider/fetch_lanes_antihang_test.go`; по ревью —
      `pkg/cfprovider/fetch_lanes_test.go` (помощник часов, задача 2.16).
      Результат (e4c13966 → 29a661db): `git diff --stat` — ровно
      `pkg/cfapi/dispatcher.go`, `pkg/cfapi/dispatcher_cancel_test.go`,
      `pkg/cfprovider/fetch.go`, `pkg/cfprovider/fetch_lanes.go`,
      `pkg/cfprovider/fetch_lanes_antihang_test.go`,
      `pkg/cfprovider/fetch_lanes_test.go` (по ревью) и один файл docs;
      прочие файлы `pkg/` и `cmd/` — пусто.
- [x] 3.2 `git diff e4c13966 -- pkg/cfprovider/provider.go pkg/cfprovider/fetch_run.go pkg/cfprovider/fetch_diagnostics.go pkg/cfprovider/avstall.go "pkg/cfprovider/fetch_wholefile*.go" pkg/cfprovider/fetch_aggregator.go pkg/cfprovider/hydration.go pkg/cfapi/callbacks.go pkg/cfapi/errorclass.go pkg/cfapi/consts.go cmd/ openspec/specs/`
      — пусто.
      Результат: пусто (ревью: `go.mod`/`go.sum` и `openspec/specs/` не
      тронуты).
- [x] 3.3 `grep -rn "SetOnFetchCancel\|onFetchCancel\|containFetchCancel" pkg/ cmd/`
      — только `pkg/cfapi/dispatcher.go` (поле, сеттер, функция, вызовы),
      `pkg/cfprovider/fetch.go` (регистрация в `startFetchPool`, внутри
      ветки `if lanes != nil`), `pkg/cfapi/dispatcher_cancel_test.go`;
      `grep -rn "noteConsumerGone\|consumerGoneCancel\|consumerGoneLocked" pkg/`
      — только `fetch_lanes.go`, `fetch.go`, `fetch_lanes_antihang_test.go`;
      `grep -n "noteOutcome(" pkg/cfprovider/*.go` — в не-тестовом коде
      определение и один вызов в `noteFetchOutcome` с `job.QueuedAt`; прежние
      вызовы тестов — двумя аргументами, новые — тремя.
      Результат: по критерию (сверено ревью и оркестратором).
- [x] 3.4 `grep -rn "FETCH_BACKOFF" pkg/ docs/` — два текста в
      `fetch_lanes.go`, тесты, один пункт docs; `grep -n "consumer gone\|neutralized" pkg/cfprovider/fetch_lanes.go`
      — ни одна строка не содержит `FETCH_AV_STALL`, `[progress]`,
      `fetch-watchdog`, `fetch-first-byte`; `grep -n "CANCEL_FETCH_DATA: transferKey" pkg/cfapi/dispatcher.go`
      — формат без изменений.
      Результат: по критерию — два текста в `fetch_lanes.go`, тесты, один
      пункт docs (`grep -o "FETCH_BACKOFF" … | wc -l` — 2); в новых
      текстах нет `FETCH_AV_STALL`, `[progress]`, `fetch-watchdog`,
      `fetch-first-byte`; формат `CANCEL_FETCH_DATA` без изменений.
- [x] 3.5 Сверить design.md (Architectural Context, Component Map, Testing)
      с кодом после коммита; перенести результаты гейтов группы 5 в design.md
      «Stand Gates» и Open Questions O1/O2.
      Сверено 19.12: Architectural Context, Component Map и Testing
      соответствуют коду после коммитов 09a8d8c1 и 29a661db (два прохода
      ревью); результаты гейтов группы 5 — в design.md «Stand Gates»
      (таблица «Результаты»), возрасты — в Open Questions O1/O2.

## Group 4. Runbook и документация

Решение: новая страница не нужна — поведение пауз полос в `docs/` не
документировано (`grep -rni "backoff\|FETCH_JOB\|FETCH_CANCEL_REJECTED\|low lane" docs/`
— только upstream `how_to_set_up_metadata_engine.md`); единственный
agio-drive runbook — `docs/en/deployment/agio-drive-antivirus-exclusion.md`,
его раздел Limits уже описывает отмену гидратации потребителем. Туда — один
пункт (AGENTS.md: «user-facing changes update the docs»).

- [x] 4.1 `docs/en/deployment/agio-drive-antivirus-exclusion.md`, раздел
      Limits — после пункта «A hydration canceled by the consumer or by
      another process …» (место после него сместилось на +14 строк после итерации 5 av-scan-stall) один пункт (английский, как документ):
      «A hydration interrupted by the consumer (the file is closed or the
      process is killed while the engine is still hydrating it) does not
      delay the next open of the file: a cancel callback that addresses a
      request issued less than 45 seconds ago, or cancels the undelivered
      remainder of such a request, marks the file as left by the consumer,
      and the rejected answers of the requests issued before the mark do not
      start the file pause. The verbose serve log shows `FETCH_BACKOFF …
      consumer gone mark set` and one `FETCH_BACKOFF … rejected outcome
      neutralized` per rejected request. A consumer that closes the file 45
      seconds or more after the requests were issued is not recognized: the
      next open waits out the file pause.» Текст пункта свёрнут по ширине
      абзаца (по ревью). Проверка: `grep -o "FETCH_BACKOFF" docs/en/deployment/agio-drive-antivirus-exclusion.md | wc -l`
      — 2; `git diff e4c13966 --stat -- docs/` — только этот файл.
      Результат: 09a8d8c1 (текст пункта свёрнут по ширине абзаца — по
      ревью); `git diff e4c13966 --stat -- docs/` — только этот файл.
- [x] 4.2 Если оркестратор решит, что пункт не нужен, — задача 4.1
      снимается решением оркестратора с записью здесь; тексты записей
      остаются задокументированными в design.md «Integration Points» и в
      спеке. Проверка: запись в этом файле.
      Снята решением оркестратора: пункт внесён (задача 4.1).

## Group 5. Стенд (Windows 26300) — гейты приёмки

Замена бинарника и рестарт движка — только по объявлению. Условия, ожидания
и разбор журнала — design.md «Stand Gates». Красный-до зафиксирован прогоном
19.12 на `929ac8c1` (`serve-int2e.log.err` :13404-13411, :13437).

- [x] 5.1 **G-B1 — W5ka** (`gates-wholefile2.ps1 -Only W5ka`): Check 2 —
      PASS (Flush ≤ T_max 160 с без ошибки, `allocEnd == 256 MiB`); по журналу
      движка: `FETCH_BACKOFF fileID=<id>: consumer gone mark set (cancel
      age=…ms flags=0x0)` ≥ 1; `FETCH_BACKOFF fileID=<id>: rejected outcome
      neutralized` — по числу терминалов `phase=failed … hresult=0x8007018e`
      файла (5); `worker picked job after queue wait 0s` для всех джоб
      повторной правки; ни одного `CANCEL_FETCH_DATA … class=timeout` с
      TransferKey файла после их постановки; нет `dropped canceled job from
      low lane` файла; серия `[progress] queue: … low=4 active=0` длиннее
      10 с не возникает.
      Результат (int2i, v5 `1.5.0+20261219.64b58a1c`, 22:24:53–22:30:25,
      FileID 121866): Check 1 PASS; по журналу: `consumer gone mark set
      (cancel age=3383ms flags=0x0)` ×4; `rejected outcome neutralized` ×5
      — по числу терминалов `phase=failed … hresult=0x8007018e`; `worker
      picked job after queue wait 0s` ×4 (джобы повторной правки);
      `CANCEL_FETCH_DATA … class=timeout` после их постановки — 0;
      `dropped canceled job` файла — 0; серий `low=4 active=0` нет
      (`[progress] queue: … active=4`). **Check 2 FAIL**: Flush 120 426 мс
      → «The operation was canceled», allocEnd = 16 МиБ + 64 КиБ. Корень
      №2 — вне этого change: платформа не выдаёт новое требование «весь
      файл», данные ranged-запросов повторной правки доставляются, но не
      сажаются; заведён change `fix-cfapi-whole-file-resume`.
      Результат (int2k, v7 1.5.0+20261220.0865c9d2, 02:39–02:41, FileID
      126980): журнальная часть выполнена — «consumer gone mark set» ×8,
      «rejected outcome neutralized» ×5 по числу терминалов phase=failed
      hresult=0x8007018e, queue wait 0s у джоб повторной правки,
      timeout-отмен 0; Check 2 FAIL — Flush 89 697 мс «The operation was
      canceled», allocEnd 151 191 552. Корень не в backoff: после первого
      принятого ответа на отмену платформа отвергает трансферы соседних явных
      джоб (RC-3, change fix-cfapi-whole-file-resume, итерация 3); исход на
      сборке v8 — в задаче 10.1 этого change.
      Результат на сборке с итерацией 3 resume (20.12 04:41-04:44, v8
      1.5.0+20261220.69c914ee, W5ka x2: FileID 132098, 132100,
      gates/int2c-int2kx-w5ka3-044118.log и …-044251.log): Check 2 PASS x2 -
      Flush 12 302 и 12 162 мс, allocEnd 256 МиБ; «consumer gone mark set
      (cancel age=3100-3900 мс flags=0x0)» x4 на эпизод; queue wait 0s у всех
      джоб повторной правки (7 из 7, иных записей нет); CANCEL_FETCH_DATA …
      class=timeout по ключу файла - 0; «dropped canceled job from low lane»
      файла - 0; серий «[progress] queue … low=N active=0» нет
      (paused=false). Отступление от буквального критерия: терминалов
      «phase=failed … hresult=0x8007018e» у явных джоб 0 (удержание отмены -
      все завершились успешно), поэтому записей «rejected outcome
      neutralized» нет. Отвергнутые после ответа последнему удержанному -
      повторные запросы платформы (2-3 на эпизод, design.md
      fix-cfapi-whole-file-resume K20): они ставятся в очередь позже отметки
      и нейтрализации не подлежат (fetch_lanes.go:168-177), по коду серия
      backoff файла получает 2-3 исхода (пауза 4-8 с); для полностью
      посаженного файла последствий не наблюдено (tail check: чтение, mmap и
      правка без единого FETCH_DATA, Flush 1-7 мс). Классификация повторных
      запросов - follow-up F1 (детектор AV-stall и backoff), change
      fix-cfapi-avstall-reject-after-hold.
- [x] 5.2 **G-B2 — W5k** (`-Only W5k`): оба Check — PASS, как прежде; за
      записью `CANCEL_FETCH_DATA … match=stale` (остаток порционной доставки)
      следует `FETCH_BACKOFF … consumer gone mark set (cancel age=≈11…ms
      flags=0x0)` — 1 и одна запись `rejected outcome neutralized` по
      монолиту.
      Результат (int2i, v5, FileID 121864): оба Check PASS (операция
      завершается, `FETCH_AV_STALL` 0, watchdog 0; повторная правка Flush
      140 302 мс ≤ 160 с, allocEnd = 256 МиБ); `CANCEL_FETCH_DATA …
      match=stale off=150994944 len=117440512` → `consumer gone mark set
      (cancel age=11418ms flags=0x0)` — 1; `rejected outcome neutralized`
      — 1 по монолиту.
- [x] 5.3 **G-B3 — pinmix (G-R7)**: критерии G-R7 без изменений; записей
      `FETCH_BACKOFF` по файлу нет.
      Результат (int2i, `int2c-int2i-pinmix-223229.log`, 27 с): PASS
      12/12, критерии G-R7 без изменений (9 джоб `session=off explicit=1
      phase=completed`, 7,2 с); записей `FETCH_BACKOFF` по файлу нет.
- [x] 5.4 **G-B4 — S11 и полный S12** (S12a/S12b/S12p): критерии без
      изменений; ложных `FETCH_AV_STALL` нет.
      Результат (int2i, v5): s11 PASS 2/3 — шаги и гидратация без событий;
      третий Check («status: AV stall none») красный из-за персистентного
      ложного события основы A из s12p (S12p-2); s12 PASS 8/9 — S12a 4/5
      (порог задержки Debug-записи: дефект разрешения времени в скрипте,
      `delaySec=-0.1` при записи в ту же секунду, что удаление;
      исправлен), S12b 3/3, S12p 1/1. Часть «ложных `FETCH_AV_STALL` нет»
      НЕ выполнена: одно ложное событие основы A в сценарии s12p (файл
      удалён сразу после ответа монолита; находка S12p-2, пре-существующая
      — есть и на v3), из-за него же третий Check S11; не связано с паузой
      backoff; кандидат — итерация 6 av-scan-stall (guard path-gone для
      основы A).
      Результат (int2k, v7 1.5.0+20261220.0865c9d2, часть B): s11 PASS 3/0
      (03:26:00–03:26:57, gates/int2c-int2k-s11-032600.log); s12 PASS 9/0
      (S12a/S12b/S12p, 03:06–03:25, gates/int2c-int2k-s12-030625.log). Ложных
      FETCH_AV_STALL нет, «status → none» зелёный: ложное событие основы A
      закрыто итерацией 6 change fix-cfapi-av-scan-stall (s12p6 PASS 3/0).
- [x] 5.5 **G-B5 (опционально)** — W5ka с поздним закрытием (пауза скрипта
      после ответа монолита 20 с вместо 4 с): те же критерии, в записи
      отметки `age=≈20000ms`. Не выполнялся — отметить с причиной.
      Не выполнялся (опциональный): после снятия корня №1 Check 2 остаётся
      красным по корню №2 (change `fix-cfapi-whole-file-resume`); G-B5
      переносится в приёмку того change.
- [x] 5.6 Серверный сценарий 17.12 (permanently зависшие meta-Read, таймаут
      фильтра раньше часов движка) — «НЕ ВЫПОЛНЯЛСЯ: на стенде невоспроизводим»;
      неизменность закреплена юнит-тестами 2.3, 2.5, 2.7 и прежними тестами
      серии. Записать в design.md «Stand Gates».
      НЕ ВЫПОЛНЯЛСЯ: на стенде невоспроизводим (постоянно зависшие
      meta-Read 17.12 на стенде не воспроизводятся). Неизменность серии
      без отметки закреплена юнит-тестами 2.3, 2.5, 2.7 и прежними тестами
      серии; записано в design.md «Stand Gates» (таблица «Результаты»).
- [x] 5.7 Результаты гейтов — в tasks.md (этот раздел) и design.md «Stand
      Gates»; возрасты из записей отметки — в Open Questions O1/O2.
      Результат: этот раздел и design.md «Stand Gates» (таблица
      «Результаты») заполнены 19.12 по сессии int2i; возрасты в записях
      отметки — 3383 мс (W5ka) и 11418 мс (W5k) — в Open Questions O1/O2.

## Definition of Done

- [x] `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .` — успех.
  Результат (09a8d8c1, 29a661db): успех; сборка с `,nowholefile` — тоже.
- [x] `go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...` — без замечаний.
  Результат: без замечаний (оба набора тегов).
- [x] `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/` — зелёные.
  Результат: зелёные (cfapi 0,35 с, cfprovider 32,1 с).
- [x] DET и RACE — зелёные; красный-до зафиксирован по задаче 2.14. RACE —
      с `-gcflags=all=-d=checkptr=0` (дословный `-race` падает до запуска
      тестов: `fatal error: checkptr` в `vfs.init` — пре-существующее для
      окружения, design.md change fix-cfapi-hydration-restart-rejected).
  Результат (ревью, второй проход): DET по паттерну — 72 PASS / 0 FAIL;
  RACE по паттерну ×3 — 0 DATA RACE, 93 PASS; красный-до — задача 2.14.
- [x] `gofmt -l` по шести изменённым `.go`-файлам — пусто.
  Результат: пусто (проверка на LF-копиях — файлы в дереве CRLF).
- [x] `golangci-lint run --build-tags cfapionly,nosqlite,nogspt,nogateway,nowebdav --new-from-rev=<база change> ./pkg/cfapi/... ./pkg/cfprovider/...` — без новых замечаний по диффу change.
  Результат: `0 issues` (`--new-from-rev=e4c13966`, оба набора тегов).
- [x] Существующие тесты зелёные без правки ожиданий: `TestFetchLanesBackoff*`,
  Результат: зелёные; правки существующих тестов — только пять строк
  присваивания часов через хелпер (задача 2.16), ожидания без изменений.
      `TestFetchOutcomeOf`, `TestFetchBrokenTerminalReleasesLaneBackoff`,
      `TestFetchLanesLegacyMode`, `TestFetchLanesStartStop100`, все
      `TestDispatcherCancel*`, `TestDispatcherCancelLogFields`.
- [x] Задачи 3.1-3.4 (сверка границ и grep-критерии) выполнены.
  Результат: выполнены.
- [x] `openspec validate fix-cfapi-backoff-after-interrupted-hydration --strict` —
  Результат (19.12 22:19): valid (INFO о MODIFIED-заголовке вне SoT —
  снимается архивацией базового change раньше).
      без предупреждений о длине тел (оба тела ≤ 500 символов); запускает
      оркестратор.

## Workflow follow-up

- `openspec validate fix-cfapi-backoff-after-interrupted-hydration --strict` —
  запускает оркестратор после записи артефактов. Пока
  `add-fetch-worker-release-antihang` не архивирован, MODIFIED адресует
  требование, которого нет в SoT, — возможна диагностика «not found»; она
  снимается архивацией базового change раньше настоящего (design.md O5,
  «Структура дельты»).
- Порядок архивации: `add-fetch-priority-lanes` →
  `add-fetch-worker-release-antihang` → настоящий change.
- После реализации и ревью — `openspec archive fix-cfapi-backoff-after-interrupted-hydration --yes`.
- Вопросы design.md (Open Questions O1-O4) — владельцу: константа таймаута
  фильтра по журналам стенда; распределение возрастов ухода; второй источник
  отметки; корреляция с close completion.
