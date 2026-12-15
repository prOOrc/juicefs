# Design: add-explicit-self-hydration

## Architectural Context

Сегодня: pin/revalidate → `store.Hydrate` (pkg/cfprovider/placeholders.go:508-511) →
`os.ReadFile` по маунт-пути → cldflt 26300 выдаёт FETCH_DATA по 4096 байт на страницу →
движок отвечает через `CfExecute` → ~340 мс на джоб → ~12 КБ/с (954 МБ ≈ 22 ч). Foreign-
чтения идут крупными джобами через worker-пул (EXR 5–30 МБ, ~5.8 МБ/с на 12 воркерах).

История: биндинг `CfHydratePlaceholder` существует (pkg/cfapi/cfapi.go:260) и заброшен
после спайка 5.2(3) — «сырой вызов AV в cldapi» (комментарий :505-507). Спека
«Гидратация по требованию» (:201-215) фиксирует монолитный SHALL «ровно один CfExecute»;
«Pin и unpin» (:225-244) — pin → немедленная гидрация платформой (U5). Диагностика
FETCH_JOB (change add-fetch-diagnostics @26ddfe85) живьём на стендe.

Ключевые структуры: CF_CONNECT_FLAGS BlockSelfImplicitHydration=0x8 (consts.go:139);
CF_OPERATION_TYPE RestartHydration=3 (:232) + флаги OperationRestartHydrationFlagNone/
MarkInSync (:239-252); CF_CALLBACK_INFO несёт FileId/FileSize/TransferKey/RequestKey
(structs.go:148-173); ProcessInfo в задания не маршаллится; callback-флаг
CallbackFetchDataFlagExplicitHydration=0x2 (:66); CF_OPERATION_PARAMETERS union — все 8
веток объявлены, включая RestartHydration (structs.go:411) и TransferData (:384);
`CfOpenFileWithOplock` (operations.go:219) — источник файлового handle.

## Goals / Non-Goals

Goals:
- самогидратация через явную гидратацию платформы (мимо 4КБ-само-чтения);
- агрегат на большом файле ≥ 120 МБ/мин (цель 180);
- резерв пула под интерактивные чтения владельца;
- настраиваемость (флаги CLI serve, дефолты = прежнее поведение).

Non-Goals: см. proposal.md.

## Decisions

### C1. Явная гидратация вместо неявного чтения
`CfHydratePlaceholder(handle, 0, S_p, flags, overlapped)` — единственный документированный
способ провайдеру инициировать гидратацию. Альтернативы отклонены:
- `CfExecute(TRANSFER_DATA)` вне колбэка — операция привязана к CallbackContext/
  TransferKey из FETCH_DATA, своего ключа у провайдера нет (высокая уверенность);
- `CfUpdatePlaceholder` — не принимает данные;
- revert + пересоздание — файл временно не плейсхолдер, гонки с открытиями, потеря
  pin-state/identity, двойной расход места;
- RESTART для всех self-запросов без явной гидратации — остаётся последовательный
  читатель (inflight=1) и `os.ReadFile` всего файла в память.

**История AV (спайк 5.2(3)) — обязателен гейт T2**: проба явной гидратации на живом
cldflt (954 МБ pinned mov) ДО включения механизма в основной путь; гипотезы причины AV
спайка: (а) handle не от CfOpenFileWithOplock, (б) вызов из FETCH-колбэк-потока
(реентрантность), (в) не-placeholder файл. Новый путь: handle от CfOpenFileWithOplock,
вызов из revalidate/pin-горутин (не FETCH-колбэков), только placeholder-файлы.

### C2. Расширение мелких джобов внутри сессии
Условие — только наличие сессии для файла (классификация initiator не используется:
происхождение fetch от явной гидратации уточняется в T0.1 — CallbackFetchDataFlag
ExplicitHydration=0x2). Foreign-read файла под полной гидратацией расширяется тоже:
диапазон всё равно будет гидратирован. Guard'ы: один RESTART на offset; отключение
после неэффективного (повторный fetch на расширённом offset с Length < W/2); бюджет
2 × ceil(range/W) + 8. RESTART_HYDRATION-параметры (structs.go:411) уже объявлены.

