# Tasks — fix-cfapi-events-cursor-precision

Зависит от: add-cfapi-events-consumer (архивируется после него — capability
`domain-cfapi-events-consumer` попадает в `openspec/specs/` только его архивированием).
От прочих fix-change'ов не зависит.

## 1. Позиция батча (pkg/cfprovider/events_stream.go, events_apply.go)

- [x] 1.1 `pumpStream`: локальная позиция `delivered` (позиция, полностью доставленная в
      буфер до текущего батча); при `WatchStarted` — курсор кадра. События батча ставить в
      буфер с `delivered`, после последнего события батча — маркер конца батча
      (`buf.push(nil, batch.GetCursor())`); затем `delivered = batch.GetCursor()`. Пустой
      батч (0 событий) маркера не ставит. Файлы: `pkg/cfprovider/events_stream.go`.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestEventsBatchCursorAdvancesAfterLastEvent|TestEventsCrashInsideBatchReplaysBatch' -count=1`.
      ✔ PASS (07.12, apply). Отступление от буквы design.md D1 по причине корректности:
      `delivered = append([]byte(nil), end...)` вместо `append(delivered[:0], end...)` —
      элементы буфера хранят срез курсора как есть, запись в общий backing array
      (`delivered[:0]`) искажала бы курсоры уже поставленных событий (комментарий в коде).
- [x] 1.2 Тест `TestEventsBatchCursorAdvancesAfterLastEvent` (`events_apply_test.go`): батч
      из трёх событий и применитель с перехватом после каждого события; после первого и
      второго события `cursor.Applied()` равна позиции до батча, после третьего (маркер
      конца) — курсору батча.
      ✔ PASS. Раскладка буфера — ровно как ставит `pumpStream` (события с позицией до
      батча + маркер конца); применитель — `applyItem` по каждому элементу с проверкой
      `Applied()` после каждого события (unknown-типы — применение без мутаций).
- [x] 1.3 Тест `TestEventsCrashInsideBatchReplaysBatch` (`events_stream_test.go`): батч из
      100 событий, применено 40, часы сдвинуты за интервал троттлинга (5 с) →
      `events.cursor` содержит позицию, не позднее позиции до батча.
      ✔ PASS. «Аварийное завершение» — прекращение применения после 40 событий (детерминированно,
      без Run); часы курсора (`cursor.now`) сдвинуты на +6с; файл содержит `srv-1`
      (позиция до батча), `Applied()`/`Load()` — тоже (Load = старт следующего поколения,
      батч доставится повторно целиком).

## 2. Сердцебиение — маркер в очереди применителя (pkg/cfprovider/events_stream.go)

- [x] 2.1 `pumpStream`, кадр `WatchHeartbeat`: вместо прямого
      `cursor.MarkApplied(...)` — `buf.push(nil, Heartbeat.GetCursor())` (маркер проходит
      буфер за событиями предыдущих батчей); `ping()` и счётчик кадров без изменений.
      Обновить комментарий функции («сердцебиение — MarkApplied (троттлинг внутри)»).
      Файлы: `pkg/cfprovider/events_stream.go`.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestEventsHeartbeatWaitsForAppliedEvents|TestEventsWatchdog|TestEventsSlowConsumer' -count=1`.
      ✔ PASS (4 теста с фильтром, включая `TestEventsHeartbeatAdvancesWhenIdle`).
      Комментарий `pumpStream` переписан (маркер сердцебиения через буфер; при тишине
      позиция у хвоста по троттлингу записи — design.md D8); слово «MarkApplied» из
      файла `events_stream.go` убрано полностью (grep DoD — 0 совпадений, включая
      комментарий `streamSignal`).
- [x] 2.2 Тест `TestEventsHeartbeatWaitsForAppliedEvents` (`events_stream_test.go`): батч из
      трёх событий, применено одно, доставлен `WatchHeartbeat` с позицией H (H > курсора
      батча): `cursor.Applied()` и содержимое `events.cursor` не содержат H; после
      применения остальных событий и маркеров `cursor.Applied()` равна H.
      ✔ PASS. `pumpStream` запущен напрямую (без Run) над фейковым стримом
      Started → батч(3) → Heartbeat(H); ожидание наполнения буфера (5 элементов), затем
      применение по одному: после первого события `Applied()` = позиция до батча и на диске
      H нет; после остальных событий и маркеров — `Applied()` = H.
- [x] 2.3 Тест «тишина»: при отсутствии событий сердцебиение по-прежнему двигает позицию
      к хвосту (существующий тест позиции сердцебиения зелёный; если такого теста нет —
      добавить `TestEventsHeartbeatAdvancesWhenIdle`).
      ✔ PASS. Существующего теста сердцебиения при тишине не было (Heartbeat-кадр в тестах
      прежде не строился) — добавлен `TestEventsHeartbeatAdvancesWhenIdle`
      (`events_stream_test.go`): Started(srv-1) → Heartbeat(srv-2) без событий, Run до
      `Applied() == "srv-2"`.

