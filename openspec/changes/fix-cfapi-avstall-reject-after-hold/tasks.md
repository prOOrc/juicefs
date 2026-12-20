# Tasks: fix-cfapi-avstall-reject-after-hold

Обозначения: `[НОВЫЙ]` — тип, функция или тест, которых в репозитории нет.
Строки — по дереву линии `c858f461`. Новый `.go`-файл не создаётся: тесты
добавляются в существующие `pkg/cfprovider/avstall_land_test.go`
(`// mutate_test_job_number: 62`), `fetch_wholefile_test.go` (50),
`fetch_wholefile_off_test.go` (64, тег `nowholefile`),
`fetch_lanes_antihang_test.go`; новый номер `mutate_test_job_number` не
требуется. Комментарии — на русском, как вокруг; фигурные скобки всегда.

Коммиты: код и тесты — ОДИН коммит (группы 1-3), откатывается revert'ом;
артефакты change и правка docs — отдельные. Владение файлами (для
параллельных исполнителей): `pkg/cfprovider/fetch_wholefile.go` — задачи
1.1, 3.2; `pkg/cfprovider/provider.go` — задачи 1.1, 3.3;
`pkg/cfprovider/avstall.go` — задачи 1.2, 3.4; `pkg/cfprovider/fetch_lanes.go`
— задача 1.3; `pkg/cfprovider/fetch.go` — задачи 3.1, 3.5; тестовые файлы —
группа 2. Файлы `pkg/cfapi/`, `fetch_diagnostics.go`, `fetch_run.go`,
`fetch_aggregator.go`, `hydration.go`, `events_apply.go`, `cmd/`, `pkg/meta`,
`pkg/fs`, `openspec/specs/` и каталоги других change не правятся.

Порядок для «красного-до»: группа 1 (скелет — новое поведение не включено) →
группа 2 (тесты; прогон DET — красные по списку задачи 2.8) → группа 3
(встраивание) → DET, OFF, RACE, TEST зелёные.

Команды проверки (общие):

```text
BUILD : GOWORK=off CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .
VET   : GOWORK=off CGO_ENABLED=0 go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...
TEST  : GOWORK=off CGO_ENABLED=0 go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/
DET   : GOWORK=off CGO_ENABLED=0 go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'AVScanPair|CancelHeld|FetchRejectedTerminal|FetchBackoffRecordTexts|ConsumerGone|FetchOutcome|AVScanClassify|FetchWholeFileCancelHeld|FetchWholeFileCancelNotHeld|FetchWholeFileStopClears' -count=1 ./pkg/cfprovider/
OFF   : GOWORK=off CGO_ENABLED=0 go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav,nowholefile -run 'WholeFile|AVScanPairHeld' -count=1 ./pkg/cfprovider/
RACE  : GOWORK=off go test -race -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -gcflags=all=-d=checkptr=0 -run 'AVScanPair|CancelHeld|FetchRejectedTerminal|FetchWholeFileStopClears' -count=3 ./pkg/cfprovider/   (при доступном CGO; иначе DET)
GOFMT : gofmt -l pkg/cfprovider/fetch_wholefile.go pkg/cfprovider/fetch.go pkg/cfprovider/avstall.go pkg/cfprovider/fetch_lanes.go pkg/cfprovider/provider.go pkg/cfprovider/avstall_land_test.go pkg/cfprovider/fetch_wholefile_test.go pkg/cfprovider/fetch_wholefile_off_test.go pkg/cfprovider/fetch_lanes_antihang_test.go
LINT  : golangci-lint run --build-tags cfapionly,nosqlite,nogspt,nogateway,nowebdav --new-from-rev=c858f461 ./pkg/cfapi/... ./pkg/cfprovider/...
```

RACE — с `-gcflags=all=-d=checkptr=0` (дословный `-race` падает до запуска
тестов: `fatal error: checkptr` в `vfs.init` — пре-существующее для
окружения). GOFMT — на LF-копиях: файлы в дереве CRLF (как в соседних
change линии).

## 1. Скелет (design.md «Эскизы кода», решения D1, D2, D6)

- [x] 1.1 `pkg/cfprovider/fetch_wholefile.go` — в блок `const` (:44-84, рядом
      с `wholeFileResumeRangesMax`) константа `wholeFileCancelHeldTTL =
      fetchConsumerGoneTTL` `[НОВЫЙ]` с комментарием; методы
      `noteWholeFileCancelHeld(fileID uint64)` и
      `wholeFileCancelHeldLive(fileID uint64) (time.Duration, bool)` `[НОВЫЙ]`
      с комментариями — дословно по эскизу design.md (критическая секция под
      `wholeFileMu`, часы `p.clock`, ленивое создание карты, чистка
      протухших отметок при постановке, срок «2 минуты и более» — сравнение
      `!now.Before(at.Add(TTL))` при постановке и `age < TTL` при чтении).
      `pkg/cfprovider/provider.go` — поле
      `wholeFileCancelHeld map[uint64]time.Time` `[НОВЫЙ]` с комментарием
      рядом с `wholeFileInterrupted` (:118-121). Методы пока ниоткуда не
      вызываются. Проверка: BUILD, VET.
      Результат (20.12): реализовано (коммит bce9a924) - BUILD, VET зелёные;
      DET 2.3/2.5 после встраивания.
- [x] 1.2 `pkg/cfprovider/avstall.go` — чистая функция
      `avScanPairHeldSuppressedText(fileID uint64, off, leng int64, heldFor time.Duration) string`
      `[НОВЫЙ]` с комментарием — рядом с `avScanStallText` (:1119-1128),
      дословно по эскизу design.md: формат
      `av-stall: request timeout pair, event suppressed fileID=%d reason=cancel-held timeout_off=%d timeout_len=%d held=%s`,
      возраст — `heldFor.Truncate(time.Millisecond)`. Проверка: BUILD, VET;
      DET — `TestAVScanPairHeldSuppressedText` зелёный после 2.1.
      Результат (20.12): реализовано (коммит bce9a924) - BUILD, VET зелёные;
      DET `TestAVScanPairHeldSuppressedText` зелёный.
