# add-clouddrive-repair

## Why
При смерти/рестарте провайдера в момент негидрированного транзита плейсхолдер
деградирует в обычный файл с дырами (атрибуты 0x401020: RECALL_ON_DATA_ACCESS и
OFFLINE, без REPARSE_POINT). Такие файлы не открываются, чтения не доходят до
провайдера; на стенде 4 таких mov (корпус приёмки фазы 2). Живой спайк 16.12:
на деградировавшем файле висят и CfOpenFileWithOplock (движковый режим), и
CreateFile GENERIC_READ (даже с FILE_FLAG_OPEN_REPARSE_POINT); проходит только
FILE_READ_ATTRIBUTES. Подкоманды ремонта нет; `cleanup --apply` делает обратное
(орфаны-плейсхолдеры → обычные файлы). Приложение не может отремонтировать само:
формат identity принадлежит движку (8 байт LE inode, pkg/cfprovider/placeholders.go:256),
дублирование в аппе — хрупкая связка. Контракт апп↔движок — короткоживущий
дочерний процесс (argv + stdout-строка + terminate), соответствует supervision-модели.

## What Changes
- Новая подкоманда `clouddrive repair PATH [--pin]` для одного деградировавшего файла
  под sync root.
- Identity (8B LE inode) и ожидаемый размер — из индекса движка (`--state-dir`,
  `Index.LookupPath`, тот же lookup, что status PATH).
- Преобразование обезвоживающее (CF_CONVERT_FLAGS: DEHYDRATE; точный набор —
  задача-скачок 0.3): локальные данные цели отбрасываются, дыры НЕ становятся
  валидными данными.
- Watchdog на весь путь изменения: открытие/конвертация деградировавшего файла могут
  висеть в фильтре (спайк) — по таймауту 30 с процесс печатает
  `error code=open_timeout` и ЗАВЕРШАЕТСЯ (выход из процесса убивает застрявший
  системный вызов; консьюмер-апп дополнительно убивает child через 60 с).
- Итоговая строка `[progress] repair: …` в stdout; диагностика в stderr; коды отказов:
  outside_root, not_found, is_directory, not_degraded, not_in_index, size_mismatch,
  open_timeout, convert_failed, verify_failed, pin_failed.

## Capabilities
### New Capabilities
- `clouddrive-repair`: поведение подкоманды repair.
### Modified Capabilities
Нет.

## Non-goals (запреты исполнителю)
- НЕ разрегистрировывать и не регистрировать sync root.
- НЕ обрабатывать больше одного пути за запуск; НЕ добавлять рекурсию и --all.
- НЕ гидрировать файл и НЕ читать его содержимое: ремонт только восстанавливает
  валидность плейсхолдера.
- НЕ сохранять локальные данные ремонтируемого файла: преобразование только
  обезвоживающее.
- НЕ менять cleanup --apply, serve и поведение провайдера в обычной работе.
- НЕ добавлять автоматический ремонт внутри serve.
- НЕ редактировать существующие тесты.

## Impact
- Код: E:\cmd\clouddrive.go (подкоманда в Subcommands :336-399; родительские флаги
  --root :95 / --state-dir :104 читаются через c.String); новый
  E:\pkg\cfprovider\repair.go; используются cfprovider.Index.LookupPath
  (pkg/cfprovider/index.go:324; IndexPathJournal+NewIndex — как в cloudDriveStatusPath
  cmd/clouddrive.go:701-704), cfapi.ConvertToPlaceholderByPath
  (pkg/cfapi/cfapi.go:394-407), cfapi.SetPinStateByPath (operations.go:447-459),
  cfapi.PlaceholderStandardInfoByPath.
- Тесты: новый E:\pkg\cfprovider\repair_test.go (чистая логика с подменой ops).
- Контракт для аппа: argv + грамматика итоговой строки (design.md).
- Стоимость: отремонтированный файл скачивается целиком заново.
