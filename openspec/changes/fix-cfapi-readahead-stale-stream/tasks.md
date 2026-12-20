# Tasks: fix-cfapi-readahead-stale-stream

Ссылки: мотивация — `proposal.md`, требования — `specs/domain-cfapi-provider/spec.md`,
устройство и полные тексты функций — `design.md` (раздел Key Code Blocks).
Все производственные файлы ниже имеют `//go:build windows`.

Все команды — из корня worktree
`C:/Users/iobukhov/github/juicefs.worktrees/feature/fix-cfapi-readahead-stale-stream`,
Windows. Обозначения:

- `T` = `cfapionly,nosqlite,nogspt,nogateway,nowebdav` — теги движка.
- Имена новых тестов совпадают со строками `Verified-by` спеки один в один;
  менять их без правки спеки нельзя.
- Владение файлами (для параллельных исполнителей): `pkg/cfprovider/fetch_aggregator.go`
  правит ТОЛЬКО исполнитель задач 1.1–1.5 (строго по порядку — задачи опираются
  друг на друга); `pkg/cfprovider/fetch_diagnostics.go` — задача 1.6;
  `pkg/cfprovider/ingest.go` — задача 1.7 (одна функция); тесты — раздел 2
  (один новый файл). Существующие тесты не переписываются. Итерация ревью 2 —
  раздел 5: задача 5.1 правит `serveCovered` в `fetch_aggregator.go` (тот же
  исполнитель, что 1.1–1.5, и только после них), 5.2 — новый тестовый файл.
- Конвенции: комментарии на русском, как вокруг; фигурные скобки всегда; без
  env-переключателей и флагов; `pkg/meta`, `pkg/vfs`, `pkg/chunk`, `pkg/fs` не
  трогать (прямых обращений к Redis нет, компакция не затрагивается).

## 1. Реализация

Файл `pkg/cfprovider/fetch_aggregator.go`, если не указано иное. Тексты
функций — целиком в design.md; номера блоков ниже — номера подразделов раздела
Key Code Blocks.

- [x] 1.1 Константы, опции, счётчики, поля (design.md, блоки 1–2).
  Добавить `fetchAggFirstTouchBytes`, `fetchAggFirstTouchMaxJob`,
  `fetchAggRewindCooldown`, `fetchAggRewindLogInterval` в `const`-блок после
  `fetchAggFillWait`; `aggResetDehydrate` в перечень причин (:156-165);
  `aggRewindBackward` отдельной константой; поля `aggOptions.firstTouchBytes`/
  `rewindCooldown`/`rewindLogEvery` (+ `defaultAggOptions`, нормализация в
  `newFetchAggregator`); `aggStats.FirstTouches`/`Rewinds` (+ `snapshot`);
  атомики `fetchAggregator.firstTouches`/`rewinds`; `aggWindow.seqEnd`/`touched`;
  `aggFile.rewoundAt`/`rewindLoggedAt`; `seqEnd: -1` в литерале окна
  `newWindowLocked`.
  Проверка: `CGO_ENABLED=0 go build -tags T ./pkg/cfprovider/`.
- [x] 1.2 Новые функции (design.md, блоки 3–4 и 7–8): `noteSeq`,
  `rewindDueLocked`, `rewindLocked`, `fillDueLocked`, `resetIno`;
  `resetByIno` становится обёрткой над `resetIno(ino, aggResetFileChange)`
  (тело прежнее переносится в `resetIno`).
  Проверка: `CGO_ENABLED=0 go build -tags T ./pkg/cfprovider/` (функции пока
  не вызываются — допустимы `unused`-предупреждения lint до задачи 1.3).
- [x] 1.3 `serveCovered` — заменить функцию целиком (design.md, блок 5):
  hit-путь получает `noteSeq` и запуск фона по `fillDueLocked`; ветка
  «инертное окно» отделена от ветки «фон живёт»; ветка `f.filling` выполняет
  перенос по `rewindDueLocked` и обслуживает джобу синхронным продлением;
  комментарий блока `awaitFillFront` сохраняется дословно.
  Проверка: `CGO_ENABLED=0 go build -tags T ./pkg/cfprovider/`.
- [x] 1.4 `extendWindow` — заменить функцию целиком (design.md, блок 6):
  `noteSeq` в обоих попаданиях и после чтения; перенос по `rewindDueLocked`
  до I/O; first-touch (`readEnd`) с ограничением концом окна; эмиссия записи о
  переносе после Unlock.
  Проверка: `CGO_ENABLED=0 go test -tags T -run 'TestFetchAgg' ./pkg/cfprovider/ -count=1`
  — все существующие `TestFetchAgg*` зелёные без правок.
- [x] 1.5 `afterServed` — заменить функцию целиком (design.md, блок 7):
  предикат `fillDueLocked` (новое подтверждение intent — синхронный чанк и
  фон; ранее подтверждённый intent — только фон).
  Проверка: `CGO_ENABLED=0 go test -tags T -run 'TestFetchAgg' ./pkg/cfprovider/ -count=1`.
- [x] 1.6 Диагностика — `pkg/cfprovider/fetch_diagnostics.go` (design.md,
  блок 10): `fetchAggStreamRewindText`; `fetchAggSummaryText` с `firstTouch=`
  и `rewinds=` в хвосте; комментарий `fetchAggResetText` дополнить `dehydrate`.
  Проверка: `CGO_ENABLED=0 go build -tags T ./pkg/cfprovider/`.
