# Tasks: add-fetch-diagnostics

## 1. Lifecycle-записи fetch-джобы

- [ ] 1.1 pkg/cfprovider/fetch.go: счётчики на job (bytes, pieces, start, lastPiece),
  cause-поле; inflight-счётчик на Provider; FETCH_JOB phase=started перед readFetch (:256).
- [ ] 1.2 FETCH_JOB phase=piece после каждой успешной порции в цикле readFetch (:404-440),
  только multi-piece.
- [ ] 1.3 Терминальная FETCH_JOB после возврата CfExecute (:281-292) на обоих путях;
  существующая строка :292 сохранена.
- [ ] 1.4 Текст записи — чистая функция; классификатор initiator — чистая функция.
- Verify: `go build ./... && go vet ./pkg/cfprovider/...`

## 2. Причина отмены и CANCEL-запись

- [ ] 2.1 cause-значения: filter-cancel (CANCEL-обработчик), watchdog (каждый watchdog),
  shutdown (provider shutdown / transfer-table teardown), deadline (из ошибки контекста),
  other (дефолт).
- [ ] 2.2 FETCH_CANCEL-запись при получении CANCEL_FETCH_DATA-колбэка.
- Verify: `go build ./... && go vet ./pkg/cfprovider/...`

## 3. Отвергнутый ответ-отмена

- [ ] 3.1 Warn `class=cancel-response-rejected` для HRESULT 0x8007018e с параметрами
  отправленного ответа (fileID/xfer/off/len/cause/status/respLen/hresult).
- [ ] 3.2 Символьное имя Win32 398 верифицировано (certutil: «The cloud operation was
  canceled by user») — включено в комментарий, в текст записи — только код.
- Verify: `go build ./... && go vet ./pkg/cfprovider/...`

## 4. PIN-revalidate записи

- [ ] 4.1 REVALIDATE-записи в revalidatePlaceholder (events_apply.go:807-838) и вокруг
  store.Hydrate (placeholders.go:505-509).
- Verify: `go build ./... && go vet ./pkg/cfprovider/...`

## 5. Тесты

- [ ] 5.1 Multi-piece: started + piece за каждую порцию + completed; single-piece — без piece.
- [ ] 5.2 Отмена после k порций: phase=canceled с cause/bytes/pieces; дедлайн контекста →
  cause=deadline.
- [ ] 5.3 Ошибка чтения: phase=failed с err; 0x8007018e-ветка →
  cancel-response-rejected-запись.
- [ ] 5.4 Классификатор initiator: self/foreign/unknown.
- [ ] 5.5 FETCH_CANCEL-запись; REVALIDATE begin/end.
- Verify: `CGO_ENABLED=0 go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfprovider/ -run 'FetchJob|FetchCancel|Revalidate|CancelResponse' -count=1 -v`

## 6. Верификация и DoD

- [ ] 6.1 `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -buildvcs=false .`
- [ ] 6.2 `CGO_ENABLED=0 go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfprovider/ ./cmd/`
- [ ] 6.3 `go test ./...` не хуже базы ветки (преждесуществующие env-отказы — A/B stash).
- [ ] 6.4 `openspec validate add-fetch-diagnostics --strict`.

## 7. Стенд (вне кода — основная сессия)

- [ ] 7.1 Деплой движка, рестарт, Debug-окно, воспроизведение на трёх больших файлах,
  сбор FETCH_JOB/FETCH_CANCEL/REVALIDATE + du-динамика, таблица фактов в канал
  (протокол в design.md).
