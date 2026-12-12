# Design: cfapi-fetch-hydration-commitment

## Контекст

Цепочка дефекта (probeGP.log 16:17:46–53, движок ae1b4085):

1. Плейсхолдер in-sync, объявленный размер 4; бэкенд-версия 18 байт.
2. Внешний читатель → FETCH_DATA: readFetch (fetch.go:252-340) читает бэкенд,
   обработчик (fetch.go:222-241) передаёт данные, размеры не сверяет.
3. Close-completion: размер 18, классификация «modified → upload» → задача.
4. Коалисер (2 с): за это окно платформа откатывает данные на диске к 4.
5. runIngest читает 4 байта → Create даёт EEXIST (fs.go:1091) → OpenWrite поверх
   записи 18 (ingest.go:2203-2217) → бэкенд стал 4.

Ограничение: изменить объявленный размер до передачи нельзя (CfSetFileSizes и
OptionalFileLength отсутствуют в SDK 10.0.26100.0). Доступен только
CfUpdatePlaceholder через UpdatePlaceholderByPath (cfapi.go:406-417); он выполняется
на закрытом файле, поэтому коммит вынесен на close-completion.

## Решение

| Механизм | Точка | Что делает |
|---|---|---|
| FETCH-проба и регистр | fetch.go, после readFetch, до первого AnswerFetchData (operations.go:57) | фиксирует, что гидрация началась на in-sync плейсхолдере с S_p != S_b |
| Коммит | обработчик close-completion (ingest.go:1063-1072), до классификации | Update плейсхолдера метаданными бэкенда; задача не создаётся |
| Гвард и ремонт | runIngest (ingest.go:2185), до чтения тела и до :2203-2217 | отказ, когда файл совпадает с записью регистра; ремонт плейсхолдера |

### Решения

- D1. Коммит на close-completion, не в обработчике FETCH: Update с Dehydrate нельзя
  выполнять при открытом хендле читателя; close-completion приходит после закрытия
  последнего хендла.
- D2. Регистр заводится только на in-sync плейсхолдере. Не in-sync плейсхолдер имеет
  размер правки пользователя; регистр на нём сделал бы коммит уничтожителем этой
  правки.
- D3. Флаги Update. In-sync ветка — Dehydrate|VerifyInSync (как в
  revalidatePlaceholder, events_apply.go:732-760): атомарная проверка, правку
  пользователя между FETCH и close не стирает (Q8). Dehydrate|MarkInSync (как в
  adoption, placeholders.go:927-936) — только по сигнатуре отката: состояние не
  in-sync и размер на диске равен S_p.
- D4. Гвард опирается на запись регистра, а не на вердикт compareVersion
  (freshness.go:72-92): откат может обновить mtime, тогда усечённый файл получит
  localNewer и пройдёт (Q2/Q6 — узкий по регистру).
- D5. Отказ гварда сопровождается ремонтом: без него усечённый плейсхолдер остаётся
  на диске, и правка поверх него уйдёт на выгрузку после TTL.
- D6. Pinned — коммит и ремонт пропускаются, отказ остаётся (Q9).
- D7. Горячий путь FETCH: одна проба StandardInfo на callback, без записи в регистр и
  без логов при равных размерах.
- D8. Регистр in-memory, TTL needsResizeTTL = time.Hour; после рестарта переводится
  следующим FETCH.

### Потоки

Плейсхолдер остался in-sync после гидрации:

1. FETCH: S_p=4, S_b=18, in-sync → запись в регистр, fetch-mismatch.
2. Close: in-sync → Update(Dehydrate|VerifyInSync) → fetch-commit-ok point=close
   mode=verify → «in sync → ignore», задачи нет.

Платформа сняла in-sync, откат после закрытия (хронология E12):

1. FETCH: как выше.
2. Close: не in-sync, на диске 18 != S_p → fetch-commit-skipped reason=no-signature →
   обычная классификация → задача; запись остаётся.