- [x] 1.7 Сброс на дегидратацию — `pkg/cfprovider/ingest.go`, `notifyDehydrate`
  (design.md, блок 9): в `defer` после `AnswerDehydrate` —
  `if p.fetchAgg != nil { p.fetchAgg.resetIno(job.FileID, aggResetDehydrate) }`;
  комментарий над функцией переписать: дополнить абзацем «ЕДИНСТВЕННОЕ
  действие провайдера — сброс состояния агрегации файла ПОСЛЕ ACK»
  (design.md, блок 9).
  Проверка: `CGO_ENABLED=0 go test -tags T -run 'TestNotifyDehydrate' ./pkg/cfprovider/ -count=1`
  — существующие `TestNotifyDehydrateAcksSuccessOnce` и
  `TestNotifyDehydrateReadOnlyStillAcks` зелёные без правок.

## 2. Тесты (unit, без cldapi.dll)

Новый файл `pkg/cfprovider/fetchagg_stream_test.go`: заголовок Apache 2.0
(шаблон — `main.go`), `//go:build windows` и `// +build windows`, аннотация
`// mutate_test_job_number: N` — N очередной свободный по
`grep -rn mutate_test_job_number --include=*_test.go .` на момент реализации
(на линии @311d27d4 заняты 1–17 и 23–26; пропуски 18–22 не занимать; 27–31
зарезервированы change `fix-cfapi-av-scan-stall` на другой ветке, которая
вольётся в ту же линию, — брать с 32, если grep не покажет иного). Харнесс —
существующий без правок: `aggTestBackend`,
`aggTestFile` (`setGate`, `preadCalls`, `bytesRead`, `closeCalls`),
`aggServe`, `aggState`, `aggBuffers`, `patternBytes`, `waitFor`,
`logCapture` (`provider_test.go`), `notifyJournalTestProvider` (`ingest_test.go`).
Хук лога — базовая линия и разность (`hook.count`): хуки пакета не снимаются.

Свои помощники в новом файле (design.md, Tests): `aggStreamWin`, `aggStreamSnap`
и

```go
// aggStream — снимок состояния потока файла (белый ящик, под a.mu).
func aggStream(a *fetchAggregator, key int64) aggStreamSnap {
	a.mu.Lock()
	defer a.mu.Unlock()
	f, ok := a.files[key]
	if !ok {
		return aggStreamSnap{fillWin: -1}
	}
	s := aggStreamSnap{exists: true, cursor: f.cursor, filling: f.filling, fillWin: -1}
	if f.fillWin != nil {
		s.fillWin = f.fillWin.off
	}
	for _, w := range f.windows {
		s.windows = append(s.windows, aggStreamWin{off: w.off, end: w.off + w.size, filled: w.filled, seqEnd: w.seqEnd, touched: w.touched, dead: w.dead, refs: w.refs})
	}
	return s
}

// aggCursor — курсор файла (под a.mu); -1 — состояния нет.
func aggCursor(a *fetchAggregator, key int64) int64 {
	s := aggStream(a, key)
	if !s.exists {
		return -1
	}
	return s.cursor
}
```

Во всех тестах: `a := newFetchAggregator(opt)`, `t.Cleanup(a.resetAll)`,
`backend := &aggTestBackend{files: map[string][]byte{…: patternBytes(n)}}`,
джобы — `aggServe(a, backend, path, key, ino, off, length)`; данные каждой
джобы сверяются с `backend.files[path]` байт-в-байт.

- [x] 2.1 `TestFetchAggStaleCursorLazyReaderGetsFill` — регрессия F2 (красный
  на текущем коде). Файл 48 МиБ, `key = ino = 96`. «Явная гидратация»: джобы
  `len = 1 МиБ` с `off = 0, 8, 16, 24, 32 МиБ` и `off = 39 МиБ` (до конца
  файла 40 МиБ); проверить `aggCursor == 40 МиБ`; `waitFor(!filling)` — фоны
  явной гидратации дочитали свои окна. Первый lazy-читатель: 2048 джоб
  `len = 4096` подряд от 0. Ожидания: `snapshot().Misses == 0`,
  `Extends <= 4`, `Rewinds == 1` (`Extends`/`FillBytes` — дельта к базовой линии фазы
  явной гидратации; `Misses`/`Rewinds` — абсолютные значения); ровно одна новая запись
  `event=stream-rewind reason=backward-stream` (подстрока
  `from=41943040 to=8192`); есть запись `event=read-ahead-started off=65536`
  (точное совпадение строки `fetchAggReadAheadStartedText(96, 65536)` по
  `hook.messages`); после `waitFor(!filling)` окна `[0, 4 МиБ)` и
  `[4 МиБ, 8 МиБ)` имеют `filled == end`, `FillBytes >= 7 МиБ`; окно
  `[0, 4 МиБ)` — в `aggStream(a, key).windows`, окон с `off > 0` из поезда
  явной гидратации нет.
  Проверка: `CGO_ENABLED=0 go test -tags T -run 'TestFetchAggStaleCursorLazyReaderGetsFill' ./pkg/cfprovider/ -count=1`.
