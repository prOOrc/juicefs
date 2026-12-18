# add-clouddrive-repair — design

## Решение
Логика ремонта — чистая функция над интерфейсом операций; CLI только собирает реальные
операции и печатает итог. Новый файл E:\pkg\cfprovider\repair.go:

    type RepairOps interface {
        Lstat(path string) (attrs uint32, size int64, isDir bool, err error)
        Lookup(path string) (inode uint64, expectedSize int64, err error) // индекс, как status PATH
        Convert(path string, identity []byte, flags uint32) error        // ConvertToPlaceholderByPath
        State(path string) (state uint32, onDisk int64, size int64, err error)
        Pin(path string) error                                            // SetPinStateByPath
    }
    type RepairRequest struct { Path, Root string; Pin bool }
    type RepairResult struct { Verb, Code, Reason string; SizeIndex, SizeFile, OnDisk int64 }
    func Repair(ctx context.Context, ops RepairOps, req RepairRequest) RepairResult
    func (r RepairResult) Line(path string) string

Порядок в Repair:
1. Проверка PATH внутри Root (filepath-нормализация, регистронезависимо на Windows)
   → outside_root.
2. ops.Lstat: не существует → not_found; каталог → is_directory;
   REPARSE_POINT → skipped reason=placeholder;
   нет RECALL_ON_DATA_ACCESS → not_degraded.
3. ops.Lookup: нет записи → not_in_index; ожидаемый размер — КОГДА ЗАДАН — не равен
   фактическому → size_mismatch (оба размера в Line). Production-индекс размера не
   хранит (journal — только inode→путь), поэтому в проде размерные проверки не
   срабатывают; контракт полон и покрыт фейками (ревью 16.12).
4. ops.Convert под watchdog: goroutine + таймер 30 с; при истечении — печать
   `error code=open_timeout` и os.Exit(1) (выход процесса убивает застрявший в
   фильтре syscall — спайк 16.12: CfOpenFileWithOplock и GENERIC_READ на
   деградировавшем файле висят; FILE_READ_ATTRIBUTES проходит).
   Консьюмер (апп) дополнительно убивает child через 60 с.
5. ops.State: состояние валидно, OnDiskDataSize == 0 и (когда размер задан) размер
   равен size_index — иначе verify_failed.
6. При --pin: ops.Pin, ошибка → pin_failed.

Identity: 8 байт LE inode — тот же формат, что createEntry/makeCreateInfo
(pkg/cfprovider/placeholders.go:256-257, :642-643).

Lookup: IndexPathJournal(stateDir) + NewIndex(stateDir) + Index.LookupPath(indexPath)
— как в cloudDriveStatusPath (cmd/clouddrive.go:701-704); indexPath в стиле `/a/b`
(разделители нормализовать).

Грамматика итоговой строки (stdout; path — всегда последний токен до конца строки):
    [progress] repair: ok size=<n> on_disk=<n> path=<...>
    [progress] repair: skipped reason=placeholder path=<...>
    [progress] repair: error code=<code> [size_index=<n> size_file=<n>] path=<...>

## Почему обезвоживающее преобразование
Обычное преобразование считает данные на диске валидными: дыры стали бы валидными
нулями, и гидрация их пропустила бы (и app-блоки, и store.Hydrate движка обходят
диапазон, не перекачивая «валидные» участки). Какие участки деградировавшего файла
целы, а какие порваны транзитом, определить нельзя — данные отбрасываются, файл
скачивается целиком. Постусловие OnDiskDataSize == 0 подтверждает обезвоживание.

CF_CONVERT_FLAGS (pkg/cfapi/consts.go:319-324): ConvertFlagNone=0x0,
MarkInSync=0x1, Dehydrate=0x2, EnableOnDemandPopulation=0x4, AlwaysFull=0x8,
ForceConvertToCloudFile=0x10. Базовый кандидат: Dehydrate|MarkInSync; рабочий набор
фиксирует задача-скачок 0.3 (на воспроизведённом корпусе после сброса состояния
фильтра ребутом).

## Эффективное представление атрибутов (квирка 26300, живой факт 16.12)
Все три API без открытия хендла — GetFileAttributesEx, FindFirstFile, os.Lstat —
дают «каталог минус REPARSE_POINT минус OFFLINE»: REPARSE в эффективном виде НЕ
виден никогда. Классификация поэтому по pin-битам: плейсхолдер = UNPINNED|PINNED
установлен (движковые плейсхолдеры несут их всегда); деградировавший = RECALL
без pin-битов. Остаточный риск: деградировавший с СОХРАНЁННЫМ pin-битом был бы
классифицирован skipped — апп тогда получит probe_timeout (подвисшая проба
плейсхолдера) и fail без подвисания; приемлемый graceful-исход.

## Подкоманда CLI
Анонимная *cli.Command в Subcommands (cmd/clouddrive.go:336-399):
Name "repair", ArgsUsage "PATH [--pin]", флаг --pin; родительские --root/--state-dir
читаются через c.String. Разрешение пути — как у pin (cloudDriveLocalPath
:1475 / cloudDriveResolveLocalPath :1481) либо прямой filepath-путь: PATH трактуется
как ЛОКАЛЬНЫЙ путь файла (апп передаёт абсолютный путь под RootPath), --root задаёт
границу.

## Тесты (новый repair_test.go, подмена RepairOps)
- Таблица классификации шага 2 (без файловой системы).
- Поток ok: порядок вызовов, переданные identity (8B LE) и флаги, постусловие.
- Каждый отказ: outside_root, not_found, is_directory, not_degraded, not_in_index,
  size_mismatch, convert_failed, verify_failed, pin_failed.
- Грамматика строк, включая путь с пробелами.
