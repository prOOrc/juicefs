# Tasks: fix-cfapi-backend-path-case

## 1. Ядро: fsPathOf verbatim + backendPathOf

- [ ] 1.1 `provider.go:737-792`: `fsPathOf` — сравнения по `low`, срез `rel`
  из `cleaned` с длиной совпавшего префикса (обе префикс-ветки :766/:778);
  ветка relative :746-755, «..»-побег, промах — без изменений.
  Файлы: pkg/cfprovider/provider.go. Проверка: `go build ./...`.

- [ ] 1.2 `backendPathOf(claimed)`: LookupPath (lower) → Path(ino) (verbatim),
  иначе claimed. Файлы: pkg/cfprovider/provider.go. Проверка: `go build ./...`.

- [ ] 1.3 Точки потребления по таблице design (upload/remove/rename-old/probe/
  FETCH-dir — backendPathOf; mkdir/rename-new — без канонизации); ключи задач —
  явный `strings.ToLower(fsPath)`; аудит каждого значения пути: verbatim.
  Файлы: pkg/cfprovider/ingest.go, fetch.go, placeholders.go.
  Проверка: `go build ./...`, `go vet ./pkg/cfprovider/`.

- [ ] 1.4 Аудит-инвариант: `grep -n "ToLower" pkg/cfprovider/*.go` — каждое
  вхождение отнесено к ключу или к значению пути; список — в design.md
  Apply-заметках. Проверка: grep без необъяснённых значений-путей.

## 2. Журнал по Ino

- [ ] 2.1 `executeDeleteOp` (journal.go:723-777): путь — по `op.Ino` из индекса
  (если Ino известен), иначе op.Path; identity-гарт по канонизированному пути.
  Replay-rename (journal.go:831/:883): old по Ino, new как записано.
  Файлы: pkg/cfprovider/journal.go. Проверка: `go test ./pkg/cfprovider/ -run TestJournal -count=1`.

## 3. Наблюдаемость удалений (ENOENT)

- [ ] 3.1 Общий помощник исходов `deleted|absent|ambiguous` для executeDeleteOp
  и propagateDelete: ENOENT известной записи → `backend=absent` + WARN (ino,
  путь); штатные каталоговые ENOENT — без WARN; `outcome=propagated` не меняется.
  Файлы: pkg/cfprovider/journal.go, ingest.go.
  Проверка: `go test ./pkg/cfprovider/ -run TestDeleteOutcome -count=1 -v`.

- [ ] 3.2 H1: при ENOENT известной записи — листинг родителя; ровно один
  регистровый кандидат с совпавшим inode → удаление по нему (`backend=deleted-case`,
  WARN); >1 или чужой → `backend=ambiguous`, ничего не удалять.
  Файлы: pkg/cfprovider/journal.go, ingest.go.
  Проверка: `go test ./pkg/cfprovider/ -run TestSelfMutationGate -count=1` (регрессия) + новые.

## 4. One-shot приведение индекса

- [ ] 4.1 Слот в старте: cmd/clouddrive.go после NewIndex (:741), до replay/
  StartWalk/events; обход List от корня, спуск только в известные каталоги,
  переписывание только существующих byIno; маркер-файл в state-dir; сбой →
  ERROR без маркера. Файлы: cmd/clouddrive.go, pkg/cfprovider (новый файл
  indexrepair.go или provider.go). Проверка: `go build ./...`.

- [ ] 4.2 Тесты приведения: legacy-фикстура (lower byIno) → verbatim; маркер;
  второй старт без листингов; сбой — без маркера (T11).
  Проверка: `go test ./pkg/cfprovider/ -run TestIndexRepair -count=1 -v`.

## 5. Тест-модель регистра

- [ ] 5.1 Строгий двойник: fakeIngestBackend уже exact-match — зафиксировать
  тестом T0 (List("00production") пуст на `00PRODUCTION`; Open/Delete lower —
  not found, объект цел). Файлы: pkg/cfprovider/ingest_test.go.
  Проверка: `go test ./pkg/cfprovider/ -run TestBackendPathCase -count=1`.

- [ ] 5.2 TestFSPathOf переписать (placeholders_test.go:1293-1326): verbatim-хвост
  (`c:\...\COMPANIES` → `COMPANIES`; `\USERS\U\…companies\SUB\FILE` → `SUB/FILE`
  с регистром входа); relative — без изменений (T1).
  Проверка: `go test ./pkg/cfprovider/ -run TestFSPathOf -count=1 -v`.

- [ ] 5.3 Негативы T2-T9: индекс (T2), наполнение без смены регистра и без
  перезаписи при ошибке листинга (T3), open/probe (T4), выгрузка нового (T5)
  и известного (T6), mkdir/rename+case-only (T7), удаление файла/каталога (T8),
  журнал по Ino (T9). Файлы: pkg/cfprovider/backendpath_test.go (новый).
  Проверка: `go test ./pkg/cfprovider/ -run TestBackendPathCase -count=1 -v`.

- [ ] 5.4 T10 ENOENT: absent-маркер+WARN при отсутствии; без маркера при
  наличии; H1-ветки deleted-case/ambiguous.
  Проверка: `go test ./pkg/cfprovider/ -run TestBackendPathCase -count=1 -v`.

## 6. Приёмка и релиз

- [ ] 6.1 Полный контракт: `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .`;
  vet с тегами; `go test -tags … ./pkg/cfprovider/... -count=1` зелёный
  (все 445 прежних + новые); `openspec validate fix-cfapi-backend-path-case --strict`.

- [ ] 6.2 Стенд M1 (свежий state-dir, ветка fix-cfapi-backend-path-case движок):
  reconnect → walk → чтение UPPERCASE-файлов (00PRODUCTION-класс) → **чтение
  того самого mp4** → полный цикл create/edit/rename/mkdir/delete с проверкой
  отсутствия `backend=absent`. Протокол — в tasks-комментарии.

## Definition of Done

- `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .` — без ошибок.
- `go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfprovider/...` — чисто.
- `go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfprovider/... -count=1`
  — зелёный, число тестов ≥ 445, все lower-контракты ключей сохранены.
- `openspec validate fix-cfapi-backend-path-case --strict` — valid (только
  пре-существующие >500-варнинги MODIFIED/гигантов, если появятся).
- Стенд 6.2 PASS (чтение UPPERCASE + mp4) — до archive; golangci-lint в репо
  не настроен (прецедент архивов).