3. Коалисер: откат к 4.
4. runIngest: L=4 < B=18, запись совпала → отказ → закрыть хендл →
   Update(Dehydrate|MarkInSync) → fetch-commit-ok point=guard mode=force.

Откат до закрытия: Close: не in-sync, на диске 4 == S_p → Update(Dehydrate|MarkInSync)
на закрытии → fetch-commit-ok point=close mode=force, задачи нет.

### Регистр

```go
// needsResizeEntry — незакоммиченная FETCH-гидрация с расхождением размеров.
type needsResizeEntry struct {
	Declared   int64     // S_p: размер плейсхолдера по данным платформы на момент FETCH
	Backend    int64     // S_b: размер бэкенд-записи на момент FETCH
	RecordedAt time.Time
}

// needsResizeRegistry — in-memory регистр; пустой после рестарта провайдера.
type needsResizeRegistry struct {
	mu      sync.Mutex
	entries map[string]needsResizeEntry
	ttl     time.Duration
	now     func() time.Time
}

func newNeedsResizeRegistry(ttl time.Duration) *needsResizeRegistry {
	return &needsResizeRegistry{entries: map[string]needsResizeEntry{}, ttl: ttl, now: time.Now}
}

func (r *needsResizeRegistry) Record(key string, declared, backend int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries[key] = needsResizeEntry{Declared: declared, Backend: backend, RecordedAt: r.now()}
}

// Pending возвращает незакоммиченную запись; устаревшая запись удаляется.
func (r *needsResizeRegistry) Pending(key string) (needsResizeEntry, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.entries[key]
	if !ok {
		return needsResizeEntry{}, false
	}
	if r.now().Sub(e.RecordedAt) > r.ttl {
		delete(r.entries, key)
		return needsResizeEntry{}, false
	}
	return e, true
}

func (r *needsResizeRegistry) Commit(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.entries, key)
}
```

Ключ пути — та же нормализация, что у задач ingest. Разные формы пути в FETCH и в
задаче делают регистр пустым для гварда.

### FETCH-проба

```go
// fetch.go — обработчик FETCH_DATA (fetch.go:222-241), сразу после readFetch (:252-340),
// до первого AnswerFetchData (pkg/cfapi/operations.go:57).
if facts, err := placeholderFactsOf(path); err != nil {
	// лог: fetch-probe-failed path err
} else if facts.Declared != backendSize {
	if facts.InSync {
		needsResize.Record(key, facts.Declared, backendSize)
	}
	// лог: fetch-mismatch path declared backend insync
}
// далее передача данных как раньше
```

### Коммит на закрытии

```go
// commitHydrationAfterClose вызывается из обработчика close-completion (ingest.go:1063-1072)
// для путей из регистра. true — плейсхолдер приведён к версии бэкенда, закрытие
// классифицируется как «in sync -> ignore».
func commitHydrationAfterClose(path, key string, entry needsResizeEntry) bool {
	facts, err := placeholderFactsOf(path)
	if err != nil {
		// лог: fetch-commit-failed point=close reason=placeholder
		return false
	}
	be, err := backendEntryStat(path)
	if err != nil {
		// лог: fetch-commit-failed point=close reason=backend
		return false
	}
	local, err := os.Lstat(path)
	if err != nil {
		// лог: fetch-commit-failed point=close reason=lstat
		return false
	}
	// диагностический маркер: fetch-commit-close declared insync local=<size>/<mtime> backend=<size>/<mtime>

	if facts.Pinned {
		// лог: fetch-commit-skipped point=close reason=pinned
		return false
	}
	var flag <UpdateFlag>
	switch {
	case facts.InSync:
		flag = <VerifyInSync>
	case local.Size() == entry.Declared:
		flag = <MarkInSync>
	default:
		// лог: fetch-commit-skipped point=close reason=no-signature
		return false
	}
	markSelfEvent(path)
	if err := UpdatePlaceholderByPath(path, makeFsMetadata(be), <Dehydrate>, flag); err != nil {
		// лог: fetch-commit-failed point=close reason=update
		return false
	}
	needsResize.Commit(key)
	// лог: fetch-commit-ok point=close mode=verify|force
	return true
}
```