- [x] 1.3 `pkg/cfprovider/fetch_lanes.go` — чистая функция
      `fetchBackoffHeldNeutralizedText(fileID uint64, since time.Duration) string`
      `[НОВЫЙ]` с комментарием — рядом с `fetchBackoffNeutralizedText`
      (:185-190), дословно по эскизу design.md: формат
      `FETCH_BACKOFF fileID=%d: rejected outcome neutralized (cancel held %s ago)`.
      Логика полос не меняется. Проверка: BUILD, VET; DET —
      `TestFetchBackoffRecordTexts` зелёный после 2.6.
      Результат (20.12): реализовано (коммит bce9a924) - BUILD, VET зелёные;
      DET `TestFetchBackoffRecordTexts` зелёный.

## 2. Тесты (детали — design.md «Testing»)

Хелперы существующие: `newFetchTestProvider`, `fetchJob`, `waitFor`
(fetch_test.go), `newFakeClock` (ingest_test.go:648), `wholeFileJob`,
`wholeFileStoreSet`, `wholeFileLogCapture`, `wholeFileLogRecords`,
`wholeFileLogLevels`, `requireWholeFileHydration`, `cancelHoldJob`
(fetch_wholefile_test.go), `landMono`, `landReject`, `landRejectOff`,
`landRejectExplicitSession`, `landHold`, `landPairHold`, `landTickDone`
(avstall_land_test.go), `avRejectStore`, `avScanSnapshotForTest`
(avstall_test.go), `standardOfCallsSnapshot` (fetch_onthefly_test.go),
`attachLogCapture`, `warnLines`, `backoffOf`, `consumerGoneOf`
(fetch_lanes_antihang_test.go). fileID: детектор — 7, полосы — 113–114,
задача — 115–116; при коллизии в пакете кодер назначит свободный.

- [x] 2.1 `pkg/cfprovider/avstall_land_test.go`:
      `TestAVScanPairHeldSuppressedText` `[НОВЫЙ ТЕСТ]` — дословный текст
      `avScanPairHeldSuppressedText(7, 65536, 4096, 1500*time.Millisecond)`
      равен `av-stall: request timeout pair, event suppressed fileID=7 reason=cancel-held timeout_off=65536 timeout_len=4096 held=1.5s`;
      подстрок `FETCH_AV_STALL`, `[progress]`, `fetch-watchdog`,
      `fetch-first-byte` нет. Проверка: DET.
      Результат (20.12): тест добавлен (коммит bce9a924) - DET зелёный;
      мутации m8/m9 убиты им.
- [x] 2.2 Тот же файл: `TestAVScanPairRejectedAfterHeldCancel` `[НОВЫЙ ТЕСТ]`
      — подтесты (а)–(з) по design.md «Testing»: (а) монолит
      `landMono(7, 1<<20, path)`, отметка `p.noteWholeFileCancelHeld(7)`,
      `landReject(7)` → счётчики 0/0, Warn `FETCH_AV_STALL` 0, маркер 0,
      Debug `av-stall: request timeout pair, event suppressed fileID=7 reason=cancel-held timeout_off=65536 timeout_len=4096 held=0s`
      ×1 уровня Debug, `landHold` → seen и land истинны, `landPairHold`
      false, `standardOfCallsSnapshot` прежний, `landTickDone` → 0/0; (б)
      `landRejectExplicitSession(7)` — то же; (в) ещё две `landRejectOff` →
      строк подавления 3, счётчики 0/0; (г) удержанная джоба (кандидат
      `explicit`, `hrFail`, `cancelled=false`) — подавлена; (д) отметка
      истекла (`wholeFileStoreSet(store, path, 1<<20)`, `fc.advance(wholeFileCancelHeldTTL)`)
      → `landReject` ставит пару (`landPairHold` true), `landTickDone` →
      events 1, files 1, Warn с
      `basis=whole-file-fetch-answered-then-request-timeout`, строк
      `cancel-held` 0; (е) `cancelled=true` при живой отметке → событий и
      строки нет (якорь); (ж) `p.WithAVScanStateFile(<tmp>/av-stall.txt)` +
      подавление → файл не существует; (з) снимок монолита без пути
      (`landMono(7, 1<<20, "")`), отметка, `landReject(7)` → 0/0, Warn 0,
      строка подавления ×1. Проверка: DET, RACE.
      Результат (20.12): тест добавлен, подтесты (а)-(з) (коммит bce9a924) -
      DET зелёный, RACE 0 DATA_RACE; мутации m1, m4, m6, m7, m8, m15 убиты
      им.
- [x] 2.3 `pkg/cfprovider/fetch_wholefile_test.go`:
      `TestWholeFileCancelHeldMark` `[НОВЫЙ ТЕСТ]` — литералы
      `wholeFileCancelHeldTTL == 2*time.Minute` и `== fetchConsumerGoneTTL`;
      `p.clock = fc`; `noteWholeFileCancelHeld(116)` →
      `wholeFileCancelHeldLive(116)` возраст 0, true; `fc.advance(10s)` и
      повторный вызов → возраст 0 (момент перенесён); `fc.advance(TTL − 1нс)`
      → true; `fc.advance(1нс)` → false, записи в карте нет;
      `noteWholeFileCancelHeld(0)` → `Live(0)` false; отметка другого FileID
      не затронута; `requireWholeFileHydration`:
      `scheduleWholeFileHydration(wholeFileJob(116, …))` → true → `Live(116)`
      false; задача в работе: повторная отметка + `scheduleWholeFileHydration`
      → false, `Live(116)` true (якорь). Проверка: DET, RACE. Ревью P2 —
      дополнительный тест `TestFetchWholeFileQueueFullKeepsCancelHeldMark`
      `[НОВЫЙ ТЕСТ]` (тот же файл): очередь полна (`wholeFileQueueCap`) →
      постановка отклонена (`result=drop reason=queue-full`), отметка жива;
      после освобождения слота успешная постановка снимает.
      Результат (20.12): тест добавлен (коммит bce9a924) - DET зелёный, RACE
      0 DATA_RACE; мутации m3, m4, m5 убиты им; отдельный тест очереди -
      `TestFetchWholeFileQueueFullKeepsCancelHeldMark` (м16).