- [x] 2.2 `TestFetchAggBackwardStreamRewindTable` — таблица (каждый кейс —
  свежий агрегатор, файл 48 МиБ; `run` выполняет джобы, затем общие проверки
  `wantRewinds`, `wantCursor`, `wantWindowOffs`, `wantLogDelta`):

  | Кейс | Джобы (off, len) | Ожидание |
  |---|---|---|
  | продолжение позади курсора — перенос | (0,4096), (16 МиБ,4096), (24 МиБ,4096), затем (4096,4096) | `rewinds=1`, `cursor=8192`, окна `[0]`, запись `from=25169920 to=8192 windows=2` |
  | окна позади сохраняются | (0,4096), (4 МиБ+8192,4096), (24 МиБ,4096), затем (4 МиБ+12288,4096) | `rewinds=1`, `cursor=4 МиБ+16384`, окна `[0, 4 МиБ+8192]`, запись `windows=1` |
  | разрыв позади курсора — без переноса | (0,4096), (16 МиБ,4096), затем (8192,4096) | `rewinds=0`, `cursor=16 МиБ+4096`, окна `[0, 16 МиБ]`, записей 0 |
  | повторное чтение — без переноса | (0,4096), (16 МиБ,4096), затем (0,4096) | исход `aggHit`, `rewinds=0`, курсор и окна прежние, записей 0 |
  | продолжение не позади курсора — без переноса | (0,4096), затем (4096,4096) | `rewinds=0`, `cursor=8192`, окна `[0]`, записей 0 |
  | кулдаун (`opt.rewindCooldown = 400 мс`, `opt.intentBytes = 1<<30`) | (0,4096), (16 МиБ,4096), (4096,4096) → перенос #1; (16 МиБ,4096) — новый якорь, курсор вперёд; попадания (8192 … 65536, 4096) — фронтир 69632; (69632,4096) в интервале кулдауна — без переноса; `time.Sleep(450 мс)`; (73728,4096) → перенос #2 | после джобы 69632: `rewinds=1`, `cursor=16 МиБ+4096`, окна `[0, 16 МиБ]`; в конце: `rewinds=2`, `cursor=77824`, окна `[0]` |
  | ограничение записи (`opt.rewindCooldown = 0`, `opt.rewindLogEvery = 1 ч`, `opt.intentBytes = 1<<30`) | (0,4096), (16 МиБ,4096), (4096,4096) → #1; попадания до фронтира 69632; (16 МиБ,4096), (69632,4096) → #2; (16 МиБ,4096), (73728,4096) → #3 | `rewinds=3`, `cursor=77824`, окон впереди нет, записей `event=stream-rewind` ровно 1 |

  Проверка: `CGO_ENABLED=0 go test -tags T -run 'TestFetchAggBackwardStreamRewindTable' ./pkg/cfprovider/ -count=1`.
- [x] 2.3 `TestFetchAggRewindWithStaleFillAndReArm` — две фазы на свежих
  агрегаторах (файлы 32 МиБ).
  Фаза A (перенос при живом чужом фоне): (0,4096); (16 МиБ, 32 КиБ);
  `gate := backend.openedOf(path).setGate(17 МиБ)`; (16 МиБ+32 КиБ, 32 КиБ) —
  intent, синхронный чанк читается (off < 17 МиБ), фон встаёт на гейте;
  `waitFor(filling && filled(окно 16 МиБ) >= 17 МиБ)`; джоба (4096,4096) подаётся
  в горутине (перенос выполняется веткой `f.filling` в `serveCovered` до её
  Pread; детерминизм — `waitFor(preadCalls == 5)` — фон уже внутри Pread
  чужого окна, окно запинено; проверяется `waitFor(cursor == 8192 && окна
  [0])`; I12 — при закрытом гейте `filling` остаётся true), затем
  `close(gate)` — фон доходит до dead-окна и выходит, джоба дообслуживается
  (в юнит-гейте порция бесконечна, синхронная подача дедлочилась бы на общем
  `aggHandle`).
  Ожидания: исход `aggExtended` (не `aggMiss`), данные верны;
  `aggStream`: `cursor == 8192`, окна `[0]`; `Rewinds == 1`; одна запись
  `event=stream-rewind`. `close(gate)`; `waitFor(!filling)`;
  `aggBuffers` → `(bufCount, free) == (2, 1)` (буфер чужого окна освобождён
  фоном); окно `[0, 4 МиБ)` живо, `filled == 69632`.
  Фаза B (перезапуск фона; агрегатор с `opt.fillPortion = 256 КиБ` — малая
  порция ограничивает забег фона по окну, иначе фронт попаданий зависел от
  темпа фона): (0, 32 КиБ); (32 КиБ, 32 КиБ) — intent, чанк 256 КиБ,
  старт фона; (16 МиБ, 4096) — курсор уходит за конец окна `[0, 4 МиБ)`;
  `waitFor(!filling)`; окно `[0, 4 МиБ)` не завершено (`filled < end`).
  Джобы (off, 4096) от 65536 с шагом 4096 до `Rewinds == 1` (цикл ограничен
  концом окна — не более 1008 джоб). Ожидания: `Rewinds == 1`;
  `aggStream.filling == true`,
  `fillWin == 0` (цель — окно потока); `waitFor(filled == end)`;
  `SyncReadBytes` не вырос на чанк после переноса (перезапуск без
  синхронного чанка: прирост синхронно прочитанных байт ≤ 64 КиБ).
  Проверка: `CGO_ENABLED=0 go test -tags T -run 'TestFetchAggRewindWithStaleFillAndReArm' ./pkg/cfprovider/ -count=1`.
