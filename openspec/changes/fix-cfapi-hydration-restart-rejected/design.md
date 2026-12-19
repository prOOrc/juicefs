# Design: fix-cfapi-hydration-restart-rejected

Related Requirements: domain-cfapi-provider (MODIFIED-дельта этого change:
«Расширение мелких FETCH-джобов сессии явной гидратации», «Итоговый лог-поток
явной гидратации», «Session-on-the-fly for pinned self-fetch» (итерация 2);
ADDED — «Отвергнутый RESTART_HYDRATION не оставляет джобу без ответа»).
Соблюдаются без правок SoT-требования «Гидратация по требованию»
(spec.md:201), «Терминальность FETCH-гидрации» (:1357), «Явная гидратация
pinned-плейсхолдеров движком» (:1872), «Явная гидратация веером по смежным
поддиапазонам» (:1895), «Порционная доставка сессионных джобов крупнее порции»
(:1956), «fetch-job-diagnostics» (:1819) и неархивированные дельты
add-fetch-worker-release-antihang («Дедлайн первого байта fetch-job», «Backoff
файла после abandon и отвергнутых ответов»). Строки кода: итерация 1 — дерево
`98a2cbce`; итерация 2 (раздел «Итерация 2 (стенд G-R6)») — дерево
`1fcac821`.

## Architectural Context

Действующие компоненты (строки — по дереву `98a2cbce`):

- `pkg/cfprovider/hydration.go` — константы `hydrationBlock` (W = 32 МиБ,
  :55) и `hydrationPortion` (P = 8 МиБ, :62); `hydrationFanoutOf` (:68-74);
  `hydrationSession` (:80-98; `onTheFly` :97, `effective` :89,
  `restarted`/`restartCount`/`restartCap` :86-88); `newHydrationSession`
  (:102-116); `observe` (:121-128); `widening` (:134-150); `served`
  (:154-158); `summaryState` (:163-167); `restartStats` (:171-175);
  `isOnTheFly` (:180-184); `wideningStateOf` (:188-193); реестр
  `hydrationRegistry` (:201-210), `add` (:217-223), `addOnTheFly`
  (:233-247), `remove` (:253-272), `lookup` (:276-288 — первая сессия списка,
  покрывающая offset); `splitRanges` (:294-321); `hydrationSummaryText`
  (:340-348); `osStore.Hydrate` (:365-421; `sessions.add` :397, `hydrateRanges`
  :399, `summaryState` :406-409); `hydrateRanges` (:427-446); `ReadHydrated`
  (:454-459).
- `pkg/cfprovider/fetch.go` — `fetchOutcomeOf` (:437-445), `noteFetchOutcome`
  (:451-458), `serveFetchJob` (:496-894): `lookup` сессии (:579),
  `avScanCandidateOf` (:586), создание сессии-на-лету (:597-599), блок
  widening (:600-643; `stopClock` :608, `RestartHydration` :613, обработка
  отказа :615-627, терминал `restarted` :630, `noteFetchOutcome` :633,
  `return nil` :641); общий путь (:646-893; `fetchOrRead` :646,
  `stopClockIfActive` :657, `noteFetchOutcome` :772, терминальная `FETCH_JOB`
  :773, счётчики :790-795); `sessionOnTheFly` (:910-926; `addOnTheFly`
  :923); `watchOnTheFlyPin` (:939-950).
- `pkg/cfprovider/fetch_run.go` — `fetchRun.arm` (:95-117; no-op после
  abandon), `progress` (:123-130), `limitOf` (:134-141), `stopClock`
  (:176-183), `stopClockIfActive` (:191-202), `onExpire` (:210-236).
- `pkg/cfprovider/fetch_diagnostics.go` — `fetchTerm` (:154-160),
  `hresultOfErr` (:163-169), `logFetchJob` (:212-226), `fetchRestartText`
  (:232-235).
- `pkg/cfprovider/fetch_lanes.go` — `noteOutcome` (:684; OK снимает паузу
  файла, Abandoned/Rejected — серия с удвоением :693-727).
- `pkg/cfprovider/fetch_wholefile.go` — `runWholeFileHydrate` (:221-247):
  `p.store.Hydrate` (:233), `result=err` → `noteAVScanHydrateFailed`
  (:235-244). Не меняется.
- `pkg/cfprovider/avstall.go` — `avScanClassify` (:148-159),
  `avScanProbeSize` (:326-341; explicit- и сессионные джобы — ранний выход),
  `noteAVScan` (:349-417; ветка default :406-416 — успешная explicit-джоба
  продлевает льготу посадки). Не меняется.
- `pkg/cfprovider/events_apply.go` — `revalidatePlaceholder` (:814-879): unpin
  (:825) → Update (:832) → re-pin (:851) → `store.Hydrate` (:866).
  `pkg/cfprovider/events_conflict.go:145` — `ReadHydrated`.
- `pkg/cfprovider/placeholders.go` — `placeholderStore.RestartHydration`
  (:108-114), реализация `osStore.RestartHydration` (:529-532) →
  `cfapi.AnswerRestartHydration` (pkg/cfapi/operations.go:131-134;
  `newRestartHydrationOperation` :103-122). `cfapi.HRESULTError`
  (pkg/cfapi/cfapi.go:67-74). Не меняются.
- `pkg/cfprovider/provider.go` — `DefaultFetchWorkers = 4` (:53), fanout
  `osStore` (:444), `WithFetchWorkers` (:558-568).

Потребители widening: единственный вызов `sess.widening` — fetch.go:603;
единственный вызов `store.RestartHydration` — fetch.go:613. Сессии создаются
в двух точках: `osStore.Hydrate` → `sessions.add` (hydration.go:397) и
`sessionOnTheFly` → `addOnTheFly` (fetch.go:923). `osStore.Hydrate` вызывают
`revalidatePlaceholder`, `runWholeFileHydrate`, `ReadHydrated`. Других путей,
где ошибка `CfExecute` оставляет джобу без ответа, нет: отказ `TRANSFER_DATA`
даёт терминал с `hrFail` (fetch.go:741-755); пути «без ответа» полос
(выброс отменённой джобы, уступка) — предмет других change'ов и тут ни при
чём.

## Root Cause

| Шаг | Что происходит | Код / факт |
|---|---|---|
| 1 | `osStore.Hydrate` открывает одну сессию `[0, S)` с блоком W и режет диапазон на F поддиапазонов | hydration.go:397, :390; `splitRanges` :294-321 |
| 2 | Платформа выставляет по одному explicit-FETCH_DATA на поддиапазон (плюс парные 4 КиБ на границах) | F3, лог :491817-491845 |
| 3 | Для W < S < F·W поддиапазоны, кроме последнего, короче W; `widening` отвечает «RESTART до W» на каждом | hydration.go:137; F1 |
| 4 | `CfExecute(RESTART_HYDRATION)` отвергнут: `HRESULT 0x8007017c` | fetch.go:613; F3 |
| 5 | Код ставит `hydrateFailed`, пишет `phase=restarted` с `hrFail`, `noteFetchOutcome` → Rejected, `return nil` — ответа фильтру нет | fetch.go:615-641 |
| 6 | Ядро ждёт до своего таймаута (~65 с), присылает `CANCEL_FETCH_DATA class=timeout`, пере-запрашивает; пауза файла в полосах растёт (2→30 с) | лог :491887-491889, :493014-493016; fetch_lanes.go:693-727 |
| 7 | `CfHydratePlaceholder` поддиапазонов завершается ошибкой 426 → `Hydrate` ошибкой → `FETCH_WHOLE_FILE result=err`; детектор AV-stall видит «нет посадки» | лог :493017-493018, :491885 |

Ответы на вопросы задачи:

- **Почему расширять нечего.** Widening (дизайн C2 change
  `add-explicit-self-hydration`) предназначен мелким джобам, размеры которых
  выбирает платформа: self-fetch запиненного файла дробится на 4–36 КиБ, и
  RESTART просит платформу перезапросить крупнее. Поддиапазоны явной
  гидратации выбрал движок (`splitRanges`), они покрывают диапазон без
  пропусков; RESTART на них просит платформу перезапросить то, что уже
  запрошено соседними поддиапазонами. Архивный дизайн (C2, Flow:
  `registry.add(fileKey, ranges)` — сессия на каждый вызов
  `CfHydratePlaceholder`, design.md:93-94, :112-113 архива) собственной джобой
  поддиапазона имел бы хвост её сессии — `off+len >= end`, без RESTART.
  Реализация регистрирует одну сессию `[0, S)` (hydration.go:397): хвост —
  только последний поддиапазон, остальные для W < S < F·W короче W и
  расширяются.
- **Почему контроли проходят.** 16 МиБ ≤ W — один поддиапазон, его джоба
  доходит до конца сессии (`off+len >= end`, hydration.go:137); 256 МиБ —
  шесть поддиапазонов по 42,67 МиБ ≥ W.
- **Почему отказ платформы не обработан.** Ветка отказа писалась как
  «терминал с диагностикой»: предполагалось, что фильтр сам завершит запрос
  таймаутом и перезапросит. На стенде перезапросы пришли и были обслужены, но
  поддиапазоны, чьи явные запросы остались без ответа, повторяли цикл
  таймаутов, пауза полос задерживала перезапросы, и `CfHydratePlaceholder`
  завершились ошибкой 426 через 5–8 минут. Инвариант «ровно один `CfExecute`
  на задание» нарушен прямо: задание отвечено нулём вызовов.
- **Где ещё widening.** Других потребителей нет (см. Architectural Context).
  Один неочевидный случай: `lookup` возвращает первую сессию списка
  (hydration.go:282-286). Сессия-на-лету живёт, пока файл запинен
  (`watchOnTheFlyPin` — keep при Pinned, fetch.go:942-946), и открывается
  раньше сессии `osStore.Hydrate`; явные джобы такого файла попадают в
  сессию-на-лету и расширяются. Для pin-revalidate (unpin → Update → re-pin →
  `Hydrate`, events_apply.go:825-866) это основной путь, а не редкость.
  Итерация 2 закрывает остальное: род джобы (явная/неявная) не учитывался
  вовсе — явная джоба без сессии `osStore.Hydrate` сама создавала
  сессию-на-лету (стенд G-R6; раздел «Итерация 2 (стенд G-R6)»).

Вердикт: два дефекта кода — (1) widening применяется к сессии, диапазоны
которой выбрал движок; (2) отказ `CfExecute(RESTART)` оставляет колбэк без
ответа. Правило cldflt, по которому отклонён RESTART, неизвестно (Open
Questions O1); для лечения оно не нужно.

## Component Map