- [x] 2.4 Тот же файл: `TestFetchWholeFileStopClearsCancelHeldMarks` `[НОВЫЙ
      ТЕСТ]` — по образцу `TestFetchWholeFileStopClearsResumeMarks`
      (:2662-2688): отметка → `Stop` → `p.wholeFileCancelHeld == nil`.
      Проверка: DET, RACE.
      Результат (20.12): тест добавлен (коммит bce9a924) - DET зелёный, RACE
      0 DATA_RACE; мутация m13 убита им.
- [x] 2.5 Тот же файл: `TestFetchWholeFileCancelHeldRejectIsNotEvent` `[НОВЫЙ
      ТЕСТ]` — сквозной путь по design.md «Testing»: полосы включены и
      опубликованы; `avRejectStore` на смещении 65536; задача «весь файл»
      поставлена; монолит `landMono(115, size, path)`; явная удержанная
      джоба (`cancelHoldJob`, 24 МиБ) через `handleFetchData` →
      `wholeFileCancelHeldLive(115)` true; повторный запрос `fetchJob(115,
      65536, 4096)` через `handleFetchData` → терминал отвергнут (Warn
      `FETCH_JOB fileID=115 … phase=completed … hresult=0x8007018e`), счётчики
      0/0, Warn `FETCH_AV_STALL` 0, Debug `… fileID=115 reason=cancel-held
      timeout_off=65536 timeout_len=4096 held=0s` ×1, записи паузы нет
      (`backoffOf(lanes, 115)`), Debug `FETCH_BACKOFF fileID=115: rejected
      outcome neutralized (cancel held 0s ago)` ×1, seen и land не сняты,
      счётчики `StatOf` и `Hydrate` не выросли, дождаться финальных записей
      FETCH-пробы обеих джоб. Контроль «отметка истекла»:
      `fc.advance(wholeFileCancelHeldTTL)` перед повторным запросом → пара
      поставлена, `landTickDone` → events 1, Warn ×1, запись паузы
      `attempts == 1`, строк `cancel-held` и `cancel held` 0. Проверка: DET,
      RACE.
      Результат (20.12): тест добавлен (основной подтест и контроль «отметка
      истекла») (коммит bce9a924) - DET зелёный, RACE 0 DATA_RACE; мутации
      m1, m2 убиты им.
- [x] 2.6 `pkg/cfprovider/fetch_lanes_antihang_test.go`:
      `TestFetchRejectedTerminalNeutralizedAfterHeldCancel` `[НОВЫЙ ТЕСТ]` —
      по образцу `TestFetchRejectedTerminalNeutralizedAfterConsumerGone`
      (:1102-1168), подтесты (а)–(д) по design.md «Testing»: (а) задание
      поставлено позже любой отметки «потребитель ушёл» → записи паузы нет,
      Debug `FETCH_BACKOFF fileID=113: rejected outcome neutralized (cancel held 0s ago)`
      ×1, `consumer gone mark set` ×0; (б) сама удержанная джоба (поставлена
      до отметки) → нейтрален; (в) существующая серия (attempts 2) не
      изменена отвергнутым терминалом, `completed`-терминал при живой отметке
      снимает запись (якорь); (г) срок истёк (`fc.advance(wholeFileCancelHeldTTL)`)
      → attempts 1, пауза 2 с, строк `cancel held` 0; (д) legacy FIFO —
      записей `FETCH_BACKOFF` 0 (якорь). В том же файле дополнить
      `TestFetchBackoffRecordTexts` третьей золотой строкой
      (`fetchBackoffHeldNeutralizedText(117795, 1500*time.Millisecond)` =
      `FETCH_BACKOFF fileID=117795: rejected outcome neutralized (cancel held 1.5s ago)`),
      две прежние проверки без изменений. Проверка: DET, RACE.
      Результат (20.12): тест добавлен, подтесты (а)-(з), третья золотая
      строка `TestFetchBackoffRecordTexts` (коммит bce9a924) - DET зелёный,
      RACE 0 DATA_RACE; мутации m4, m10, m11, m12, m14, m17, m18, m19 убиты
      ими.
- [x] 2.7 `pkg/cfprovider/fetch_wholefile_off_test.go` (тег `nowholefile`):
      `TestFetchWholeFileCancelHeldMarkNotSetByBuildTag` `[НОВЫЙ ТЕСТ]` — по
      образцу `TestFetchWholeFileCancelNotHeldByBuildTag`: отменённая явная
      джоба без задачи → ответ `StatusCloudFileRequestCanceled`,
      `wholeFileCancelHeldLive` false, `event=cancel-held` и
      `reason=cancel-held` ×0. Проверка: OFF.
      Результат (20.12): тест добавлен (коммит bce9a924) - OFF зелёный.
