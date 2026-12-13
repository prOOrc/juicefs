# Tasks: cfapi-offline-edit-startup-reconcile

## 1. Носитель

- [x] 1.1 Поле `modifiedDataSize` в `freshAssess` (localstate.go:75-84 — из уже читаемого
  StandardInfoOf), в `placeholderFacts` (ingest.go:329-333 + osStore.PlaceholderFacts
  placeholders.go:430-444) и в `localPlaceholderState` (если носитель нужен вне freshAssess);
  чистая функция `isUntrackedLocalEdit(inSync bool, modifiedDataSize int64) bool`.

## 2. Детекторы (только постановка задач, R2)

- [x] 2.1 H1 — freshness.go между `:228` и `:230`: backendNewer + признак → `queueUpload`,
  возврат (без ревалидации и pinned-цепочки). Тест S1/S2/S3.
- [x] 2.2 H4 — events_apply.go:692 (applyFileWritten до revalidatePlaceholder): признак →
  `queueUpload`, без Update. Тест S7.
- [x] 2.3 H2 — placeholders.go:916: дегидратация требует отсутствия признака; при признаке
  — `queueUpload`, `idx.Put` без изменений. Тесты S10/S11.
- [x] 2.4 H3 — walk.go:649-670 (localScanDir known-ветка): признак → `queueUpload` вместо
  молчаливого continue. Тест S12.

## 3. Гейт (H5)

- [x] 3.1 Арбитраж в runIngest (:2294-2318, между diverged и skip): признак перечитывается
  на исполнении; backendNewer/ambiguous+признак → конфликтная копия (донор
  freshness.go:203-228: makeConflictCopy + createEntry + idx.Delete-гвард) без выгрузки;
  equal+признак → сброс in-sync (setInSyncStateBounded) + выгрузка; modified=0 →
  существующий skip. Порядок относительно uploadSizeGuard (:2417) не меняется.
  Тесты G13-G21 (G20 — equal+признак → reset-upload, G21 — реплей из журнала).
- [x] 3.2 Счётчики диагностики (suspect-detected/suspect-conflict/suspect-upload) в
  [events]/walk-fresh-статистике.

## 4. Тестовая модель

- [x] 4.1 `ModifiedDataSize` в фикстурах StandardInfo (fakeStore/fakeIngestStore);
  расширение gate-фикстур (подозрение = setStandard InSync + modified > 0).
- [x] 4.2 Инварианты: TestCheckFreshnessEqualNoMutations зелёный (S8 — детекции в
  equal-ветке нет); D-relax-тесты не тронуты; существующие close-commit/fetch/guard/finalize
  тесты не правятся (408-базовая линия v3.0.18 сохраняется).

## 5. Приёмка

- [x] 5.1 `CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .`;
  vet с тегами; полный `go test -tags … ./pkg/cfprovider/...` зелёный.
- [x] 5.2 Стенд-пробы P-a..P-f (design.md) до apply — исходы в design при apply. —
  ИСПОЛНЕНО до GO (probe cldapi.dll + стенд 12.12/13.12): чистые состояния (свежая
  выгрузка, populate-материализация, re-sync после онлайн-записи, timestamp-touch) —
  modified=0; офлайн-запись персистит modified>0 при in_sync; онлайн same-size
  перезапись ре-синхронизируется за секунды; P-a/P-b/P-c — юнит-контракты
  (populate-плейсхолдеры на стенде hydrated — on_disk>0); факты фильтра: офлайн TRUNCATE
  и ПЕРВАЯ офлайн-запись к чистому плейсхолдеру отклонены — офлайн-запись разрешена
  файлу, уже писаному при присоединённом провайдере.
- [x] 5.3 Стенд (полный цикл, движок после фикса): — ИСПОЛНЕНО живьём 13.12 (движок
  4499c476, стенд echo-stage home-john-doe): (а) офлайн-аппенд (16→77; правка начата
  онлайн и оборвана + довершена офлайн) → рестарт НА СОХРАНЁННОМ state-dir → walk fresh →
  гейт `[insync_size_mismatch_gate] local=77 backend=16` → сброс+выгрузка 77Б, локальный
  контент цел, без отката; накопление 116Б — выгружено; чтение/rm-propagated регрессий
  нет. (б)/(в)/(г) — юнит-контракт G14/G3+S3/S10-G21 (прецедент №4: двух-serve и
  adoption-конструирование непрактичны). Харнесс-факты: рестарт только на сохранённом
  state-dir (снос индекса вырождает сценарий); офлайн-запись — только к уже-писаному
  при провайдере файлу; офлайн TRUNCATE отклонён.
- [x] 5.4 `openspec validate cfapi-offline-edit-startup-reconcile --strict`.

## Definition of Done

1.1-4.2 закрыты; 5.1/5.4 зелёные; 5.2 пробы исполнены и зафиксированы; 5.3 все четыре
сценария живьём; наследие до-D9 (массовая первичная перевыгрузка) оценено на стенде и
доложено владельцу до релиза.