| Файл | Тип / функция | Статус | Роль |
|---|---|---|---|
| pkg/cfprovider/hydration.go | `hydrationSession.widening` | изменён | Widening только сессий-на-лету (D1) |
| pkg/cfprovider/hydration.go | `hydrationSession.wideningOff` | `[НОВЫЙ]` | Отключение расширения до конца сессии с Debug-записью (D2, D3) |
| pkg/cfprovider/hydration.go | `hydrationRegistry.add` | изменён | Гасит widening перекрытых сессий-на-лету файла (D2) |
| pkg/cfprovider/hydration.go | `hydrationSession.summaryState` | изменён | `na` для сессии `osStore.Hydrate` (D5) |
| pkg/cfprovider/hydration.go | комментарий заголовка (:20-33), `hydrationSession` (:76-80), `Hydrate` (:350-364) | изменён (только комментарий) | Описание соответствует новому правилу |
| pkg/cfprovider/fetch.go | `serveFetchJob`, ветка RESTART (:600-643) | изменён | Отказ RESTART → обслуживание данными (D3, D4) |
| pkg/cfprovider/fetch.go | комментарий блока сессии (:571-578) | изменён (только комментарий) | — |
| pkg/cfprovider/fetch_diagnostics.go | `fetchRestartRejectedText` | `[НОВЫЙ]` | Чистая функция Warn-записи `FETCH_RESTART_REJECTED` (D4) |
| pkg/cfprovider/fetch_run.go, fetch_lanes.go, avstall.go, fetch_aggregator.go | — | без изменений | Инварианты I6, I7 |
| pkg/cfprovider/fetch_wholefile.go, placeholders.go, events_apply.go | — | код без изменений (только комментарии, задача 1.8 — решение оркестратора по O3) | Инварианты I6, I7 |
| pkg/cfapi | — | без изменений | — |
| pkg/cfprovider/fetch_restart_rejected_test.go | 7 тестов | `[НОВЫЙ]` | Якоря MODIFIED/ADDED-требований |
| pkg/cfprovider/placeholders_test.go | `fakeStore.restartErr` | изменён (тест) | Инъекция отказа `RestartHydration` |
| pkg/cfprovider/fetch_widen_test.go, fetch_run_test.go, fetch_broken_test.go, hydrate_explicit_test.go | существующие тесты | изменены (тесты) | Widening-сценарии — на сессиях-на-лету; `widening=na` |

Таблица выше — итерация 1 (коммит 1). Строки итерации 2 (коммит 2) —
«Component Map (итерация 2)» в разделе «Итерация 2 (стенд G-R6)».

## Decisions & Rationale

| Решение | Почему |
|---|---|
| **D1. Widening — только сессий-на-лету (вариант B).** Guard стоит внутри `hydrationSession.widening` (по флагу `onTheFly`), а не в точке вызова. | Устраняет причину: джобы, размеры которых выбрал движок, не расширяются. Не зависит от непроверенной гипотезы о отвечаемости колбэка после отказа (O2) — в отличие от варианта A. Внутри типа инвариант держит любой вызов, а не только текущий (fetch.go:603). |
| **D2. Сессия `osStore.Hydrate` гасит widening перекрытых сессий-на-лету того же файла** (`add`, флаг `effective = false`). | Без этого явные джобы файла с живой сессией-на-лету (pin-revalidate) попадают через `lookup` в сессию-на-лету и расширяются — D1 их не ловит. Снятие «до конца сессии» — тот же смысл, что у guard'а неэффективности; после гидратации файла расширять нечего. Уточнение итерации 2: после D9 явные джобы до сессий-на-лету не доходят; D2 остаётся правилом для НЕявных мелких джоб файла во время явной гидратации (см. «Последствия D9»). |
| **D3. Отказ RESTART — страховка (вариант A): джоба обслуживается данными, расширение сессии отключается.** | Восстанавливает инвариант «ровно один ответ на задание» для единственной оставшейся точки выпуска RESTART (сессии-на-лету). Отключение расширения после первого отказа ограничивает цену худшего случая (O2 ложна) одной джобой на сессию вместо одной на каждый offset. |
| **D4. Учёт отказа: одна Warn-запись `FETCH_RESTART_REJECTED`, без `hydrateFailed`, исход полос — по финальному ответу.** | Джоба не failed — она доставлена. Прежний учёт (`hydrateFailed.Add(1)` + терминал `hrFail`) врал в счётчиках и открывал паузу файла (fetch_lanes.go:693-727), задерживая перезапросы. HRESULT отказа сохраняется в отдельной записи; `FETCH_JOB` и `FETCH_RESTART` не меняются (формат — контракт fetch-job-diagnostics). |
| **D5. HYDRATE_SUMMARY: `restarts=0`, `widening=na` для потока `osStore.Hydrate`.** | `widening=on` утверждал бы активное расширение, которого нет; `off` означал бы guard. `na` честно говорит «неприменимо» и служит доказательством на стенде, что сборка несёт изменение. Читателей `widening=` нет ни в `openspec/`, ни в `cmd/`; в `pkg/` — только `hydrate_explicit_test.go:303` (правится, задача 3.4). |
| **D6. Часы: после отказа `run.arm(run.limitOf())` — джоба возвращается под дедлайн первого байта; abandon обрабатывает общий путь.** | `stopClock` перед RESTART снял часы; без перевзведения зависшее чтение backend висело бы без abandon. `arm` — no-op после abandon (fetch_run.go:98), а общий путь отвечает отменой (fetch.go:657-659, :1173-1193). |
| **D7. Детектор AV-stall и задача «весь файл» не трогаются.** | Явные джобы теперь доходят до `noteAVScan` (ветка default — успешная explicit-джоба продлевает льготу посадки, avstall.go:406-416); `avScanProbeSize` для explicit/сессионных джоб I/O не делает (:327-331). Ложное основание «нет посадки» исчезает вместе с дефектом. |
| **D8. Один коммит кода с тестами; откат — revert.** | Правка атомарна: D1 без D2 оставляет смешанный случай на откуп страховке D3; D3 без D1/D2 оставляет по 5 отказов и Warn на файл. |

Отвергнутые контуры:

| Контур | Вердикт | Почему |
|---|---|---|
| Только страховка (вариант A без B) | Отвергнут | Оставляет 5 бесполезных `CfExecute` и 5 Warn на файл и целиком стоит на непроверенной гипотезе O2 |
| Менять fanout / W / резку поддиапазонов (вариант C) | Отвергнут | Меняет спеку «Явная гидратация веером по смежным поддиапазонам»; маскирует дефект для одних размеров и не лечит widening чужих мелких джоб внутри сессии; класс просто переезжает на другие размеры |
| Guard в точке вызова (`if sess.isOnTheFly()` в `serveFetchJob`) | Отвергнут | То же правило, но держится дисциплиной вызова; D1 держится типом |
| Не регистрировать сессию для `osStore.Hydrate` | Отвергнут | Сессия несёт порционную доставку, `session=on`, `jobs=`, сброс окон агрегатора (`onRemove`); потеря больше, чем выигрыш |
| Сессия на каждый поддиапазон (как в архивном дизайне C2) | Отвергнут | Меняет реестр, сводку `jobs=` (сумма по сессиям) и сброс агрегатора (удаление каждой сессии); widening чужих мелких чтений внутри поддиапазона остаётся непроверенным на платформе; D1–D2 закрывают класс меньшей правкой |
| Снимать сессии-на-лету при открытии явной | Отвергнут | Сессия-на-лету нужна pin-наблюдателю (`watchOnTheFlyPin`); снятие владельцем-чужаком ломает её жизненный цикл |
| Повторять RESTART после отказа | Отвергнут | Платформа уже ответила отказом на тот же диапазон; повтор — тот же отказ |
| Флаг конфигурации / переключатель отката | Отвергнут | Вторая ветка поведения в пути ответа; откат — revert |

## Execution Flow (после изменения)

A. `osStore.Hydrate`, файл 64 МиБ, F = 6 (write-open холодного файла, mmap,
   pin-revalidate без сессии-на-лету):

   1. `sessions.add(fileKey, 0, S, W)` — сессия явной гидратации; `splitRanges`
      → шесть поддиапазонов по 11182080/11182081 байт; `hydrateRanges` —
      параллельные `CfHydratePlaceholder`.
   2. Платформа выставляет explicit-FETCH_DATA по поддиапазону. `lookup`
      находит сессию; `served()`; `observe` (no-op — `restarted` пуст);
      `widening` → `false` (сессия не на-лету). Часы не останавливаются.
   3. Джоба 11182080 > P доставляется порциями `[off, off+8388608)` и
      `[off+8388608, off+11182080)` (`readFetchPortioned`); парная 4 КиБ —
      монолит. Терминал `phase=completed … hresult=0x0`, `hydrateDone`,
      исход полос OK.
   4. `noteAVScan` (default): успешная explicit-джоба продлевает льготу
      посадки; `OnDiskDataSize` растёт → наблюдение снято без события.
   5. `Hydrate` → nil; `HYDRATE_SUMMARY … ranges=6 … restarts=0 widening=na
      result=ok`; `FETCH_WHOLE_FILE … result=ok`.

B. Сессия-на-лету, RESTART принят (без изменений): `widening` → `true`;
   `stopClock`; `FETCH_RESTART`; `CfExecute` = nil; терминал `phase=restarted`;
   `noteFetchOutcome` OK; `watchOnTheFlyPin`.

C. Сессия-на-лету, RESTART отвергнут:

   1. `CfExecute` вернул `*cfapi.HRESULTError`.
   2. `wideningOff("restart rejected …")` — `effective = false` до конца
      сессии.
   3. Warn `FETCH_RESTART_REJECTED fileID=… xfer=… off=… len=… block=…
      hresult=0x…`; `phase` = `read`; Debug `fetch-phase=restart-rejected`.
   4. `run.arm(run.limitOf())` — дедлайн первого байта заново.
   5. Общий путь: `fetchOrRead` → `readFetch` → ровно один `TRANSFER_DATA`
      на `[RequiredOffset, RequiredOffset+RequiredLength)` (порции, если
      джоба > P) либо код отказа; терминал `phase=completed`; счётчики —
      один раз по финальному статусу; `noteFetchOutcome` по финальному
      `term` (OK — снимает паузу файла); `noteAVScan`; `watchOnTheFlyPin`.
   6. Следующая джоба сессии: `widening` → `false` (`effective = false`) —
      сразу данные.

D. Файл с живой сессией-на-лету, затем `osStore.Hydrate` (pin-revalidate):
   `add` под `mu` реестра выключает `effective` у перекрытых сессий-на-лету
   (Debug «widening disabled: overlapped by explicit hydration session»).
   Явная джоба диапазона ищет только сессию `osStore.Hydrate` и обслуживается
   ею (итерация 2, D9); неявная мелкая джоба находит сессию-на-лету, её
   `widening` → `false`; дальше как A.3.

E. Худший случай (O2 ложна — `TRANSFER_DATA` после отказа тоже отвергнут):
   Warn `FETCH_DATA … transfer status=…`; терминал `phase=completed` с
   `hresult` отказа (существующее поведение отвергнутого ответа, fetch.go:741-755);
   исход полос Rejected → пауза файла; фильтр ждёт свой таймаут и
   перезапрашивает. Отличие от стенда: расширение уже выключено — следующие
   джобы файла обслуживаются данными без RESTART, цикл не повторяется на
   каждом offset.