- [x] 2.8 Красный-до/зелёный-после. На дереве с группой 1 и группой 2, но БЕЗ
      группы 3, DET и OFF: красные ровно — 2.2 (а)–(г), (з) (пара ставится,
      в (з) событие сразу), 2.3 («новая задача снимает отметку»), 2.4
      (`wholeFileCancelHeld != nil` после `Stop`), 2.5 (основной подтест:
      отметки после реального удержания нет — событие тиком и запись паузы),
      2.6 (а), (б) (запись паузы появляется); зелёные и в этом состоянии
      (якоря) — 2.1, 2.2 (д), (е), (ж), 2.3 (остальные проверки), 2.5
      (контроль «отметка истекла»), 2.6 (в), (г), (д), 2.7. После группы 3 —
      DET, OFF, RACE, TEST зелёные. Вывод зафиксировать здесь.
      Результат (20.12): зафиксировано - текст выше (отклонение: 2.6 (в)
      красный и до группы 3); ревью итерации 1-2 подтвердило.

      Результат (красный-до, DET): красные — 2.2 (а) «повторный запрос
      подавлен…» (строк подавления 0, пара ставится, seen/land сняты), (б)
      «отвергнутая джоба явной сеансной гидратации…» (строк 0, пара), (в)
      «ещё две отвергнутые джобы…» (строк 0 вместо 3), (г) «отвергнутая
      удержанная джоба…» (строк 0, пара), (з) «снимок монолита без пути…»
      (events=1 — событие сразу); 2.3 `TestWholeFileCancelHeldMark` (единственная
      ошибка — «постановка новой задачи „весь файл“ не сняла отметку»,
      остальные проверки зелёные); 2.4 `TestFetchWholeFileStopClearsCancelHeldMarks`
      (`map[101:…] != nil` после `Stop`); 2.5 основной подтест
      «отвергнутый повторный запрос…» (после удержания отметки нет), контроль
      «отметка истекла» зелёный; 2.6 (а) «задание позже отметки…» и (б)
      «сама удержанная джоба…» (запись паузы появляется). Зелёные якоря:
      2.1, 2.2 (д), (е), (ж), 2.6 (г), (д), 2.7, TestFetchBackoffRecordTexts
      (третья строка). OFF: красные — 2.3 (та же ошибка) и 2.4; зелёные —
      2.1 и 2.7; 2.5 в OFF скипается (`requireWholeFileHydration`), 2.2/2.6
      под регулярку OFF (`WholeFile|AVScanPairHeld`) не попадают. Отклонение
      от списка выше: 2.6 (в) «существующая серия не изменена…» красный и в
      этом состоянии (attempts 2→3) — подтест проверяет ровно нейтрализацию
      отвергнутого исхода (группа 3.5): без неё отвергнутый терминал доходит
      до `noteOutcome` и растит серию, поэтому якорем быть не может; после
      группы 3 (в) зелёный и убивает m12. После группы 3 — DET, OFF, RACE,
      TEST зелёные (прогоны в 3.6).

## 3. Встраивание (design.md «Эскизы кода», решения D1–D5)

- [x] 3.1 `pkg/cfprovider/fetch.go`, `readFetchPortioned`, ветвь удержания
      (:1385-1390): при истинном `holdWholeFileCancel(job)` — вызов
      `p.noteWholeFileCancelHeld(job.FileID)` на каждом применении
      удержания, до условия `if !held`; Debug-запись `event=cancel-held` —
      по-прежнему одна на обслуживание; ветка ответа отменой без изменений.
      Проверка: BUILD, VET; DET 2.5 зелёный; RACE.
      Результат (20.12): встроено (коммит bce9a924) - BUILD, VET, DET 2.5,
      RACE зелёные.
- [x] 3.2 `pkg/cfprovider/fetch_wholefile.go`, `enqueueWholeFileTask`
      (:322-324): в ветви успешного `select` — после регистрации
      `wholeFileInflight` — `delete(p.wholeFileCancelHeld, job.FileID)` с
      комментарием (по nil-карте — no-op); при отказе постановки (задача
      файла в работе, очередь полна) отметку не трогать — снятие только
      поставленной задачей (ревью P2). Проверка: BUILD, VET; DET 2.3 зелёный;
      DET `TestFetchWholeFileQueueFullKeepsCancelHeldMark` зелёный.
      Результат (20.12): встроено (коммит bce9a924) - delete перенесён в
      ветвь успешного select по ревью P2; BUILD, VET, DET 2.3 зелёные.
- [x] 3.3 `pkg/cfprovider/provider.go`, `Stop`, секция `wholeFileMu`
      (:925-926): `p.wholeFileCancelHeld = nil`; комментарий блока дополнить
      одним предложением. Проверка: BUILD, VET; DET 2.4 зелёный; RACE.
      Результат (20.12): встроено (коммит bce9a924) - BUILD, VET, DET 2.4,
      RACE зелёные.
- [x] 3.4 `pkg/cfprovider/avstall.go`, `noteAVScan` (:476-566): до захвата
      `w.mu` — чтение отметки `wholeFileCancelHeldLive(av.fileID)` только
      для джоб формы второй половины пары (`av.hrFail`, `av.hresult ==
      hresultCancelResponseRejected`, `!av.cancelled`); в ветви
      `avScanStall` — первой строкой: отметка жива → `w.mu.Unlock()`,
      Debug-запись `avScanPairHeldSuppressedText(av.fileID, av.off, av.leng,
      heldFor)`, возврат — до снятия `seen`/`land`, до учёта и до
      `w.pair`. Тело ветви после этой проверки, `avScanClassify`, ветви
      монолита и `default` — без изменений. Комментарий ветви дополнить.
      Проверка: BUILD, VET; DET 2.2, 2.5 зелёные; RACE; существующие
      `TestAVScanPairFileGone`, `TestAVScanPairOneRequirementOneEvent`,
      `TestAVScanPairStopNoEmission`, `TestAVScanPairNoSyncIOOnAnswerPath`,
      `TestAVScanClassify` — без правок.
      Результат (20.12): встроено (коммит bce9a924) - BUILD, VET, DET
      2.2/2.5, RACE зелёные; `TestAVScanPairFileGone`,
      `…OneRequirementOneEvent`, `…StopNoEmission`, `…NoSyncIOOnAnswerPath`,
      `TestAVScanClassify` - без правок и зелёные (ревью).