- [x] 2.4 `TestFetchAggFirstTouchChunkTable` — таблица (свежий агрегатор на
  кейс; для кейсов без запуска фона `opt.intentBytes = 1 << 30`):

  | Кейс | intentBytes | Файл | Джобы (off, len) | Ожидания после джоб |
  |---|---|---|---|---|
  | 4 КиБ | default | 8 МиБ | (0,4096), (4096,4096) | `preadCalls == 2`, `bytesRead == 69632`, `filled == 69632`, `FirstTouches == 1` |
  | 8 КиБ | default | 8 МиБ | (0,8192), (8192,8192) | `preadCalls == 2`, `bytesRead == 73728`, `filled == 73728`, `FirstTouches == 1` |
  | 16 КиБ — без first-touch | default | 8 МиБ | (0,16384), (16384,16384) | `bytesRead == 32768`, `FirstTouches == 0` |
  | разрыв — без first-touch | 1<<30 | 8 МиБ | (0,4096), (65536,4096) | `bytesRead == 69632`, `FirstTouches == 0`, `touched == false` |
  | повторное чтение | 1<<30 | 8 МиБ | (0,4096), (0,4096) | исход 2-й `aggHit`, `preadCalls == 1`, `FirstTouches == 0` |
  | один на окно | 1<<30 | 8 МиБ | (0,4096), (4096,4096), (69632,4096) | `bytesRead == 73728`, `FirstTouches == 1` |
  | конец файла | 1<<30 | 32768 | (0,4096), (4096,4096) | `bytesRead == 32768`, `filled == 32768`, `FirstTouches == 1`, обе джобы отвечены |

  Проверка: `CGO_ENABLED=0 go test -tags T -run 'TestFetchAggFirstTouchChunkTable' ./pkg/cfprovider/ -count=1`.
- [x] 2.5 `TestFetchAggIntentOnBufferHitStartsFill` — (0,4096);
  (4096,4096) → `filling == false` (frontier 8192 < порога); попадания
  (8192 … 61440, 4096) — 14 джоб, каждая `aggHit`, после первых 13 `filling ==
  false`; 14-е попадание (61440, 4096) → `aggHit`, `filling == true`;
  точная строка `fetchAggReadAheadStartedText(ino, 65536)` в `hook.messages`
  ровно один раз; `snapshot()`: `SyncReadBytes == 69632`, `FirstTouches == 1`,
  `Hits == 14`, `Misses == 0`; `waitFor(filled == end)` окна `[0, 4 МиБ)`.
  Проверка: `CGO_ENABLED=0 go test -tags T -run 'TestFetchAggIntentOnBufferHitStartsFill' ./pkg/cfprovider/ -count=1`.
- [x] 2.6 `TestFetchAggRandomAccessNoFirstTouchNoReadAhead` (страж, зелёный
  и на текущем коде): три файла по 16 МиБ, `key = ino = 300, 301, 302`; в
  каждом пять джоб `len = 4096` со смещениями
  `{5 МиБ+123, 9 МиБ+4567, 15 МиБ+891, 1 МиБ+777, 14 МиБ+31337}` (смещение
  12 МиБ+891 попадало во вторую половину окна, открытого джобой 9 МиБ+4567, и
  запускало существующий read-ahead — ожидание «нет `ra=true`» было бы
  недостижимо и на текущем коде). Ожидания:
  каждый ответ равен данным backend и не `aggMiss`; на файл
  `backend.openedOf(path).preadCalls() == 5`, `filling == false`;
  прирост `snapshot().FirstTouches`, `.Rewinds`, `.FillBytes` за тест равен 0;
  в логе нет `event=stream-rewind`, `event=read-ahead-started` и
  `event=window-open` с `ra=true`; окон на файл <= 4 (I2).
  Проверка: `CGO_ENABLED=0 go test -tags T -run 'TestFetchAggRandomAccessNoFirstTouchNoReadAhead' ./pkg/cfprovider/ -count=1`.
- [x] 2.7 `TestNotifyDehydrateResetsAggregator` —
  `p, _, store, _, idx, _, _ := notifyJournalTestProvider(t)`;
  `aggBackend := &aggTestBackend{files: map[string][]byte{"/deh.bin": patternBytes(1 << 20), "/other.bin": patternBytes(1 << 20)}}`;
  `p.fbackend = aggBackend`; `p.WithFetchAggregate(true)`;
  состояния: `aggServe(p.fetchAgg, aggBackend, "/deh.bin", 5000, 50, 0, 4096)`
  и `("/other.bin", 5100, 51, 0, 4096)`; хук лога.
  `p.notifyDehydrate(&cfapi.NotifyDehydrateJob{ConnectionKey: testConn,
  TransferKey: testTransfer, RequestKey: testRequest, FileID: 50, Path:
  filepath.Join(p.root, "deh.bin")})`. Ожидания:
  `store.dehydrateAckCount() == 1` со статусом успеха и ключами уведомления;
  `aggState(p.fetchAgg, 5000).exists == false`; хэндл файла 50 закрыт
  (`aggBackend.openedOf("/deh.bin").closeCalls() == 1`), чтение по нему
  отвечает `errAggHandleClosed` (как `TestFetchAggResetOnCancel`);
  `aggState(p.fetchAgg, 5100).exists == true`, его хэндл не закрыт; одна
  запись `event=reset reason=dehydrate windows=1`. Повторное уведомление для
  inode 50 (состояния уже нет) и уведомление для inode 999: по одному ACK,
  записей сброса больше нет.
  Проверка: `CGO_ENABLED=0 go test -tags T -run 'TestNotifyDehydrateResetsAggregator' ./pkg/cfprovider/ -count=1`.