В обработчике close-completion ветка стоит до классификации «правка пользователя».
При true используется существующая ветка «in sync → ignore».

### Гвард

```go
type uploadGuardDecision int

const (
	uploadProceed uploadGuardDecision = iota
	uploadRefuseHydrationEcho
)

// uploadSizeGuard — чистая функция решения гварда.
func uploadSizeGuard(localSize, backendSize int64, pending needsResizeEntry, hasPending bool) uploadGuardDecision {
	if hasPending && localSize < backendSize && localSize == pending.Declared && backendSize == pending.Backend {
		return uploadRefuseHydrationEcho
	}
	return uploadProceed
}
```

```go
// ingest.go:2185 — после openLocalSharedRead и Stat, до чтения тела и до :2203-2217.
be, beErr := backendEntryStat(path)
if beErr == nil {
	pending, ok := needsResize.Pending(key)
	if uploadSizeGuard(localSize, be.Size, pending, ok) == uploadRefuseHydrationEcho {
		// закрыть локальный хендл
		// лог: upload-guard-refused reason=hydration-echo local backend
		facts, ferr := placeholderFactsOf(path)
		switch {
		case ferr != nil:
			// лог: fetch-commit-failed point=guard reason=placeholder
		case facts.Pinned:
			// лог: fetch-commit-skipped point=guard reason=pinned
		default:
			markSelfEvent(path)
			if err := UpdatePlaceholderByPath(path, makeFsMetadata(be), <Dehydrate>, <MarkInSync>); err != nil {
				// лог: fetch-commit-failed point=guard reason=update
			} else {
				needsResize.Commit(key)
				// лог: fetch-commit-ok point=guard mode=force
			}
		}
		// завершить задачу без повтора — по образцу отказа гейта (ingest.go:2072)
		return
	}
}
// выгрузка как раньше
```

### placeholderFactsOf

```go
// placeholderFacts — что коммиту нужно знать о плейсхолдере.
type placeholderFacts struct {
	Declared int64
	InSync   bool
	Pinned   bool
}

// placeholderFactsOf читает состояние через PlaceholderStandardInfoByPath (cfapi.go:423).
```

В юнит-тестах placeholderFactsOf, UpdatePlaceholderByPath и markSelfEvent достигаются
через точку подмены — ту же, где объявлен SetInSyncState (ingest.go:293, реализация
osStore — placeholders.go:419).

### Имена и сигнатуры для сверки исполнителем

| Что | Где |
|---|---|
| Сигнатура и тип флагов UpdatePlaceholderByPath | pkg/cfapi/cfapi.go:406-417 |
| Поля результата PlaceholderStandardInfoByPath: объявленный размер, in-sync, pin | pkg/cfapi/cfapi.go:423 |
| Константы флагов VerifyInSync, MarkInSync, Dehydrate | events_apply.go:732-760, placeholders.go:927-936 |
| makeFsMetadata, backendEntryStat (поле Size) | по телу revalidatePlaceholder (events_apply.go:732-760) |
| compareVersion и идентификаторы вердиктов | freshness.go:72-92 |
| markSelfEvent | events_apply.go:732-760 |
| Тело обработчика close-completion и ветка «in sync → ignore» | ingest.go:1040-1100 |
| Завершение задачи без повтора | отказ гейта, ingest.go:2072 |
| Точки подмены в тестах | fetch_test.go |
| Пакет провайдера | github.com/juicedata/juicefs/pkg/cfprovider (E0) |

### Тесты

fetch_test.go (`//go:build windows`, подменные fetchBackend/placeholderStore):

- размеры равны: регистр пуст, маркеров нет;
- расхождение, in-sync: запись (S_p, S_b), fetch-mismatch;
- расхождение, не in-sync: регистр пуст;
- ошибка пробы: регистр пуст, fetch-probe-failed, передача идёт;
- ключ регистра совпадает с ключом задачи ingest.