## Эскизы кода

```go
// pkg/cfprovider/hydration.go

// widening — widening-решение джобы сессии (дизайн C2): ТОЛЬКО сессия-на-лету
// (change fix-cfapi-hydration-restart-rejected): len < W, джоба не доходит до
// конца сессии, offset ещё не расширялся, бюджет не исчерпан → RESTART (true,
// размер запрошенного платформе блока — не более остатка сессии); иначе
// обычная доставка. Сессия потока osStore.Hydrate не расширяет никогда:
// поддиапазоны CfHydratePlaceholder выбрал сам движок, расширять нечего, а
// такой RESTART платформа отвергает (0x8007017c, стенд 19.12). Вызывается
// после observe.
func (s *hydrationSession) widening(off, length int64) (bool, int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.onTheFly || !s.effective || length >= s.block || off+length >= s.end {
		return false, 0
	}
	if s.restarted[off] || s.restartCount >= s.restartCap {
		return false, 0
	}
	s.restarted[off] = true
	s.restartCount++
	n := s.block
	if rest := s.end - off; rest < n {
		n = rest
	}
	return true, n
}

// wideningOff — отключить расширение до конца сессии (change
// fix-cfapi-hydration-restart-rejected): платформа отвергла RESTART_HYDRATION
// либо диапазон сессии-на-лету перекрыт сессией явной гидратации того же
// файла. Повторный вызов — no-op. reason — текст Debug-записи.
func (s *hydrationSession) wideningOff(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.effective {
		return
	}
	s.effective = false
	logger.Debugf("hydration session [%d,%d): widening disabled: %s", s.start, s.end, reason)
}

// summaryState — снимок счётчиков сессии для HYDRATE_SUMMARY: обслуженные
// джобы, выпущенные RESTART'ы и состояние расширения (on — активно; off —
// отключено guard'ом; na — сессия потока osStore.Hydrate, расширение
// неприменимо).
func (s *hydrationSession) summaryState() (jobs, restarts int, widening string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.onTheFly {
		return s.jobs, s.restartCount, "na"
	}
	return s.jobs, s.restartCount, wideningStateOf(s.effective)
}

// add — открыть сессию файла (ДО вызовов CfHydratePlaceholder потока).
// Расширение сессий-на-лету того же файла, перекрытых диапазоном [start, end),
// отключается до их конца: диапазон гидратирует движок, RESTART на его
// поддиапазонах платформа отвергает (change fix-cfapi-hydration-restart-
// rejected). Порядок блокировок mu реестра → mu сессии; обратного нет.
func (r *hydrationRegistry) add(fileKey int64, start, end, block int64) *hydrationSession {
	s := newHydrationSession(start, end, block)
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, cur := range r.sessions[fileKey] {
		if cur.isOnTheFly() && cur.start < end && start < cur.end {
			cur.wideningOff(fmt.Sprintf("overlapped by explicit hydration session [%d,%d)", start, end))
		}
	}
	r.sessions[fileKey] = append(r.sessions[fileKey], s)
	return s
}
```

```go
// pkg/cfprovider/fetch.go — serveFetchJob, блок widening (вместо :600-643)
	if sess != nil && !job.Cancel.Load() && !broken {
		sess.served()
		sess.observe(job.RequiredOffset, job.RequiredLength)
		if ok, n := sess.widening(job.RequiredOffset, job.RequiredLength); ok {
			// RESTART-ответ терминален и под дедлайн первого байта НЕ попадает
			// (спека «Дедлайн первого байта fetch-job»): часы остановлены —
			// abandon на рестарт-пути невозможен, джоба доводится до
			// RESTART-ответа обработчиком.
			run.stopClock()
			phase.Store("restart")
			logger.Debugf("fetch %s: fetch-phase=restart off=%d len=%d block=%d", job.Path, job.RequiredOffset, job.RequiredLength, n)
			restarts, budget := sess.restartStats()
			logger.Debugf("%s", fetchRestartText(job, n, restarts, budget))
			rerr := p.store.RestartHydration(job.ConnectionKey, job.TransferKey, job.RequestKey, job.FileIdentity, cfapi.OperationRestartHydrationFlagNone)
			if rerr == nil {
				// Терминальная FETCH_JOB phase=restarted (C7): данных джоба не
				// несла — bytes=0, respLen=0; сессия видна в session=on.
				term := &fetchTerm{status: cfapi.StatusSuccess, respLen: 0}
				p.logFetchJob(job, "restarted", diag, term, time.Now())
				// Хук терминала в планировщик полос (design.md D8): RESTART —
				// исход OK, пауза файла снимается (не начинается).
				p.noteFetchOutcome(job, run, term)
				// Асинхронная проверка pin — и на RESTART-пути (change
				// add-session-on-the-fly): без неё unpin между рестартами не
				// снимал бы сессию никогда.
				if sess.isOnTheFly() {
					p.watchOnTheFlyPin(job, sess)
				}
				return nil
			}
			// CfExecute отверг рестарт (change fix-cfapi-hydration-restart-
			// rejected): ответа у фильтра нет. Джоба НЕ бросается — иначе
			// фильтр ждёт свой таймаут (~60 с) и пере-запрашивает (стенд
			// 19.12: 0x8007017c на explicit-джобах, минуты вместо секунд).
			// Расширение сессии отключается до её конца, часы взводятся
			// заново, джоба обслуживается данными общим путём — ровно один
			// TRANSFER_DATA на запрошенный диапазон либо код отказа. Отказ
			// учитывается записью FETCH_RESTART_REJECTED, не счётчиком
			// неудачных гидратаций; исход полос — по финальному ответу.
			sess.wideningOff(fmt.Sprintf("restart rejected off=%d len=%d", job.RequiredOffset, job.RequiredLength))
			hr, hrKnown := hresultOfErr(rerr)
			logger.Warnf("%s", fetchRestartRejectedText(job, n, hr, hrKnown))
			phase.Store("read")
			logger.Debugf("fetch %s: fetch-phase=restart-rejected off=%d len=%d: serving data", job.Path, job.RequiredOffset, job.RequiredLength)
			run.arm(run.limitOf())
		}
	}
```

```go
// pkg/cfprovider/fetch_diagnostics.go

// fetchRestartRejectedText — чистая сборка Warn-записи FETCH_RESTART_REJECTED
// (change fix-cfapi-hydration-restart-rejected): RESTART_HYDRATION отвергнут
// платформой, джоба обслуживается данными. block — запрошенный платформе
// блок; hresult — код HRESULT отказа (hrKnown=false — ошибка без HRESULT:
// na). Запись дополнительная: форматы FETCH_JOB и FETCH_RESTART не меняются.
func fetchRestartRejectedText(job *cfapi.FetchDataJob, block int64, hresult uint32, hrKnown bool) string {
	hr := "na"
	if hrKnown {
		hr = fmt.Sprintf("%#x", hresult)
	}
	return fmt.Sprintf("FETCH_RESTART_REJECTED fileID=%d xfer=%s off=%d len=%d block=%d hresult=%s",
		job.FileID, fetchXferOf(job.TransferKey), job.RequiredOffset, job.RequiredLength, block, hr)
}
```

```go
// pkg/cfprovider/placeholders_test.go — fakeStore: инъекция отказа RESTART
	// restartErr — ответ RestartHydration (change
	// fix-cfapi-hydration-restart-rejected): nil — рестарт принят (модель
	// фильтра по умолчанию), ошибка — CfExecute(RESTART_HYDRATION) отвергнут.
	restartErr error
…
func (f *fakeStore) RestartHydration(…) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restarts = append(f.restarts, restartCall{…})
	return f.restartErr
}
```

## Invariants

- **I1** — каждое принятое задание FETCH_DATA получает ровно один ответ
  фильтру: `TRANSFER_DATA` (данные, отказ, отмена) либо принятый
  `RESTART_HYDRATION`; отвергнутый `CfExecute(RESTART)` ответом не считается.
- **I2** — в сессии `osStore.Hydrate` и в перекрытой ею сессии-на-лету
  `store.RestartHydration` не вызывается ни при каком Length и Offset.
- **I3** — widening и guard'ы сессии-на-лету без изменений: сценарии
  «Мелкий fetch в сессии», «Хвост сессии», «Уже крупный fetch», «Один restart
  на offset», «Неэффективный restart», «Бюджет restart'ов исчерпан» и спека
  «Session-on-the-fly for pinned self-fetch».
- **I4** — принятый RESTART-ответ терминален и под дедлайн первого байта не
  попадает; после отвергнутого RESTART задание живёт под дедлайном первого
  байта (abandon — по общему пути).
- **I5** — счётчики прогресса и `noteFetchOutcome` учитываются ровно один раз
  на задание — по финальному ответу; отказ RESTART сам по себе не меняет
  `hydrateFailed` и паузу файла.
- **I6** — код `fetch_run.go`, `fetch_lanes.go`, `avstall.go`,
  `fetch_wholefile.go`, `fetch_aggregator.go`, `fetch_wholefile_on.go`,
  `pkg/cfapi` не правится; правка устаревших комментариев «сессия widening'а»
  в `fetch_wholefile.go` — задача 1.8 (решение оркестратора по O3, только
  комментарии — поведение и инвариант не меняются).
- **I7** — форматы `FETCH_JOB`, `FETCH_RESTART`, `FETCH_AV_STALL`,
  `FETCH_WHOLE_FILE` без изменений; `HYDRATE_SUMMARY` — те же ключи, новое
  значение `widening=na`.
- **I8** — на пути ответа нет нового I/O: ветка отказа RESTART выполняет
  только операции в памяти и записи лога.

Инварианты итерации 2 (I9–I13) — раздел «Итерация 2 (стенд G-R6)».

## Integration Points

- **cldapi.dll**: `CfExecute` — существующий биндинг (`cfapi.AnswerRestartHydration`,
  operations.go:131-134; `AnswerFetchData` для `TRANSFER_DATA`); новых
  импортов и вызовов нет.
- **`placeholderStore.RestartHydration`** (placeholders.go:108-114): сигнатура
  без изменений; фейк получает поле `restartErr`.
- **Реестр сессий**: `add` вызывает `isOnTheFly`/`wideningOff` сессий под `mu`
  реестра (порядок mu реестра → mu сессии); ни один метод сессии не берёт
  `mu` реестра.
- **Лог serve**: Warn `FETCH_RESTART_REJECTED fileID=%d xfer=%s off=%d len=%d
  block=%d hresult=%s` (grep-точка гейтов); Debug `fetch-phase=restart-rejected`,
  `hydration session […): widening disabled: …`; `HYDRATE_SUMMARY …
  restarts=0 widening=na`.
- **Плосы**: `noteFetchOutcome` вызывается один раз по финальному `term`
  (fetch.go:772); классификация `fetchOutcomeOf` не меняется.
