# Proposal: cfapi-not-a-cloud-file-known-skip

## Зачем

Задача выгрузки для известного провайдеру файла может исполняться, когда файл уже
не является плейсхолдером: запрос состояния синхронизации возвращает
ERROR_NOT_A_CLOUD_FILE (0x80070178). Сегодня такой ответ трактуется как
«plain-файл → выгрузить» (сценарий «Определённый ответ „не плейсхолдер"» в дельте
change'а cfapi-ingest-sync-guard), даже если содержимое уже выгружено и не
менялось. В живой гонке suppression-удалений 11.12 (трасса pa-2.5, движок
ca05a074) это даёт повторную выгрузку («uploaded 10 bytes, in sync»), финализацию
с recreate-плейсхолдером, зарядку окна подавления self-event (finalizeIngest,
ingest.go:1810) и последующее съедание настоящего 0x1-close и NOTIFY_DELETE этим
окном — backend сохраняет файл, который пользователь удалил.

Попутный дефект — диагностический: строка лога в
pkg/cfprovider/ingest.go:1047 печатает «delete propagated» безусловно, в том
числе когда deletePlaceholderCore вышел по подавлению (фактического
распространения не было).

## Что меняется

1. **Класс ошибки.** ERROR_NOT_A_CLOUD_FILE получает в pkg/cfapi/errorclass.go
   отдельный класс вместо FilterErrorInternal. Распознавание — готовым предикатом
   cfapi.IsNotAPlaceholder (pkg/cfapi/identity.go:41-58, Cleanup уже пользуется).
2. **Гейт в runIngest** (pkg/cfprovider/ingest.go, определённая ветка повторной
   классификации). При ответе «не плейсхолдер»: файл известен (knownPlaceholder,
   ingest.go:1069-1076) и запись backend для пути задачи совпадает с дескриптором
   открытого файла по размеру и mtime (секунды и наносекунды, строго, без
   допуска) — задача завершается без выгрузки, финализации и окна подавления.
   Иначе — прежний путь (plain → upload). Любая ошибка F.Stat()/backend.Stat —
   прежний путь с диагностикой в логе.
3. **Лог исхода удаления.** deletePlaceholderCore (ingest.go:1182-1220) логирует
   фактический исход: suppressed / propagated / not-applicable; ошибка
   propagateDelete — отдельная строка.

Решение принимается в одной точке — в воркере runIngest. Через неё идут все
постановщики задач: роутер, watcher, queueUpload (notifyRenamePaths, freshness,
walk, reconcileDir), журнальный реплей executeUploadOp (journal.go:682-690).

## Non-goals

- Не менять classifyNotifyClose: в роутер не добавляются обращения к backend,
  задача для известного файла ставится как раньше (решение R2 — одна точка
  решения на дескрипторе воркера).
- Не менять индекс: indexRecord (index.go:42-45), формат журнала
  placeholders.journal и порядок записи в finalizeIngest (ingest.go:1838-1841,
  1903-1912) остаются прежними. Гейт не пишет и не удаляет записи индекса.
- Не менять семантику «таймаут + известный файл» и текст дельты
  cfapi-ingest-sync-guard.
- Не вводить допуск по mtime и не менять точность BackendEntry.MtimeNsec
  (placeholders.go:56-63).
- Не сериализовывать suppression-удаления с выполняющимися выгрузками и не
  обрабатывать ветку «известный + изменённый» (Fix 2 — остаточный класс
  «мутация применителя/финализации, затем реальное удаление в пределах окна
  10 с» — отложен, направление на будущее: реестр собственных удалений в
  identity-форме).
- Не менять обработку остальных HRESULT-ошибок и plain-ошибок запроса состояния.
- Не трогать pkg/cfapi/identity.go (предикат готов), генерируемые файлы
  (genqlient, wire_gen), go.mod, схему sqlite, GraphQL-контракты.
- Сборка и релиз (NSIS-инсталлятор) — вне изменения.

## Capabilities

### Modified capabilities

- domain-cfapi-provider — два новых требования (ADDED): «Пропуск выгрузки
  известного неизменённого файла при ответе „не плейсхолдер"», «Логирование
  фактического исхода удаления плейсхолдера».

### Skip specs

- Остальные capabilities из openspec/specs/ — поведение не меняется.

## Impact

- Код: pkg/cfapi/errorclass.go (+ pkg/cfapi/errorclass_test.go),
  pkg/cfprovider/ingest.go (+ pkg/cfprovider/ingest_test.go).
- Без изменений: pkg/cfapi/identity.go, pkg/cfprovider/index.go,
  placeholders.go, journal.go, watcher.go, pkg/di, pkg/db.
- Новых провайдеров Wire, миграций и зависимостей нет.
- Порядок архивации: сначала cfapi-ingest-sync-guard (новое требование ссылается
  на правило «таймаут + известный файл», которого в SoT пока нет).