ingest_test.go (gateRealUploadOnce :3764-3799, logCapture provider_test.go:37-62,
notifyJournalTestProvider :1928):

- закрытие, in-sync: Update с Dehydrate|VerifyInSync, записи нет, fetch-commit-ok,
  задачи нет;
- закрытие, не in-sync, на диске S_p: Update с Dehydrate|MarkInSync, записи нет;
- закрытие, не in-sync, на диске другой размер: Update нет, fetch-commit-skipped,
  запись остаётся;
- закрытие, pinned: Update нет, запись остаётся;
- закрытие, ошибка бэкенда: fetch-commit-failed, запись остаётся;
- (L=4, B=18, запись (4,18), localNewer): записей в бэкенд-фейке нет,
  upload-guard-refused, ремонт вызван, задача без повтора;
- то же с backendNewer: тот же исход;
- (4, 18, без записи, localNewer): PUT как раньше;
- (18, 18), (20, 18), записи бэкенда нет, ошибка stat бэкенда: PUT как раньше;
- гвард, pinned: отказа есть, ремонта нет, запись остаётся;
- таблица решений uploadSizeGuard.

### Стенд

Снимок: `clouddrive status <PATH>` (cmd/clouddrive.go:605-673) — State/StandardInfo
(объявленный FileSize, in-sync); NTFS-размер и mtime; размер и хэш бэкенда
(`clouddrive ls`/`hash`).

**Подпись ловушки TS** (проверяется ДО шага читателя):
- `clouddrive status <PATH>`: FileSize (объявленный) = M, in-sync = true;
- размер бэкенд-записи N, причём N != M;
- рядом фиксируются FileAvailable, NTFS EOF, mtime и хэш бэкенда H0.

| № | Конструктор TS | Детерминизм | Условие |
|---|---|---|---|
| K3 | Естественная ловушка в копии реальных данных: аудит status + размер бэкенда по дереву | полный, состояние уже есть | на стенде копия, где гейт уже лечил дивергенции |
| K2 | Клиент A отдаёт F (M байт, дегидратирован, in-sync); второй клиент пишет N; читатель на A до walk | полный, если A узнаёт об удалённых правках периодическим walk | X3 |
| K1 | Истинный origin: swallow → рестарт → лечение гейтом | флэйк на этапе swallow, дальше детерминированно | только на движке без фикса origin; цикл до TS |

Порядок: K3, затем K2, затем K1 в цикле. Если ни один не дал TS — «не воспроизведено»,
и это протоколируется.

| Шаг | Действие |
|---|---|
| P0 | Проверка TS. Провал — конструктор не сработал или ревалидация успела; повторить |
| P1 | `cmd /c type <PATH>` |
| P2 | Сразу после: `status` (FileSize, FileAvailable, in-sync), NTFS EOF, mtime |
| P3 | Через >= 5 с: размер и хэш бэкенда, grep лога |

**Маркеры базовой линии (движок без фикса):**
- B1: FETCH прочитал N из нового бэкенд-чанка.
- B2: после читателя есть «modified → upload».
- B3: бэкенд — размер != N или хэш != H0. Транзиентная потеря тоже считается: окно
  фиксируется по логу.
- B4: FileSize в P0/P2 — различает R-1 (объявленный 16, устаревший VFS-чанк) и R-2
  (объявленный 4, ловушка).

**Маркеры фикса:**
- M1: fetch-mismatch declared=M backend=N insync=true.
- M2: либо fetch-commit-ok point=close, либо fetch-commit-skipped, затем
  upload-guard-refused reason=hydration-echo и fetch-commit-ok point=guard.
- M3: бэкенд N, хэш равен H0.
- M4: status — FileSize=N, in-sync; повторное чтение даёт N байт без fetch-mismatch.
- M5: fetch-commit-close записал insync и mtime.
- M6 (фикс origin): после лечения — finalize-declared-fixed и FileSize равен размеру
  бэкенда.