- **Детектор AV-stall**: `noteAVScan` вызывается общим путём (fetch.go:831-833).
- **Тесты**: перехват лога — `diagHook` (fetch_diagnostics_test.go:51-61,
  `fetchLines`/`findLine`), `logCapture.countWarn` (provider_test.go:53-63);
  сессии-на-лету — `captureOnTheFlyLog` + `waitFor(hook.count(onTheFlyToken)
  == N)` (fetch_onthefly_test.go:50, :106-114) — каждый тест с сессией-на-лету
  дожидается своего pin-наблюдателя (детерминизм и отсутствие утечки горутин
  в следующие тесты).

## Testing (юниты, без cldapi.dll)

Новый файл `pkg/cfprovider/fetch_restart_rejected_test.go`
(`// mutate_test_job_number: 65` — занятые номера: 1–17, 23–32, 40, 41, 50,
60–64; pkg/cfapi — 1, 27, 60). «Красный» — на дереве `98a2cbce` до правки,
«зелёный» — после.

| Тест | Сценарий | Проверки | До → после |
|---|---|---|---|
| `TestFetchExplicitSessionSmallJobServedWithoutRestart` | «Сессия явной гидратации движка» | Сессия `p.hydration.add(fileKey, 0, 64 МиБ, W)` (как `osStore.Hydrate`); explicit-джобы `[0, +11182080)` и `[11182080, +11182080)` (флаг `CallbackFetchDataFlagExplicitHydration`, backend 24 МиБ): 0 RESTART; порции `[off, off+8388608)`, `[off+8388608, off+11182080)` с данными байт-в-байт; терминал `FETCH_JOB … session=on explicit=1 phase=completed … hresult=0x0`, записей `phase=restarted` нет; `hydrateDone=1`, `hydrateFailed=0`, `bufs.Busy()==0`. Таблица: поддиапазон 48 МиБ/F = 8388608 = P — один `TRANSFER_DATA` (монолит) | красный (1 RESTART, 0 ответов) → зелёный |
| `TestHydrationSessionWideningOnlyOnTheFly` | он же | `newHydrationRegistry().add(…)`-сессия: `widening(0, 4096)` и `widening(11182080, 11182080)` → false; `summaryState` → `restarts=0`, `na`. `addOnTheFly`-сессия: `widening(0, 4096)` → `(true, W)`; `summaryState` → `on` | красный → зелёный |
| `TestFetchExplicitSessionDisablesOnTheFlyWidening` | он же (перекрытие) | Реестр: `addOnTheFly(fileKey, 0, 64 МиБ, W)`, затем `add(fileKey, 0, 64 МиБ, W)`; у сессии-на-лету `widening(0, 4096)` → false, `summaryState` → `off`; explicit-джоба `lookup` находит сессию-на-лету, 0 RESTART, данные ровно диапазона; ожидание одного pin-наблюдателя. Итерация 2: перепрофилирован под НЕявную джобу (после D9 явная обслуживается сессией `osStore.Hydrate` и наблюдателя не запускает) — задача 6.8 | красный (RESTART через сессию-на-лету) → зелёный |
| `TestFetchRestartRejectedServesData` | «Отказ рестарта в сессии-на-лету» | Сессия-на-лету (`onTheFlyFile`, Pinned; `p.hydration.addOnTheFly`), `store.restartErr = &cfapi.HRESULTError{Call: "CfExecute", Code: cfapi.HRESULT(-2147024516)}`; джоба 4096 на off 0: 1 вызов `RestartHydration`; ровно один `TRANSFER_DATA` SUCCESS `[0, 4096)` с данными; Warn `FETCH_RESTART_REJECTED … off=0 len=4096 block=33554432 hresult=0x8007017c`; терминал `phase=completed … status=0x0 respLen=4096 hresult=0x0`, `phase=restarted` нет; `hydrateDone=1`, `hydrateFailed=0`; нет `worker released` / `fetch-first-byte`; `handleFetchData` = nil | красный (0 ответов, `hydrateFailed=1`) → зелёный |
| `TestFetchRestartRejectedDisablesWideningAndKeepsServing` | «Расширение отключено после отказа» | Продолжение: джоба 4096 на off 4096 — вызовов RESTART по-прежнему 1, ответ `[4096, 8192)` с данными; `summaryState` сессии → `off`; два pin-наблюдателя | красный (второй RESTART) → зелёный |
| `TestFetchRestartRejectedRearmsFirstByteClock` | «Часы взведены после отказа» | `WithFetchFirstByteTimeout(50ms)`, `p.fbackend = &stalledFetchBackend{inner, release}` (fetch_test.go:1211); отказ RESTART → `handleFetchData` = `errFetchAbandoned`; один `TRANSFER_DATA` со статусом отмены `[0, 4096)` без данных; `hook.count("fetch-first-byte")==1`; терминал `phase=canceled cause=watchdog`; `FETCH_RESTART_REJECTED` — 1 | красный (nil, 0 ответов) → зелёный |
| `TestFetchRestartRejectedLaneOutcomeFollowsFinalAnswer` | «Удержание полос по финальному ответу» | Полосы (`WithFetchLanes(true, "")`, `newFetchLanesIfEnabled`, `fetchLanesPtr.Store` — fetch_run_test.go:775-777): (а) отказ RESTART + успешный `TRANSFER_DATA` — записи `backoff[fileID]` нет; (б) `transferFailStore` (fetch_wholefile_test.go:186) + отказ RESTART — одна попытка `TRANSFER_DATA`, запись `backoff[fileID]` есть, терминал несёт `hresult` отказа | красный (а: пауза есть) → зелёный; (б) — якорь худшего случая |

Существующие тесты (правки):

| Файл :: тест | Правка |
|---|---|
| fetch_widen_test.go :: `TestFetchWideningDecision`, `TestFetchWideningTailAndLarge`, `TestFetchWideningOnePerOffset`, `TestFetchWideningCanceledJob` | Сессия widening-сценариев — на-лету: `p.hydration.addOnTheFly(fileKey, 0, end, W)` вместо `add` (:62, :116, :159, :187); `captureOnTheFlyLog` и ожидание pin-наблюдателей в конце; ожидания ответов без изменений; половина «Нет сессии» без изменений |
| fetch_widen_test.go :: `TestFetchWideningIneffectiveGuard` (:218, :239), `TestFetchWideningBudget` (:254) | Сессии — `newHydrationRegistry().addOnTheFly(1, 0, диапазон, W)`; остальные проверки без изменений |
| fetch_run_test.go :: `TestFetchRestartStopsProgressClock` (:870) | `add` → `addOnTheFly`; `captureOnTheFlyLog` + ожидание одного pin-наблюдателя |
| fetch_broken_test.go :: `TestFetchBrokenRefusalBypassesAggregatorAndWidening` (:512) | `add` → `addOnTheFly` (иначе «0 RESTART» выполняется тривиально); ожидание pin-наблюдателя |
| hydrate_explicit_test.go :: `TestHydrationSummaryLog` (:303) | Ключ `"widening=on"` → `"widening=na"`; `TestHydrateExplicitBeforeRead` (:174) — только комментарий |
| fetch_onthefly_test.go (все), fetch_diagnostics_test.go (`TestSessionDelivery*`), fetch_wholefile_test.go, fetchagg_test.go | Без правок — зелёные и до, и после (сессии-на-лету widening сохранён; порционные джобы — хвост сессии или ≥ W) |

## Stand Gates (Windows 26300)

Замена бинарника и рестарт движка — только по объявлению; serve `--verbose`,
Defender исключён; полосы включены (как на стенде 19.12). Порог времени —
`T_max(S) = max(10 с, S / 1.6 МиБ/с)` (fix-cfapi-write-cold-placeholder):
48 МиБ → 30 с, 64 → 40 с, 96 → 60 с, 128 → 80 с, 160 → 100 с.

Общие критерии по файлу (для каждого гейта):

- по каждому `FETCH_JOB … phase=started` — терминал `phase=completed`
  с `hresult=0x0`;
- ни одной записи `FETCH_RESTART`, `phase=restarted`,
  `restart hydration failed`, `FETCH_RESTART_REJECTED`;
- ни одного `CANCEL_FETCH_DATA … class=timeout` с TransferKey файла; ни
  одного `fetch-first-byte` / `fetch-watchdog`; ни одного `FETCH_AV_STALL`;
- `HYDRATE_SUMMARY path=… size=<S> ranges=<6|1> … restarts=0 widening=na
  result=ok`; `FETCH_WHOLE_FILE … result=ok`.

| Гейт | Условие | Ожидание |
|---|---|---|
| G-R1 | Повтор W2c: write-open холодного 64 МиБ (`clockwork\wh-*\e.bin`) | `Flush` ≤ 40 с без ошибки платформы, повторная правка успешна; шесть explicit-джоб `session=on explicit=1 phase=completed` (возможны парные 4 КиБ на границах — `jobs=` ≥ 6); `HYDRATE_SUMMARY … size=67108864 ranges=6 … restarts=0 widening=na result=ok`, `dur` ≈ 11-15 с (было 490291 мс); `FETCH_WHOLE_FILE … result=ok` (было `result=err dur=490297ms`) |
| G-R2 | Повтор W7c: sequential-scan mmap холодного 64 МиБ (`clockwork\mm-*\m64.bin`) | время ≤ 40 с без ошибки 426; `HYDRATE_SUMMARY … ranges=6 … restarts=0 widening=na result=ok`, `dur` ≈ 11-15 с (было 302762 мс) |
| G-R3 | Развёртка write-open: 48, 96, 128, 160 МиБ | те же критерии; поддиапазоны 8 / 16 / 21,33 / 26,67 МиБ — все короче W (класс); 48 МиБ — поддиапазон ровно P, монолит 8388608; `dur` ориентир ≈ 8 / 16 / 21 / 27 с; `T_max` — 30 / 60 / 80 / 100 с |
| G-R4 | Контроли: 16 и 256 МиБ (write-open) | 16: `ranges=1 restarts=0 widening=na result=ok`; 256: `ranges=6 restarts=0 widening=na result=ok`, время сопоставимо с контролем (42-56 с) |
| G-R5 | Pin-driven session-on-the-fly (если воспроизводим): запиненный дегидрированный плейсхолдер читается мелкими блоками (4 КиБ) | widening сохранён: `FETCH_RESTART fileID=… off=… len=4096 block=33554432 restarts=… budget=…`, каждый закрыт терминалом `phase=restarted … hresult=0x0`; `FETCH_RESTART_REJECTED` нет. Если отказ всё же появился — это первое живое свидетельство по O2: проверить, что за `FETCH_RESTART_REJECTED` следует `phase=completed … hresult=0x0` без паузы ~60 с, и записать результат в Open Questions |
| G-R6 | Pin-revalidate класса (если воспроизводим): запиненный файл 64 МиБ с серверным обновлением → revalidate | `REVALIDATE fileID=… step=hydrate-end` без `err=`; `HYDRATE_SUMMARY … ranges=6 restarts=0 widening=na result=ok`; ни `FETCH_RESTART`, ни `FETCH_RESTART_REJECTED` (в том числе через перекрытую сессию-на-лету) |