- [x] 3.5 `pkg/cfprovider/fetch.go`, `noteFetchOutcome` (:483-490): выход
      при `p.fetchLanesPtr.Load() == nil` до чтения отметки; исход
      `fetchOutcomeRejected` и живая отметка → Debug-запись
      `fetchBackoffHeldNeutralizedText` и возврат без `noteOutcome`;
      прочие исходы — прежний вызов `l.noteOutcome(job.FileID, out,
      job.QueuedAt)`. `fetchOutcomeOf` не менять. Проверка: BUILD, VET;
      DET 2.5, 2.6 зелёные; RACE; `TestFetchRejectedTerminalNeutralizedAfterConsumerGone`,
      `TestFetchOutcomeOf`, `TestFetchLanesConsumerGone*` — без правок.
      Результат (20.12): встроено (коммит bce9a924) - BUILD, VET, DET
      2.5/2.6, RACE зелёные;
      `TestFetchRejectedTerminalNeutralizedAfterConsumerGone`,
      `TestFetchOutcomeOf`, `TestFetchLanesConsumerGone*` - без правок
      (ревью).
- [x] 3.6 DET, OFF, RACE, TEST — зелёные; красный-до → зелёный-после
      зафиксирован (2.8). GOFMT по девяти файлам — пусто.
      Результат (20.12, ревью итерации 2): BUILD (оба набора тегов) и VET -
      exit 0; TEST - cfapi ok 0,5 с, cfprovider ok 34,2 с; DET 27 PASS / 0
      FAIL; OFF 0 FAIL; RACE (`-count=3`) ok 6,2 с; GOFMT по девяти LF-копиям
      - пусто.

## 4. Сверка

- [x] 4.1 Мутации (design.md «Testing», m1–m15): каждая убита указанным
      тестом и откачена; вывод зафиксировать здесь. Существующие тесты —
      без правки ожиданий.
      Результат (20.12): мутации m1-m19 - см. выше; m16 и m19 перепроверены
      оркестратором (покраснение и побайтовое восстановление).

      Результат: все 15 мутаций применялись по одной, каждая убита указанным
      тестом (m1 — 2.2 (а)–(г), (з) + 2.5; m2 — 2.5; m3 — 2.3 «в момент
      срока»; m4 — 2.3 + 2.2 (д) + 2.6 (г); m5 — 2.3 «не сняла отметку»;
      m6 — 2.2 (а) landHold; m7 — 2.2 (а) landPairHold; m8 — 2.2 (а) уровень
      записи [warning], вариант «в тексте есть FETCH_AV_STALL» убивается
      2.1; m9 — 2.1; m10 — 2.6 (а), (б); m11 — 2.6 (д) (записей FETCH_BACKOFF
      1 вместо 0); m12 — 2.6 (в) «completed не снял»; m13 — 2.4; m14 — 2.6
      (б); m15 — 2.2 (з)), и откачена: `git diff HEAD --numstat` по пяти
      продакшен-файлам вернулся к номиналу change (31/23,4/9/63/8 добавленных
      строк), маркеров мутаций в дереве нет. Существующие тесты — без правки
      ожиданий. Ревью (P2, P3-2/3/5) — четыре дополнительные мутации, каждая
      убита и откачена: m16 — снятие отметки до `select` (и при queue-full):
      красен `TestFetchWholeFileQueueFullKeepsCancelHeldMark`
      («отметка снята отклонённой queue-full постановкой»); m17 —
      нейтрализация только при ненулевом `QueuedAt`: красен подтест «задание
      без момента постановки — нейтрален»; m18 — нейтрализация и Abandoned
      (`out != fetchOutcomeOK`): красен подтест «исход Abandoned при живой
      отметке — серия растёт» (серия 1 вместо 2); m19 — обход раннего
      возврата в `noteFetchOutcome`: красен подтест «обе отметки живы — одна
      строка cancel held» (вторая запись `neutralized (consumer gone`)
      и соседние.
- [x] 4.2 `git diff c858f461 --stat -- pkg/ cmd/` — изменены только:
      `pkg/cfprovider/fetch_wholefile.go`, `fetch.go`, `avstall.go`,
      `fetch_lanes.go`, `provider.go`, `avstall_land_test.go`,
      `fetch_wholefile_test.go`, `fetch_wholefile_off_test.go`,
      `fetch_lanes_antihang_test.go`. `git diff c858f461 -- pkg/cfapi pkg/meta pkg/fs pkg/cfprovider/fetch_diagnostics.go pkg/cfprovider/fetch_run.go pkg/cfprovider/fetch_aggregator.go pkg/cfprovider/hydration.go pkg/cfprovider/events_apply.go go.mod go.sum openspec/specs/`
      — пусто.
      Результат (20.12): см. текст выше - ровно девять файлов, второй diff
      пуст (числа обновлены по итоговому диффу).

      Результат: `git diff c858f461 --stat -- pkg/ cmd/` — ровно девять
      перечисленных файлов (продакшен: avstall.go +31, fetch.go +23/−4,
      fetch_lanes.go +9, fetch_wholefile.go +63, provider.go +8; тесты:
      avstall_land_test.go +225, fetch_wholefile_test.go +309 к HEAD,
      fetch_wholefile_off_test.go +52, fetch_lanes_antihang_test.go +254 к
      HEAD — против c858f461 тестовые файлы несут ещё правки самой линии);
      второй diff (cfapi/meta/fs/диагностика/go.mod/go.sum/openspec/specs) —
      0 строк.