**Гейты:** G0' — TS наблюдается до читателя, именно FileSize из StandardInfo.
G1 — проба не блокирует FETCH.

**Приёмка:** юнит-контракт основной (прецедент №4), стенд — по возможности. Если
единственный конструктор — K1, TS строится на движке без фикса, затем движок с фиксом
стартует на том же корне.

### Альтернативы

- Size-first через CfSetFileSizes — API не существует.
- Безусловный MarkInSync по попаданию в регистр — стирает правку пользователя в окне
  FETCH..close.
- Коммит без Dehydrate (сохранить данные на диске) — требует метаданных с FileAvailable
  и проверки семантики платформы; кандидат в follow-up.
- Revalidate на каждом закрытии in-sync плейсхолдера с объявленным размером, не равным
  размеру на диске, — покрывает только случай, когда плейсхолдер остаётся in-sync;
  кандидат в L2.
```

В design.md в решении D2 исправьте опечатку: `registr` → `регистр`.

---

## tasks.md

```markdown
## 0. Стенд до apply — основная сессия

- [ ] 0.1 Снять базовую линию v3.0.16 / be72ebd5 на одноразовой копии по разделу
      «Стенд» design.md: снять S0–S4, зафиксировать B1–B3.
- [ ] 0.2 Проверить гейт G0 (S0/S1: объявленный 4 при бэкенде 18). При провале —
      стоп, эскалация архитектору.

## 1. Сверка имён

- [ ] 1.1 Сверить имена и сигнатуры по таблице design.md «Имена и сигнатуры для
      сверки». Расхождение с design.md — зафиксировать в design.md до кода.

## 2. Регистр

- [ ] 2.1 Добавить needsResizeEntry, needsResizeRegistry (Record, Pending, Commit),
      константу needsResizeTTL = time.Hour — код из design.md.
- [ ] 2.2 Юнит-тесты регистра: Record/Pending, Commit удаляет, TTL удаляет,
      перезапись обновляет.
- [ ] 2.3 Завести регистр на уровне провайдера с доступом из fetch.go и ingest.go.

## 3. FETCH-проба

- [ ] 3.1 Добавить placeholderFacts и placeholderFactsOf поверх
      PlaceholderStandardInfoByPath (pkg/cfapi/cfapi.go:423) и добавить операцию в
      интерфейс с SetInSyncState (ingest.go:293; реализация osStore по образцу
      placeholders.go:419).
- [ ] 3.2 В обработчике FETCH_DATA (fetch.go:222-241) после readFetch (:252-340) и до
      первого AnswerFetchData вызвать пробу, запись в регистр и маркеры по design.md.
      Состав и способ передачи данных не менять.
- [ ] 3.3 Тесты в fetch_test.go: пять сценариев из design.md, включая совпадение
      ключа пути с задачей ingest.
- [ ] 3.4 Комментарии: fetch.go:215-217 (ссылка на Commit указывает на
      commitHydrationAfterClose), fetch.go:342-349 (initiatorOf не различает
      процесс-читателя).

## 4. Коммит на закрытии

- [ ] 4.1 Добавить commitHydrationAfterClose по design.md.
- [ ] 4.2 В обработчике close-completion (ingest.go:1063-1072) до классификации
      вызывать коммит для путей из регистра; при успехе идти по ветке
      «in sync → ignore».
- [ ] 4.3 Комментарий ingest.go:1063-1072: описать исключение для собственной
      гидрации.
- [ ] 4.4 Тесты: пять сценариев закрытия из design.md.

## 5. Гвард

- [ ] 5.1 Добавить uploadSizeGuard и таблицу решений в тестах.
- [ ] 5.2 В runIngest (ingest.go:2185), до чтения тела и до :2203-2217, вызвать
      гвард; при отказе — маркер, ремонт, завершение задачи без повтора по образцу
      отказа гейта (ingest.go:2072).