## 3. Reset и позиция 0-0 (pkg/cfprovider/events_cursor.go)

- [x] 3.1 `Reset(cursor)`: кроме записи на диск ставить `lastApplied = cursor` (позиция
      предыдущего поколения забывается). Файлы: `pkg/cfprovider/events_cursor.go`.
      Проверка: `go test ./pkg/cfprovider/ -run TestEventsResetDropsPreviousGenerationPosition -count=1`.
      ✔ PASS.
- [x] 3.2 Тест `TestEventsResetDropsPreviousGenerationPosition` (`events_stream_test.go`):
      позиция K отклонена (`WatchCursorRejected` EXPIRED), новый стрим открыт с пустым
      курсором, `WatchStarted.cursor = S`, стрим разорван до применения событий; второй
      вызов `OpenWatchEvents` содержит `cursor = S`, не K.
      ✔ PASS. Три поколения: K отклонён → хвост → WatchStarted(S) → разрыв → реконнект
      с `cursor = srv-S`. След K в применённой позиции памяти засеян `MarkApplied("old-K")`
      (в прежней семантике он переживал бы `Reset` — тест падает на старом коде, зелёный
      на новом); часы подписчика запинены на не-пиковый момент — хвостовой обход
      исполняется немедленно (как в `TestEventsCursorRejectedStartsTailSubscription`).
- [x] 3.3 Константа `eventsCursorWindowStart = "0-0"` и нормализация `onDiskCursor`:
      `saveLocked` пишет и запоминает в `lastSaved` нормализованную позицию; `MarkApplied`
      сравнивает с `lastSaved` нормализованную позицию (нет перезаписи и счётчика на каждом
      сердцебиении пустого кольца); `Load` возвращает «отсутствует» для позиции `0-0`.
      Файлы: `pkg/cfprovider/events_cursor.go`.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestEventsCursorFileNeverStoresWindowStart|TestEventsCursor' -count=1`.
      ✔ PASS (5 тестов с фильтром `TestEventsCursor*`). `SaveForced` не менялся (вне
      дизайна D4): его сравнение с `lastSaved` остаётся по ненормализованной `lastApplied`,
      единственная перезапись с тем же содержимым на диске возможна только при Shutdown.
- [x] 3.4 Тест `TestEventsCursorFileNeverStoresWindowStart` (`events_cursor_test.go`):
      `Reset("0-0")` и сердцебиение с `0-0` → файл JSON содержит `"cursor":""`, `Load()` — nil,
      `Applied()` — `0-0`; повторный heartbeat `0-0` не увеличивает счётчик записей;
      файл, вручную содержащий `"cursor":"MDA..."` (base64 от `0-0`), `Load()` читает как
      отсутствующий.
      ✔ PASS. Новый файл `events_cursor_test.go` (без build-тегов, как `events_test.go`);
      счётчик записей — дельта `cfapi_events_cursor_saves_total` (prometheus testutil) до/после
      двух сердцебиений 0-0 — без изменений.

## 4. Существующие тесты и сборка

- [x] 4.1 Прогон `go test ./pkg/cfprovider/ -run 'TestEvents' -count=1`; тесты, фиксировавшие
      прежнее продвижение позиции (сердцебиение → `MarkApplied` сразу, позиция батча после
      первого события), обновить; каждое изменение ожидания объяснить здесь (файл, тест,
      старое/новое ожидание, почему новое соответствует спеке).
      ✔ PASS — весь фильтр `TestEvents` зелёный. Обновлён ОДИН существующий тест:
      - Файл/тест: `pkg/cfprovider/events_stream_test.go` ::
        `TestEventsSlowConsumerResumesWithCursor`.
      - Старое ожидание: стрим оканчивается `slow consumer` СРАЗУ после батча-кадра;
        реконнект обязан открыть стрим с курсором применённого батча (`cs[1] == "batch-1"`).
        Опиралось на прежнюю семантику, где само событие уже несло курсор батча.
      - Новое ожидание: стрим держится открытым до выпуска (`release`-канал фейка, как в
        superseded-сценарии); тест ждёт `Applied() == "batch-1"` (маркер конца батча дошёл
        до применителя), ЗАТЕМ закрывает `release` → `slow consumer` → реконнект с
        `cs[1] == "batch-1"`; проверка немедленного реконнекта (base backoff 5с) и первый
        wait без изменений.
      - Почему новое соответствует спеке: по обновлённому требованию «Открытие стрима и
        протокол» позиция батча становится применённой только после его последнего события
        (маркер конца), поэтому в момент разрыва стрима применённой может быть и позиция,
        предшествующая батчу — честный реконнект с ней повторит батч (сценарий «Обрыв
        внутри батча»). Правка устраняет гонку «реконнект против применителя» (маркеров
        в очереди стало на один элемент больше), сохранив утверждение спеки «Slow consumer»:
        переподключение без задержки и с последним ПРИМЕНЁННЫМ курсором. Остальные тесты
        `TestEvents*` ожиданий позиции не меняли (watchdog/wake-тесты реконнектятся по
        `Applied()`/`Load()` после `WatchStarted`, что в обеих семантиках даёт тот же курсор).