- [x] 2.8 `TestFetchAggStreamRewindTextAndSummary` — чистые функции:
  `fetchAggStreamRewindText(96, aggRewindBackward, 41943040, 8192, 2) ==
  "FETCH_AGG fileID=96 event=stream-rewind reason=backward-stream from=41943040 to=8192 windows=2"`;
  `fetchAggSummaryText(aggStats{FirstTouches: 3, Rewinds: 1}, 2, 1)` содержит
  `firstTouch=3 rewinds=1` и оканчивается этой подстрокой; префикс до
  `files=1` совпадает с прежним форматом;
  `fetchAggResetText(96, aggResetDehydrate, 1)` содержит `reason=dehydrate`.
  Проверка: `CGO_ENABLED=0 go test -tags T -run 'TestFetchAggStreamRewindTextAndSummary' ./pkg/cfprovider/ -count=1`.

## 3. Верификация

- [ ] 3.1 `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -buildvcs=false .`
- [ ] 3.2 `CGO_ENABLED=0 go vet -tags T ./pkg/cfprovider/ ./cmd/`
- [ ] 3.3 `CGO_ENABLED=0 go test -tags T ./pkg/cfprovider/ -count=1` — полный
  пакет; существующие тесты агрегатора зелёные БЕЗ правок:
  `TestFetchAggFirstJobOpensWindow`, `TestFetchAggBufferHits`,
  `TestFetchAggNoWaitOnReadAhead`, `TestFetchAggBulkUnchanged`,
  `TestFetchAggSingleHandle`, `TestFetchAggIntentThreshold`,
  `TestFetchAggReadAhead`, `TestFetchAggMemoryLimit`, `TestFetchAggTTL`,
  `TestFetchAggResetOnCancel`, `TestFetchAggResetOnSessionRemove`,
  `TestFetchAggDisabledUnchanged`, `TestFetchAggDiagnostics`,
  `TestFetchAggResetWhileFilling`, `TestFetchAggEventsResetByIno`,
  `TestFetchAggWaitFillFrontHit`, `TestFetchAggWindowTrainAdvance`,
  `TestFetchLanesDropCancelledResetsAggWindows`,
  `TestNotifyDehydrateAcksSuccessOnce`, `TestNotifyDehydrateReadOnlyStillAcks`,
  `TestFetchBrokenRefusalBypassesAggregatorAndWidening`.
- [ ] 3.4 `CGO_ENABLED=0 go test -tags T ./cmd/ -run TestClouddrive -count=1` —
  cmd-регресс.
- [x] 3.5 `golangci-lint run --build-tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfprovider/...` (конфиг `.golangci.yml`; без тегов линтер не загружает cgofuse).
      Выполнено 2026-12-19: `--new-from-rev=7f687aae` по всей волне — 0 замечаний.
- [ ] 3.6 gofmt изменённых файлов (CRLF-checkout — проверка по
  LF-нормализованному содержимому).
- [x] 3.7 `openspec validate fix-cfapi-readahead-stale-stream --strict` —
  зелёный (основная сессия).
      Повторено оркестратором 2026-12-19 15:34 на линии 98a2cbce: `openspec validate
      fix-cfapi-readahead-stale-stream --strict` → «is valid»; единственная INFO —
      порядок архивации (MODIFIED «Окно агрегации fetch-джоб» из add-fetch-aggregator).
- [x] 3.8 Красный-до/зелёный-после: задачи 2.1–2.5 и 2.7–2.8 красные на коде
  до задач 1.1–1.7 и зелёные после (проверяется исполнителем на одном дереве
  до/после); 2.6 зелёный в обоих случаях. Итерация ревью 2: тест задачи 5.2
  красный на коде до задачи 5.1 и зелёный после (5.3).
      Повторено оркестратором 2026-12-19 15:29: на коде до change (311d27d4, временный
      worktree + три новых тест-файла change) пакет не собирается: undefined
      `aggStats.FirstTouches`, `aggFile.rewoundAt`, `aggOptions.rewindCooldown`,
      `aggStats.Rewinds` — красный уровня сборки (`[build failed]`, 22 с); на линии
      98a2cbce те же тесты (`-run FetchAgg`) — 28/28 PASS (6 с). Поассертный красный
      на одном дереве до/после — по отчёту кодера (ревью итер. 2 APPROVED).

## 4. Стенд-гейты (основная сессия; движок = integration-сборка с задач 1–3)

Условия общие: Win11 26300, Defender исключён, читатель тот же, что в
воспроизведении 19.12 (`.NET File.Open(Read)` + `MD5.ComputeHash`, чтения по
4 КиБ). Лог serve — с `--verbose` (Debug) для проверок V1–V3 и на уровне Info
для гейтов R1–R5. Эталон md5 каждого файла — вычислен заранее. Агрегатор
включён — дефолт линии, флаг serve `--fetch-aggregate` (`cmd/clouddrive.go:224-226`,
`Value: true`), как в воспроизведении 19.12 (в логе есть `event=window-open`);
прогон с `--fetch-aggregate=false` идёт монолитным путём и гейтом не считается.