- [x] 4.3 `grep -n "noteWholeFileCancelHeld\|wholeFileCancelHeldLive" pkg/cfprovider/*.go`
      — определения в `fetch_wholefile.go`; продакшен-вызовы: `fetch.go` ×2
      (ветвь удержания, `noteFetchOutcome`), `avstall.go` ×1 (`noteAVScan`);
      `grep -n "delete(p.wholeFileCancelHeld" pkg/cfprovider/*.go` —
      `enqueueWholeFileTask`, `wholeFileCancelHeldLive`;
      `grep -n "wholeFileCancelHeld" pkg/cfprovider/provider.go` — поле и
      одна строка в `Stop`;
      `git diff c858f461 -- pkg/cfprovider/avstall.go | grep "^[-+].*avScanClassify"`
      — пусто;
      `git diff c858f461 --numstat -- pkg/cfprovider/fetch_lanes.go` — один
      hunk только с добавленными строками (функция
      `fetchBackoffHeldNeutralizedText` с комментарием), удалённых строк 0.
      Результат (20.12): см. текст выше - grep-критерии сходятся, ссылки на
      строки обновлены по bce9a924.

      Результат: определения отметок — только `fetch_wholefile.go`
      (`noteWholeFileCancelHeld` :461, `wholeFileCancelHeldLive` :485);
      продакшен-вызовы — `fetch.go` ×2 (ветвь удержания :1405,
      `noteFetchOutcome` :497), `avstall.go` ×1 (`noteAVScan` :490);
      `delete(p.wholeFileCancelHeld…` — три: `enqueueWholeFileTask` :349 (ветвь успешного select — ревью P2),
      `wholeFileCancelHeldLive` :499 и чистка срока внутри
      `noteWholeFileCancelHeld` :475 (снятие сроком по design.md D2/J6);
      `provider.go` — поле :125 и одна строка в `Stop` :934; diff avstall.go
      по `avScanClassify` — 0 строк; `fetch_lanes.go` — numstat 9/0.
- [x] 4.4 `grep -n "reason=cancel-held\|cancel held" pkg/cfprovider/*.go` —
      форматные строки только в `avstall.go` и `fetch_lanes.go` (по одной) и
      в тестах; ни одна новая форматная строка не содержит `FETCH_AV_STALL`,
      `[progress]`, `fetch-watchdog`, `fetch-first-byte`;
      `grep -n "FETCH_AV_STALL fileID=%d path=%s size=%d monolith_off=0" pkg/cfprovider/avstall.go`
      — одна строка (формат без изменений).
      Результат (20.12): см. текст выше.

      Результат: форматные строки `reason=cancel-held` / `cancel held` — по
      одной в `avstall.go` (:1157, подавление пары) и `fetch_lanes.go` (:197,
      нейтрализация), остальные совпадения grep — тесты; новые форматные
      строки без `FETCH_AV_STALL`, `[progress]`, `fetch-watchdog`,
      `fetch-first-byte` (совпадения grep по этим подстрокам в проде — только
      прежние комментарии и формат маркера очереди); формат
      `FETCH_AV_STALL fileID=%d path=%s size=%d monolith_off=0` — одна строка.
- [x] 4.5 Тела требований дельты — не длиннее 500 символов (MODIFIED
      «Событие пары подтверждается наличием файла», ADDED «Отвергнутый
      ответ после удержанной отмены»); в артефактах change нет CJK-символов:
      `grep -rnP "[\x{3000}-\x{303F}\x{4E00}-\x{9FFF}\x{FF00}-\x{FFEF}]" openspec/changes/fix-cfapi-avstall-reject-after-hold/`
      — пусто. После кода сверить design.md (Architectural Context,
      Component Map, Testing) с деревом; расхождения — правкой design.md.
      Результат (20.12): тела дельты - 474 и 419 символов (<= 500); CJK в
      артефактах - 0; design.md сверен с деревом по bce9a924 (эскиз
      `enqueueWholeFileTask`, Component Map, Testing - по ревью P2);
      `openspec validate --strict` - valid.

## 5. Документация

- [x] 5.1 `docs/en/deployment/agio-drive-antivirus-exclusion.md`, раздел
      Limits, пункт «When the whole-file request has already been answered
      and the application …» (:170-194): заменить выделенный фрагмент
      «(2) until the AV-stall detector is taught to tell these rejections
      from an antivirus scan, each of them is also reported as
      `FETCH_AV_STALL … basis=whole-file-fetch-answered-then-request-timeout`
      (an informational line) and counted by the `AV stall: events=` line of
      the engine status — no Defender exclusion is needed in this case.»
      на текст (английский, как документ; свёрнут по ширине абзаца):
      «(2) the engine does not mistake these rejections for an antivirus
      stall: for 2 minutes after the last held portion of a request of the
      file, a rejected request of that file is neither reported as
      `FETCH_AV_STALL` nor counted in the `AV stall: events=` line of the
      engine status, and it does not start or extend the file pause. The
      verbose serve log shows one Debug line `av-stall: request timeout pair,
      event suppressed` with `reason=cancel-held` and one Debug line
      `FETCH_BACKOFF … rejected outcome neutralized (cancel held … ago)` per
      rejected request. No Defender exclusion is needed in this case.» В
      соседнем пункте списка подавлений пары («The same rule applies to the
      pair basis …», :216-226) после предложения про `reason=path-gone` или
      `reason=file-replaced` добавить одно предложение: «A request repeated
      by the platform after a held cancellation of the same file is not
      reported either (the same Debug line with `reason=cancel-held`).»
      Проверка: `grep -c "reason=cancel-held" docs/en/deployment/agio-drive-antivirus-exclusion.md`
      — 2; `grep -c "until the AV-stall detector is taught" docs/en/deployment/agio-drive-antivirus-exclusion.md`
      — 0; `git diff c858f461 --stat -- docs/` — только этот файл.
      Результат (20.12): пункт Limits переписан, в списке подавлений пары
      добавлено предложение; `reason=cancel-held` - 2, «until the AV-stall
      detector is taught» - 0; добавленные строки <= 79 символов (ревью);
      `git diff HEAD --stat -- docs/` - только этот файл.

## 6. Стенд (Windows 26300) — гейты приёмки

Сборка — линия с итерацией 3 и этим change. Замена бинарника и рестарт
движка — только по объявлению; гейты — на свежем serve (счётчик
`av-stall.txt` с момента запуска). Условия, ожидания и разбор журнала —
design.md «Stand Gates». Красный-до зафиксирован сеансом v8 (K19–K24).