- [x] 4.2 Тест бюджета памяти «Нагрузка в пределах бюджета»
      (`TestEventsBufferMemoryBudget`) зелёный без изменений; если маркеры меняют учёт —
      зафиксировать здесь.
      ✔ PASS без изменений теста. Учёт не изменился: `eventPayloadBytes(nil) == 0` —
      маркеры не растят байтовый учёт буфера; слоты счётчика `maxEvents` маркеры занимают
      (не более 1/(N+1) ёмкости на батч из N событий) — тест ставит события без маркеров.

## 5. Спека и валидация

- [x] 5.1 Дельта `specs/domain-cfapi-events-consumer/spec.md`: MODIFIED «Открытие стрима и
      протокол» — сохранены сценарии «Сохранённый курсор подтверждён», «Нет курсора — хвост»,
      «Курсор отклонён», «Неподдерживаемая версия протокола» (заголовки дословно), добавлены
      «Сердцебиение после неприменённых событий», «Обрыв внутри батча», «Позиция 0-0 на
      диске», «Позиция предыдущего поколения»; Verified-by на тесты 1.2, 1.3, 2.2, 3.2, 3.4.
      Проверка: `openspec validate fix-cfapi-events-cursor-precision --strict`.
      ✔ Дельта не менялась (написана на propose, применена как есть). Валидация (07.12,
      apply): ошибок нет; ОДНО предупреждение пре-существенного класса —
      `MODIFIED "Открытие стрима и протокол": Requirement text is very long (>500
      characters)` (тело требования ~1859 символов). Класс зафиксирован в handoff §4.3 как
      пре-существенный и не чинится в диффах (тот же подход в fix-upload-key-collision,
      a2135ae1: «варнинги >500-символьных требований — вне диффа, не чинить»); устранение
      требует разбивки требования в дельте — вне рамок apply.

## Definition of Done

- `go build ./...` зелёный; сборка выпускным рецептом
  `CGO_ENABLED=0 go build -tags "cfapionly,nosqlite,nogspt,nogateway,nowebdav" ./cmd` — exit 0.
- `go vet ./pkg/cfprovider/...` (те же теги) чисто.
- `go test ./pkg/cfprovider/... -count=1` зелёный; правки ожиданий существующих тестов —
  только перечисленные в 4.1.
- Тесты 1.2, 1.3, 2.2, 2.3, 3.2, 3.4 существуют и зелёные.
- Grep: в `pkg/cfprovider/events_stream.go` нет вызова `cursor.MarkApplied` в ветке
  `WatchHeartbeat` (`grep -n 'MarkApplied' pkg/cfprovider/events_stream.go` — 0 совпадений
  в `pumpStream`).
- `openspec validate fix-cfapi-events-cursor-precision --strict` — без ошибок и
  предупреждений.

## Примечание к гейтам (apply 07.12, Windows-машина владельца)

Как и в fix-upload-key-collision, полный `go build ./...`/`go test ./pkg/cfprovider/`
без тегов на этой машине падают пре-существенно (`winfsp/cgofuse`, `go-fuse`); гейты
закрыты tagged-прогонами:

- `CGO_ENABLED=0 go build -tags "cfapionly,nosqlite,nogspt,nogateway,nowebdav" ./cmd` — exit 0.
- `CGO_ENABLED=0 go build -tags "…" ./pkg/cfprovider/... ./pkg/meta/...` — exit 0
  (промежуточная проверка до написания тестов).
- `CGO_ENABLED=0 go vet -tags "…" ./pkg/cfprovider/...` — чисто.
- `CGO_ENABLED=0 go test -tags "…" ./pkg/cfprovider/ -count=1` — `ok` (весь сьют пакета).
- Точечные прогоны 1.1/2.1/3.1/3.3 — PASS каждый; `go test -tags "…" ./pkg/cfprovider/
  -run 'TestEvents' -count=1` — `ok … 1.446s`.
- Grep: `grep -n 'MarkApplied' pkg/cfprovider/events_stream.go` — 0 совпадений во всём
  файле (не только в `pumpStream`: слово убрано и из комментариев).
- gofmt: содержимое изменённых файлов чисто (checkout-wide CRLF — `w/crlf`, `i/lf` —
  пре-существенно, не считать; прецедент — ревью fix-upload-key-collision).
- `openspec validate fix-cfapi-events-cursor-precision --strict` — ОШИБОК нет; одно
  ПРЕДУПРЕЖДЕНИЕ пре-существенного класса «Requirement text is very long (>500
  characters)» на MODIFIED «Открытие стрима и протокол» (тело ~1859 символов) — см. 5.1;
  класс зафиксирован handoff §4.3 как не чинимый в диффах. Пункт DoD «без предупреждений»
  достижим только правкой дельты (разбивка требования) — вынесено на решение владельца.
