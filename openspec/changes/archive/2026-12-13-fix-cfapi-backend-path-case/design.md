# Design: fix-cfapi-backend-path-case

## Architectural Context

CfAPI-провайдер ведёт индекс плейсхолдеров (`index.go`: byIno map[uint64]string
verbatim-as-written + byPath map[string]uint64 lower-ключ — Windows-семантика
lookup'ов). Backend (`fs.FileSystem` настоящего движка JuiceFS, cmd/clouddrive.go:1002)
— регистрозависимый. Листинг backend (`BackendFS.List`, ReaddirPlus) и walk/createEntry
несут verbatim-регистр; регистр теряется в единственной точке — `fsPathOf`
(provider.go:737-792), через которую проходят все входы фильтра/watcher'а.
Git-археология: fsPathOf родилась verbatim (0af291fc) и была понижена 1493ed39
(27.11; мотивировка — проба U2: NormalizedPath без буквы диска + «регистр фильтр
не гарантирует»). Пониженные пути уходят в backend (Create/Mkdir/Rename/Delete/Stat,
probe-List) и перезаписывают byIno (upload-финализация ingest.go:3241
`prev != task.fsPath` — case-sensitive усилитель; buildPopulatedDir:649-654
`prev != rel` с mixed-rel). Идемпотентный ENOENT (journal.go:756-758,
ingest.go:2155) маскирует промахи как успех. Полевые state-dir'ы несут уже
испорченные byIno (M1: placeholders.journal 4919 записей) — ленивое самолечение
не покрывает окно до обхода (upload/reconcile/readFetch читают byIno напрямую).

## Component Map

- `fsPathOf` (provider.go:737-792): сравнения — по `low` (case-insensitive),
  срез `rel` — из `cleaned` с длиной совпавшего префикса; ветка относительного
  входа :746-755 уже verbatim — не трогается; семантика промаха/«..»-побега
  сохраняется.
- `backendPathOf(claimed)`: `idx.LookupPath(claimed)` (lower-ключ) → `idx.Path(ino)`
  (byIno verbatim); иначе `claimed`. Только для роли «существующая запись».
- Потребители: classifyNotifyClose (upload: ключ — явный lower, путь backend —
  backendPathOf), notifyDeletePath/handleCloseCompletionDeleted (backendPathOf),
  notifyRenamePaths (old — backendPathOf; new — без канонизации),
  notifyDirCreate (без канонизации — новое имя), fetch probe (backendPathOf),
  handleFetchPlaceholders (dir = backendPathOf(fsPathOf(job.Path)); ветка
  FileIdentity/ResolveIno регистр сохраняет).
- Удаления: общий помощник исходов `deleted|absent|ambiguous`; маркер
  `backend=absent`/`backend=deleted-case`/`backend=ambiguous` в строке исхода
  (значение `outcome=propagated` не меняется — grep-стабильность потребителей
  лога); WARN с inode и путём; H1-листинг родителя при ENOENT известной записи;
  исключение — штатные каталоговые ENOENT (без WARN, иначе шум).
- Журнал: JournalOp.Ino уже есть (journal.go:79-95); executeDeleteOp/replay —
  путь по Ino из индекса в момент исполнения.
- One-shot приведение: слот в старте — после `NewIndex` (cmd/clouddrive.go:741),
  до journal replay (:812) и StartWalk/events (:814/:819); обход List сверху вниз
  от корня, спуск только в известные индексу каталоги, переписывание только
  существующих записей; маркер-файл в state-dir; при ошибке/недоступном backend —
  ERROR и повтор при следующем старте; byPath не трогается.
- Тест-двойник: `fakeIngestBackend` (ingest_test.go:86-108) уже exact-match —
  строгая модель регистра; негатив-тесты регистра (T0-T12) на нём же.

## Execution Flow

Регистр пути backend по операциям (после фикса):

| Операция | Путь backend |
|---|---|
| Upload нового файла | fsPathOf (регистр NTFS), ключ — lower |
| Upload известного | backendPathOf → byIno |
| Mkdir | fsPathOf (новое имя, без канонизации) |
| Rename (old) | backendPathOf |
| Rename (new), включая case-only | fsPathOf без канонизации |
| Delete (notify/close-deleted/journal/reconcile/localScan) | backendPathOf → byIno |
| Fetch open (readFetch) | idx.Path(ino) as-is (byIno уже verbatim) |
| Fetch probe | backendPathOf |
| FETCH_PLACEHOLDERS dir | backendPathOf(fsPathOf(job.Path)) |
| Journal replay | путь по Ino из индекса; new-rename — как записано |

Удаление: канонизация → identity-гарт (journal.go:742-750, Stat по тому же
канонизированному пути) → Delete → ENOENT: `backend=absent` + WARN (кроме
штатных каталоговых ENOENT); H1 — один регистровый кандидат с совпавшей
идентичностью → `backend=deleted-case`; >1 или чужая → `backend=ambiguous`,
ничего не удалять. one-shot при старте: маркер отсутствует → приведение →
маркер; сбой → ERROR, без маркера.

## Invariants

- Классификация close (classifyNotifyClose) не ходит на backend (R2);
  backendPathOf — lookup в локальном индексе.
- Ровно один STANDARD/Fetch-запрос на сигнал; новые операции I/O — только
  листинг родителя при ENOENT известной записи (аномальный путь) и one-shot
  при старте (один листинг на известный каталог, однократно).
- Локальные ключи (задания, супрессии, stuck, журнал-дедуп, byPath) остаются
  lower; локальные NTFS-операции case-insensitive.
- Существующие 445 тестов зелёные; lower-контракты ключей не изменяются
  (TestFSPathOf переписывается — он фиксировал lower-ЗНАЧЕНИЕ, дефект).
- F-07 (коалисер по имени), hub WatchEvent, NTFS-семантика, generated, go.mod —
  вне скоупа.

## Decisions & Rationale

- D1. Три слоя (fsPathOf-verbatim + канонизация по ролям + one-shot) вместо
  «убрать ToLower»: регистр входа не гарантирован фильтром и локальное имя может
  расходиться с backend (adoption, journal-rename) — рассеянные EqualFold не
  закрывают readFetch/reconcile, читающие byIno напрямую; one-shot закрывает окно
  до первого обхода (upload/reconcile/fetch по stale byIno).
- D2. Канонизация запрещена в роли нового имени: case-only rename иначе съедается
  (LookupPath(new) == запись old по lower-ключу → Rename(old, old)).
- D3. FETCH_PLACEHOLDERS: dir канонизирован, сравнение `prev != rel` остаётся
  точечным (EqualFold заморозил бы первый, возможно неверный, регистр и
  заблокировал лечение); при ошибке листинга записи не переписываются.
- D4. ENOENT-наблюдаемость вместо ужесточения: идемпотентность нужна (replay,
  гонка с хабом); маркер+WARN дают детектор будущих фантомов; H1 чинит
  регистровый сдвиг на месте (один кандидат + identity).
- D5. one-shot в коде (а не операционный пере-синк): полевые клиенты самолечатся
  одним листингом на известный каталог; альтернатива теряет локальные данные
  гидратированного медиа. Слот до replay/reconcile/наблюдателей — иначе окно
  фантомов возвращается на старте.
- D6. Строгий двойник (fakeIngestBackend уже exact-match) + T0 фиксируют
  регистрочувствительность; впервые даёт негативное покрытие регистра.
- D7. Решения владельца по open questions (13.12, по рекомендациям в рамках GO):
  фантомный список 122 — без авто-переудаления (задокументирован d145941);
  M1-сеанс на свежем state-dir (Фаза 3 не блокирует сеанс); H1 включён; маркер —
  отдельное поле при сохранённом outcome; F-07 и коллизия нового файла —
  follow-up'ы; регистр pb.WatchEvent — риск вне репо; аудит lowercase-«близнецов»
  backend — вопрос mac-сессии (были ли Create/Mkdir/Rename в окно бага).
- D8. Референс для точек: `prev != task.fsPath` (ingest.go:3240) — усилитель
  порчи, уходит сам с verbatim fsPath; adopt/queue (placeholders.go:964) — ключ
  lower, fsPath verbatim — уже корректно.

## Integration Points

- provider.go:737-792 fsPathOf; новый backendPathOf рядом.
- ingest.go:1432 (upload-classify), :1857/:2205 (delete-входы), :2429-2430
  (rename), :2577 (mkdir), :3240-3241 (финализация), :2145-2167
  (propagateDelete), :2015-2030 (backendEntryStat).
- fetch.go:491 (probe), :379-392 (readFetch — без изменений, byIno
  вербатизируется one-shot'ом).
- placeholders.go:1075-1180 (FETCH_PLACEHOLDERS), :649-654 (buildPopulatedDir),
  :964 (adopt-ключ).
- journal.go:723-777 (executeDeleteOp), :791-816 (decomposeDeleteDir),
  :831/:883 (replay rename), :79-95 (JournalOp.Ino).
- cmd/clouddrive.go:741 (слот one-shot после NewIndex).
- index.go — без изменений схемы (byIno/byPath как есть).

## Open Questions

- Q2 (mac): были ли Create/Mkdir/Rename в окно бага на case-sensitive томе —
  аудит листинга meta на lowercase-«близнецы» (вне кода; рунбук владельца).
- Q8: регистр pb.WatchEvent со стороны хаба — вне репо; если hub отдаёт lower,
  порча вернётся через apply-ветки (риск зафиксирован, мониторинг suspect-маркеров).
- Хвост: сценарий «Повторные сигналы удаления безопасны» (:341-343) остаётся
  нормативным — идемпотентность сохранена.

## Apply-заметки (13.12)

Apply **a76ead08** (поверх propose 8b68c764; 445→464 тестов, 0 FAIL; build/vet
с тегами чисты; working tree чист). Отклонения от design:

1. `executeUploadOp` (journal.go:688) тоже канонизируется backendPathOf — строка
   Execution Flow «Upload известного → backendPathOf» покрывает replay: legacy
   lower op.Path создавал бы lower-двойника через Create. Существующий тест
   executeUploadOp исхода не изменил (канонический путь == op.Path там).
2. RepairIndexCase добавлен identity-гарт (`ino == e.Inode`): перезапись
   устаревшего LookupPath-хита испортила бы карту при разошедшейся идентичности;
   «только существующие byIno» соблюдено строже. Тест T11d.
3. Каталоговые ENOENT replay: op.IsDir=true с ino=0 (хвост отложенных удалений
   неизвестной записи) — Debug без WARN; файловые и reconcile-dir — полная
   классификация с H1. Notify-путь классифицирует и каталоги (фантом-критично).
4. Отказ удаления кандидата в H1 — обычный errno (транзиентный повтор
   replayer'ом / отказ ACK), quiet-маркер.
5. ambiguous чистит индекс (как всякий ENOENT-успех): «ничего не удалять»
   относится к backend; идемпотентность без retry-шторма.

Дополнение: fetch_test.go:822-824 правка не потребовалась (пара fsPath/key
lower по обеим сторонам — расходится с предсказанием якорей). grep-аудит
ToLower (задача 1.4): все вхождения pkg/cfprovider — ключи/сравнения, ни одного
над значением пути backend (полный список в отчёте apply; ключевые:
index.go byPath-схема, ключи задач walk/reconcile/freshness/placeholders,
реестры супрессий/журнала Key()). Unicode-гарда fsPathOf: ToLower, меняющий
длину байт (İ-класс) → консервативный срез из low. Флейки
TestEventsWakeFromSleepReconnects/TestEventsWatchdogThreeMissedHeartbeats —
2 из ~10 полных прогонов, файл не менялся (тайминговая чувствительность под
нагрузкой, не дифф).

**Итерация 2 (13.12): APPROVED.** P2 — Verified-by выровнены по фактическим
именам (16/16 резолвятся; якорь _IndexPutOverwriteSameIno снят — поведение
ассертится в UploadKnownFile/RewritesLegacyLower). P3×4 — dir-тест
канонизации (TestBackendPathCaseDeleteDirCanonicalizes: canonical-dir-byino +
h1-dir-rmdir-repair), WARN отказа H1 разведён с маркером успеха, мёртвое
`&& known` убрано, чистка delIno при op.Ino==0. Прогон: 464 PASS + 1 SKIP +
104 субтеста, 0 FAIL.
