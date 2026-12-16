# add-clouddrive-repair — tasks

## 0. Скачок на стенде (после сборки, до приёмки; блокирует ТОЛЬКО живую приёмку, не код)
- [ ] 0.1 Состояние фильтра сбрасывается ребутом машины; воспроизвести деградацию на
      отладочном маунте (jfs-tmp: serve + pin файла + kill serve в транзите гидрации),
      проверить attr-пробу (FILE_READ_ATTRIBUTES OK) и что read-intent открытие висит.
- [ ] 0.2 После ребута на воспроизведённом файле: repair должен пройти ok — зафиксировать
      рабочий набор CF_CONVERT_FLAGS (Dehydrate|MarkInSync; при отказе — варианты с
      EnableOnDemandPopulation / ForceConvertToCloudFile), атрибуты, OnDiskDataSize,
      логический размер после.
- [ ] 0.3 Записать выбранный набор флагов в этот design.md.

## 1. Чистая логика
- [ ] 1.1 Новый pkg/cfprovider/repair.go: RepairOps, RepairRequest, RepairResult,
      Repair, Line — по design.md (включая watchdog 30 с с печатью open_timeout и
      os.Exit(1)).
- [ ] 1.2 Новый pkg/cfprovider/repair_test.go: таблица классификации, поток ok,
      все отказы, грамматика строк (в т.ч. путь с пробелами).
- [ ] 1.3 go test ./pkg/cfprovider/ -run Repair — зелёный.

## 2. Подкоманда CLI
- [ ] 2.1 cmd/clouddrive.go: подкоманда `repair PATH [--pin]` в Subcommands
      (:336-399); родительские --root/--state-dir через c.String; usage при
      неверном числе аргументов.
- [ ] 2.2 Реальная реализация RepairOps: IndexPathJournal+NewIndex+LookupPath
      (cloudDriveStatusPath :701-704 как образец; indexPath `/a/b`);
      ConvertToPlaceholderByPath с флагами кандидата; SetPinStateByPath;
      PlaceholderStateByPath/PlaceholderStandardInfoByPath.
- [ ] 2.3 stdout содержит только итоговую строку с префиксом; диагностика — в stderr;
      коды выхода по spec.
- [ ] 2.4 cobra/urfave-cli-регистрация без правок существующих подкоманд.

## 3. Проверка
- [ ] 3.1 go build ./... ; go vet ./... ; go test ./... — зелёные.
- [ ] 3.2 Существующие *_test.go не изменены (git diff --stat).
- [ ] 3.3 На здоровом placeholder-файле: repair печатает `skipped reason=placeholder`,
      код 0. На plain-файле без RECALL: `error code=not_degraded`. (ok-путь — после
      скачка 0.2.)