Результаты 19.12 на сборке `6ac4a1ff` (коммит 1; лог `serve-int2d.log.err`,
строки — этого файла): G-R1 — PASS (`HYDRATE_SUMMARY … ranges=6 dur=11946ms
jobs=6 restarts=0 widening=na result=ok`, :6090); G-R2 — PASS (`dur=10804ms …
result=ok`, :7996); G-R3 — PASS (48 / 96 / 128 / 160 МиБ: `dur=4528ms` :6361 /
`12394ms` :6702 / `22426ms` :7129 / `30095ms` :7639, все `jobs=6 restarts=0
widening=na result=ok`); G-R4 — PASS (16 МиБ `ranges=1 … result=ok`, :11204;
256 МиБ `ranges=6 dur=46680ms … result=ok`, :12626); G-R5 — не воспроизводим
(pinotf: между pin и CLI-гидрацией платформенных FETCH_DATA по файлу нет,
:11741-11747); G-R6 — стенд исполнил как смешанный случай pinmix (pin +
`clouddrive hydrate`): FAIL — `FETCH_RESTART` (:11753) и
`FETCH_RESTART_REJECTED` (:11755) на явной джобе, файл гидрирован страховкой
D3. Причина и закрытие — раздел «Итерация 2 (стенд G-R6)»; повтор — гейты
G-R7 … G-R10.

Ожидаемые записи (G-R1, вид):

```text
FETCH_JOB fileID=<id> xfer=0x… off=0 len=67108864 initiator=self session=off explicit=0 … phase=completed … status=0x0 respLen=67108864 hresult=0x0
FETCH_JOB fileID=<id> xfer=0x… off=0 len=11182080 initiator=self session=on explicit=1 … phase=completed bytes=11182080 pieces=2 … status=0x0 respLen=11182080 hresult=0x0
… (off=11182080, 22372352, 33554432, 44740608, 55926784 — то же)
HYDRATE_SUMMARY path=…\e.bin size=67108864 ranges=6 dur=1…ms jobs=6..12 restarts=0 widening=na result=ok
FETCH_WHOLE_FILE fileID=<id> path=…\e.bin size=67108864 result=ok waited=…ms dur=…ms
```

## Risks

| № | Риск | Митигация |
|---|---|---|
| R1 | Гипотеза O2 (колбэк отвечаем после отвергнутого `CfExecute(RESTART)`) не проверена живьём: после D1/D2 отказ RESTART на стенде не возникает | Страховка D3 покрывает логику движка юнитами; худший случай (O2 ложна) — поток E: не хуже стенда, а расширение уже выключено. Подтверждена стеном 19.12 (int2d :11755-11765, факт F12 раздела «Итерация 2»): после отвергнутого RESTART ответ `TRANSFER_DATA` на том же колбэке принят, `phase=completed … hresult=0x0` |
| R2 | Причина отказа платформы неизвестна (O1): если она не в «explicit», а в параллельности передач, под нагрузкой может быть отвергнут и RESTART сессии-на-лету | То же: D3 отвечает данными, Warn `FETCH_RESTART_REJECTED` делает случай видимым (grep гейтов) |
| R3 | Смешанный случай D2: после явной гидратации запиненного файла его сессия-на-лету не расширяет до конца (unpin/повторное создание) | Цена — мелкие платформенные чтения этого файла без widening; файл только что гидратирован движком, чтений мало |
| R4 | `widening=na` — новое значение поля HYDRATE_SUMMARY | Читателей `widening=` в репозитории нет, кроме `hydrate_explicit_test.go:303` (grep по `pkg/`, `cmd/`, `openspec/`); гейты других change'ов читают `result=` |
| R5 | В сессии `osStore.Hydrate` мелкие чужие чтения больше не расширяются | Прежнее «расширение» на стенде было отказом и таймаутом; теперь — монолит 4 КиБ, задание отвечено |
| R6 | Явные джобы доходят до `noteAVScan` и FETCH-пробы после ответа (раньше — ранний `return`) | Так уже работает последний поддиапазон и все джобы контроля 256 МиБ; `avScanProbeSize` для explicit-джоб I/O не делает |

## Rollback

Код и тесты — один коммит (tasks.md, группы 1-3); артефакты — отдельный.
Откат — `git revert` коммита кода: возвращает widening сессий явной
гидратации и бросание джобы при отказе RESTART, то есть дефект класса
W < S < F·W (на стенде 32 < S < 192 МиБ; при дефолтных воркерах 32 < S <
64 МиБ). Персистентного состояния изменение не имеет — откат чист.

Итерация 2 — отдельный коммит 2 (tasks.md, группа 6), откатывается revert'ом
независимо от коммита 1: возвращает создание сессии-на-лету явными джобами
запиненного файла и их widening (путь G-R6). Страховка D3 коммита 1 при
таком откате остаётся — джоба обслуживается данными после отказа.

## Open Questions

- **O1** — по какому правилу cldflt отклоняет `RESTART_HYDRATION` на
  явных джобах (`0x8007017c`). После итерации 2 известны границы класса: за
  две сессии стенда 19.12 отвергнуты все 11 попыток — и все на джобах с флагом
  ExplicitHydration (10 — int2c, поддиапазоны 11182080; 1 — int2d,
  платформенный кусок 8388608). Принятого RESTART стенд не видел ни для одного
  класса (O5). Джобы несут optional-диапазон на остаток файла и один
  TransferKey на файл; документация ответа не даёт. Изменение от причины не
  зависит; выяснение — отдельная проба стенда.
- **O2 — закрыта стеном 19.12 (int2d :11755-11765).** Колбэк остаётся
  отвечаемым после отвергнутого `CfExecute(RESTART_HYDRATION)`: ответ
  `TRANSFER_DATA` на том же колбэке принят фильтром, терминал
  `phase=completed … status=0x0 respLen=8388608 hresult=0x0`, CLI-гидрация
  завершилась успешно. Поток E (худший случай) остаётся в коде как страховка.
- **O3** — устаревшие формулировки «сессия widening'а» для явной гидратации
  в комментариях файлов вне change: `fetch_wholefile.go` (:29, :217),
  `placeholders.go` (:97-98), `events_apply.go` (:807-808). Только комментарии;
  правка — на усмотрение основной сессии (в tasks.md не входит).
- **O4** — смежные наблюдения стенда (вне change): (а) `FETCH_AV_STALL …
  basis=whole-file-fetch-answered-no-landing … on_disk=257245184 events=3` на
  контроле 256 МиБ с `HYDRATE_SUMMARY … result=ok` (лог :496626, :495038) —
  детектор фиксирует событие при успешной гидратации; (б) explicit-джобы
  платформы выравниваются к страницам относительно диапазона `CfHydratePlaceholder`
  (11190272 / 11186176 / 11177984 против 11182080) и несут парный запрос 4 КиБ
  на границе; (в) литерал HRESULT в `transferFailStore`
  (fetch_wholefile_test.go:194): `-2147478498` = `0x8000141e`, в комментарии —
  `0x8007018e` (на тест не влияет: используется только `hrFail`).
- **O5** (итерация 2) — платформенная pin-гидрация (cldflt U5: одиночный
  pin → немедленная гидратация) на стенде 19.12 не воспроизведена: pin через
  CLI приложения не дал FETCH_DATA за 3 с до CLI-гидрации (int2d
  :11741-11747). Неизвестны флаги её джоб (явные или нет) и принимается ли
  RESTART хоть на каком-либо классе джоб. Если её джобы оказываются явными —
  у widening сессий-на-лету не остаётся известного потребителя (кандидат на
  отдельный change — вопрос владельцу). Проверка — гейт G-R8: pin одиночного
  дегидрированного файла движковым CLI `clouddrive pin` (cmd/clouddrive.go:429)
  без `hydrate`, с записью `flags=` и `len=` платформенных джоб в протокол.
  **Исход G-R8 (19.12 20:46-20:51, сборка линии e4c13966):** не воспроизведена и
  движковым CLI — pin установлен (`clouddrive pin` exit=0), FETCH_DATA по файлу
  за 306 с нет (fileID=118786; `gates/int2c-int2h-pineng-204617.log`, 6/7, FAIL —
  только критерий гидрации). Флаги `flags=` и `len=` джоб pin-гидрации записать
  не из чего; R9 остаётся открытым (вопрос владельцу). На платформенном
  поведении это не сказывается: CLI-гидрация запиненного файла идёт явными
  джобами вне сессий-на-лету (G-R9).

## Итерация 2 (стенд G-R6)

### Контекст и факты

Стенд 2026-12-19, сборка линии `1fcac821` (`1.5.0+20261219.6ac4a1ff`:
коммит 1 `03d66642` + ревью-коммит `1fcac821`), serve `--verbose`, Defender
исключён, полосы включены, `workers=12` (лог `serve-int2d.log.err` :15-16;
строки ниже — этого файла). Строки кода — дерево `1fcac821`.

- **F9 — G-R6 (pinmix: pin + CLI-гидрация запиненного файла).** Файл 64 МиБ
  запинен (закрытие после pin — :11741-11746, 16:34:47.5), через 3 с —
  `clouddrive hydrate`. Первая же явная джоба платформы (`off=0 len=8388608
  optional=8388608+58720256 flags=0x2 initiator=self`, :11748) не нашла
  сессии (`FETCH_JOB … session=off explicit=1 phase=started`, :11750) и сама
  создала сессию-на-лету (`on-the-fly hydration session [0,67108864) ready for
  pinned self-fetch`, :11751) → `FETCH_RESTART … off=0 len=8388608
  block=33554432 restarts=1 budget=12` (:11753) → `widening disabled: restart
  rejected` (:11754) → Warn `FETCH_RESTART_REJECTED … hresult=0x8007017c`
  (:11755). Функционально файл гидрирован — страховка D3 обслужила джобу
  данными за 938 мс (`phase=completed … status=0x0 respLen=8388608 hresult=0x0`,
  :11765); остальные восемь джоб файла шли `session=on explicit=1` без RESTART
  (:11789-11914), CLI завершился за ~9,3 с (:11747 → :11914). По критерию
  гейта это FAIL: `FETCH_RESTART` и `FETCH_RESTART_REJECTED` на явной джобе —
  путь в widening, не закрытый D1/D2 (эскалация по задаче 5.7).
- **F10 — механизм.** D1/D2 классифицируют сессии по происхождению, но род
  джобы на пути сессии не учитывается. `sessionOnTheFly` (fetch.go:917-933)
  вызывается для любой джобы без сессии, если инициатор self и плейсхолдер
  запинен (fetch.go:600-602); `lookup` (hydration.go:310-322) подбирает сессию
  только по попаданию offset в диапазон — первую сессию списка файла. Флаг
  ExplicitHydration на этом пути не читает никто: `explicit` вычисляют только
  фидер полос (fetch.go:277-278), `fetchJobText` (fetch_diagnostics.go:182-185),
  детектор AV-stall (avstall.go:310) и предикат «весь файл»
  (fetch_wholefile.go:91).
