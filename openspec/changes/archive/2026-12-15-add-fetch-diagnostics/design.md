# Design: add-fetch-diagnostics

## Context

`handleFetchData` (fetch.go:207-348) создаёт job, зовёт `readFetch` (:256), отправляет ровно
один ответ через `p.store.TransferData` (:290) и логирует только при отказе `CfExecute` (:292).
`readFetch` (:358-446) проверяет отмену до старта (:361-364) и между порциями (:407-410), читает
порциями `fetchBlock` = 4 МБ (:404-440). `fetchStatusOf` (:525-537): context.Canceled →
`StatusCloudFileRequestCanceled` (0xC000CF1B). Отказный ответ несёт Length = job.RequiredLength
и nil-буфер (:281-284).

Декод HRESULT (certutil, 14.12): 0x8007018e = Win32 398 «The cloud operation was canceled by
user» — диапазон ERROR_CLOUD_FILE_* (cldflt-специфика). Ранее неверное имя POSSIBLE_DEADLOCK
снято.

## Goals / Non-Goals

Goal: получить геометрию джоб (off/len), initiator, причину отмены и прогресс на момент
отмены на живом репро за один рестарт стенда. Non-Goals: см. proposal.md — на wire ничего не
меняется.

## Decisions

### D1. Контракт записи — одна grep-абельная строка

    FETCH_JOB fileID=<n> xfer=<hex|na> off=<n> len=<n> initiator=<self|foreign|unknown> inflight=<n> phase=<started|piece|completed|canceled|failed> bytes=<n> pieces=<n> elapsed=<ms>

Опциональные ключи: `pieceMs` (phase=piece); `cause`, `hresult`, `status`, `respLen`
(терминальные). Текст записи — чистая функция (тесты без захвата лога). `xfer` — transfer key
колбэка, если джоба его несёт, иначе `na`. Существующая строка :292 не меняется (отчёт о
дефекте ссылается на неё).

### D2. Точки хуков (логика чтения не меняется)

- `started`: в `handleFetchData` перед вызовом `readFetch` (:256).
- `piece`: в цикле readFetch (:404-440) после каждой успешной порции; счётчики на job.
- Терминальная: после возврата `CfExecute` (:281-292), на обоих путях.
- `inflight`: инкремент на `started`, декремент на терминальной.

### D3. Причина отмены (cause)

Каждый источник отмены выставляет cause на job до отмены: обработчик CANCEL_FETCH_DATA —
`filter-cancel`; каждый fetch-watchdog — `watchdog`; shutdown провайдера и teardown
transfer-таблицы — `shutdown`; `deadline` выводится из ошибки контекста джобы на терминальной
записи (истёк дедлайн контекста); без идентифицированного источника — `other`. Без
`context.WithCancelCause` (независимость от версии Go).

### D4. Инициатор (initiator)

`self` — если процесс-источник колбэка совпадает с процессом провайдера; `foreign` — иначе;
`unknown` — если информация колбэка не раскрывает источник. Поле-источник — что несёт
CallbackInfo (сверить при кодинге: transfer key/процесс/NTSTATUS).

### D5. Уровни и объём

`started`, `piece`, `completed`, `FETCH_CANCEL` — Debug. `canceled`, `failed` и
cancel-response-rejected — Warn (ретрай-цикл виден без Debug). Максимум одна `piece`-запись на
4 МБ; rate-limiter не нужен.

### D6. Ветка 0x8007018e

Дополнительный Warn `class=cancel-response-rejected` с фактами: движок ответил отменой,
чтение было прервано ранее (см. `cause`), отказ — вторичное событие. Влияет ли отказ на
ретрай-цикл — не утверждается. Символьное имя Win32 398 включается только после верификации
(сделано: certutil — «The cloud operation was canceled by user», диапазон ERROR_CLOUD_FILE_*).

### D7. Записи PIN-revalidate гидрации

    REVALIDATE fileID=<n> step=<unpin|update|repin|hydrate-begin|hydrate-end> size=<n> deadline=<none|remaining> read=<n> elapsed=<ms> err=<text>

В `revalidatePlaceholder` (events_apply.go:807-838) и вокруг `store.Hydrate`
(placeholders.go:505-509). `hydrate-begin` — размер и остаток дедлайна контекста;
`hydrate-end` — байт прочитано, elapsed, err (Warn при ошибке). Эти записи различают, кто
ведёт ~75с-цикл: движок (дедлайн revalidate предшествует отменам) или фильтр (отмены без
завершённого `hydrate-end`).

### D8. Корреляция с гипотезой само-гидрации

Если initiator=`unknown`, драйвер цикла определяется порядком `REVALIDATE`, `FETCH_CANCEL` и
терминальных `FETCH_JOB` в одном цикле. `elapsed` — по монотонным часам.

## Changes

Контракты (не реализация):

```go
// pkg/cfprovider/fetch.go — счётчики на job и diagnose-хелпер
type fetchDiag struct{ bytes, pieces int; start, lastPiece time.Time }
// + cause-поле на job, inflight-счётчик на Provider
func (p *Provider) logFetchJob(job, phase, diag)   // чистая функция текста
func fetchInitiatorOf(job) string                  // self|foreign|unknown
```

- pkg/cfprovider/fetch.go: счётчики, хуки D2, cause-поле, запись 0x8007018e-ветки.
- pkg/cfprovider: inflight на Provider; FETCH_CANCEL-запись в CANCEL-обработчике.
- pkg/cfprovider/events_apply.go + placeholders.go: REVALIDATE-записи.

## Testing

| Тест | Что проверяет |
|---|---|
| TestFetchJobStartedRecord | started-запись с off/len/initiator/inflight |
| TestFetchJobPieceRecords | piece-записи только у multi-piece; pieceMs |
| TestFetchJobCompletedRecord | терминальная completed c bytes/pieces/elapsed/hresult |
| TestFetchJobCanceledRecord | cause/bytes/pieces/hresult/status/respLen на Warn |
| TestFetchJobFailedRecord | err-ветка |
| TestCancelResponseRejectedRecord | class=cancel-response-rejected с параметрами ответа |
| TestFetchCancelRecord | FETCH_CANCEL до отмены джобы |
| TestRevalidateHydrateRecords | begin/end на пути revalidate |

Реальный CfExecute в юнит-тестах невоспроизводим (fakeStore) — HRESULT-ветка тестируется
подстановкой статуса ответа; живой репро — стенд-гейт (секция 6 tasks).

## Invariants

- I1. Поведение чтения/ответа побайтно прежнее (только записи).
- I2. Диагностика не меняет уровни/объём существующих логов (:292 сохранён).
- I3. Записи однострочные key=value (grep-абельность).

## Risks / Mitigations

| Риск | Митигация |
|---|---|
| Debug-шум других подсистем в окне наблюдения | окно time-boxed |
| initiator остаётся unknown | D8: порядок записей как дискриминатор |
| Стоимость логирования на read-пути | ничтожна против секундных порций; level-check до форматирования |

## Migration Plan

Миграции нет.

## Open Questions

- Какое поле CallbackInfo доходит до job для initiator (сверить при кодинге).
- Пишет ли этот билд fetch-phase/DEBUG-строки вообще (на стенде их не видно — возможно,
  уровень или отсутствие кода; диагностика заменяет).
