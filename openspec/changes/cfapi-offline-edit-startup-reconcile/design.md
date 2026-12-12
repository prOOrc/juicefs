# Design: cfapi-offline-edit-startup-reconcile

## Носитель и предикат

`CF_PLACEHOLDER_STANDARD_INFO.ModifiedDataSize` (pkg/cfapi/structs.go:540-551 —
существующая обёртка) — грязные байты с последней синхронизации. Верификация probe'ом
(cldapi.dll, стенд 12.12, файл 17Б, движок 56873297):

| Состояние | lstat/EOF | validated | modified | in_sync |
|---|---|---|---|---|
| после выгрузки | 17 | 17 | 0 | true |
| онлайн-запись +11 | 28 | 17 | 11 | **true (залип)** |
| офлайн-запись +4 | 32 | 17 | 15 | **true** |

Фильтр трекает грязные диапазоны наперекор in_sync-флагу; завершившаяся синхронизация
сбрасывает modified в 0; FETCH-гидрация читателем modified не поднимает (on_disk=17 при
modified=0). Классов CF_PLACEHOLDER_INFO только два (BASIC/STANDARD, cfapi.h:977);
отдельного поля «объявленный при синхронизации размер» нет — modified и есть носитель
«локального, не отмеченного платформой».

Предикат (новая чистая функция pkg/cfprovider):

```go
// inSync и modifiedDataSize — из уже выполняемого StandardInfoOf (localstate.go:53-65).
func isUntrackedLocalEdit(inSync bool, modifiedDataSize int64) bool {
	return inSync && modifiedDataSize > 0
}
```

Поле добавляется в `freshAssess` (localstate.go:75-84) и в `placeholderFacts`
(ingest.go:329-333 + osStore.PlaceholderFacts placeholders.go:430-444) — ноль
дополнительного I/O: структура STANDARD и так читается на всех точках.

## Точки

- **H1** — `freshness.go`, между `:228` и `:230` (после out-of-sync конфликт-ветки, до
  pinned): `if isUntrackedLocalEdit(assess.inSync, assess.modifiedDataSize) {
  fc.counts.queuedUpload++; p.queueUpload(ingestTask{fsPath: rel, local: localPath, key:
  strings.ToLower(rel)}); return }`. Сюда доходит только backendNewer — ревалидация и
  pinned-цепочка для подозрения не выполняются.
- **H2** — `placeholders.go:916`: условие дегидратации дополняется
  `!isUntrackedLocalEdit(...)`; при подозрении — `queueUpload` (задача), `idx.Put :933`
  без изменений. Same-size-правка при freshEqual (ранее невидимая) теперь обнаружима.
- **H3** — `walk.go:649-670` (localScanDir, ветка known): `standardOnce` читает
  StandardInfo → `if isPh && isUntrackedLocalEdit(inSync, modified) { queueUpload; }`
  вместо молчаливого `continue`. Носитель локальный — hub-less сохранён («Сверка при
  старте»: локальная часть без запросов листинга). RunLocalScan — единственный полный
  обход дерева при старте в режиме events.Run.
- **H4** — `events_apply.go:692` (applyFileWritten, до revalidatePlaceholder :732):
  `st` (StandardInfo) несёт ModifiedDataSize; при подозрении — `queueUpload`, Update не
  вызывается. Главная онлайн-защита: сегодня удалённое обновление затирает локальную
  правку, потому что in-sync залип и VerifyInSync проходит.
- **H5** — гейт `ingest.go:2294-2318` (между diverged-веткой и skip): признак
  перечитывается на исполнении (`StandardInfoOf` в boundedSyncState уже есть —
  ModifiedDataSize из того же ответа). Арбитраж — см. ниже. Порядок гейта относительно
  uploadSizeGuard (:2417) не меняется.

## Арбитраж гейта (H5)

