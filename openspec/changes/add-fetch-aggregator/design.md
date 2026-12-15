# Design: add-fetch-aggregator

Решение архитектора по карте explorer (все path:line — от explorer, ветка
feature/fix-cfapi-followups @017575be+). Спека — дельта
`specs/domain-cfapi-provider/spec.md` (ADDED «Агрегация fetch-джоб и
read-ahead», MODIFIED «Гидратация по требованию»).

## D1. Per-file state — отдельный fetchAggregator, не сессия

Отдельный `fetchAggregator` со своим реестром `map[FileKey]*aggFile`;
`hydrationSession` не расширяется. Причина: сессии живут по pin/unpin, а
агрегатор должен жить, пока идут чтения (главный сценарий — foreign плеер-чтения
без всякой сессии). Жизненный цикл файла: TTL 60 c с последней обслуженной
джобы (не на окно — RA-окно медленного читателя не должно истекать раньше),
вытеснение LRU по глобальному лимиту, явный сброс — cancel / удаление сессии
(по любой причине, включая on-the-fly; ложный сброс стоит одного re-open 70 мс)
/ shutdown. Sweep TTL — не чаще раза в 5 с (aggSweepInterval).

Защита: один `sync.Mutex` агрегатора — под ним только копии 4КБ и изменения
состояния, никакого I/O и ожиданий. Хэндл имеет собственный мьютекс
(сериализует Pread/Close, `closed`-флаг исключает use-after-close). Копия в
буфер джобы обязательна — буфер окна никогда не уходит в TransferData.

## D2. Окно — якорь на off первой джобы, растущий префикс

Окно `[off_якоря, +min(B, остаток_файла))`, НЕ выравнено на B (выравнивание
читало бы до 4МиБ позади курсора). Покрытие = вложение интервала
`w.off <= off && off+len <= w.off+filled`. Заполнение растущим префиксом:

- джоба-якорь: синхронно ровно её диапазон (столько же I/O, сколько сегодня);
- продолжение в окне: синхронно только недостающий хвост до `off+len`;
- остаток окна: фон порциями `min(fetchBlock, 1МиБ)` (конвенции коротких чтений
  fetch.go:683-699), префикс публикуется после каждой порции; EOF обрезает
  `w.size`.

## D3. Кэш хэндла backend

Один хэндл на файл, живёт, пока у файла есть окна; открывается той же
последовательностью, что fetch.go:637-659 (`ResolveIno` → `Open` с
`MODE_MASK_R` — FEK-семантика сохраняется по построению), вынесенной в общий
хелпер `openFetchFile` (readFetch пользуется тем же хелпером, поведение не
меняется). Thread-safety не предполагается: все Pread/Close под мьютексом
хэндла. Лимит хэндлов = лимиту окон. Закрытие: вытеснение последнего окна
файла, сброс, shutdown. Это снимает главный оверхед — ~70 мс open на каждую
джобу.

## D4. Read-ahead

Одно окно вперёд. Следующее окно `[end, end+min(B, остаток))` создаётся при
попадании чтений во вторую половину ведущего окна. ≤ 4 окон на файл (≤16 МиБ —
эскиз mac 831a3bb). Порядок фон-заполнения — от окна с курсора по возрастанию
off; окна позади курсора фон не читает.

**Intent-порог**: фон-заполнение якорного окна стартует только после 64 КиБ
последовательного чтения из него (синхронно дочитывается chunk 1 МиБ при
подтверждении). Без порога разовые чтения заголовков на тысячах файлов давали
бы 4МиБ I/O на файл. Один фон-горутин на файл (`filling`), глобально ≤ 2
(`fillSem`).

## D5. Память

8 окон × 4 МиБ = 32 МиБ default, минимум 4. Свои буферы `make([]byte, B)` и
free-list внутри агрегатора (BufferPool — для CF-transfer-буферов, связка даёт
unpredictable reuse без выгоды). Инвариант: живых + свободных буферов ≤ лимита.
Флаг `--fetch-agg-windows` (default 8).

## D6. Конкурентность и приоритет

Пул воркеров не трогается; фон-заполнение — на горутинах агрегатора, не на
воркерах. Гонка открытия окна снимается state-мьютексом (singleflight по
построению). Конкурирующая джоба того же окна ждёт `w.busy` (ограничено ctx
джобы) — не дублирует open; джоба нового файла ждёт `f.opening`. Джоба вне
опубликованного префикса при активном фоне — монолитный путь без ожидания
(спека). Порядок блокировок: `a.mu`, затем `h.mu`; `a.mu` никогда не держится
при open/Pread/Close/ожиданиях; Close — после Unlock под `h.mu`.

## D7. Взаимодействие с сессиями