- **F11 — охват.** За всю сессию int2d: одна сессия-на-лету (:11751 — создана
  явной джобой), один `FETCH_RESTART` (:11753) и один `FETCH_RESTART_REJECTED`
  (:11755) — все три на явной джобе; записей «widening disabled: overlapped
  by explicit hydration session» (срабатывание D2) нет; `pinotf` не
  воспроизведён — между pin (16:34:47) и CLI-гидрацией (16:34:50)
  платформенных FETCH_DATA по файлу нет (:11741-11747).
- **F12 — страховка D3 подтверждена живьём; O2 закрыта.** После отвергнутого
  `CfExecute(RESTART_HYDRATION)` (:11755, 16:34:50.659) ответ `TRANSFER_DATA`
  на том же колбэке принят фильтром (`transfer answered in 2ms (status=0x0
  bytes=8388608)`, :11766; терминал :11765). Цена пути без правки итерации 2 —
  один бесполезный `CfExecute`, Warn-запись, синхронный STANDARD-запрос на пути
  ответа и девять pin-наблюдателей на девять джоб файла (`on-the-fly pin-probe
  keep session`: :11776, :11793, :11808, :11828, :11846, :11866, :11886,
  :11904, :11922).
- **F13 — гейты итерации 1 на сборке `6ac4a1ff`.** PASS: G-R1–G-R4 (значения —
  абзац «Результаты 19.12» в разделе Stand Gates); `CANCEL_FETCH_DATA …
  class=timeout` и `FETCH_RESTART` на джобах `osStore.Hydrate` — ни одного. По
  отчёту стенда FAIL дали только сетевые пороги (W9-256, W8s1, W3) и W5k-1 — к
  дефекту отношения не имеют (раздел «Наблюдения стенда», H2, H3).

### Корень: классифицировались сессии, а не джобы

D1/D2 различают сессии по происхождению (`onTheFly`; владелец — поток
`osStore.Hydrate`), но не джобы по роду. Род джобы — флаг колбэка
`CF_CALLBACK_FETCH_DATA_FLAG_EXPLICIT_HYDRATION` — на пути сессии не
учитывается. Явная джоба попадает в widening тремя путями:

| Путь | Условие | Код `1fcac821` | Наблюдалось |
|---|---|---|---|
| П1 | Явная джоба без сессии, плейсхолдер запинен, инициатор self | `lookup` → nil → `sessionOnTheFly` создаёт сессию-на-лету → `widening` → RESTART (fetch.go:582, :600-602, :603-606) | G-R6 (F9) |
| П2 | Явная джоба при живой сессии-на-лету файла | `lookup` возвращает первую покрывающую сессию списка — сессию-на-лету (hydration.go:316-319) → `served`, `observe`, `widening` | код; на стенде не встретился |
| П3 | Явная джоба при обеих сессиях (pin-revalidate: сессия-на-лету открыта раньше) | та же первая сессия списка: джоба числится на сессии-на-лету; RESTART нет только потому, что D2 успел погасить widening | код; на стенде не встретился |

Почему условие инициатора явную джобу не отсекает: все колбэки приходят на
подключение движка, `initiator=self` всегда (fetch_wholefile.go:86-87). CLI
`clouddrive hydrate` — отдельный процесс: он вызывает `CfHydratePlaceholder`
на весь диапазон и сессии `osStore.Hydrate` в движке не открывает; платформа
режет диапазон на куски по 8 МиБ с парным запросом 4 КиБ на стыке (:11748,
:11771, :11774). У явных джоб такого файла нет сессии-владельца — до итерации 2
они заводили себе сессию-на-лету сами.

### Решение

| Решение | Почему |
|---|---|
| **D9. Явные джобы не участвуют в widening: не создают сессию-на-лету и не обслуживаются ею.** Класс задаёт флаг джобы, а не происхождение сессии. | Класс «явная джоба» совпадает с классом отвергнутых RESTART по наблюдению стенда (11 из 11 — все на джобах с флагом). Устраняет саму принадлежность явной джобы к widening, а не только выпуск RESTART. Неявные джобы не затронуты: их widening ни разу не наблюдался отвергнутым, и его назначение (дробь 4–36 КиБ self-fetch запиненного файла) остаётся. |
| **D9a. `sessionOnTheFly` возвращает nil для явной джобы — до любого I/O.** Guard внутри метода, первой строкой. | Ни pin-проверки (STANDARD-запрос + Lstat), ни регистрации сессии, ни pin-наблюдателя. Инвариант держит любой вызов, а не только текущий (как D1). |
| **D9b. `lookupFor(fileKey, offset, explicit)`: явная джоба пропускает сессии-на-лету.** | Явная джоба обслуживается сессией `osStore.Hydrate`, если она есть; иначе остаётся без сессии и идёт общим путём. `lookup(fileKey, offset)` сохранён как обёртка `lookupFor(…, false)` — прежнее поведение для неявных джоб; вызовы `lookup` в тестах (fetch_onthefly_test.go, hydrate_explicit_test.go) не правятся. |
| **D9c. `fetchSessionStateOf(…, explicit)` — то же правило.** | `session=` в FETCH_JOB относится к сессии, которая реально обслуживает джобу: для CLI-гидрации запиненного файла — `session=off explicit=1` (сейчас `off` на `phase=started`, затем `on`). |
| **D10. Отдельный коммит 2.** | Правка атомарна и откатывается независимо от коммита 1 (Rollback). |

Сравнение с альтернативами:

| Контур | Вердикт | Почему |
|---|---|---|
| **P — предложение оркестратора: (a) `sessionOnTheFly` → nil для явной джобы; (b) явная джоба не матчится с сессиями-на-лету в lookup** | Принят (D9a + D9b) | Закрывает все три пути одной классификацией — по роду джобы; снимает побочные эффекты (STANDARD-запрос на пути ответа, pin-наблюдатели, заниженный `jobs=`, ложный `session=on`) |
| **Q — точечный guard `!explicit` только вокруг widening (в `serveFetchJob`, перед `sess.widening`)** | Отвергнут | Дифф меньше (одно условие), но закрывает лишь симптом. (1) Сессия-на-лету по-прежнему создаётся явной джобой (П1): синхронный STANDARD-запрос и Lstat на пути ответа, наблюдатель на каждую джобу (9 из 9 на стенде), сессия живёт, пока файл запинен, — уже после гидратации файла. (2) `session=on` утверждает сессию, в которой widening запрещён; `jobs=` HYDRATE_SUMMARY смешанного случая остаётся заниженным (П3). (3) `observe` явной джобы по-прежнему меняет guard'ы сессии-на-лету. (4) D2 для явных джоб становится недостижимым кодом. (5) Держится дисциплиной вызова — тот же недостаток, что у guard'а в точке вызова, отвергнутого в итерации 1 (D1) |
| Класс по длине джобы (widening только для Length < W/2) | Отвергнут | Отвергнутый на стенде класс определён флагом, а не длиной: отказ получали и поддиапазоны 11182080, и кусок 8388608; длина не отделяет куски платформы (8 МиБ) от поддиапазонов веера (8–42 МиБ) |
| Снять widening сессий-на-лету целиком (принятого RESTART стенд не видел) | Отвергнут для этого change | Меняет SoT-сценарии «Первый self-fetch запиненного файла» и «Guard'ы widening'а действуют» без свидетельства о вреде; вопрос вынесен в O5 после гейта G-R8 |
| Не создавать сессию-на-лету только для CLI-гидрации (по инициатору или процессу) | Отвергнут | Инициатор у всех колбэков один (движок); признак CLI-гидрации — тот же флаг ExplicitHydration |

### Последствия D9 (ответы на вопросы задачи)

| Вопрос | Последствие |
|---|---|
| **D2** (гашение widening перекрытых сессий-на-лету при `add`) | Остаётся самостоятельным правилом — для НЕявных мелких джоб файла во время явной гидратации (чужое чтение запиненного файла, платформенная pin-гидрация). После D9 явные джобы до сессий-на-лету не доходят, но неявная мелкая джоба по-прежнему находит сессию-на-лету первой и без D2 выпустила бы RESTART (приём неизвестен — O5). Не страховка (страховка — D3) и не удаляется; комментарий `add` и тест `TestFetchExplicitSessionDisablesOnTheFlyWidening` переадресуются на неявную джобу. |
| **`jobs=` в HYDRATE_SUMMARY смешанного случая** | Становится точным: явные джобы числятся на сессии `osStore.Hydrate`, которая их обслужила (П3). Для CLI-гидрации HYDRATE_SUMMARY не пишется — потока `osStore.Hydrate` нет (как и раньше). |
| **`avScanCandidateOf(job, sess != nil)` (`inSession`)** | `inSession` = «джоба обслужена сессией `osStore.Hydrate`» — становится буквальным. Классификация не меняется: для явной джобы основание монолита закрыто флагом explicit (`avScanClassify`, avstall.go:153-155; ранний выход `avScanProbeSize`, :327-331), основание A от `inSession` не зависит (:149-151), ветка default смотрит только `av.explicit` (:410). |
| **Полосы** (`classifyFetch`, fetch_lanes.go:165-182; `noteFetchOutcome`) | Без изменений: полоса задаётся флагом explicit колбэка и длиной (fetch.go:277-278) до обслуживания; исход учитывается один раз по финальному ответу — явная джоба без сессии идёт общим путём и отвечает данными. |
| **Pin-наблюдатель** (`watchOnTheFlyPin`, fetch.go:851-853) | Для явных джоб не запускается: `sess` — либо nil, либо сессия `osStore.Hydrate` (`isOnTheFly` = false). На стенде G-R6 было девять наблюдателей на девять джоб. |
| **Агрегатор** (fetch.go:1077-1078) **и задача «весь файл»** (fetch.go:828-831) | Явная джоба без сессии `osStore.Hydrate` идёт общим путём без сессии — как сегодня любая джоба без сессии (в т. ч. CLI-гидрация незапиненного файла). Агрегатор включается флагом serve `--fetch-aggregate` (дефолт OFF — provider.go:636-642) и берёт только Length < окна 4 МиБ (fetch_aggregator.go:52): куски 8 МиБ идут монолитом в любом случае, окно касалось бы лишь парных запросов 4 КиБ. Задача «весь файл» не ставится — `wholeFileRequirement` исключает explicit (fetch_wholefile.go:88-92). |
| **D3** (страховка) | Остаётся для неявных джоб сессий-на-лету; подтверждена стеном (F12). |
| **`FETCH_JOB … session=`** | Для CLI-гидрации запиненного файла — `session=off explicit=1` на всех записях джобы. Для смешанного случая — `on` относится к сессии `osStore.Hydrate`. Читателей значения `session=` в `pkg/` и `cmd/` нет, кроме тестов (grep). |

### Component Map (итерация 2)