- [x] R1 Свежий файл 40 МиБ (выгружен, auto-dehydrated): lazy-чтение всего
  файла <= 30 с (ожидание ~17 с). Критерии лога:
  `FETCH_AGG … event=window-open off=0 size=4194304 ra=false`; холодные джобы
  (`FETCH_JOB … elapsed` порядка 0.3 с) — только первые две, дальше —
  поток попаданий; `event=read-ahead-started off=65536` не позднее 2 с от
  первой `FETCH_JOB` читателя; далее `window-open … ra=true` с интервалом
  ~1.6 с; записей `event=stream-rewind` нет; в `FETCH_AGG_SUMMARY` на
  последовательном участке `misses=0` (не растёт).
      Выполнено 2026-12-19 (Integration #2 этап C, сборка линии 1.5.0+20261219.98a2cbce): 20,9 с, md5 совпал;
      `window-open off=0` — 1, `read-ahead-started off=65536` — на +0,0 с, окон `ra=true` — 10, rewind 0, `misses` не растёт. PASS.
- [x] R2 После `clouddrive hydrate` + `clouddrive dehydrate` — ПЕРВЫЙ
  lazy-читатель (без промежуточного убивания читателя и без перезапуска
  serve). Ожидается ровно одна из картин (определяется V1):
  (а) в логе есть Debug `NOTIFY_DEHYDRATE: path=… reason=…` и Info
  `FETCH_AGG … event=reset reason=dehydrate windows=N` — далее картина R1;
  (б) уведомления нет — одна Info
  `FETCH_AGG … event=stream-rewind reason=backward-stream from=41943040
  to=<конец джобы-продолжения> windows=N` на первых джобах читателя (при
  строго последовательной подаче 4 КиБ джоб ядром — на второй, `to=8192`; при
  параллельной подаче с разрывом — на первой джобе, продолжающей фронтир,
  `to` больше), далее картина R1.
  В обоих случаях: `read-ahead-started off=65536` в первые ~2 с (off может
  быть больше — до 131072, если ядро подало несколько джоб вперёд), окна
  `ra=true`, весь файл <= 30 с, md5 совпадает с эталоном R1.
      Выполнено 2026-12-19 (та же сборка): 23,8 с, md5 совпал; вариант (б) — одна запись
      `event=stream-rewind reason=backward-stream from=41943040 to=8192`, `resets(dehydrate)=0`; `read-ahead-started off=65536`
      на +0,0 с; окон `ra=true` — 10. PASS.
- [x] R3 Круг (файл 72 МиБ, живой круг аппа): implicit open — PASS по
  критериям аппа. Критерии лога: нет `read-ahead-started off=75497472` (EOF)
  без окон `ra=true`; записи `event=stream-rewind` — не более одной на 30 с
  наблюдения на файл.
      Выполнено 2026-12-19 (гейт `circle`, та же сборка): 19/19; явная гидрация 72 МиБ 9,1–11,8 с, дегидратация 3,3 с,
      неявная (ленивое чтение читателем 4 КиБ) 38 с ≈ 1,9 МиБ/с; `stream-rewind` по файлу круга — см. лог гейта. PASS.
- [x] R4 Случайный доступ: 3 файла по 5 запросов 4 КиБ со случайными
  несмежными смещениями (другие чтения на время прогона остановлены). Ни одной
  записи `event=stream-rewind`, `event=read-ahead-started`,
  `window-open … ra=true` на этих файлах; значения `firstTouch=` и `rewinds=`
  в `FETCH_AGG_SUMMARY` до и после прогона не изменились; каждый ответ —
  успех с верными данными; время запроса — не хуже базовой линии (один
  холодный Pread).
      Выполнено 2026-12-19: данные верны (15/15), запрещённых событий 0, максимум чтения 3,74 с (первое чтение файла);
      счётчик `firstTouch` вырос на 13 — продолжение подаёт само ядро (ведомая джоба `(X+8192, 4096)` с отменой через
      380–760 мс). Критерий «first-touch не растёт» пересмотрен на «first-touch <= числа чтений», код не меняется —
      design.md, «Результаты стенд-измерений» (follow-up FU6).
- [x] R5 Без шторма: за все прогоны R1–R4 на одном файле `event=stream-rewind`
  <= 1 записи за 30 с; `event=reset reason=dehydrate` <= числа
  дегидрированных файлов с живыми окнами; `event=read-ahead-started` — не
  более одной на поколение фона (нет записи на каждую джобу).
      Выполнено 2026-12-19: максимум 1 запись `stream-rewind` на файл за все R1–R4; `read-ahead-started` — не более 2 на
      файл. PASS.
- [x] V1 Доставка `NOTIFY_DEHYDRATE` на API-путь примитива (`CfUpdatePlaceholder
  DEHYDRATE|MARK_IN_SYNC`): Debug-строка `NOTIFY_DEHYDRATE: path=… reason=…`
  в логе serve после `clouddrive dehydrate`. Результат записать в change
  (design.md, Open Questions) и в coord-канал.
      Измерено 2026-12-19: уведомление на API-путь примитива НЕ приходит — после `clouddrive dehydrate` записей
      `NOTIFY_DEHYDRATE` и `event=reset reason=dehydrate` нет; R2 идёт по варианту (б). Записано в design.md
      («Результаты стенд-измерений»).
- [x] V2 (информационно) Размер явных джоб: Debug `FETCH_JOB … explicit=1 …
  off= len=` во время `clouddrive hydrate`.
      Измерено 2026-12-19 (1 ГиБ): диапазон 8 МиБ — одна джоба `len=8388608 pieces=2` (120 из 128), 8 диапазонов —
      парой `4096` + `8384512`; джоба 1,0–1,5 с.
- [x] V3 (информационно) Чем платит холодный Pread: Debug `GET <key>
  [RANGE(off,len)](…)` против `GET <key> (…)` (cached_store.go:865, :937) и
  Warning `fail to read sliceId` (reader.go:938) при чтении 4 КиБ. Питает
  критерии FU1/FU2 (design.md D9).
      Измерено 2026-12-19: холодный Pread — всегда `GET <ключ блока>` целиком (4 МиБ), без `RANGE`, 340–550 мс;
      соседние джобы одного файла блок не переиспользуют (второй GET того же блока); `fail to read sliceId` — 0.
- [x] R6 (информационно; проводить по решению основной сессии — питает FU5
  design.md D9) Два последовательных читателя одного холодного файла 40 МиБ
  (тот же читатель 4 КиБ, старт второго через ~2 с после первого) либо читатель
  + `clouddrive hydrate` того же файла. Наблюдение: оба дочитывают файл; в
  `FETCH_AGG_SUMMARY` `rewinds=` растёт, `misses=` растёт эпизодами (кулдаун
  между переносами), а не непрерывно; после записи `stream-rewind` у потока
  читателя снова идут окна `ra=true`.
      Решение основной сессии 2026-12-19: не проводился — информационный, питает FU5; триггер FU5 не достигнут
      (R5 без шторма, один `stream-rewind` на файл). Оставлен как материал отдельной дельты.

## 5. Итерация ревью 2 — замечание 3: продолжение потока за монолитом

Дефект (проба ревьюера P4): на пути aggMiss в `serveCovered` фронтир `seqEnd`
не двигался. Первое продолжение потока в кулдауне при живом чужом фоне уходило
монолитом — и цепочка рвалась: следующая джоба уже не удовлетворяла
`off == w.seqEnd`, не срабатывали ни перенос, ни first-touch, и до самого
выхода чужого фона поток читал монолитом по 4 КиБ (20 из 20 aggMiss, переносов
1). Вердикт: вариант A — джоба-продолжение, ушедшая монолитом из живого
окна, двигает фронтир той же `noteSeq` (строго при `off == w.seqEnd`);
основание переноса, кулдаун, I4 и протокол буферов не
меняются (design.md D2, I8, Flow C/D, Risks, блоки 5 и 11). Главный сценарий
R1/R2 и одиночный читатель правку не замечают (у них нет монолитов из окна
потока при живом чужом фоне).

- [x] 5.1 `serveCovered` — две одинаковые вставки перед `a.misses.Add(1)`
  (design.md, блок 5; файл `pkg/cfprovider/fetch_aggregator.go`, строки — на
  момент вердикта):
  1. `:606-612`, ветка `!a.awaitFillFront(ctx, f, w, localEnd)` (место
     вставки — перед `:608`): `if off == w.seqEnd { noteSeq(w, off, length) }`
     с однострочным комментарием по блоку 5.
  2. `:654-658`, ветка `!a.rewindDueLocked(f, w, off, now)` внутри
     `if f.filling` (`now := time.Now()` — `:653`, место вставки — перед
     `:655`): тот же условный вызов с комментарием по блоку 5.
  Условие строгое: фронтир двигает только джоба-продолжение
  (`off == w.seqEnd`). Джоба с разрывом, ушедшая монолитом, фронтир не
  двигает — иначе чужое чтение в спане окна впереди потока отбирает у потока
  продолжение (до выхода чужого фона и далее, уже без first-touch).
  3. Только комментарии: doc-комментарий `serveCovered` (`:591-597`),
     комментарий поля `aggWindow.seqEnd` (`:280-286`) и комментарий ветки
     `if f.filling` (`:647-652` — «с истёкшим кулдауном переносов») — по
     блокам 2 и 5 design.md.
  Не менять: ветку инертного окна (`w.err != nil`, `:639-644`), выходы после
  `awaitHandle`/`extendWindow` (`:669-679`), `serveAnchor`, гварды `serve`,
  `noteSeq`, `rewindDueLocked`, `rewindLocked`; `filled`, `high` и `cursor`
  на пути монолита не трогать.
  Проверка: `CGO_ENABLED=0 go build -tags T ./pkg/cfprovider/`; затем
  `CGO_ENABLED=0 go test -tags T -run 'TestFetchAgg' ./pkg/cfprovider/ -count=1`
  — существующие зелёные без правок (по чтению кода правка не меняет их
  поведение: в `TestFetchAggNoWaitOnReadAhead` после монолитов новых джоб тех
  окон нет; в `TestFetchAggWindowTrainAdvance` джобы по 64 КиБ — first-touch
  недоступен, окно не позади курсора; `TestFetchAggWaitFillFrontHit` — без
  монолитов).
- [x] 5.2 Новый файл `pkg/cfprovider/fetchagg_stream_miss_test.go`: заголовок
  как у `fetchagg_stream_test.go`, `// mutate_test_job_number: 41` (40 занят
  `fetchagg_stream_invariants_test.go`; 27–39 не занимать; на момент
  реализации перепроверить
  `grep -rn mutate_test_job_number --include=*_test.go .` и взять следующий
  свободный номер не ниже 41). Текст файла — целиком design.md, блок 11; имя
  теста `TestFetchAggStreamContinuationAfterMiss` — строка Verified-by спеки
  (сценарии «Ответ не ждёт чужой read-ahead», «Кулдаун переносов», «Монолит
  не разрывает цепочку продолжений»). Два под-теста (`t.Run`):
  - «кулдаун при живом чужом фоне» — последовательность пробы P4 без sleep:
    `rewindCooldown = 1 ч`, `intentBytes = 1 МиБ`, `key = ino = 202`, файл
    48 МиБ. Поток A: (0,4096) `aggOpened`, (4096,4096) `aggExtended`
    (first-touch), попадания (8192 … 65536) `aggHit`; поток B: (16 МиБ,4096)
    `aggOpened`; A (69632,4096) `aggExtended`, `Rewinds == 1`. B
    переанкоривается с intent: гейт 18 МиБ, (16 МиБ+4096, 1 МиБ) `aggOpened`,
    `waitFor(preadCalls >= base+3)`, `filling == true`, `fillWin == 16 МиБ +
    4096`; гейт закрывается на любом выходе под-теста (`sync.Once` +
    `t.Cleanup(closeGate)` — `resetAll` дожидается выхода запаркованного
    фона, замечание 5 ревью 2).
    A (73728,4096) с дедлайном (помощник `aggServeDeadline`) → `aggMiss`,
    `Rewinds == 1`, `Misses == 1`; фронтир окна [0, 4 МиБ) `== 77824`,
    `filled == 73728`, курсор прежний (16 МиБ + 1 МиБ + 4096). Джоба с
    разрывом (131072,4096) с дедлайном → `aggMiss`, фронтир остаётся
    `77824`, `high` окна `== 73728` (монолиты ветки `f.filling` high-water
    не двигают, замечание 6 ревью 2), курсор прежний (`Misses == 2`).
    Кулдаун истёк —
    белым ящиком (`f.rewoundAt = time.Now().Add(-2 * time.Hour)` под `a.mu`).
    A (77824,4096) подаётся в горутине; `waitFor(cursor == 81920 && окна [0])`
    при всё ещё живом фоне (`Rewinds == 2`, `filling == true`);
    `closeGate()`; исход `aggExtended`, данные байт-в-байт;
    `waitFor(!filling)`; `Misses == 2`;
    буферы `(bufCount, free) == (2, 1)`. A (81920,4096) → `aggExtended`,
    фронтир `86016`.
  - «бюджет фронта своего окна» — `fillWait = 30 мс`, `key = ino = 203`, файл
    8 МиБ: (0, 32 КиБ) `aggOpened`; гейт 1 МиБ (закрывается cleanup'ом через
    `sync.Once`); (32 КиБ, 32 КиБ) `aggExtended`
    (intent: чанк, префикс `64 КиБ + 1 МиБ`, фон запаркован —
    `waitFor(filling && filled == 64 КиБ + 1 МиБ)`); попадания (65536 …
    `64 КиБ + 1 МиБ − 4096`, 4096) `aggHit` — фронтир `64 КиБ + 1 МиБ`;
    продолжение (`64 КиБ + 1 МиБ`, 4096) → `aggMiss`; фронтир `== 64 КиБ +
    1 МиБ + 4096`, `filled == 64 КиБ + 1 МиБ`; джоба с разрывом
    (`64 КиБ + 1 МиБ + 8192`, 4096) → `aggMiss`, фронтир остаётся `64 КиБ +
    1 МиБ + 4096` (замечание 6 ревью 2); курсор и `high` `== 64 КиБ +
    1 МиБ`, `Misses == 2`, `Rewinds == 0`; `closeGate()`, `waitFor(!filling)`.
  Проверка: `CGO_ENABLED=0 go test -tags T -run 'TestFetchAggStreamContinuationAfterMiss' ./pkg/cfprovider/ -count=1`.
- [x] 5.3 Красный-до/зелёный-после (см. 3.8): тест 5.2 красный на коде до 5.1
  — первое срабатывание «фронтир окна после монолита = 73728, ожидается
  77824» — и зелёный после. Пробу ревьюера P4 повторно не запускать: после 5.1
  она зависает — подаёт джобу переноса синхронно, а её синхронное продление
  ждёт хэндл файла за запаркованным на гейте фоном (гейт в пробе закрывается
  позже); роль пробы выполняет тест 5.2 (джоба в горутине, гейт снимается
  после переноса).
      По отчёту кодера итерации ревью 2 (первое срабатывание «фронтир окна после
      монолита = 73728, ожидается 77824» на коде до 5.1, зелёный после); повторно не
      запускался — код до 5.1 отдельным коммитом не сохранён (5.1 и 5.2 в одном
      коммите 57de5fb7), проба P4 по условию задачи не запускается.
- [x] 5.4 Гигиена дерева: перед прогонами раздела 3 в `pkg/cfprovider/` нет
  файлов проб (`zz_review_probe_test.go` и подобных) — иначе они попадают в
  `go test ./pkg/cfprovider/`.
      Выполнено 2026-12-19: в `pkg/cfprovider/` линии 98a2cbce файлов проб нет.
- [ ] 5.5 Полная верификация — задачи 3.1–3.7 (build, vet, весь пакет, cmd,
  lint, gofmt, `openspec validate`).

## Definition of Done

- `go build -tags T .`, `go vet -tags T ./pkg/cfprovider/ ./cmd/` — зелёные;
  `go test -tags T ./pkg/cfprovider/ -count=1` — зелёный (включая 8 новых
  тестов раздела 2, тесты итерации ревью (design.md, Tests) и тест задачи 5.2,
  и все существующие без правок); `go test -tags T ./cmd/ -run
  TestClouddrive -count=1` — зелёный; `golangci-lint run ./pkg/cfprovider/...`
  — без новых замечаний; gofmt — чистый.
- `openspec validate fix-cfapi-readahead-stale-stream --strict` — зелёный.
- Регрессия 2.1 красная на коде до change и зелёная после.
- Стенд-гейты R1–R5 сняты основной сессией на integration-сборке; V1–V3
  измерены и записаны; цифры — в coord-канал.
- Артефакты change (`proposal.md`, `design.md`, `tasks.md`,
  `specs/domain-cfapi-provider/spec.md`) соответствуют реализации. Archive
  (`openspec archive fix-cfapi-readahead-stale-stream --yes`) — после
  реализации, по решению основной сессии.
