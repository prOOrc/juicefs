# Proposal: cfapi-offline-edit-startup-reconcile

## Why

Платформа не снимает in-sync при локальной правке (офлайн при выключенном serve и,
как доказано probe'ом 12.12, даже при онлайн-записи — класс «проглоченной правки»).
Рестарт-пути (проверка свежести, нормализация при усыновлении, ревалидация по событию)
могут выполнить дегидратирующий Update по вердикту equal/backendNewer раньше, чем гейт
insync-size-mismatch-gate снимет in-sync и заведёт выгрузку — 12.12 живьём воспроизведена
потеря данных (R9). VerifyInSync здесь не защищает: файл остаётся in-sync, аттестация
проходит.

Верифицированный носитель (probe cldapi.dll, стенд 12.12, файл 17Б):
`CF_PLACEHOLDER_STANDARD_INFO.ModifiedDataSize` (грязные байты с последней синхронизации)
трекается фильтром наперекор залипшему in_sync — растёт при любой записи (онлайн +11 →
modified=11, in_sync=true; офлайн +4 → modified=15, in_sync=true), сбрасывается в 0
завершившейся синхронизацией и не учитывает FETCH-гидрацию читателем. Поле уже читается
существующим `StandardInfoOf` (pkg/cfapi/structs.go:540-551) — детекция без новых биндингов
и без дополнительных I/O. Предикат: **подозрение = in-sync && ModifiedDataSize > 0**.
Устаревший плейсхолдер (чужая выгрузка не применена, локальных записей нет) даёт
modified=0 — не подозрение; ложных классов нет.

## What Changes

- Вводится признак «нетрекнутая локальная правка»: in-sync && ModifiedDataSize > 0
  (поле добавляется в freshAssess/placeholderFacts — носитель уже читается).
- Детекторы ставят задачу выгрузки и не мутируют подозрение:
  - H1 — checkFreshness, ветка backendNewer (до pinned-ветки): задача вместо ревалидации;
  - H2 — нормализация при усыновлении (ensureDehydrated): дегидратация требует modified=0;
  - H3 — локальный скан при старте (localScanDir): known+in-sync с modified>0 — задача
    вместо молчаливого пропуска;
  - H4 — ревалидация по событию записи файла (applyFileWritten): задача вместо Update.
- Гейт в воркере получает арбитраж (признак перечитывается на исполнении):
  freshLocalNewer — существующие сброс+выгрузка; backendNewer/ambiguous при modified>0 —
  конфликтная копия (донор freshness.go:203-228) без выгрузки исходного пути;
  equal при modified>0 — сброс in-sync + выгрузка (same-size правки стали обнаружимы);
  modified=0 — существующий пропуск без мутаций.

### Capabilities

- `domain-cfapi-provider` — MODIFIED ×5, ADDED ×3

### Impact

Код: pkg/cfprovider — localstate.go (поле freshAssess), freshness.go (H1),
placeholders.go (H2 + расширение чтения StandardInfoOf), walk.go (H3),
events_apply.go (H4), ingest.go (H5-арбитраж); тесты тех же файлов. pkg/cfapi — без
новых биндингов (носитель в существующей CF_PLACEHOLDER_STANDARD_INFO). Схемы данных
нет: индекс не расширяется.

## Non-goals

- Не менять FETCH-пробу и close-путь (hotfix cfapi-delete-fetch-terminal применён;
  TOCTOU — отдельный change поверх).
- Не трогать дегидратацию после выгрузки (finalizeDeclaredSize, D9).
- Не добавлять чтения в equal-ветку checkFreshness (инвариант нулевых мутаций сохранён:
  детекция в equal-ветке отсутствует, этот класс ловят H2/H3 и гейт).
- Не выполнять мутации (Update, SetInSyncState, unpin) на горутинах детекторов —
  только постановка задач (R2-принцип: детектор — ходок, воркер — исполнитель).
- Не вводить хеширование контента (резерв для «наследия до-D9» при массовой
  первичной перевыгрузке — решение владельца при применении).
- Не менять createEntry, naming-логику populateDirectory, порядок старта, J1/classify,
  D-relax и поведение для не-подозрений.