- [x] 6.1 **G1 — W5ka** (`gates-wholefile2.ps1 -Only W5ka`): Check 2 PASS
      (Flush ≤ 160 с без ошибки, `allocEnd == 256 МиБ`); по журналу движка
      `--verbose` по FileID файла: `FETCH_WHOLE_RESUME … event=cancel-held`
      ≥ 1; `FETCH_AV_STALL` — 0; `[progress] av-stall:` — 0; число строк
      `av-stall: request timeout pair, event suppressed fileID=<id> reason=cancel-held`
      равно числу терминалов `FETCH_JOB fileID=<id> … hresult=0x8007018e`
      без `cause=filter-cancel`; значения `held=` — записать; каждая
      отвергнутая джоба файла имеет одну строку `FETCH_BACKOFF fileID=<id>:
      rejected outcome neutralized`, среди них есть `(cancel held …)`.
      Результат (20.12, v9 `1.5.0+20261220.c81c7150`, ручной serve --verbose
      07:16-07:55, gates/int2c-int2m-w5ka3-071643.log и …-071817.log):
      SUMMARY PASS=3 FAIL=0 в обоих прогонах, форма S1 (cancelHeld 1 и 3;
      явные джобы completed, result=ok, armed 0); повторная правка после
      убийства редактора - Flush 12 418 и 16 454 мс, allocEnd 256 МиБ. Разбор
      журнала f1check.ps1 (int2m-f1check.out; повторно по полному журналу
      сеанса - SUMMARY v9F1-full pass=4 fail=0): файлов с удержанием 5, строк
      cancel-held 12, отвергнутых терминалов 0x8007018e без filter-cancel по
      этим файлам 9, строк подавления reason=cancel-held 9 (неподавленных 0,
      подавлений без отвергнутой джобы 0), FETCH_AV_STALL 0, `[progress]
      av-stall:` 0, FETCH_BACKOFF `rejected outcome neutralized (cancel held
      ...)` 9 (расхождений 0). По файлам: 136194 held=1 rejected=3
      suppressed=3; 136196 held=3 rejected=3 suppressed=3; 136198 held=2
      rejected=1 suppressed=1; 136201 held=3 rejected=1 suppressed=1; 136204
      held=3 rejected=1 suppressed=1.
- [x] 6.2 **G2 — серия и status**: W5ka ×3–4 эпизода на одном serve, затем
      `clouddrive status` → `AV stall:   none`.
      Результат (20.12, v9 `1.5.0+20261220.c81c7150`, тот же serve): 5
      эпизодов с удержанием на одном serve (W5ka ×2, W5kaR ×2, W5kaM);
      `clouddrive status` после эпизодов - «AV stall: none» (f1check со
      status - SUMMARY v9F1-status pass=5 fail=0); строк `[progress]
      av-stall:` за весь сеанс 0. Сеанс v9b 08:10-08:29 (тот же бинарник):
      ещё 3 файла с удержанием (W5kaL ×2, W5kaS), status в конце - «AV stall:
      none» (SUMMARY v9bF1-status pass=4 fail=0). Файл состояния app-режима
      av-stall.txt после сеансов: events=0, files=0.
- [x] 6.3 **G3 — s12p6**: PASS 3/0, в том числе clause `status → none`.
      Результат (20.12, v9 `1.5.0+20261220.c81c7150`,
      gates/int2c-int2m-s12p6-072549.log, 07:25:51-07:30:55): SUMMARY PASS=3
      FAIL=0, в том числе clause «`status` reports AV stall: none» - PASS
      после пяти эпизодов с удержанием того же serve; подавление пары ровно
      одно reason=path-gone. На v8 тот же гейт давал FAIL 2/1 по status
      (ложные события K24).
- [x] 6.4 **G4 — головы W5kaM/W5kaL/W5kaR**: clause `avStall=0` PASS во
      всех головах.
      Результат (20.12, v9 `1.5.0+20261220.c81c7150`): сеанс 07:16-07:55 -
      W5kaR ×2 (gates/int2c-int2m-w5kar-071955.log, …-072142.log) и W5kaM
      (…-w5kam-072343.log): форма S1, cancelHeld 2/3/3, avStall=0,
      watchdog=0, SUMMARY PASS=4 FAIL=0 каждый. Сеанс v9b 08:10-08:29 - W5kaL
      (gates/int2c-int2n-w5kal-081050.log): оба эпизода (3 и 15 мин) - форма
      S1, avStall=0, SUMMARY PASS=2 FAIL=0; W5kaS (…-w5kas-081411.log):
      SUMMARY PASS=1 FAIL=0. Clause avStall=0 PASS во всех головах.
- [x] 6.5 **G5 — tail check** (`tailcheck.ps1` после эпизода): чтение 64
      КиБ, mmap, правка внутри отвергнутой части — без ошибки, `FETCH_DATA`
      по файлу 0, как на v8.
      Результат (20.12, v9 `1.5.0+20261220.c81c7150`,
      gates/int2c-int2m-w5kar-071955.log, …-072142.log, …-w5kam-072343.log):
      tail check PASS 3/0 в каждом из трёх эпизодов с отвергнутым повторным
      запросом (явная джоба 4 КиБ): чтение 64 КиБ внутри отвергнутой части
      чужим процессом 353, 303 и 292 мс, md5 = эталон; mmap всего файла ok за
      356, 352 и 359 мс; правка внутри отвергнутой части - Flush 2, 2 и 1 мс
      без ошибки, alloc = 256 МиБ; FETCH_DATA по файлу во всех окнах 0. В
      сеансе v9b (W5kaL ×2, W5kaS) отвергнутых повторных запросов не было -
      проверка N/A.
- [x] 6.6 **G6 — регрессии**: s12 (9 проверок), s11, av — как на v8;
      `FETCH_AV_STALL` — только по настоящим парам S12.
      Результат (20.12, v9 `1.5.0+20261220.c81c7150`, тот же serve): s12 -
      SUMMARY PASS=8 FAIL=0 (gates/int2c-int2m-s12-073056.log; 8 проверок
      вместо 9: в S12a landing watch завершился до удаления - INFO гейта,
      ветвь «файл исчез» упражнялась в s12p6; status до и после - «AV stall:
      none»); av - SUMMARY avstall pass=8 fail=0 (…-av-075103.log; S5 status:
      none); S11 - PASS=3 FAIL=0 (…-s11-075332.log); pinmix PASS 12/0
      (…-pinmix-075430.log). FETCH_AV_STALL за весь журнал сеанса - 0 (на v8
      - 3 ложные), строк reason=cancel-held в окнах S12 - 0 (удержаний там
      нет).