### C3. Параллелизм fan-out
F = max(1, workers/2) — резерв воркеров под интерактивные чтения владельца. Одновременные
CfHydratePlaceholder на один файл — T0.1 сверка с SDK; при запрете — F=1 (последовательно,
агрегат деградирует, но 12КБ/с-проблема всё равно решается: джобы станут W-блочными).

### C4. Порционная доставка
Только джобы сессии с Length > P (8 МиБ). Foreign и малые — монолит (не трогаем).
Побочный эффект: платформа получает данные регулярно → снижает риск таймаута fetch на
медленном потоке (R5).

### C5. Guard BlockSelfImplicitHydration
Флаг за конфигом (CLI serve `--block-self-implicit-hydration`, default OFF; app-plamb —
отдельный follow-up по образцу add-engine-tuning-args). Helper
`readPlaceholderHydrated(path)`: открыть handle (CfOpenFileWithOplock) → явная гидратация
[0, EOF) → чтение. Ошибка гидратации — вернуть без чтения. Таблица self-read sites —
explorer: osStore.Hydrate (главный), events_conflict.go:142 copyAsPlainFile (резервный
путь конфликта), ingest.go:3537 (выгрузка — читает ЛОКАЛЬНЫЙ файл, всегда полный —
исключён), events_cursor.go:155 (state-dir — исключён).

### C6. Валидация
Длина гидратации — S_p (размер плейсхолдера). S_b — только в проверках. Короткое чтение
backend — ошибка джоба. `revalidatePlaceholder` — после валидации, как сегодня.

### C7. Диагностика (add-fetch-diagnostics @26ddfe85) — расширение сессийными полями
FETCH_JOB-записи дополняются `session=on|off|na` (принадлежность джобы активной сессии
явной гидратации) — фильтрация <1МиБ джоб в стенд-гейте T8 отличает сессионные.
Поля причин/фаз — без изменений.

## Flow

