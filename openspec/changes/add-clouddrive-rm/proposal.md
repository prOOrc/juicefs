# Proposal: add-clouddrive-rm

## Why

На прод-томе vector/company home-john-doe есть две ПУСТЫЕ lowercase-директории,
отличающиеся от живых UPPERCASE только регистром («регистровые близнецы»).
Hub-verbatim-walk скипает их как коллайдеров (hub entries, walk.go:541), и ни
один клиент не может к ним адресоваться: Windows-вид тома регистронезависим
(`mount` форсирует `CaseInsensi=true`, cmd/mount.go:663), поэтому клиентский
rmdir разрешается в ЖИВОЙ UPPERCASE-каталог (проверено живьём 14.12, коорд-канал
coord/2026-12-14-1600-win-b-rmdir-verdict.md).

Ни один существующий верб их не сносит:

- `rmr` — маунт-уровневый: требует FUSE-маунт, которого нет ни на Windows-CfAPI,
  ни в подах (попытка mac в поде 14.12: FATAL «lookup inode for /go/...»).
- Мета-уровневые вербы `ls` (cmd/clouddrive.go:1127-1150) и `hash`
  (cmd/clouddrive.go:1155-1197) — read-only.

Стек clouddrive уже даёт все нужные свойства — change это один тонкий верб с
тестами:

- Точный регистр: стек строится на `meta.DefaultConf()` с `CaseInsensi=false`
  (pkg/meta/config.go:55,73); `Lookup` (pkg/meta/base.go:1368-1412) берёт
  case-insensitive fallback (`resolveCase`, pkg/meta/base.go:1356-1366) только
  при выставленном `CaseInsensi`.
- Изоляция корня: `Chroot(subdir)` ремапит корневой inode (cmd/clouddrive.go:990).
- Семантика удаления: `fs.Delete` (pkg/fs/fs.go:547) → `Delete0`
  (pkg/fs/fs.go:588-608) — файл через `Unlink`, директория через `Rmdir`
  (только пустая; непустая → `ENOTEMPTY`).
- Trash: одиночные `Unlink`/`Rmdir` не несут флага обхода trash
  (pkg/meta/grpc_client_fuse.go:407-413); решение принимает метасервис по
  политике тома (pkg/meta/grpc_server_fuse.go:739-754, pkg/meta/base.go:3246-3251).

Владелец дал [GO на снос] ровно двух проверенных пустых lowercase-путей
(инспекция mac: обе цели пустые, живые UPPERCASE — 7 и 31 ребёнок — не
трогаются). Верб закрывает весь класс «снос неотиндексированных пустых
хвостов» без маунта.

## What Changes

- Новый subcommand `juicefs clouddrive rm META-URL PATH [PATH...]` в
  cmd/clouddrive.go (только Windows-сборка, регистрация рядом с остальными
  вёрбами, cmd/clouddrive.go:268-330). Для каждого `PATH` удаляет один
  существующий файл или пустую директорию через `withCloudDriveStack`
  (cmd/clouddrive.go:1091) с точнорегистровым матчингом имён, путь относительно
  `--subdir`. Каждый `PATH` обрабатывается независимо; rc=0 только если удалён
  каждый `PATH`.
- Новые тесты в cmd/clouddrive_rm_test.go на мета-only in-memory fixture
  (паттерн createTestFS, pkg/fs/fs_test.go:691).
- Дельта спеки domain-cfapi-provider: только ADDED Requirements (3 требования).
- Без изменений в pkg/, gRPC-контрактах, метасервисе, рецепте релизной сборки и
  не-Windows заглушке (cmd/clouddrive_other.go:29-41).

### Capabilities

- `domain-cfapi-provider` — дельта в specs/domain-cfapi-provider/spec.md:
  `## ADDED Requirements` (3 требования). Ни одно существующее требование не
  модифицируется и не удаляется.

### Impact

- Код: cmd/clouddrive.go (регистрация и логика верба), cmd/clouddrive_rm_test.go
  (новый).
- Спеки: openspec/specs/domain-cfapi-provider/spec.md через дельту.
- Ops: один операторский прогон на прод-томе по двум approved-путям (tasks,
  секция 6). Без деплоя метасервиса.

## Related Requirements

| Requirement (openspec/specs/domain-cfapi-provider/spec.md) | Якорь | Связь |
|---|---|---|
| Backend Path Case Preservation | spec.md:1522 | `rm` — операторский counterpart: адресует сохранённые имена ровно как они лежат на backend |
| Deletion ENOENT Observability | spec.md:1580 | `rm` держит CLI-консистентность: отсутствующий точнорегистровый путь репортится и валит прогон |
| Гидратация по требованию | spec.md:201 (`hash` в THEN :207) | `rm` входит в то же мета-семейство операторских инструментов |
| Выгрузка новых и изменённых файлов | spec.md:245 (`hash`/`status` в THEN :251) | то же семейство; их поведение не меняется |
| Распространение удалений, переименований и создания каталогов | spec.md:615 (`ls` в THEN :624) | `ls`/`hash` — инструменты сверки, `rm` — дополнение; поведение существующих вербов не меняется |

## Non-goals

- Рекурсивное удаление в любой форме: ни мета-уровневый рекурсивный Remove, ни
  walk-and-delete цикл, ни `-r`/`-R`/`--recursive`. Непустая директория
  отказывается с `ENOTEMPTY`.
- Любой флаг, меняющий что/как удаляет `rm`: нет `--force`, нет `--skip-trash`,
  нет trash-опций.
- Изменения сборки общего стека (`Load(true)`, STS, session) для ls/hash/rm.
- Замена, обёртка или изменение `rmr`.
- Интеграция в приложение v3 или дата-путь CfAPI-провайдера
  (pkg/v3/engine.go:162 продолжает звать только `serve`).
- Изменения под pkg/ (pkg/meta, pkg/fs, proto, gRPC-сервер) и редеплой
  метасервиса.
- Не-Windows поддержка: cmd/clouddrive_other.go остаётся как есть.
- Dry-run, режим листинга, JSON-вывод, интерактивное подтверждение,
  дедупликация повторных PATH, проверки бит прав.
- Реиндексация hub и обработка коллизий после сноса.
- Рецепт релиза, нумерация версий, изменения инсталлятора.