Хук перед readFetch (fetch.go:328) с guard «session == nil && len < B».
Сессионные джобы, дошедшие до readFetch после исчерпания restartCap, агрегатор
не берёт (нет дублирующего I/O с гидратацией). readFetchPortioned (8МиБ) —
условием `len < B` отсекается, не меняется. `resetFile` вешается на удаление
сессии из реестра по любой причине и на cancel FETCH_DATA.

## D8. Флаги

- `--fetch-aggregate` — **default OFF**. Причины: приёмка A/B на одном билде
  (OFF/ON), откат на прод-маунте без пересборки, фича меняет шаблон I/O и
  добавляет память при здоровом bulk-пути. Смена default на ON — отдельное
  решение владельца после цифр стенда. Для прод-маунта владельца: включение
  через конфиг-ключ аппа (паттерн add-engine-tuning-args @f557d7c) — отдельный
  маленький change.
- `--fetch-agg-windows` — default 8.
- Проводка по образцу `--hydration-workers` (cmd/clouddrive.go:181, 813).

## D9. Наблюдаемость

Полные записи `FETCH_AGG` только на редкие события: window-open,
read-ahead-started, evict (с reason), fill-error, reset. `buffer-hit` —
счётчики (atomics): hits, hitBytes, opens, extends, misses, syncReadBytes,
fillBytes, fillErrors, evictions. Сводка `FETCH_AGG_SUMMARY` из sweep, ≤ 1/5с.
Это снимает риск лог-шторма (иначе сотни записей на окно).

## D10. Структура кода

Новый файл `fetch_aggregator.go` (пакет cfprovider), ключевые типы:
`fetchAggregator` (mu, files, free-list, live/alloc counters, fillSem, closing,
wg, stats), `aggFile` (key, h *aggHandle, opening chan, windows []*aggWindow,
filling, fillWin, cursor, lastUsed, dead), `aggHandle` (f fetchFile, mu,
closed), `aggWindow` (off, size, buf len=B, filled, busy chan, complete, eof,
err, detached, seq).

API:

```go
func newFetchAggregator(opt aggOptions) *fetchAggregator
func (a *fetchAggregator) serve(ctx, key FileKey, fileSize, off uint64, dst []byte,
    open func(context.Context) (fetchFile, error)) aggOutcome // aggMiss/aggHit/aggOpened/aggExtended
func (a *fetchAggregator) resetFile(key FileKey)
func (a *fetchAggregator) resetAll()
func (a *fetchAggregator) snapshot() aggStats
```

Хуки: fetch.go:328 (перед readFetch — guard-переключатель), fetch.go:637-659
(вынос openFetchFile), provider.go:53 (конструирование по флагам), shutdown
(`resetAll` после остановки воркеров), hydration.go — точки удаления сессии
(`resetFile`), cancel FETCH_DATA (`resetFile`).

Инварианты (для тестов): I1 живых окон ≤ MaxWindows; I2 окон на файл ≤ 4;
I3 ответ из окна только при полном покрытии префиксом; I4 джоба не ждёт фон;
I5 ≤ 1 хэндл на файл; I6 len≥B и сессионные — мимо агрегатора; I7 после сброса
нет Pread по закрытому хэндлу.

## D11. Риски

- **Устаревшие данные**: окно/хэндл переживает удалённое изменение файла —
  обязательный `resetFile` на cancel/события изменения (events) и удаление
  сессии; вопрос 2 (как приходят серверные изменения) — кодер проверяет
  события и вешает сброс.
- **Шторм на джобу**: FETCH_JOB-лог и probe на каждую джобу при тысячах джоб/с
  — агрегатор сам снижает частоту в ~1000×; сэмплирование FETCH_JOB/probe —
  опционально кодеру, не блокер.
- **Память**: открытый vfs-ридер держит свои буферы сверх 32МиБ окон — учесть в
  приёмке (замер RSS).
- **Деградация за капом**: >4 активных файлов — LRU и re-open 70мс; приемлемо.

## D12. Non-goals

Дисковый кэш; изменение протокола/widening; кэш-хэндлы для bulk/монолитного
пути; тюнинг B/глубины/TTL флагами; изменение readFetchPortioned; default ON
(до цифр стенда).

## Открытые вопросы (к кодеру/стенду)

1. Размер файла без I/O: если idx не отдаёт — передавать 0, размер окна
   min(B, ...) + clamp по EOF, RA-окно после eof-окна не создаётся.
2. Пост-обработка после Pread в readFetch (расшифровка/checksum) — если есть,
   применить к байтам окна (по карте explorer — нет, чтение идёт через
   fbackend/fs.File напрямую).
3. probeFetchMismatch — I/O на каждую джобу: с агрегатором частота падает
   автоматически; сэмплирование — опция кодера.
4. -race на стенде требует CGO/gcc — прогон race опционален, инварианты
   покрываются тестами без race.