| Файл | Тип / функция | Статус | Роль |
|---|---|---|---|
| pkg/cfprovider/hydration.go | `hydrationRegistry.lookupFor(fileKey, offset int64, explicit bool)` | `[НОВЫЙ]` | Поиск сессии с учётом рода джобы (D9b) |
| pkg/cfprovider/hydration.go | `hydrationRegistry.lookup(fileKey, offset)` (:310-322) | изменён (обёртка) | `lookupFor(fileKey, offset, false)` — прежнее поведение |
| pkg/cfprovider/hydration.go | `fetchSessionStateOf` (:357-368) | изменён (сигнатура) | `session=` в FETCH_JOB по тому же правилу (D9c); единственный вызов — fetch_diagnostics.go:220 |
| pkg/cfprovider/hydration.go | комментарий `add` (:241-245) | изменён (только комментарий) | Правило — для неявных джоб |
| pkg/cfprovider/fetch.go | `serveFetchJob` (:582) | изменён | `explicit := fetchExplicitOf(job)`; `lookupFor` |
| pkg/cfprovider/fetch.go | `sessionOnTheFly` (:917-920) и комментарий (:903-916) | изменён | Guard: явная джоба → nil до любого I/O (D9a) |
| pkg/cfprovider/fetch.go | комментарий блока сессии (:571-581) | изменён (только комментарий) | Род джобы на пути сессии |
| pkg/cfprovider/fetch_diagnostics.go | `fetchExplicitOf(job *cfapi.FetchDataJob) bool` | `[НОВЫЙ]` | Чистый предикат явной джобы (рядом с `fetchInitiatorOf`, :92-105) |
| pkg/cfprovider/fetch_diagnostics.go | `logFetchJob` (:220) | изменён | Аргумент `explicit` |
| pkg/cfprovider/fetch_run.go, fetch_lanes.go, avstall.go, fetch_wholefile*.go, fetch_aggregator.go, pkg/cfapi | — | без изменений | I6, I10, I12 |
| pkg/cfprovider/fetch_restart_rejected_test.go | 4 теста; правка одного | `[НОВЫЙ]` / изменён (тест) | Якоря новых сценариев |

### Эскизы кода (итерация 2 — минимальный дифф)

```go
// pkg/cfprovider/hydration.go

// lookup — сессия файла, покрывающая offset, для НЕявной джобы (nil — реестра
// нет, ключ 0 или сессии с покрытием нет): fetch обслуживается обычным путём.
func (r *hydrationRegistry) lookup(fileKey, offset int64) *hydrationSession {
	return r.lookupFor(fileKey, offset, false)
}

// lookupFor — сессия файла, покрывающая offset, с учётом рода джобы (change
// fix-cfapi-hydration-restart-rejected, итерация 2): явная джоба
// (CallbackFetchDataFlagExplicitHydration) обслуживается только сессией
// потока osStore.Hydrate — сессии-на-лету её не обслуживают (их widening
// платформа на явных джобах отвергает — 0x8007017c, стенд 19.12). Неявная
// джоба — первая покрывающая сессия списка, как прежде. Порядок блокировок
// mu реестра → mu сессии (isOnTheFly), как в add.
func (r *hydrationRegistry) lookupFor(fileKey, offset int64, explicit bool) *hydrationSession {
	if r == nil || fileKey == 0 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.sessions[fileKey] {
		if offset >= s.start && offset < s.end && !(explicit && s.isOnTheFly()) {
			return s
		}
	}
	return nil
}

// fetchSessionStateOf — значение session= в FETCH_JOB (дизайн C7): on —
// джоба внутри активной сессии, обслуживающей её (явная джоба — только
// сессия osStore.Hydrate); off — реестр опрошен, сессии нет; na —
// определять не по чему (реестра нет или у задания нет FileKey).
func fetchSessionStateOf(reg *hydrationRegistry, fileKey, offset int64, explicit bool) string {
	if reg == nil || fileKey == 0 {
		return "na"
	}
	if reg.lookupFor(fileKey, offset, explicit) != nil {
		return "on"
	}
	return "off"
}
```

```go
// pkg/cfprovider/fetch_diagnostics.go — рядом с fetchInitiatorOf

// fetchExplicitOf — чистый предикат явной гидратации задания: флаг
// CallbackFetchDataFlagExplicitHydration колбэка (change
// fix-cfapi-hydration-restart-rejected, итерация 2): такие джобы не создают
// сессию-на-лету и не обслуживаются ею (fetch.go, hydration.go).
func fetchExplicitOf(job *cfapi.FetchDataJob) bool {
	return job.Flags&cfapi.CallbackFetchDataFlagExplicitHydration != 0
}

// logFetchJob (:220) — аргумент session:
	…, fetchSessionStateOf(p.hydration, job.FileKey, job.RequiredOffset, fetchExplicitOf(job)), phase, …
```

```go
// pkg/cfprovider/fetch.go — serveFetchJob, вместо :582
	// Род джобы (итерация 2): явная гидратация в widening не участвует —
	// сессию-на-лету не создаёт и сессией-на-лету не обслуживается.
	explicit := fetchExplicitOf(job)
	sess := p.hydration.lookupFor(job.FileKey, job.RequiredOffset, explicit)
// :600-602 — без изменений: p.sessionOnTheFly(job) для явной джобы вернёт nil

// pkg/cfprovider/fetch.go — sessionOnTheFly, первая проверка (:918-920)
func (p *Provider) sessionOnTheFly(job *cfapi.FetchDataJob) *hydrationSession {
	if job.FileKey == 0 || job.RequiredOffset < 0 || fetchExplicitOf(job) {
		return nil // явная гидратация сессию-на-лету не создаёт — до любого I/O
	}
	… // остальное тело без изменений
```

Вычисление флага в `fetchJobText` (fetch_diagnostics.go:182-185), фидере
полос (fetch.go:277), детекторе (avstall.go:310) и `wholeFileRequirement`
(fetch_wholefile.go:91) не трогается.

### Invariants (итерация 2)

- **I9** — явная джоба ни при каком состоянии реестра не вызывает
  `store.RestartHydration`: ни через создание сессии-на-лету, ни через поиск
  сессии. Дополняет I2 для файлов без сессии `osStore.Hydrate`.
- **I10** — сессию-на-лету создают и обслуживают только неявные джобы; её
  счётчики и guard'ы меняют только неявные джобы (`served`, `observe`,
  `widening`, `wideningOff`, pin-наблюдатель) и открытие сессии
  `osStore.Hydrate` (D2).
- **I11** — `session=` в FETCH_JOB и `jobs=` в HYDRATE_SUMMARY относятся к
  сессии, реально обслужившей джобу.
- **I12** — неявные джобы: `lookupFor(…, false)` даёт прежний результат
  `lookup`; поведение сессий-на-лету, их widening и guard'ы без изменений
  (SoT-сценарии «Первый self-fetch запиненного файла» … «Гоночное двойное
  создание»).
- **I13** — для явной джобы вне сессии `osStore.Hydrate` на пути ответа нет
  синхронного запроса состояния (STANDARD-запрос, Lstat): guard D9a стоит до
  `onTheFlyPathOf` и `pinnedSizeOf`.

### Testing (итерация 2 — юниты, без cldapi.dll)

Новые тесты — в том же файле `pkg/cfprovider/fetch_restart_rejected_test.go`
(`// mutate_test_job_number: 65`); ino 6508–6511, fileKey 8508–8511. Хелперы:
`onTheFlyFile`, `captureOnTheFlyLog`, `waitFor`, `standardOfCallsSnapshot`,
`registrySessionCount`, `onTheFlyToken` (fetch_onthefly_test.go), `widenJob`
(fetch_widen_test.go), `explicitJob`. «Красный» — на дереве
`1fcac821` до задач группы 6, «зелёный» — после.

| Тест | Сценарий спеки | Проверки | До → после |
|---|---|---|---|
| `TestFetchExplicitJobDoesNotCreateOnTheFlySession` | «Явная джоба вне сессии явной гидратации», «Явная джоба не создаёт сессию-на-лету» | Форма G-R6: `p.ownConnKey = cfapi.ConnectionKey{Internal: 1}` (все колбэки — self), файл 64 МиБ запинен (`onTheFlyFile(…, cfapi.PinStatePinned)`), реестр пуст. Прямая проверка: `p.sessionOnTheFly(explicitJob(6508, fileKey, 0, 8388608))` = nil, `registrySessionCount` = 0, `standardOfCallsSnapshot` = 0. Затем `handleFetchData` той же джобы (`Path` = локальный путь): `restartCalls` пуст; ровно один `TRANSFER_DATA` SUCCESS `[0, 8388608)` с данными backend; `handleFetchData` = nil; терминал `FETCH_JOB … session=off explicit=1 phase=completed … status=0x0 respLen=8388608 hresult=0x0`; записей `on-the-fly hydration session`, `FETCH_RESTART`, `FETCH_RESTART_REJECTED`, `phase=restarted`, `on-the-fly pin-probe`, `FETCH_WHOLE_FILE` нет; `standardOfCallsSnapshot` = 0; `hydrateDone=1`, `hydrateFailed=0`, `bufs.Busy()==0` | красный (`sessionOnTheFly` создал сессию; RESTART = 1, ответов = 0) → зелёный |
| `TestFetchExplicitJobSkipsOnTheFlySession` | «Явная джоба при живой сессии-на-лету» | Файл запинен; `otf := p.hydration.addOnTheFly(fileKey, 0, 64<<20, hydrationBlock)`. Явная джоба `[0, 8388608)`: `restartCalls` пуст; один `TRANSFER_DATA` SUCCESS `[0, 8388608)` с данными; `otf.summaryState()` = `(0, 0, on)`; терминал `session=off explicit=1 phase=completed … hresult=0x0`; `hook.count(onTheFlyToken)` = 0; `standardOfCallsSnapshot` = 0. Затем НЕявная джоба 4096 на off 8388608: ровно один RESTART (flags NONE), терминал `session=on explicit=0 … phase=restarted`, `otf.summaryState()` = `(1, 1, on)`; `waitFor(onTheFlyToken == 1)`; `standardOfCallsSnapshot` = 1 | красный (явная джоба получила RESTART через сессию-на-лету) → зелёный |
| `TestFetchExplicitJobMixedCountsOnExplicitSession` | «Сессия явной гидратации движка» (третья часть) | `otf := addOnTheFly(fileKey, 0, 64<<20, W)`, затем `exp := p.hydration.add(fileKey, 0, 64<<20, W)` — сессия-на-лету в списке первая. Явная джоба `[0, 8388608)`: `restartCalls` пуст; один `TRANSFER_DATA` SUCCESS `[0, 8388608)`; `exp.summaryState()` = `(1, 0, na)`, `otf.summaryState()` = `(0, 0, off)`; терминал `session=on explicit=1 phase=completed … hresult=0x0`; `hook.count(onTheFlyToken)` = 0. Затем неявная джоба 4096 на off 8388608: обслужена сессией-на-лету данными (widening погашен D2), `otf.summaryState()` = `(1, 0, off)`, `restartCalls` по-прежнему пуст; `waitFor(onTheFlyToken == 1)` | красный (`jobs` сессии `osStore.Hydrate` = 0 — джоба числилась на сессии-на-лету) → зелёный |
| `TestFetchSessionStateOfExplicitJob` | `session=` (D9c) | Чистый реестр: только сессия-на-лету — `fetchSessionStateOf(reg, key, 0, false)` = `on`, `(…, true)` = `off`; обе сессии — `on` / `on`; только сессия `add` — `on` / `on`; `lookupFor(key, 0, true)` возвращает сессию `add`, `lookupFor(key, 0, false)` и `lookup(key, 0)` — сессию-на-лету; nil-реестр и ключ 0 — `na` / nil | только после правки (новая сигнатура) |
| `TestFetchExplicitSessionDisablesOnTheFlyWidening` (правка, задача 6.8) | «Сессия явной гидратации движка» (вторая часть — D2) | Джоба на пути сессии-на-лету — НЕявная (`widenJob(6502, fileKey, 0, 11182080)`): 0 RESTART, две порции `[0, P)` и `[P, 11182080)` с данными; один pin-наблюдатель. Проверки гашения (`widening(0, 4096)` → false, `summaryState` → `off`, одна Debug-запись) без изменений | на дереве с D9 и старым телом — красный (`условие не выполнено за 3 c`: явная джоба наблюдателя не запускает); после правки — зелёный |

