# Tasks: add-session-on-the-fly

Все команды — из корня ворктри
`C:/Users/iobukhov/github/juicefs.worktrees/feature/fix-cfapi-followups`, Windows.

## 1. Реализация

- [x] T1 Реестр: флаг `onTheFly` у `hydrationSession` (публикация после
  установки), `addOnTheFly` с дедупликацией гоночного создания
  (pkg/cfprovider/hydration.go). Проверка:
  `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .`,
  TestFetchOnTheFlyCreationDedup [НОВЫЙ ТЕСТ].
- [x] T2 Fetch-путь: hook widening-решения в `handleFetchData` (создание
  `sessionOnTheFly` при initiator=self и lookup-промахе; pin-проверка только
  при создании), асинхронный `watchOnTheFlyPin` на обоих путях терминала
  сессионной джобы (RESTART-ветка и post-finish), `onTheFlyPathOf`
  (pkg/cfprovider/fetch.go). Проверка: TestFetchOnTheFlyPinnedSelfRestart,
  TestFetchOnTheFlyNotPinnedAndForeign, TestFetchOnTheFlyGuards,
  TestFetchOnTheFlyUnpinAsyncRemoval [НОВЫЙ ТЕСТ].

## 2. Верификация

- [x] 2.1 `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -buildvcs=false .`
- [x] 2.2 `CGO_ENABLED=0 go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfprovider/ ./cmd/`
- [x] 2.3 `CGO_ENABLED=0 go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfprovider/ -count=1` — полный пакет (вкл. 30 тестов add-explicit-self-hydration и FETCH_JOB-диагностику 26ddfe85). Windows-юниты повторно — на этапе деплоя (вердикт mac cc5569c).
- [x] 2.4 `CGO_ENABLED=0 go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./cmd/ -run TestClouddrive -count=1` — cmd-регресс.
- [x] 2.5 `openspec validate add-session-on-the-fly --strict` и
  `openspec validate add-explicit-self-hydration --strict` — оба зелёные (второй change заархивирован @851ea86a).
- [x] 2.6 gofmt изменённых файлов (в worktree CRLF-checkout — проверка по
  LF-нормализованному содержимому).

## 3. Согласование смежного change

- [x] 3.1 Снять противоречие Non-goal в add-explicit-self-hydration:
  proposal.md «Не расширять RESTART_HYDRATION запросы файлов вне активной
  сессии явной гидратации» → «вне активных сессий явной гидратации и
  сессий-на-лету» (формулировки согласованы с этим change).

## Definition of Done

- tagged build/vet — зелёные; `go test ./pkg/cfprovider/ -count=1` — зелёный;
  cmd-регресс — зелёный; `openspec validate` обоих change — зелёные.
- Известное ограничение «onTheFly-сессии без fetch'ей остаются в реестре»
  зафиксировано в design Risks (TTL/sweep — follow-up, Non-goals).
- Коммит на линию feature/fix-cfapi-followups (выполняет основная сессия).
