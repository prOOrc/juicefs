# Tasks — cfapi-surviving-edit

Решения владельца 11.12 ночь: «правка побеждает удаление» — да; rename —
сплит по именам. Гейты — tagged (cfapionly-набор); сьют cfprovider.

## 1. Реализация (pkg/cfprovider)

- [ ] 1.1 Счётчики cntSurvivedDelete/cntSurvivedRename (evCounter :60-85) +
      incCounter-паттерн.
- [ ] 1.2 applyFileDeleted (:904-909): skip → постановка OpUpload по текущему
      пути + Info surviving_edit_delete; конфлик-копия не создаётся (№4).
- [ ] 1.3 applyFileRenamed (:993-998): skip → постановка OpUpload по СТАРОМУ
      пути + Info surviving_edit_rename.
- [ ] 1.4 Страховка reconcile: absent-from-hub + dirty → OpUpload
      идемпотентно (рядом с защитой removeGhost events_walk.go:267-269).

## 2. Тесты (pkg/cfprovider/events_apply_test.go)

- [ ] 2.1 Серверное удаление dirty-файла: файл на диске, OpUpload поставлена,
      после выгрузки in-sync, backend-запись существует, конфликтной копии нет.
- [ ] 2.2 Не-dirty файл при серверном удалении — удаляется как раньше
      (существующие тесты зелёные).
- [ ] 2.3 Серверное переименование dirty-источника: файл на старом пути,
      OpUpload по старому пути, выгрузка создаёт запись; новое имя не
      перезаписывается.
- [ ] 2.4 Ветка backendNewer с конфликтной копией (freshness.go:202-215) —
      без изменений.
- [ ] 2.5 Страховка reconcile: absent-from-hub + dirty → идемпотентная
      OpUpload; removeGhost для dirty по-прежнему не трогает.

## 3. Верификация

- [ ] 3.1 Tagged-гейты: build, vet, сьют cfprovider.
- [ ] 3.2 Стенд P-EDIT-D (после apply, основная сессия): файл dirty (занят
      воркерами/чужим дескриптором), серверное удаление прод-мутацией,
      блокировка снята — локальный файл остаётся, довыгружается, на сервере
      запись существует, in-sync, pending в трее 0.
- [ ] 3.3 Стенд P-EDIT-R: то же с серверным rename — файл на старом пути,
      довыгрузка, две записи на сервере, pending 0.

## Definition of Done

- Тесты 2.1-2.5 зелёные на tagged-гейтах.
- На стенде P-EDIT-D/P-EDIT-R правка довыгружена, счётчики/маркеры видны.
- `openspec validate cfapi-surviving-edit --strict` — без структурных ошибок.

## Известные замечания validate

- WARNING >500-симв — пре-существующий класс SoT (эскалация при архивации).
