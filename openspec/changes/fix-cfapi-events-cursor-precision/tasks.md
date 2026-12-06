# Tasks — fix-cfapi-events-cursor-precision

Зависит от: add-cfapi-events-consumer (архивируется после него — capability
`domain-cfapi-events-consumer` попадает в `openspec/specs/` только его архивированием).
От прочих fix-change'ов не зависит.

## 1. Позиция батча (pkg/cfprovider/events_stream.go, events_apply.go)

- [ ] 1.1 `pumpStream`: локальная позиция `delivered` (позиция, полностью доставленная в
      буфер до текущего батча); при `WatchStarted` — курсор кадра. События батча ставить в
      буфер с `delivered`, после последнего события батча — маркер конца батча
      (`buf.push(nil, batch.GetCursor())`); затем `delivered = batch.GetCursor()`. Пустой
      батч (0 событий) маркера не ставит. Файлы: `pkg/cfprovider/events_stream.go`.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestEventsBatchCursorAdvancesAfterLastEvent|TestEventsCrashInsideBatchReplaysBatch' -count=1`.
- [ ] 1.2 Тест `TestEventsBatchCursorAdvancesAfterLastEvent` (`events_apply_test.go`): батч
      из трёх событий и применитель с перехватом после каждого события; после первого и
      второго события `cursor.Applied()` равна позиции до батча, после третьего (маркер
      конца) — курсору батча.
- [ ] 1.3 Тест `TestEventsCrashInsideBatchReplaysBatch` (`events_stream_test.go`): батч из
      100 событий, применено 40, часы сдвинуты за интервал троттлинга (5 с) →
      `events.cursor` содержит позицию, не позднее позиции до батча.

## 2. Сердцебиение — маркер в очереди применителя (pkg/cfprovider/events_stream.go)

- [ ] 2.1 `pumpStream`, кадр `WatchHeartbeat`: вместо прямого
      `cursor.MarkApplied(...)` — `buf.push(nil, Heartbeat.GetCursor())` (маркер проходит
      буфер за событиями предыдущих батчей); `ping()` и счётчик кадров без изменений.
      Обновить комментарий функции («сердцебиение — MarkApplied (троттлинг внутри)»).
      Файлы: `pkg/cfprovider/events_stream.go`.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestEventsHeartbeatWaitsForAppliedEvents|TestEventsWatchdog|TestEventsSlowConsumer' -count=1`.
- [ ] 2.2 Тест `TestEventsHeartbeatWaitsForAppliedEvents` (`events_stream_test.go`): батч из
      трёх событий, применено одно, доставлен `WatchHeartbeat` с позицией H (H > курсора
      батча): `cursor.Applied()` и содержимое `events.cursor` не содержат H; после
      применения остальных событий и маркеров `cursor.Applied()` равна H.
- [ ] 2.3 Тест «тишина»: при отсутствии событий сердцебиение по-прежнему двигает позицию
      к хвосту (существующий тест позиции сердцебиения зелёный; если такого теста нет —
      добавить `TestEventsHeartbeatAdvancesWhenIdle`).

## 3. Reset и позиция 0-0 (pkg/cfprovider/events_cursor.go)

- [ ] 3.1 `Reset(cursor)`: кроме записи на диск ставить `lastApplied = cursor` (позиция
      предыдущего поколения забывается). Файлы: `pkg/cfprovider/events_cursor.go`.
      Проверка: `go test ./pkg/cfprovider/ -run TestEventsResetDropsPreviousGenerationPosition -count=1`.
- [ ] 3.2 Тест `TestEventsResetDropsPreviousGenerationPosition` (`events_stream_test.go`):
      позиция K отклонена (`WatchCursorRejected` EXPIRED), новый стрим открыт с пустым
      курсором, `WatchStarted.cursor = S`, стрим разорван до применения событий; второй
      вызов `OpenWatchEvents` содержит `cursor = S`, не K.
- [ ] 3.3 Константа `eventsCursorWindowStart = "0-0"` и нормализация `onDiskCursor`:
      `saveLocked` пишет и запоминает в `lastSaved` нормализованную позицию; `MarkApplied`
      сравнивает с `lastSaved` нормализованную позицию (нет перезаписи и счётчика на каждом
      сердцебиении пустого кольца); `Load` возвращает «отсутствует» для позиции `0-0`.
      Файлы: `pkg/cfprovider/events_cursor.go`.
      Проверка: `go test ./pkg/cfprovider/ -run 'TestEventsCursorFileNeverStoresWindowStart|TestEventsCursor' -count=1`.
- [ ] 3.4 Тест `TestEventsCursorFileNeverStoresWindowStart` (`events_cursor_test.go`):
      `Reset("0-0")` и сердцебиение с `0-0` → файл JSON содержит `"cursor":""`, `Load()` — nil,
      `Applied()` — `0-0`; повторный heartbeat `0-0` не увеличивает счётчик записей;
      файл, вручную содержащий `"cursor":"MDA..."` (base64 от `0-0`), `Load()` читает как
      отсутствующий.

## 4. Существующие тесты и сборка

- [ ] 4.1 Прогон `go test ./pkg/cfprovider/ -run 'TestEvents' -count=1`; тесты, фиксировавшие
      прежнее продвижение позиции (сердцебиение → `MarkApplied` сразу, позиция батча после
      первого события), обновить; каждое изменение ожидания объяснить здесь (файл, тест,
      старое/новое ожидание, почему новое соответствует спеке).
- [ ] 4.2 Тест бюджета памяти «Нагрузка в пределах бюджета»
      (`TestEventsBufferMemoryBudget`) зелёный без изменений; если маркеры меняют учёт —
      зафиксировать здесь.

## 5. Спека и валидация

- [ ] 5.1 Дельта `specs/domain-cfapi-events-consumer/spec.md`: MODIFIED «Открытие стрима и
      протокол» — сохранены сценарии «Сохранённый курсор подтверждён», «Нет курсора — хвост»,
      «Курсор отклонён», «Неподдерживаемая версия протокола» (заголовки дословно), добавлены
      «Сердцебиение после неприменённых событий», «Обрыв внутри батча», «Позиция 0-0 на
      диске», «Позиция предыдущего поколения»; Verified-by на тесты 1.2, 1.3, 2.2, 3.2, 3.4.
      Проверка: `openspec validate fix-cfapi-events-cursor-precision --strict`.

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