- [ ] 5.3 Тесты: восемь сценариев гварда из design.md.
- [ ] 5.4 Подтвердить grep-ом, что :2185 лежит на каждом пути к перезаписи
      существующей записи (:2203-2217). Если есть обход — вызвать гвард и там,
      покрыть тестом.

## 6. Стенд после apply — основная сессия

- [ ] 6.1 Гейт G1, затем маркеры M1–M5 и сценарий с обрывом читателя.
- [ ] 6.2 Зафиксировать, какая ветка M2 сработала, и mtime из M5 в design.md.

## 7. DoD

- [ ] 7.1 `go build ./...`, `go vet ./...`, `go test ./...` — зелёные на Windows.
- [ ] 7.2 G0 пройден до apply; G1 и M1–M4 пройдены после apply.
- [ ] 7.3 В fetch.go нет новых вызовов CfExecute; в pkg/cfapi нет изменений.
- [ ] 7.4 Решения владельца по Q2, Q6, Q8–Q10 отражены в delta.
```

В задаче 0.1 исправьте: `базовая линия` → `базовую линию`.

---

## П. 10. Таблица рисков

| № | Риск | Смягчение | Проверка |
|---|---|---|---|
| R1 | Проба открывает гидратируемый файл внутри FETCH-callback: реэнтер или блокировка потока | только чтение метаданных, до передачи; горячий путь — один вызов | гейт G1 |
| R2 | Pinned: Dehydrate без разворота pin | коммит и ремонт пропускаются, отказ остаётся; локаль остаётся устаревшей до TTL | Q9 |
| R3 | Правка пользователя в окне FETCH..close | VerifyInSync в in-sync ветке; принудительный коммит только по сигнатуре отката | тест, Q8 |
| R4 | Правка размером ровно `S_p` в окне..TTL принята за откат | TTL ограничен; остаток принятый | Q10 |
| R5 | Update при открытом хендле | коммит только на close-completion; в гварде — после закрытия своего хендла; ошибка → маркер, отказ остаётся | тест, стенд |
| R6 | Коммит дегидратирует только что прочитанный файл | касается только гидратаций с расхождением; вариант без Dehydrate — follow-up | M4 |
| R7 | Журнал считает собственный Update правкой пользователя | markSelfEvent перед Update, как в revalidatePlaceholder | notifyJournalTestProvider, M2 |
| R8 | Ключ пути в FETCH и в задаче различается → регистр пуст для гварда | единая нормализация | тест ключа; цепочка M1→M2 |
| R9 | Ложный отказ легитимного усечения безрегистровой частью | эта часть не включена | Q2 |
| R10 | Рестарт теряет регистр | перевзвод следующим FETCH | Q2 |
| R11 | Откат между Stat и чтением тела (мс-окно) | повторное эхо в пределах TTL ловится гвардом | остаток |
| R12 | Базовая линия не воспроизводится или порядок close/откат другой | гейт G0; дизайн покрывает оба порядка | стенд |
| R13 | Происхождение состояния не устранено: офлайн-правка заменяется контентом бэкенда | вне scope | Q7 |
| R14 | Обход точки :2185 при перезаписи существующей записи | задача 5.4 | grep |

## Вопросы владельцу — РАЗРЕШЕНЫ

Q2/Q6 — узкий гвард по регистру, равные размеры не блокируются; Q8 — VerifyInSync в
in-sync ветке; Q9 — pinned пропуск; Q4 — TOCTOU отдельным change; Q10 — остаток R4
принят (все по рекомендациям, 12.12). Q7 — L2 «Стартовая сверка нетрекнутых
офлайн-правок» — отдельный change (кандидат, в Non-goals): единственная защита самой
офлайн-правки (платформа её не отмечает; при гидрации заменяет контентом бэкенда;
adoption может дегидратировать по freshEqual); скоуп эскиза у архитектора: на старте
populate и в walk сравнивать размер/mtime на диске с объявленным размером платформы и
записью провайдера; при расхождении на in-sync плейсхолдере — считать нетрекнутой
локальной правкой: снимать in-sync, заводить выгрузку или разрешение конфликта;
запретить дегидратирующие Update до исхода. В тот же change — приведение объявленного
размера после выгрузки гейта (E12: лечение оставляет плейсхолдер с объявленным 4).

## Сверка имён и сигнатур (исполнение, 12.12, HEAD 0f317f8f)

Результат сверки по таблице «Имена и сигнатуры для сверки»; расхождения зафиксированы
до кода, эскизы применены с точными именами репозитория.

| Что | design.md | Репозиторий (проверено) | Решение |
|---|---|---|---|
| UpdatePlaceholderByPath | cfapi.go:406-417 | `UpdatePlaceholderByPath(path string, fsMetadata *CFFileMetadata, updateFlags uint32) error` — совпадает | флаги — голые `uint32` (`cfapi.UpdateFlag*`: VerifyInSync 0x1, MarkInSync 0x2, Dehydrate 0x4) |
| Поля PlaceholderStandardInfoByPath | «объявленный размер, in-sync, pin» | `CF_PLACEHOLDER_STANDARD_INFO` (structs.go:540-551) ОБЪЯВЛЕННОГО РАЗМЕРА НЕ НЕСЁТ (OnDiskDataSize/ValidatedDataSize/…/PinState/InSyncState) | **расхождение**: `Declared` читается `os.Lstat` — логический размер из метаданных фильтра (прецедент `StatOf`, placeholders.go:511 «у плейсхолдера — из метаданных фильтра»; TS-подпись «FileSize из status» — тот же os.Stat); InSync/Pinned — из STANDARD-ответа |
| Константы флагов | events_apply.go:732-760, placeholders.go:927-936 | те же константы; в эскизах `<UpdateFlag>`-плейсхолдеры заменены `cfapi.UpdateFlagVerifyInSync`/`MarkInSync`/`Dehydrate` | без расхождения |
| makeFsMetadata, backendEntryStat | по телу revalidatePlaceholder | `makeFsMetadata(e BackendEntry) CFFileMetadata` (placeholders.go:553); `backendEntryStat(ctx, fsPath) (BackendEntry, error)` — поле `Size`; **требует ctx** | эскиз дополнен ctx-параметром; BackendEntry.IsDir-запись гвардом не считается |
| compareVersion и вердикты | freshness.go:72-92 | `freshEqual/freshLocalNewer/freshBackendNewer/freshAmbiguous` | гвард их не использует (D4) — только сверка наличия |
| markSelfEvent | events_apply.go:732-760 | `markSelfEvent(key string)` — key = lower fsPath | вызов — `task.key`/`strings.ToLower(fsPath)` |
| Тело close-completion | ingest.go:1040-1100 | `classifyNotifyClose` фактически :1071-1138; ветка «in sync → ignore» :1128-1131; гейт-отказ («завершение без повтора», ingest.go:2072) — голый `return nil` (:2072-2090) | коммит-ветка вставлена после os.Stat-каталога, до `boundedSyncState` |
| Точки подмены | fetch_test.go | probe/коммит/ремонт идут через `p.istore` (ingestStore — fakeIngestStore) и `p.store.Update` (fakeStore.updateCalls — как adoption placeholders.go:935); прямой вызов cfapi.UpdatePlaceholderByPath в тестах недостижим | без расхождения |
| Пакет | github.com/juicedata/juicefs/pkg/cfprovider (E0) | совпадает | — |

Отступления от эскизов (без изменения поведения спек):

1. **Declared из os.Lstat** (см. строку 2) — StandardInfo размера не имеет; альтернатива
   OnDiskDataSize отвергнута: у дегидратированного плейсхолдера она 0, а сигнатура
   отката (S_p) с ней не выражается.
   **НЕОПРЕДЕЛЁННОСТЬ (ревью P2, арбитр — живой маркер M1):** значение `os.Lstat`
   в момент FETCH-колбэка при транзиентной гидрации (до TransferData) из кода не
   выводится и юнит-тестами не покрывается (фейк управляет фактами). Если фильтр
   возвращает уже гидратированный размер (18), проба записывает (18, 18) → горячий
   путь, mismatch не регистрируется — механизм молча мёртв для кейса probe 1
   (backend 18, метаданные 4), причём обе ноги: сигнатура отката коммита
   (`localFi.Size() == entry.Declared`) и гвард (`localSize == pending.Declared`).
   Если 4 — покрытие полное и цепочка согласована. Арбитр: маркер M1
   (`fetch-mismatch declared=M` при G0-prime-TS) на живом прогоне; при 18 — пересмотр
   механизма (кандидат: проба через OnDiskDataSize/ValidatedDataSize или трассировка
   transferKey).
2. **commitHydrationAfterClose(ctx, fsPath, key, entry)** — принимает fsPath (стиль
   индекса, как ingestTask.fsPath) и ctx (для backendEntryStat); локальный путь выводит
   `localJoin(p.root, fsPath)` — эскизовый `os.Lstat(path)` выполняется по локальному
   пути, `backendEntryStat` по fsPath.
3. **Update через `p.store.Update`** (точка подмены — та же, где SetInSyncState;
   osStore.Update биндит cfapi.UpdatePlaceholderByPath) — эскизовый прямой вызов в
   тесты не доносится (инвариант «Движок проверяется без CfAPI»).
4. **Гвард: `Pending` до `backendEntryStat`** — эскиз звал List на КАЖДУЮ выгрузку;
   узкий гвард (Q2/Q6) без записи в регистре не нуждается в размере бэкенда:
   `hasPending=false` в чистой функции не возникает в проде (таблица решений тестирует
   её напрямую), исходы спеки идентичны, листинг каталога на горячем пути выгрузки
   не добавляется.
5. **Проба пропускается при пустом `job.Path`** (фильтр не прислал NormalizedPath —
   поле опционально) и при `p.backend == nil` (без листера сравнение невозможно;
   FETCH-пул без data path в проде не существует — тесты остаются без вызовов DLL).
6. **backendEntryStat-ошибка пробы — тот же маркер fetch-probe-failed** (эскиз оговаривал
   только отказ facts): обе части пробы — чтение состояния, отказ любой — проба не
   состоялась, регистр пуст, передача идёт.
7. **finalizeDeclaredSize(task, uploadedEntry(...))** — без ctx: вызовы
   (`istore.PlaceholderFacts`, `os.Lstat`, `store.Update`) бюджетов не имеют, строго
   добавочный шаг после успешного SetInSync (как и сам SetInSync под бюджетом — ошибка
   шага только в лог).
8. Гвард/ремонт: явное закрытие локального хендла (`srcOf.Close()`, srcClosed=true) до
   Update — R5; эскиз оговаривал «закрыть локальный хендл» без механизма (ownedFile).

Примечание: хвостовые строки-инструкции design.md («исправьте опечатку registr»,
tasks 0.1 «базовая линия») уже выполнены в ревизии 0f317f8f — опечаток в D2 и tasks 0.1
нет.

Дополнение 4a.2 (прочие SetInSyncState-вызовы после выгрузки): grep по
`setInSyncBounded`/`SetInSync` даёт два места — finalizeIngest placeholder-ветка
(ingest.go, пост-выгрузочная финализация — правило применено: finalizeDeclaredSize
после успешного SetInSync) и applyFileRenamed re-assert in-sync после переноса
(events_apply.go:1122). Rename не выгружает содержимое — выгруженной версии и
uploadedEntry нет, declared соответствует записи; правило «приведения после выгрузки»
к нему не применяется (обоснование отказа).

Дополнение 5.4 (grep путей перезаписи): `ibackend.Create/OpenWrite` — единственное
место runIngest; вызовы runIngest — воркер пула (ingest.go) и replayer журнала
(journal.go:690) — оба проходят через тело runIngest, гвард в точке :2185 покрывает
каждый путь к перезаписи существующей записи; обходов нет.