| Свежий вердикт (compareVersion) | modified | Исход |
|---|---|---|
| localNewer (diverged) | любой | сброс in-sync + выгрузка (существующий) |
| backendNewer / ambiguous (not diverged) | > 0 | конфликтная копия (донор freshness.go:203-228: makeConflictCopy + createEntry + idx.Delete-гвард) + плейсхолдер версии бэкенда; без выгрузки исходного пути |
| equal | > 0 | сброс in-sync + выгрузка (same-size правка/наследие до-D9; выгрузка без потерь, finalize сбрасывает modified) |
| любой | = 0 | существующий пропуск без мутаций (G8) |

Equal+modified>0 выгружается (рекомендация, решение владельца): skip не сходится
(файл остаётся в подозрении навсегда), reset без выгрузки скрывает невыгруженную
same-size-правку. Риск наследия: файлы до-D9-эры на реальных корнях могут дать
массовую первичную перевыгрузку при первом старте после обновления — если у
BackendEntry появится контрольная сумма, сверять хеш и при совпадении обходиться без
выгрузки (резерв, вне этого change).

## Расширения fake-модели

- `fakeStore.StandardInfo` / `StandardInfoOf` и `fakeIngestStore.standard`: поле
  `ModifiedDataSize` в CFPlaceholderStandardInfo-фикстурах (носитель подозрения).
- `freshAssess` в тестах строится с modifiedDataSize.
- Гейт-фикстуры: подозрение задаётся `setStandard(local, InSyncStateInSync)` +
  ModifiedDataSize > 0.

## Инварианты, которые не ломаются

- `TestCheckFreshnessEqualNoMutations` (S8): equal-ветка detection не получает —
  ноль STANDARD-запросов и мутаций сохранено (детекция equal-класса — H2/H3/гейт).
- R2: детекторы только ставят задачу; сброс in-sync выполняет только воркер
  (setInSyncStateBounded :2854 — как сегодня).
- D-relax (freshness.go:176-189) не трогается: H1 стоит после него и срабатывает на
  носителе modified, независимом от листинга.
- Порядок гейта → uploadSizeGuard не меняется; сценарий «Устаревший листинг не
  вызывает выгрузку» (G8) цел для modified=0.

## Стенд-пробы до GO на apply (cfprobe.exe)

| # | Проба | Ожидание |
|---|---|---|
| P-a | Чтение де-гидратированного плейсхолдера (FETCH читателем) | modified = 0, validated растёт |
| P-b | Pinned-цепочка unpin→Update→re-pin→гидрация | modified = 0 |
| P-c | Update только MarkInSync/VerifyInSync без Dehydrate | сбрасывает ли modified — важно для TOCTOU |
| P-d | In-place перезапись валидированного диапазона без изменения размера | modified > 0 |
| P-e | Изменение только атрибутов/timestamp | modified = 0 |
| P-f | Значение on_disk при dehydrated (проба 1: on_disk=17) | уточнить семантику |

Пробы выполняются до apply (coder'ом — задача в tasks.md; результат — в design при
apply). Если P-c/P-e нарушат ожидания — эскалация архитектору до apply.

## Структура дельты (отступление от эскиза архитектора, обосновано валидатором)

Architect pass 3 предлагал MODIFIED ×5 (:103/:674/:1138/:1153/:1168). Валидатор
openspec 2.2.0 в --strict требует ноль предупреждений, а MODIFIED предупреждает при
РОСТЕ тела сверх 500 символов относительно текущего SoT-тела — тела-гиганты :103
(3173 симв) и :674 (3033) несут основную семантику в сценариях, и любое тело-вставку
они классифицируют как рост. Решение: MODIFIED только :1138/:1153/:1168 (тела сжаты
до не-роста, сценарии всех существующих по именам сохранены + добавлены), поведения
H1/H2/H3 полностью живут в ADDED «Обнаружение нетрекнутой локальной правки» (сценарии
«Проверка свежести, backendNewer» / «Нормализация из метаданных hub» / «Локальный скан
при старте» / «Событие записи файла»). Тела-гиганты :103/:674 не переписываются —
их детальные правила остаются в SoT как есть, уточнение носителя входит новой
требованием-исключением (прецедент: ADDED «Коммит FETCH-гидрации» уточнял базовую
«Гидрацию по требованию» без её MODIFIED).