pin / revalidate → store.Hydrate(path)
  S_p = размер плейсхолдера; W, F
  ranges = splitRanges(S_p, F, W)
  registry.add(fileKey, ranges)                      // сессии
  errgroup: for r in ranges: CfOpenFileWithOplock(path) → CfHydratePlaceholder(r)
     платформа → FETCH_DATA (флаг ExplicitHydration) → обработчик:
        session = registry.lookup(fileKey, offset)
        session.observe(off, len)
        if ok, n := session.widening(off, len); ok:
             CfExecute(RESTART_HYDRATION{Key, MinimumOffset: off, MinimumLength: n})
        else if session != nil && len > P:  deliverPortions(...)
        else:                               существующий путь (монолит)
  registry.remove(fileKey)
  err? → return err                                // без чтения
  → чтение через маунт-путь (данные валидны, fetch'ей нет)
  → существующая валидация S_p/S_b + чек-сумма
  → revalidatePlaceholder (unpin→Update→re-pin)     // как сегодня

## Data structures

```go
type hydrationSession struct {
    start, end int64 // диапазон одного вызова CfHydratePlaceholder
    block      int64 // W

    mu           sync.Mutex
    restarted    map[int64]bool
    restartCount int
    restartCap   int
    effective    bool // false после неэффективного RESTART или исчерпания бюджета
}
```

Реестр: ключ файла (FileId из CF_CALLBACK_INFO, structs.go:157) → список сессий;
lookup по попаданию offset в [start, end).

## Key code

```go
// widening решает, отвечать ли на FETCH_DATA операцией RESTART_HYDRATION.
func (s *hydrationSession) widening(off, length int64) (bool, int64) {
    s.mu.Lock(); defer s.mu.Unlock()
    if !s.effective || length >= s.block || off+length >= s.end {
        return false, 0
    }
    if s.restarted[off] || s.restartCount >= s.restartCap {
        return false, 0
    }
    s.restarted[off] = true
    s.restartCount++
    n := s.block
    if rest := s.end - off; rest < n { n = rest }
    return true, n
}

// observe до widening: платформа игнорирует MinimumLength — гасим расширение.
func (s *hydrationSession) observe(off, length int64) {
    s.mu.Lock(); defer s.mu.Unlock()
    if s.effective && s.restarted[off] && length < s.block/2 {
        s.effective = false
    }
}

// splitRanges режет [0,size) не более чем на fanout смежных диапазонов.
func splitRanges(size int64, fanout int64, block int64) [][2]int64 { /* как в architect */ }

// deliverPortions доставляет джобу сессии порциями не более portion байт.
func deliverPortions(ctx context.Context, op transferOp, src io.Reader, portion int32) error { /* как в architect */ }
```

Биндинг (pkg/cfapi): `CfHydratePlaceholder` уже есть (:260) — переиспользуется с
исправленным вызовом; `CF_OPERATION_TYPE_RESTART_HYDRATION` + параметры — consts.go:232,
structs.go:411; `CfExecute`-маршаллинг переиспользуется (Type + Parameters).

## Self-read sites

| Сайт | Обработка |
|---|---|
| osStore.Hydrate (placeholders.go:508-511) — главный | заменяется на явную гидратацию (C1) |
| events_conflict.go:142 copyAsPlainFile (резерв конфликта) | через helper (редкий путь; дегидрированный плейсхолдер — явная гидратация) |
| ingest.go:3537 выгрузка (os.Open локального файла) | исключён: выгрузка читает только полные локальные файлы |
| events_cursor.go:155 (state-dir курсор) | исключён: не плейсхолдер |
| UI-превью/thumbnail в движке | отсутствуют (grep 0) |

## Windows-специфика
- `CfHydratePlaceholder` синхронный и блокирует OS-поток; F горутин держат максимум F
  потоков. Права handle — по доке (T0.1).
- Вокруг вызова не держать блокировки, нужные FETCH-путям (та же структура, что у
  сегодняшнего блокирующего чтения).
- Отмена — платформенная: unpin → CANCEL_FETCH_DATA, unmount → ошибка вызова.
  `CancelSynchronousIo` вне объёма.
- Код привязан к build tag windows; реестр, widening, splitRanges, порции —
  платформенно-независимые и тестируются на любой ОС.

## Сверка с SDK (T0.1 — cfapi.h машины сборки: Windows SDK 10.0.26100.0)

- **CfHydratePlaceholder** (cfapi.h:867): сигнатура `(HANDLE FileHandle,
  LARGE_INTEGER StartingOffset, LARGE_INTEGER Length, CF_HYDRATE_FLAGS
  HydrateFlags, _Inout_opt_ LPOVERLAPPED Overlapped)` — соответствует обёртке
  pkg/cfapi/cfapi.go:260; Overlapped опционален (nil — синхронный вызов, так в
  продукте). HydrateFlags — только CF_HYDRATE_FLAG_NONE. Handle: заголовок
  требует HANDLE записи sync root; продукт использует handle от
  CfOpenFileWithOplock (cfapi.h:765 — «protected handle» предназначен для
  Cf-операций плейсхолдеров, переживает дегидратацию/гидрацию). Вызовы — из
  горутин потока гидратации (apply'ер/revalidate), НЕ из FETCH-колбэк-потоков
  (C1; живая проба AV — гейт T2, отдельная задача основного сессии).
- **CF_OPERATION_TYPE_RESTART_HYDRATION** (cfapi.h:552) = 3; параметры
  (cfapi.h:662-668): `{Flags; CONST CF_FS_METADATA* FsMetadata;
  LPCVOID FileIdentity; DWORD FileIdentityLength}` — **БЕЗ
  MinimumOffset/MinimumLength** (подтверждено; ранний вариант дизайна с
  MinimumOffset/MinimumLength скорректирован 04871059): рестарт — СИГНАЛ
  платформе перезапустить гидратацию файла, размер повторных запросов
  определяет платформа. Флаги — NONE (0x0) / MARK_IN_SYNC (0x1). Буфера данных
  ветка не несёт. FsMetadata/FileIdentity опциональны (продукт: FsMetadata nil,
  FileIdentity — эхо копии identity колбэка). Transкрипция struct
  operationRestartHydrationParams (pkg/cfapi/structs.go:411) сверена эталонами
  layout_dump (layout_test.go: goldSizeofOpRestartHydration = 32,
  смещения 0/8/16/24).
- **CF_CONNECT_FLAG_BLOCK_SELF_IMPLICIT_HYDRATION** (cfapi.h:516) = 0x8 —
  сверено; транскрипция consts.go:139. Конкретный HRESULT заблокированного
  self-read заголовком 26100 не документируется (поведение фильтра); явная
  гидратация CfHydratePlaceholder не является чтением данных через фильтр —
  флагом не блокируется (флаг адресует только неявную гидратацию чтениями
  процесса провайдера). Дефолт OFF — включение на стенде за гейтом T2/T8.
- **Одновременные CfHydratePlaceholder на один файл**: заголовок запрета не
  содержит; каждый поддиапазон открывает собственный protected-handle (как в
  Flow дизайна). Живая проверка параллельных вызовов — гейт T2; при отказе —
  F=1 (C3, деградация без потери механики: джобы остаются W-блочными).
- **ProcessInfo.ProcessId у fetch от явной гидратации**: callback-флаг
  CF_CALLBACK_FETCH_DATA_FLAG_EXPLICIT_HYDRATION = 0x2 (cfapi.h, consts.go:66)
  маркирует джобы явной гидратации; ProcessInfo маршаллируется только при
  CF_CONNECT_FLAG_REQUIRE_PROCESS_INFO (не подключено — классификация
  инициатора осталась по ConnectionKey, fetch.go initiatorOf). Наблюдение
  ProcessId — вне скоупа (заметка для будущей диагностики).

## Testing

| Тест | Что проверяет |
|---|---|
| TestHydrateExplicitBeforeRead | явная гидратация до чтения (fake cldflt/handle harness) |
| TestHydrateFailureSkipsRead | ошибка гидратации → без чтения |
| TestHydrateExplicitAlreadyHydrated | полностью гидратированный — без FETCH |
| TestHydrationRangeSplit (+Small) | splitRanges: F частей, ±1 байт, union = range |
| TestFetchWideningDecision/TailAndLarge/OnePerOffset/IneffectiveGuard/Budget | widening-решения и guard'ы |
| TestSessionDeliveryPortions/SmallJobMonolith/ForeignUnchanged/Cancel/ShortRead | порционная доставка |
| TestConnectFlagBlockSelfImplicit | Connect-флаг по конфигу |
| TestHydrationSummaryLog | summary-запись потока |

Юнит-часть (widening/split/portions/cause) — платформенно-независимая; CfExecute/
CfHydratePlaceholder — живой стенд-гейт (T2/T8): юниты не подменяют стенд.

## Invariants

- I1. Малые/foreign джобы — монолит (поведение прежнее).
- I2. Self-read контента плейсхолдеров — только через helper (явная гидратация).
- I3. RESTART_HYDRATION — только внутри сессий, с guard'ами; без передачи данных.
- I4. Порции без пропусков/перекрытий; отказ после доставленных порций покрывает
  только остаток.
- I5. Диагностика FETCH_JOB (26ddfe85) не меняется (только +session-поле при C7).
- I6. Валидация S_p/S_b и чек-сумм — прежняя.

## Risks / Mitigations

| Риск | Митигация |
|---|---|
| AV cldapi история спайка 5.2(3) | T0.1 сверка cfapi.h + T2 проба ДО включения; handle от CfOpenFileWithOplock; вне FETCH-колбэк-потоков |
| RESTART неэффективен на 26300 | guard'ы widening; при джобах < 8 МиБ — эскалация план B |
| Deadlock: блокировки FETCH-пути вокруг вызова | правило design (без блокировок вокруг CfHydratePlaceholder) |
| Голодание интерактивных чтений | F = workers/2; при симптомах — приоритизация отдельным change |
| Флаг ON ломает неизвестный self-read | default OFF; таблица sites; T8 с ON |
| Таймаут fetch при медленном потоке | порции 8 МиБ (~16 с при 0.5 МБ/с); P константа |
| 0x8007018e на успешных доставках | вне объёма (диагностика 26ddfe85); критерии не по hresult |
| 44 МБ mov <100 с при 12 КБ/с self-path | R7: возможно иной путь/частичная гидрация; explorer сверяет по FETCH_JOB-логу; на вердикт не влияет |

## Migration Plan

Флаг default OFF → миграции нет. Стенд: включение флагом после гейта T2.
Откат: убрать флаг, рестарт.

## Open Questions

- Разрешает ли SDK одновременные CfHydratePlaceholder на один файл (C3) — T0.1.
- «Один CfExecute на задание» (:203) для сессионных порций заменяется MODIFIED —
  формат (см. дельту спеки этого change).
- Порог 44 МБ vs 954 МБ (R7) — explorer по FETCH_JOB-логу до T8.
