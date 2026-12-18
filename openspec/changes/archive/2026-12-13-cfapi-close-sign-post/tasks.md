# Tasks: cfapi-close-sign-post

## 1. Классификация

- [x] 1.1 `ingest.go:1164`: связать modified (убрать `_`); `:1190`: skip сузить
  условием `!isUntrackedLocalEdit(inSync, modified)` — in-sync с признаком проваливает
  к `:1194` (постановка без мутаций). Тесты T1 (признак → одна задача, 0 Update,
  0 SetInSyncState, listCalls=0 + регресс-строки таймаута/отказа чтения) и T2
  (= C1: modified=0 → 0 задач; C1 не расширять — в его фикстуре modified=0 явно).
  Регресс-строки таймаута/отказа чтения — прежними тестами
  (TestClassifyStateQueryTimeoutKeepsRouterAlive, plain→upload-ветки) — не правились.

## 2. Pending-путь

- [x] 2.1 `ingest.go:1150-1156`: признак читается ДО коммита гидрации
  (boundedSyncState до commitHydrationAfterClose); commit=true не прерывает
  постановку при признаке; commit=false — провал к классификации. Тесты T3
  (Pending, commit=true, признак → задача после коммита, listCalls=0), T4
  (Pending, commit=false, in-sync+признак → задача, не ignore), T5 (Pending,
  commit=true, без признака → ignore).
  Примечание apply: listCalls в T3/T4 = 1 — ровно stat коммита
  (backendEntryStat); pre-check и классификация backend не читают (нулевая
  прибавка) — см. design.md «Apply-заметки (13.12)».

## 3. Идемпотентность

- [x] 3.1 T6: серия close одного пути с признаком → одна задача (дедуп журнала);
  после исхода (modified=0 в fake) новых задач нет.

## 4. Тестовая модель

- [x] 4.1 ModifiedDataSize в StandardInfo харнесса close-пути (fakeStore/
  fakeIngestStore — переиспользование setModified с *testing.T); управление
  Pending и результатом commitHydrationAfterClose (реюз closeCommitFixture :5386
  и F-фикстур hotfix-серии). T1 — рядом с C1 (C1 — якорь негатива, не расширять).

## 5. Приёмка

- [x] 5.1 `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .`;
  vet с тегами; полный `go test -tags … ./pkg/cfprovider/...` зелёный (весь контракт
  v3.0.19 — 426 тестов — не правится).
- [x] 5.2 Стенд (полный цикл, движок после фикса): — ИСПОЛНЕНО живьём 13.12
  (движок 10e8b769, echo-stage home-john-doe): онлайн-аппенд (16→45) → close →
  **выгрузка за 4.2с БЕЗ рестарта** (второй uploaded-маркер; backend=45), локальный
  контент цел, чтение/rm-propagated регрессий нет. Трасса прогона: в этом прогоне
  фильтр пометил файл dirty штатно (insync=false в fetch-mismatch-маркере
  declared=45 backend=16) — выгрузка пошла dirty-путём; swallow-ветка классификации
  (in-sync+признак) — юнит T1/T3-T5 (live-флейк 1/4, детерминизм недостижим).
  (Онлайн-правка + удалённое обновление → конфликтная копия — юнит G14-класс;
  чтение де-гидратированного → 0 задач — юнит T5-класс; прецедент №4.)
- [ ] 5.3 `openspec validate cfapi-close-sign-post --strict`.

## Definition of Done

1.1-4.1 закрыты; 5.1/5.3 зелёные; 5.2 сценарий (онлайн-правка → close → выгрузка)
живьём; C1 зелёный без правок; мутаций на classify-пути нет (дельта-запрет).