- [x] 6.7 Результаты гейтов — в этом разделе и в design.md «Stand Gates»;
      значения `held=` — в design.md Open Questions O1; если встретился
      возраст больше 60 с — сообщить оркестратору до архивации (срок
      `wholeFileCancelHeldTTL` пересматривается).
      Результат (20.12): результаты гейтов - в «Результат» задач 6.1-6.6 и в
      design.md «Stand Gates»; значения held= (9 замеров, сеанс 07:16-07:55):
      1.02s, 3.571s, 5.474s, 6.399s, 6.556s, 6.672s, 9.75s, 9.833s, 10.108s -
      максимум 10.108 с, возрастов больше 60 с не встретилось (в сеансе v9b
      подавлений не было - замеров нет); срок `wholeFileCancelHeldTTL`
      остаётся 2 мин. Полные журналы сеансов и app-smoke - в
      integration-2-results.md (Temp/jfs-build).

## Definition of Done

- [x] `GOWORK=off CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .` — успех (с `,nowholefile` — тоже).
      Результат (20.12): BUILD exit 0 для обоих наборов тегов (кодер, ревью
      итерации 1-2).
- [x] `GOWORK=off CGO_ENABLED=0 go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...` — без замечаний.
      Результат (20.12): VET exit 0 для обоих наборов тегов (cfapi,
      cfprovider, cmd).
- [x] `GOWORK=off CGO_ENABLED=0 go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/` — зелёные.
      Результат (20.12): pkg/cfapi ok, pkg/cfprovider ok (ревью итерации 2:
      0,500 с / 34,198 с).
- [x] DET, OFF и RACE — зелёные; красный-до зафиксирован по задаче 2.8;
      мутации m1–m15 убиты (задача 4.1).
      Результат (20.12): DET 27 PASS / 0 FAIL; OFF 0 FAIL; RACE ok 0
      DATA_RACE; красный-до - задача 2.8; мутации m1-m19 убиты (4.1).
- [x] `gofmt -l` по девяти изменённым `.go`-файлам — пусто.
      Результат (20.12): по LF-копиям девяти файлов - пусто.
- [x] `golangci-lint run --build-tags cfapionly,nosqlite,nogspt,nogateway,nowebdav --new-from-rev=c858f461 ./pkg/cfapi/... ./pkg/cfprovider/...` — без новых замечаний по диффу change.
      Результат (20.12): `--new-from-rev=HEAD` - 0 issues.
- [x] Существующие тесты зелёные без правки ожиданий: `TestAVScanClassify`,
      `TestServeFetchJobNotifiesAVScan`, `TestAVScanPairFileGone`,
      `TestAVScanPairOneRequirementOneEvent`, `TestAVScanPairStopNoEmission`,
      `TestAVScanPairNoSyncIOOnAnswerPath`, `TestWholeFileCancelHold`,
      `TestFetchWholeFileCancelHeld*`, `TestFetchWholeFileCancelNotHeld*`,
      `TestFetchLanesConsumerGone*`,
      `TestFetchRejectedTerminalNeutralizedAfterConsumerGone`,
      `TestFetchOutcomeOf`; единственная правка существующего теста —
      дополнение `TestFetchBackoffRecordTexts` третьей проверкой.
      Результат (20.12, ревью): перечисленные тесты без правок и зелёные;
      единственная правка существующего теста - третья проверка
      `TestFetchBackoffRecordTexts`.
- [x] Задачи 4.2–4.5 (сверка границ и grep-критерии) выполнены.
      Результат (20.12): выполнены - тексты «Результат» в задачах 4.1-4.5
      (числа обновлены по итоговому диффу).
- [x] Задача 5.1 (документация) выполнена.
      Результат (20.12): выполнена.
- [x] Стенд-гейты 6.1–6.6 пройдены; результаты — в задаче 6.7 и design.md
      «Stand Gates».
      Результат (20.12): G1-G6 пройдены на v9 (сеансы 07:16-07:55 и
      08:10-08:29) - задачи 6.1-6.6.
- [x] `openspec validate fix-cfapi-avstall-reject-after-hold --strict` — без
      предупреждений о длине тел; запускает оркестратор.
      Результат (20.12): valid; единственное сообщение - INFO о порядке
      архивации (MODIFIED «Событие пары подтверждается наличием файла»
      применяется после архивации fix-cfapi-av-scan-stall), предупреждений о
      длине тел нет.

## Workflow follow-up

- `openspec validate fix-cfapi-avstall-reject-after-hold --strict` — запускает
  оркестратор после записи артефактов. Пока `fix-cfapi-av-scan-stall` не
  архивирован, MODIFIED адресует требование, которого нет в SoT, — возможна
  диагностика «not found» / INFO; она снимается архивацией базового change
  раньше настоящего (design.md «Структура дельты»).
- Порядок архивации: `fix-cfapi-av-scan-stall` → настоящий change;
  `fix-cfapi-whole-file-resume` и `fix-cfapi-backoff-after-interrupted-hydration`
  — в любом порядке относительно настоящего (заголовки дельт не
  пересекаются); циклов нет.
- После реализации и ревью — `openspec archive fix-cfapi-avstall-reject-after-hold --yes`.
- Вопросы design.md (Open Questions O1–O3) — оркестратору и владельцу:
  значения `held=` и срок отметки; уточнение WHEN сценария «Отметка действует
  только на задания до неё» в дельте backoff при её следующей правке; сброс
  счётчика `av-stall.txt` без перезапуска serve.