Регрессия без правок ожиданий: `fetch_onthefly_test.go` (все),
`fetch_widen_test.go`, `fetch_run_test.go`, `fetch_broken_test.go`,
`fetch_wholefile_test.go`, `hydrate_explicit_test.go`, `fetchagg_test.go`,
`fetch_diagnostics_test.go` — неявные джобы идут через `lookupFor(…, false)` с
прежним результатом.

### Stand Gates (итерация 2, Windows 26300)

Условия и общие критерии — раздел Stand Gates. Все гейты — на сборке коммита 2.

| Гейт | Условие | Критерий |
|---|---|---|
| G-R7 | Повтор pinmix: запиненный дегидрированный файл 64 МиБ → `clouddrive hydrate` (скрипт стенда) | CLI `state=ok`, время ≤ T_max(64 МиБ) = 40 с (19.12 — ~9,3 с). По файлу нет записей `on-the-fly hydration session`, `on-the-fly pin-probe`, `FETCH_RESTART`, `FETCH_RESTART_REJECTED`, `fetch-phase=restart`, `phase=restarted`, `widening disabled`; каждая явная джоба — `FETCH_JOB … session=off explicit=1 … phase=completed … hresult=0x0` (19.12 — девять джоб); `CANCEL_FETCH_DATA … class=timeout` нет. `session=off` — ожидаемое значение: CLI-гидрация сессии `osStore.Hydrate` не открывает |
| G-R8 | pinotf: одиночный pin дегидрированного файла движковым CLI `clouddrive pin`, без `hydrate` | Обязательное: в протокол записаны `flags=` и `len=` платформенных джоб pin-гидрации и исход каждой. Джобы явные (`flags=0x2`) — критерий G-R7. Джобы неявные — `FETCH_RESTART` закрыт терминалом `phase=restarted … hresult=0x0` либо `FETCH_RESTART_REJECTED` + `phase=completed … hresult=0x0` (D3); файл гидрирован. Ни в одном случае — `CANCEL_FETCH_DATA … class=timeout`, `FETCH_AV_STALL`. Если платформенная гидратация по pin не возникает — «не воспроизводим на стенде» с причиной (как 19.12: pin через CLI приложения не дал джоб за 3 с). Результат — в Open Questions O5 |
| G-R9 | pinmix-live: на запиненном файле с живой сессией-на-лету (сразу после G-R8) — `clouddrive hydrate` | Явные джобы — `session=off explicit=1 … phase=completed … hresult=0x0` (сессию-на-лету не обслуживают); новых `FETCH_RESTART`, `FETCH_RESTART_REJECTED`, `widening disabled` от явных джоб нет; последующая неявная мелкая джоба файла расширяется, как в G-R8 |
| G-R10 | Дым: W2c (write-open 64 МиБ) и W7c (mmap 64 МиБ) | Без регрессии коммита 1: явные джобы `session=on explicit=1 phase=completed`, `HYDRATE_SUMMARY … ranges=6 restarts=0 widening=na result=ok`, `dur` ≈ 11-12 с |

Результаты (19.12; сборки линии `929ac8c1` и `e4c13966` — с итерацией 5
`fix-cfapi-av-scan-stall`; журналы `gates/int2c-int2e-*`, `gates/int2c-int2h-*`):

| Гейт | Сборка | Исход |
|---|---|---|
| G-R7 | 929ac8c1 / e4c13966 | PASS 12/12: CLI `state=ok` за 8,78 с / 11,37 с (≤ 40); 9 явных джоб `session=off explicit=1 phase=completed … hresult=0x0`; записей `on-the-fly hydration session`, `on-the-fly pin-probe`, `FETCH_RESTART`, `FETCH_RESTART_REJECTED`, `phase=restarted`, `widening disabled`, `CANCEL_FETCH_DATA … class=timeout` — 0 |
| G-R8 | e4c13966 | «Не воспроизводим на стенде»: pin через движковый CLI (exit=0) не запускает платформенную pin-гидрацию — за 306 с FETCH_DATA по файлу 118786 нет; `flags=`/`len=` её джоб неизвестны (O5) |
| G-R9 | e4c13966 | PASS 12/12: `state=ok` за 14,35 с; 9 явных джоб `session=off explicit=1 phase=completed`; `sessionsCreatedAfter=0`, `rejectedAfter=0`; неявных джоб по файлу не пришло — расширение неявной мелкой джобы не упражнено (закреплено юнит-тестами) |
| G-R10 | 929ac8c1 / e4c13966 | PASS: 929ac8c1 — W2c Flush 22,999 с, `dur=14030ms`; W7c map 24,081 с, `dur=13524ms`; e4c13966 — W2c Flush 29,160 с, `dur=19183ms`; W7c map 20,723 с, `dur=11789ms`; везде `ranges=6 jobs=6 restarts=0 widening=na result=ok` |

Ни одного `FETCH_RESTART` / `FETCH_RESTART_REJECTED` на явных джобах ни в одном
гейте — эскалации по задаче 6.15 нет.

### Risks (итерация 2)

| № | Риск | Митигация |
|---|---|---|
| R7 | Явная джоба без сессии `osStore.Hydrate` на запиненном файле идёт общим путём без сессии — без порционной доставки | Так уже обслуживается явная джоба незапиненного файла (вся CLI-гидрация вне движка): монолит кусками ≤ fetchBlock, один `TRANSFER_DATA` (19.12: 8 МиБ за ~1 с) |
| R8 | Изменение значения `session=` для CLI-гидрации запиненного файла (`on` → `off`) | Читателей `session=` в `pkg/` и `cmd/` нет, кроме тестов (grep); гейты других change'ов читают `phase=completed` и `result=`; значение стало буквальным |
| R9 | Если платформенная pin-гидрация оказывается явной (O5), у widening сессий-на-лету не остаётся известного потребителя | Не дефект: функция сохранена по спеке; вопрос — отдельному change после G-R8 |
| R10 | `isOnTheFly()` под `mu` реестра в `lookupFor` | Тот же порядок блокировок, что у `add` (mu реестра → mu сессии, hydration.go:245); обратного порядка в коде нет; флаг `onTheFly` ставится до публикации сессии и не меняется |

## Наблюдения стенда (вне change — только факты)

Стенд 2026-12-19, сборки `98a2cbce` (лог `serve-int2c.log.err`) и
`6ac4a1ff` (лог `serve-int2d.log.err`). Проектирования здесь нет; H1 —
кандидат на отдельный change детектора AV-stall.

- **H1 — ложное событие `FETCH_AV_STALL` после успешной гидратации 256 МиБ.**
  W5k (повторная правка): `HYDRATE_SUMMARY path=…\wf2-162308\f000.bin
  size=268435456 ranges=6 dur=54365ms jobs=6 restarts=0 widening=na result=ok`
  (int2d :9395, 16:30:30.985) и `FETCH_WHOLE_FILE fileID=112667 … result=ok
  waited=1251ms dur=54365ms` (:9397); через 30,4 с — Warn `FETCH_AV_STALL
  fileID=112667 … size=268435456 monolith_off=0 monolith_len=268435456
  elapsed=86s on_disk=262840320 events=1 files=1
  basis=whole-file-fetch-answered-no-landing` (:10896, 16:31:01.419). То же в
  int2c на контроле 256 МиБ: `on_disk=257245184 events=3` (:496626; сводка
  :495038). `OnDiskDataSize` через 30 с после успешного завершения всех шести
  `CfHydratePlaceholder` остаётся ниже размера файла: не хватает 5595136 байт
  (int2d) и 11190272 байта (int2c). Детектор честно видит «нет посадки» по
  своим замерам; причина расхождения (гидратация завершена успешно, на диске
  данных меньше) по логу не устанавливается.
- **H2 — критерий гейта W5 неприменим к фазе монолита.** W5k-1: читатель убит
  через 12 с внутри монолитного чтения cold-файла 256 МиБ. Отмена читателя:
  `CANCEL_FETCH_DATA … off=109051904 len=159383552 flags=0x0 class=canceled
  active=1 match=stale` (int2d :8843, 16:24:01); джоба завершилась
  `FETCH_JOB fileID=112667 … off=0 len=268435456 … session=off explicit=0 …
  phase=failed bytes=117440512 pieces=14 elapsed=12589ms status=0xc00000e5
  respLen=159383552 hresult=0x8007018e` (:8853) — ответ на отменённый запрос
  отвергнут фильтром; записи `FETCH_WHOLE_FILE` за этот эпизод нет: задача
  «весь файл» ставится только после успешного ответа (fetch.go:828-831).
  Ожидание гейта (`FETCH_WHOLE_FILE result=err`, событие подавлено) к этой фазе
  неприменимо.
- **H3 — сетевые пороги.** По отчёту стенда FAIL дали только W9-256, W8s1 и W3
  (пороги пропускной способности сети); к widening и гидратации отношения не
  имеют.
- **H4 — сессии-на-лету на стенде.** За две сессии (int2c, int2d) сессию-на-лету
  создала единственный раз явная джоба (int2d :11751); платформенная
  pin-гидрация не воспроизведена (F11); принятого RESTART стенд не видел ни для
  одного класса джоб.
- **H5 — резка явных джоб CLI-гидрации платформой.** `CfHydratePlaceholder` на
  весь диапазон даёт куски по 8 МиБ и парный запрос 4 КиБ на стыке:
  `off=0 len=8388608 optional=8388608+58720256` (:11748), затем пара
  `off=8392704 len=8384512` (:11771) и `off=8388608 len=4096` (:11774).
