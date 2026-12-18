# Tasks

## 1. Счётчики гидрации

- [x] 1.1 Реестр atomic-счётчиков рядом с `ingestFailed` (pkg/cfprovider/provider.go:104): hydrate{active,queued,done,failed,bytes} и ingest{active,queued,done,failed,bytes}.
- [x] 1.2 Инкремент/декремент `active`, инкременты `done`/`failed`/`bytes` вокруг handleFetchData и завершения задания (pkg/cfprovider/fetch.go:172-207; bytes — сумма прочитанных порций).
- [x] 1.3 `queued` гидрации: len() очереди FETCH_DATA диспетчера + канала переполнения (pkg/cfapi/dispatcher.go:84, fetch.go:147); при отсутствии len — отдельные счётчики постановки/взятия (Open Question design.md).

## 2. Счётчики выгрузки

- [x] 2.1 `done`/`bytes` у финализации MARK_IN_SYNC (pkg/cfprovider/ingest.go:1394-1439); `failed` — существующий ingestFailed (provider.go:104); `active` — вокруг runIngest (ingest.go:1181) или len(activeUploads) (provider.go:124).
- [x] 2.2 `queued` выгрузки: journal.Len() (pkg/cfprovider/journal.go:444) минус active плюс окно дебаунсера (ingest.go:423, Received/FiredConsumed :453/:461); семантику подтвердить тестом.

## 3. Репортер маркеров

- [x] 3.1 Горутина-репортер с тикером 2 с рядом с walk-тикером (provider.go:235): правило эмиссии «изменилось с прошлой эмиссии ИЛИ активность», финальная строка серии с active=0 queued=0, остановка по context.
- [x] 3.2 Форматтер строк `[progress] hydrate:`/`[progress] ingest:` — фиксированный порядок ключей, без путей и кавычек, уровень INFO.

## 4. Финальная walk-строка

- [x] 4.1 `walk complete:`/`walk cancelled:` через общий форматтер с ключами `walk:` (pkg/cfprovider/walk.go:473-481; pending=0 для complete, остаток для cancelled); если ключи уже есть — только верификация.

## 5. Тесты и проверки

- [x] 5.1 Золотые строки теста — дословно совпадают с золотыми строками клиентского change add-mount-progress-ui (контракт в design.md обоих репо): периодическая, финальная серия, финальная walk, уровень INFO без verbose.
- [x] 5.2 Тест репортера с фейковым тикером/часами: правило эмиссии, финальная строка, тишина в простое; неотрицательность queued.
- [x] 5.3 Проверки: `go build ./...`, `go vet ./...`, `go test ./pkg/cfprovider/... ./pkg/cfapi/...` (теги сборки — как в текущем конвейере движка; windows-only код — проверки на Windows).
