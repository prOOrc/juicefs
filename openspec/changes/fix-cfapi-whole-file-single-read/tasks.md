# Tasks: fix-cfapi-whole-file-single-read

Обозначения: `[НОВЫЙ]` — файл, тип или функция, которых в репозитории нет.
Строки кода — по линии @b77402ad (worktree `feature/fix-cfapi-followups`; база
ветки change — 136190d6 = та же линия + propose-коммит). Change применяется
поверх линии с follow-up F1 (`fix-cfapi-avstall-reject-after-hold`): перед
реализацией ветка change перебазируется на линию с F1, и исполнитель сверяет
якоря по именам функций — после F1 строки fetch.go ниже `noteFetchOutcome`
смещаются на +13 (`serveFetchJob` :541, `openFetchFile` :1110,
`fetchAggAnswer` :1163, `readFetch` :1210, `readFetchPortioned` :1382,
`markPlaceholderBroken` :1686), fetch_wholefile.go ниже `runWholeFileHydrate`
(:606) — на +59.

Невлитые дельты, которых эта дельта не касается: `add-fetch-aggregator`,
`add-fetch-priority-lanes`, `add-explicit-hydration-high`,
`add-fetch-worker-release-antihang`, `fix-cfapi-fetch-fail-fast`,
`fix-cfapi-av-scan-stall`, `fix-cfapi-dehydrate-lazy-open`,
`fix-cfapi-cancel-key-aliasing`, `fix-cfapi-write-cold-placeholder` (V2),
`fix-cfapi-whole-file-resume`, `fix-cfapi-backoff-after-interrupted-hydration`,
`fix-cfapi-avstall-reject-after-hold` (F1): дельта этого change содержит только
ADDED-требования и на чужие заголовки не посягает. Новый `.go`-файл начинается
лицензионным заголовком Apache 2.0 (как pkg/cfprovider/fetch_wholefile.go:1-18)
и строками `//go:build windows` / `// +build windows`; в новом тестовом файле
пакета cfprovider — комментарий `// mutate_test_job_number: N`. Занятые
значения по grep `mutate_test_job_number:` по pkg на момент проектирования:
1, 2, 4–12, 14, 16, 23–25, 27–30, 32, 40, 41, 50, 60–65; change использует 70 —
перед применением исполнитель повторяет grep. Комментарии — на русском,
фигурные скобки всегда, без env-переключателей и новых флагов.

Один коммит кода с тестами (группы 1–3); артефакты change и правка docs —
отдельные коммиты. Группа 0 (стенд) выполняется до группы 1: её исходы задают
значение `wholeFileLaneFileCap` и текст гейта 4.8.

Команды проверки (общие):

```text
TAGS  = cfapionly,nosqlite,nogspt,nogateway,nowebdav
BUILD : GOWORK=off CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .
VET   : GOWORK=off CGO_ENABLED=0 go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...
TEST  : GOWORK=off CGO_ENABLED=0 go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/
DET   : GOWORK=off CGO_ENABLED=0 go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'WholeFile|Lane|FetchDataCallback|Hydrat|Widen|OnTheFly|FetchDiag|Broken|AVScan|CancelHeld|CancelNotHeld|ConsumerGone|FetchRejectedTerminal' -count=1 ./pkg/cfapi/ ./pkg/cfprovider/
EVT   : GOWORK=off CGO_ENABLED=0 go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'Events|Apply' -count=1 ./pkg/cfprovider/
OFF   : GOWORK=off CGO_ENABLED=0 go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav,nowholefile -run 'WholeFile|Lane|CancelHeld' -count=1 ./pkg/cfprovider/
RACE  : GOWORK=off CGO_ENABLED=1 go test -race -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -gcflags=all=-d=checkptr=0 -run 'WholeFile|Lane|Hydrat|Widen|CancelHeld' -count=3 ./pkg/cfprovider/   (при доступном CGO; иначе DET)
FMT   : gofmt по LF-копиям изменённых .go-файлов — пусто (дерево CRLF: gofmt считает CR отличием). Рецепт: для каждого файла из `git status --porcelain -- '*.go'` выполнить `tr -d '\r' < FILE | gofmt -l` — вывод пуст.
LINT  : golangci-lint run --build-tags cfapionly,nosqlite,nogspt,nogateway,nowebdav --new-from-rev=<база> ./pkg/cfapi/... ./pkg/cfprovider/...   (база — коммит линии с F1, на который перебазирована ветка change)
```

`RACE` требует CGO (mingw-w64 gcc); `checkptr=0` — по прецеденту линии
(пре-существующее падение `-race` на init в `pkg/win`, change
`cfapi-ingest-read-deadline`, задача 9.1).

## Group 0. Стенд-эксперименты (оркестратор)

До реализации групп 1–2. Порядок, команды и рецепты счёта — design.md
«Стенд-эксперименты». Замена бинарника, остановка приложения и движка,
исключение Defender — только оркестратор. Для каждого шага сохраняются: вывод
скрипта, кусок `--verbose`-лога от смещения до шага до его конца, посчитанные
числа.

- [x] 0.1 **Спайк-сборка**: worktree `exp/whole-file-lane-spike` от линии с F1;
      Результат (20.12 08:58): worktree exp/whole-file-lane-spike @1fc0a186 +
      патч (Temp/jfs-build/spike/spike-1fc0a186.patch: новый
      pkg/cfprovider/spike_wf.go; +39/-1 в fetch.go, fetch_wholefile.go,
      provider.go, cmd/clouddrive.go); режимы AGIO_SPIKE_WF: schedule
      (постановка задачи до ответа в serveFetchJob перед fetchOrRead +
      пропуск wholeFileSettle), hold-mem (удержание размера требования >= 128
      МиБ срезами по 4 МиБ, освобождение через 60 с после finish(), строки
      SPIKE_WF hold-mem … allocating/released); маркер `SPIKE_WF mode=<…>` в
      cloudDriveServe после setup. Проверка без переключателя: BUILD (оба
      набора тегов), VET - exit 0; TEST cfapi 0,3 с / cfprovider 33,9 с -
      зелёные; OFF - зелёный. Смоки: hold-mem - зелёный; schedule - ожидаемо
      красные тесты, фиксирующие постановку после ответа и наблюдение посадки
      (6 имён - в отчёте реализации). Бинарник
      Temp/jfs-build/spike/1.5.0+20261220.1fc0a186-spk/juicefs-cfapi.exe
      (sha256 c607280c…), в линию не влит, не запушен.
  патч по design.md «Сборка спайка» (режимы env `AGIO_SPIKE_WF`: `schedule`,
  `hold-mem`; запись `SPIKE_WF mode=` Debug при старте serve). В линию не
  вливается; переключатель и записи `SPIKE_WF` в линию не переносятся.
  Проверка: BUILD, VET, TEST спайк-дерева.
- [x] 0.2 **Подготовка**: приложение и движок остановлены; `serve-manual.ps1
      Результат (20.12 08:58): фазы сеанса запускаются по одной
      (run-spike-session.sh: app и движок останавливаются, ручной serve
      --verbose из Temp, AGIO_SPIKE_WF задан на фазу, JFS_ENGINE_LOG
      указывает на журнал serve; после фазы app-режим возвращается);
      свободное место C: 825,9 ГиБ; файлы 64/128/256/512/1024 МиБ создаются
      шагами и дегидрируются перед замером (для 512/1024 МиБ - ожидание
      дегидратации до 900/1200 с, write-hang-observe2.ps1); память serve -
      ежесекундная выборка Win32_Process (PrivatePageCount, WorkingSetSize) в
      gates/<метка>-<шаг>-<время>.mem.csv.
  -ExePath <спайк>`; `$env:JFS_ENGINE_LOG` указывает на лог; свободное место
  тома ≥ 3 × 1 ГиБ; файлы 128, 256, 512 и 1024 МиБ подготовлены и дегидратированы.
- [x] 0.3 **X0 — форма и счёт GET**: режим не задан (поведение линии);
      Результат (20.12 08:59–09:00, сеанс spkA1, спайк-сборка
      `1.5.0+20261220.1fc0a186-spk`, режим не задан = поведение линии; журнал
      serve-spkA1-session.log.err, шаги gates/spkA1-x0h64-085906.log и
      spkA1-x0w64-085933.log): форма GET — полный `GET
      chunks/0/<id/1024>/<id>_<blockIdx>_4194304`, один GET на блок 4 МиБ,
      формы RANGE нет (том незашифрованный). CLI-гидрация 64 МиБ: 17 GET за
      8,3 с (16 блоков + 1 повторный от джобы 4 КиБ). Правка холодного 64 МиБ
      (V2): 40 GET за шаг = неявное требование 16 (ответ 8,0 с) + явная
      гидратация 24 (6 джоб ~11 МиБ с optional-хвостами); Flush 21 017 мс.
      Ожидание 32 не подтвердилось (смежные джобы читают граничные блоки
      дважды, optional-хвосты, singleflight дедуплицирует лишь одновременные
      чтения) — числа в design.md «Исходы».
  `ab-hydrate-test.ps1 -FileMiB 64`; `write-hang-observe.ps1 -FileMiB 64`.
  Фиксируется: `RANGE(off,len)` в `GET chunks/…` либо полный GET (том стенда
  незашифрованный либо шифрованный); счёт GET на правку V2 (ожидание 32) и на
  CLI-гидрацию (16) — калибровка рецепта «один GET на блок 4 МиБ».
- [x] 0.4 **X-D — база для крупных файлов**: режим не задан;
      Результат (20.12 09:02–09:24, сеанс spkA2, режим не задан = поведение
      линии; журнал serve-spkA2-session.log.err, шаги
      gates/spkA2-xdw512-090309.log, spkA2-xdw1024-090651.log,
      spkA2-xdm1024-091613.log): правка холодного 512 МиБ — успех, Flush 149
      197 мс (ответ 52,4 с + наблюдение 1,25 с + явные джобы 92,1–95,6 с),
      alloc растёт с +10 с после старта явных джоб; правка холодного 1024 МиБ
      — успех, Flush 296 625 мс (116,0 + 1,25 + 162–179 с); mmap 1024 МиБ с
      SEQUENTIAL_SCAN — успех, map 285 372 мс (105,9 + 1,25 + 175–178 с),
      alloc после = 1 ГиБ; повторных запросов платформы не было. Числа,
      память serve и выводы — design.md «Исходы» (X-D).
  `write-hang-observe.ps1 -FileMiB 512 -MaxSec 600` и `-FileMiB 1024 -MaxSec 900`;
  `mmap-matrix.ps1 -SizesMiB 1024 -Flags 1048576 -TimeoutSec 900`. Фиксируется:
  исход операции (успех / 426 / повтор запроса), время, `alloc` в момент
  исхода. Частично закрыт K25 (60,4 с доведены) и K15 (426 на 85,6 с в форме
  B); ожидание 120 с при растущем `alloc` не локализовано — остаётся.
- [x] 0.5 **X-M — цена памяти при потолке 256 МиБ**: режим `hold-mem`;
      Результат (20.12, три прогона: B 09:24–09:33 — некорректен для решения,
      `make` 4 МиБ страницы не трогает и база загрязнена ingest; A3
      09:36–09:44 — база линии 256 МиБ без накопителя с паузей 150 с; B2
      09:44–09:58 — hold-mem спайк v3, страницы затронуты; журналы
      serve-spkB-session.log.err, serve-spkA3-session.log.err,
      serve-spkB2-session.log.err; шаги gates/spkB-xmw256-092509.log,
      spkB-xmw128-092931.log, spkA3-xw256s-093704.log,
      spkB2-xmw256s-094500.log, spkB2-xmw128s-095212.log и .mem.csv; разбор
      Temp/jfs-build/xm-analyze.py): A3 — база 833 МиБ, пик в правке +463
      МиБ, после правки +375 МиБ держатся до следующей сборки мусора, возврат
      к базе через ~127 с; Flush 77 633 мс. B2 256 МиБ — база 868 МиБ,
      удержание 256 МиБ закоммичено за 19 мс, Flush 84 576 мс (успех), плато
      после правки 1515 МиБ = +647 МиБ = плато линии + 256 + 16; освобождение
      через 89 с после начала; heapAlloc 557 → 1093 → 1149 МиБ (+30 с),
      private bytes 1515 МиБ стоят 120 с после освобождения (+647), +131 с →
      1130 МиБ (+262), через 5,4 мин — 388 МиБ (heapAlloc 75 МиБ). B2 128 МиБ
      — база 388 МиБ (heapAlloc 75 МиБ), Flush 38 996 мс (успех), плато 956
      МиБ = +568 МиБ, освобождение через 73 с, heapAlloc 75 → 688 → 688 МиБ
      (+30 с), private bytes 956 МиБ 60 с после освобождения, +96 с → 762 МиБ
      (+373). Пороги таблицы: 256 МиБ — пик +647 > +576, через 120 с +425 >
      +64; 128 МиБ — пик +568 > +320, через 120 с +373 > +64. Вывод: цена
      накопителя = ровно его размер; пороги были записаны без базы линии
      (сама линия держит +375…463 МиБ на правку 256 МиБ и не возвращает их за
      120 с); по букве правило дало бы 64 МиБ — не применять; решение 0.8 — с
      оговоркой, в дизайн добавляется детерминированное освобождение (O2 —
      владельцу).
  `write-hang-observe.ps1 -FileMiB 256 -MaxSec 240` и `-FileMiB 128 -MaxSec 120`.
  Фиксируется: база serve до правки, пик PrivateBytes/рабочей группы за шаг,
  значение через 120 с после строки `SPIKE_WF` об освобождении.
- [x] 0.6 **X-A — явные колбэки до терминала неявного требования**: режим
      Результат (20.12 09:59–10:04, сеанс spkC, спайк-сборка
      1.5.0+20261220.1fc0a186-spk3, режим schedule; журнал
      serve-spkC-session.log.err; шаги gates/spkC-xaw256-100117.log,
      spkC-xaw5k-100226.log; разбор Temp/jfs-build/xa-analyze.py): правка
      холодного 256 МиБ — одно требование flags=0x0, явных колбэков flags=0x2
      нет вообще (вопрос «раньше phase=completed» не возник); alloc растёт с
      +2,2 с шага и достигает 256 МиБ на +23,4 с — данные сажаются во время
      ответа; 32 порции по 8 МиБ, максимальный интервал 1,009 с,
      предупреждений watchdog/first-byte 0, CANCEL_FETCH_DATA 0; 64 GET на
      256 МиБ = один GET на блок (линия 152); Flush 22 797 мс (линия 77
      633–84 576 мс); HYDRATE_SUMMARY ranges=6 jobs=0 result=ok dur=22796ms.
      W5k (редактор убит на 12 с): отмены от платформы нет, требование
      доведено до phase=completed за 22 474 мс, файл досажается до 256 МиБ
      через 12 с после ухода редактора, задача result=ok, 64 GET; повторная
      правка сразу — Flush 8 мс, файл гидратирован; PASS 2/2 (в линии v9b:
      failed 0x8007018e, 188 GET, повторная правка читает файл дважды).
      Вывод: посылки F1/F6 опровергнуты — при CfHydratePlaceholder,
      запрошенном до начала трансфера, платформа сажает данные самого ответа
      и явных колбэков не присылает; одно чтение достигается порядком, а не
      накопителем. Расширение на 512/1024 МиБ и mmap — фаза D. Отступление от
      запрета итерации 2 (догидратация после ухода потребителя) — вопрос O8
      владельцу; направление дизайна — на пересмотр архитектору после фазы D.
  `schedule`; `write-hang-observe.ps1 -FileMiB 256 -MaxSec 240`. Фиксируется:
  первые `FETCH_DATA … flags=0x2` раньше `FETCH_JOB … phase=completed` неявной
  джобы (да/нет); каденс `phase=piece` (остановы, Warn watchdog/first-byte);
  `CANCEL_FETCH_DATA:` (`match=`); `Flush` и исход правки. Информационный шаг —
  решение не об этом change (design.md «Критерии выбора варианта»). Опция: тот
  же режим, редактор убит на 12 с (`-Only W5k`-сценарий) — исход для возможного
  отдельного change (риск RC-3).
- [x] 0.7 **X-R — повторные запросы по журналам v8** (без стенда):
      Результат (20.12 08:50, офлайн, без стенда;
      `Temp/jfs-build/xr-analysis.py`, вывод `xr-outcomes.txt`; журналы
      serve-int2kx-v8-session.log.err, serve-int2kz-tailcheck.log.err,
      serve-int2m-v9-session.log.err, serve-int2n-v9b-session.log.err): 17
      эпизодов с удержанной отменой (v8 ×9, v9 ×5, v9b ×3), повторные запросы
      платформы - в 16 из них, всего 39 (ranged flags=0x0 8–20 МиБ и явные
      flags=0x2 4 КиБ). Первый повторный запрос приходит через 17,0–32,1 с
      после первого удержания; последний удержанный ответ - за 23,0–32,1 с до
      терминальной строки FETCH_WHOLE_FILE … result=ok. Относительно
      терминальной строки: 38 из 39 повторных запросов пришли ДО неё (за 10
      572 … 38 мс), один - после (+9 мс, FileID 132100, v8). Вывод для
      wholeFileLaneGrace: повторные запросы приходят внутри жизни задачи
      «весь файл» (пока держится ссылка задачи), запаздывание после терминала
      не превышает 9 мс - отсрочки 60 с для них достаточно с большим запасом.
      W5k (FileID 132102, 136211, 136213, 138258): первое требование
      заканчивается phase=failed hresult=0x8007018e без собственного колбэка
      отмены (отвергнуто платформой при уходе редактора); повторная правка
      приходит через 301–371 с после терминала монолита - это фиксированное
      ожидание 300 с гейта, а не естественная задержка пользователя;
      накрывать ли отсрочкой накопителя 5–6 минут (цена - память 256 МиБ на
      файл) - вопрос владельца (в design.md «Исходы»).
  `serve-int2kx-v8-session.log.err` (сеанс 20.12 04:41–05:21). Для каждого
  эпизода W5ka: моменты повторных запросов (`FETCH_DATA` с `flags=0x0` длиной
  8–20 МиБ и с `flags=0x2` длиной 4096 после `event=cancel-held`) относительно
  `FETCH_WHOLE_FILE … result=ok`: до/после терминальной строки, задержки в мс.
  Для W5k: чем закончилось первое требование (`FETCH_JOB … phase=` и
  `cause=`), момент повторной правки.
- [x] 0.8 **Решение**: оркестратор вносит исходы в design.md (таблица «Исходы
      Решение (20.12 10:30, по исходам группы 0 — design.md «Исходы», строки
      X0, X-D, X-M, X-A, X-R, и блок «Решение»): направление меняется —
      накопитель не реализуется, wholeFileLaneFileCap, wholeFileLaneBudget и
      wholeFileLaneGrace не вводятся. Основание: пороги X-M не выполнены (256
      МиБ: пик +647 > +576, через 120 с после освобождения +425 > +64; 128
      МиБ: +568 > +320, +373) и записаны без базы линии — сама линия держит
      +375…463 МиБ после правки 256 МиБ до следующей сборки мусора (~127 с),
      т.е. правило «256 → 128 → 64» по букве даёт 64 МиБ и лишает смысла
      change; вместо этого X-A (фазы C и D, режим schedule спайка) показал,
      что одно чтение для всех размеров даёт порядок «запрос гидратации до
      первого TransferData ответа»: GET равно числу блоков 4 МиБ
      (64/256/512/1024 МиБ = 16/64/128/257), Flush 5,9/22,8/51,9/94,7 с
      против 21,0/77,6/149,2/296,6 с в линии, mmap 1 ГиБ 125 с против 285 с,
      содержимое SHA256 match. Гейт 4.8 (G7) — «первая попытка без ошибки»
      (линия: правки 149/297 с и mmap 285 с доведены; новый порядок: 1 ГиБ
      правка 94,7 с, mmap 125 с). Конвейер (F6) не нужен: явных колбэков нет,
      веера явных джоб нет. Отсрочка не нужна: повторные запросы после
      удержанных ответов на этом пути не возникают. O1–O4 и O7 снимаются;
      открыт O8 — завершение гидратации после ухода потребителя (W5k в новом
      порядке: отмены нет, файл досажается, повторная правка 8 мс) — вопрос
      владельцу. Change передан архитектору на перепроектирование (proposal,
      design, tasks, дельта спеки); группы 1–4 прежнего плана (накопитель) не
      исполняются и будут заменены.
  стенд-экспериментов») и принимает решение по design.md «Критерии выбора
  варианта»:
  - `wholeFileLaneFileCap`: 256 МиБ, если на 256 МиБ пик памяти ≤ база +
    2 × 256 МиБ + 64 МиБ и возврат к базе + 64 МиБ в пределах 120 с; иначе
    128 МиБ при тех же условиях на 128 МиБ (пик ≤ база + 320 МиБ); иначе 64 МиБ
    (значение propose 19.12). Пороги — вопрос владельцу (design.md O2);
  - `wholeFileLaneGrace`: 60 с, если по X-R повторные запросы и повторная
    правка приходят не позже 60 с после удержанного ответа / отмены
    (ожидание по K20/K23/K25: миллисекунды и 20 с); иначе — больше
    наблюдённого максимума с запасом;
  - гейт 4.8 (1 ГиБ): формулировка исхода операции — по X-D;
  - конвейер: при положительном X-A (колбэки до терминала, ответ без
    остановов, без CANCEL, операция доведена) — вопрос владельцу об отдельном
    change; при отрицательном — вопрос закрыт прямым измерением, дизайн
    конвейера в этот change не возвращается.
  Затем `stop-manual.ps1`; приложение и движок возвращаются в штатный режим.

## Group 1. Реализация — накопитель

- [ ] 1.1 pkg/cfprovider/fetch_lane.go `[НОВЫЙ]`, тексты — design.md «Key Code
  Blocks»: константы `wholeFileLaneFileCap` (значение — задача 0.8; по
  умолчанию 256 МиБ), `wholeFileLaneBudget` (256 МиБ), `wholeFileLaneGrace`
  (= `fetchFilterIOTimeout`, 60 с); типы `wholeFileLane`, `wholeFileLanes`
  (поля `fileCap`, `budget`, `grace` — значения констант в `newWholeFileLanes`,
  точки подмены в тестах), `laneFile`; функции `newWholeFileLanes`,
  `(*wholeFileLanes).open`, `.retain`, `.drop`, `.publish`, `.closeAll`,
  `(*wholeFileLane).finishLane` (метод на `wholeFileTask`, nil-safe, первый
  вызов выигрывает), `.expectFollowUp`, `.served`; `wholeFileBlockRanges`
  (чистая), `fetchWholeFileLaneText` (чистая), `(*laneFile).Pread`, `.Close`,
  `.ReadCause`; `Provider.openWholeFileLane`, `Provider.wrapLaneFile`,
  `Provider.noteWholeFileLaneHeld`, `Provider.dropWholeFileLane`,
  `Provider.closeWholeFileLanes`. Строка `FETCH_WHOLE_LANE` собирается только
  в `fetchWholeFileLaneText` и пишется один раз на накопитель при разрушении
  (Info при `end=ok`, иначе Debug). Порядок блокировок `wholeFileLanes.mu` →
  `wholeFileLane.mu`; ни под `wholeFileMu`, ни под другими замками линии код
  накопителя замков не берёт. Файлы: pkg/cfprovider/fetch_lane.go.
  Проверка: BUILD, VET.
- [ ] 1.2 pkg/cfprovider/fetch_wholefile.go: поле `wholeFileTask.lane`
  (`nil` — задачи продолжения и тесты); `scheduleWholeFileHydration` (:275-284)
  удерживает накопитель (`p.lanes.retain`) до постановки и освобождает при
  отказе; `enqueueWholeFileTask` (:312-341) — четвёртый аргумент `lane`
  (`scheduleWholeFileResume` передаёт `nil`; строка F1 `delete(p.wholeFileCancelHeld,
  job.FileID)` сохраняется); `runWholeFileHydrate` (:547-612) — `defer
  t.finishLane("stopped")` после `defer p.wholeFileDone`, `t.finishLane("skip")`
  на Landed, `t.finishLane("err")` перед возвратом в ветке отказа (после
  `armWholeFileInterrupted`/`clearWholeFileInterrupted`), `t.finishLane("ok")`
  после записи `result=ok`. Существующие тесты (fetch_wholefile_test.go)
  собираются без правок: задачи-литералы без накопителя — nil-safe путь.
  Файлы: pkg/cfprovider/fetch_wholefile.go. Проверка: BUILD, VET, TEST.
- [ ] 1.3 pkg/cfprovider/fetch.go, четыре точки (тексты — design.md «Key Code
  Blocks», «pkg/cfprovider/fetch.go — встраивание»):
  - `serveFetchJob`, после блока widening (:691) и до `fetchOrRead` (:694):
    `lane = p.openWholeFileLane(job)` при `sess == nil && !broken &&
    !job.Cancel.Load() && job.FileID != 0 && wholeFileRequirement(job)`,
    `defer lane.release()`;
  - `serveFetchJob`, после ветви постановки задачи (:875-884): при `lane != nil
    && job.Cancel.Load()` — `lane.expectFollowUp()`;
  - `openFetchFile` (:1108-1117): `f = p.wrapLaneFile(job, f)`;
    `fetchAggAnswer`, `open`-замыкание (:1163-1167): `return p.wrapLaneFile(job, f), nil`;
  - `markPlaceholderBroken` (:1685-1687): `p.dropWholeFileLane(job.FileID)`.
  Док-комментарий `serveFetchJob` дополнить абзацем о накопителе. Файлы:
  pkg/cfprovider/fetch.go. Проверка: BUILD, VET, TEST.
- [ ] 1.4 pkg/cfprovider/fetch.go, `readFetchPortioned`, ветвь удержания
  (:1385-1390): `p.noteWholeFileLaneHeld(job.FileID, job.FileSize)` рядом с
  вызовом F1 `p.noteWholeFileCancelHeld(job.FileID)` — одна строка, остальная
  ветвь без изменений. Проверка: BUILD, VET, DET.
- [ ] 1.5 pkg/cfprovider/provider.go: поле `lanes *wholeFileLanes` (рядом с
  полями задачи «весь файл», :115-121); в `New` (:431, рядом с `wholeFileCh`
  :453) — `lanes: newWholeFileLanes()`; в `Stop` — `p.closeWholeFileLanes()`
  после секции `wholeFileMu` (:916-927), до `fetchAgg.resetAll` (:932).
  Файлы: pkg/cfprovider/provider.go. Проверка: BUILD, VET, TEST.
- [ ] 1.6 pkg/cfprovider/events_apply.go: `e.p.dropWholeFileLane(ev.GetInode())`
  сразу после каждого `e.p.clearWholeFileInterrupted(ev.GetInode())` (:739,
  :1048). Файлы: pkg/cfprovider/events_apply.go. Проверка: BUILD, VET, EVT.

## Group 2. Тесты — накопитель

pkg/cfprovider/fetch_lane_test.go `[НОВЫЙ]` (`// mutate_test_job_number: 70`).
Харнесс — newFetchTestProvider/fetchJob/fakeFetchBackend (fileHook, onRead)/
waitFor (fetch_test.go), wholeFileJob/wholeFileStoreSet/wholeFileLogCapture/
wholeFileLogRecords/wholeFileLogLevels/requireWholeFileHydration/
cancelHoldJob/resumeStore (fetch_wholefile_test.go), widenJob
(fetch_widen_test.go), fakeStore (placeholders_test.go), standardOfCallsSnapshot
(fetch_onthefly_test.go), newFakeClock (ingest_test.go), avRejectStore
(avstall_test.go); `[НОВЫЙ]` подменный backend со счётчиком байт
`countingBackend` (обёртка `*fakeFetchBackend`: `Open` возвращает файл,
считывающий байты и смещения `Pread`). Потолок и отсрочка в тестах уменьшены
через поля `wholeFileLanes`. Тесты, которым нужна задача «весь файл», начинаются
с `requireWholeFileHydration(t)`; тест 2.22 выполняется только в сборке
`nowholefile`. Имена тестов = `Verified-by` дельта-спеки:

- [ ] 2.1 `TestWholeFileBlockRanges` — таблица: запрос в одном блоке;
  невыровненное начало; невыровненный конец; несколько блоков; хвостовой
  короткий блок; `off >= size` → пусто; `length <= 0` → пусто.
- [ ] 2.2 `TestWholeFileLaneSpecConstants` — литералы: потолок = значению
  задачи 0.8, бюджет 256 МиБ, отсрочка = `fetchFilterIOTimeout`;
  `newWholeFileLanes` берёт их в `fileCap`/`budget`/`grace`.
- [ ] 2.3 `TestWholeFileLanePutGetEvict` — публикация и попадание; над
  потолком (`fileCap` теста) вытесняется старейший, `evicted` и `peak` растут,
  счётчик `used` реестра сходится.
- [ ] 2.4 `TestWholeFileLaneBudgetShared` — второй накопитель не публикует
  сверх общего бюджета, первый продолжает.
- [ ] 2.5 `TestWholeFileLaneLookupSizeMismatch` — `retain` с другим размером
  файла → nil; с нулевым `FileID` → nil.
- [ ] 2.6 `TestWholeFileLaneRefsAndText` — разрушение при уходе последней
  ссылки; `finishLane` срабатывает один раз (первый вызов выигрывает);
  дословный текст `FETCH_WHOLE_LANE fileID=7 path=<путь> size=1048576
  store=1048576 lane=1048576 evicted=0 peak=1048576 post=0 end=ok`; уровень
  Info при `end=ok`, Debug при `end=skip`; одна строка на накопитель.
- [ ] 2.7 `TestWholeFileLaneGrace` — без `expectFollowUp` разрушение при уходе
  последней ссылки; после `expectFollowUp` накопитель жив `grace` на часах
  провайдера и разрушен с одной строкой (`end=canceled` для отменённого
  требования); новое требование того же файла в отсрочке переиспользует
  накопитель; `open` нового требования снимает повод отсрочки; `drop` в
  отсрочке → `end=reset`.
- [ ] 2.8 `TestWholeFileLaneDrop` — `drop`: блоки освобождены, `retain` → nil,
  строка `end=reset` одна, после drop публикации не принимаются; `closeAll` —
  все накопители сброшены, по одной строке `end=stopped`, `used` реестра равен 0.
- [ ] 2.9 `TestLaneFileServesCopyWithoutStore` — два последовательных задания
  файла (требование, затем явное): второй ответ байт-в-байт равен первому,
  байты backend равны размеру файла, `lane=` равен размеру файла.
- [ ] 2.10 `TestLaneFileUnalignedSplitsByBlock` — невыровненный запрос явного
  задания: `inner.Pread` ровно по числу отсутствующих блоков, каждый — ровно
  запрошенный кусок, публикаций нет; тот же запрос неявного задания: каждый
  `inner.Pread` — ровно блок, блоки опубликованы; данные ответа байт-в-байт.
- [ ] 2.11 `TestLaneFileReadCauseForwarded` — внутренний хендл с причиной
  `utils.ErrObjectNotFound`: ответ `StatusObjectNameNotFound`, `diag.missing`
  доходит до `markPlaceholderBroken`, накопитель сброшен (`end=reset`).
- [ ] 2.12 `TestLaneFileTailAndEOF` — хвостовой блок короче B читается целиком
  один раз; `off >= size` → `(0, io.EOF)`.
- [ ] 2.13 `TestFetchWholeFileAfterAnswerSingleRead` — через `handleFetchData`:
  требование ≤ потолка отвечено прежним правилом (одна задача после ответа,
  `RestartHydration` не вызывался); явная джоба того же файла с флагом 0x2
  отвечена данными, байты backend не выросли; `FETCH_WHOLE_LANE … store=<size>
  lane=<size> evicted=0 end=ok`.
- [ ] 2.14 `TestFetchWholeFileOversizeTailSingleRead` — файл в 6 блоков при
  потолке 4 блока: сумма байт backend = `2 × size − fileCap`, `evicted =
  size − fileCap`, последние `fileCap` байт прочитаны один раз.
- [ ] 2.15 `TestFetchWholeFileRepeatRequestsFromLane` — задача `result=ok` с
  удержанной явной джобой (cancelHoldJob): после записи `result=ok` —
  ranged-джоба `flags=0x0` длиной 12 МиБ со смещением 1 МиБ и явная джоба
  4096 байт `flags=0x2` отвечены байт-в-байт без чтения backend, `post > 0`;
  после `grace` — одна строка `end=ok`.
- [ ] 2.16 `TestFetchWholeFileReeditAfterCancelFromLane` — требование отменено
  после первой порции (задачи нет, `FETCH_WHOLE_RESUME` нет); второе
  требование того же файла в отсрочке: удержанные блоки прочитаны без backend,
  сумма байт backend за оба требования равна размеру, одна строка `store=<size>
  end=ok`.
- [ ] 2.17 `TestFetchWholeFileCancelHeldReadsFromLane` — явная порционная
  джоба с флагом отмены после первой порции, возраст < предела: доставлена до
  конца, `event=cancel-held` одна, байты backend равны размеру файла.
- [ ] 2.18 `TestFetchWholeFileResumeContinuationFromLane` — первый эпизод
  `result=err` по коду отмены после удержания (отметка `event=armed`); в
  отсрочке ranged-задание и явные задания продолжения отвечены из накопителя;
  задача продолжения поставлена с `lane == nil`.
- [ ] 2.19 `TestFetchWholeFileResumeContinuationNoLane` — то же после
  истечения отсрочки: задания продолжения читают backend, ответ прежний.
- [ ] 2.20 `TestFetchWholeFileLaneNoSyncIOOnAnswerPath` — при открытом
  накопителе счётчики `StandardInfoOf`, `StatOf`, `Hydrate` не растут до
  возврата `serveFetchJob`.
- [ ] 2.21 `TestFetchWholeFileRangedNoLane` — ranged-джоба и джоба без
  `FileSize` файла без накопителя: накопителя нет, обёртки нет (счётчик
  `inner.Pread` прежний), ни одной `FETCH_WHOLE_LANE`.
- [ ] 2.22 `TestWholeFileLaneOffByBuildTag` — только в сборке `nowholefile`:
  требование обслужено, накопителя нет, записей `FETCH_WHOLE_LANE` нет.
- [ ] 2.23 `TestWholeFileLaneConcurrentReaders` — требование и шесть явных
  читателей одновременно (`-race`): данные всех ответов байт-в-байт, байты
  backend равны размеру файла, `used` реестра после задач равен 0.

Проверка: DET, TEST, OFF, RACE.

Мутации (каждая применяется и откатывается; ожидаемо красные тесты):

- m1 — `laneFile.Pread` всегда читает `inner` (накопитель игнорируется):
  2.9, 2.13, 2.16;
- m2 — явные задания публикуют блоки (флаг «публикует» для всех): 2.10, 2.14;
- m3 — вытеснение не выполняется: 2.3, 2.14;
- m4 — вытесняется новейший блок вместо старейшего: 2.3, 2.14;
- m5 — бюджет не проверяется: 2.4;
- m6 — `retain` не сверяет размер файла: 2.5;
- m7 — строка `FETCH_WHOLE_LANE` пишется при каждом `release`: 2.6, 2.8;
- m8 — `finishLane`: последний вызов выигрывает: 2.6;
- m9 — уровень Info для любого `end`: 2.6;
- m10 — `expectFollowUp` не вызывается из ветви удержания (задача 1.4):
  2.15, 2.17;
- m11 — `expectFollowUp` не вызывается для отменённого требования (задача
  1.3): 2.16;
- m12 — отсрочка без повода (вооружается при каждом уходе ссылки): 2.7, 2.13;
- m13 — `open` нового требования всегда создаёт новый накопитель: 2.16;
- m14 — таймер отсрочки не разрушает накопитель: 2.7;
- m15 — `drop` не освобождает блоки: 2.8, 2.11;
- m16 — `closeAll` не вызывается в `Stop` (задача 1.5): 2.8;
- m17 — `laneFile` без `ReadCause`: 2.11;
- m18 — в `openWholeFileLane` добавлен `wholeFileOnDisk`: 2.20;
- m19 — задаче передаётся `lane == nil`: 2.13;
- m20 — `wrapLaneFile` открывает накопитель для файла без требования: 2.21;
- m21 — накопитель открывается в сборке `nowholefile`: 2.22 (OFF);
- m22 — `store` не считает чтения явных заданий: 2.14;
- m23 — `post` считается и до завершения задачи: 2.15;
- m24 — `off >= size` отвечает данными вместо `(0, io.EOF)`: 2.12;
- m25 — `wholeFileBlockRanges` не ограничен размером файла: 2.1.

## Group 3. Верификация и документация

- [ ] 3.1 FMT — пусто (по LF-копиям всех изменённых и новых `.go`-файлов).
- [ ] 3.2 BUILD — успех.
- [ ] 3.3 VET — без замечаний.
- [ ] 3.4 TEST — зелёные; `git diff --stat -- '*_test.go'` пуст, новый
  тестовый файл один (`fetch_lane_test.go`).
- [ ] 3.5 DET — зелёные (включая `AVScan*`, `Broken*`, `Hydrat*`, `Widen*`,
  `CancelHeld*`, `ConsumerGone*` — детектор, fail-fast, widening и удержание
  итерации 3 не задеты).
- [ ] 3.6 EVT — зелёные (применение событий с новыми сбросами).
- [ ] 3.7 OFF — зелёные (сборка `nowholefile`: задач нет, накопителя нет).
- [ ] 3.8 RACE — зелёные, 0 DATA_RACE.
- [ ] 3.9 `grep -n "openWholeFileLane\|expectFollowUp\|wrapLaneFile\|noteWholeFileLaneHeld\|dropWholeFileLane" pkg/cfprovider/fetch.go`
  — вызовы: `openWholeFileLane` 1, `expectFollowUp` 1, `wrapLaneFile` 2
  (`openFetchFile`, `fetchAggAnswer`), `noteWholeFileLaneHeld` 1
  (`readFetchPortioned`), `dropWholeFileLane` 1 (`markPlaceholderBroken`);
  `grep -n "dropWholeFileLane" pkg/cfprovider/events_apply.go` — 2;
  `grep -n "closeWholeFileLanes" pkg/cfprovider/provider.go` — 1 (в `Stop`);
  `grep -n "finishLane" pkg/cfprovider/fetch_wholefile.go` — 4 (`stopped`
  в defer, `skip`, `err`, `ok`);
  `grep -n "ReadCause() error" pkg/cfprovider/fetch_lane.go` — есть.
- [ ] 3.10 `grep -n "CfHydratePlaceholder\|\.Hydrate(\|StandardInfoOf\|StatOf\|wholeFileMu" pkg/cfprovider/fetch_lane.go`
  — пусто (накопитель не гидратирует, не опрашивает состояние и не берёт
  `wholeFileMu`); `grep -n "Getenv\|SPIKE\|RestartHydration(" pkg/cfprovider/fetch_lane.go`
  — пусто; `grep -rn "SPIKE\|AGIO_SPIKE" pkg/cfprovider/ cmd/` — пусто.
- [ ] 3.11 `grep -c "FETCH_WHOLE_LANE" pkg/cfprovider/*.go` — сборка записи
  только в `fetch_lane.go`; `git diff -- pkg/cfprovider/fetch_wholefile_test.go pkg/cfprovider/avstall.go pkg/cfprovider/avstall_test.go`
  — пусто; новых `cli.*Flag` в cmd/clouddrive.go нет.
- [ ] 3.12 `git diff --stat -- cmd pkg/chunk pkg/fs pkg/vfs pkg/meta pkg/cfapi`
  — пусто; `go.mod` без `replace` и новых `require`.
- [ ] 3.13 `openspec validate fix-cfapi-whole-file-single-read --strict` — без
  ошибок и предупреждений (дельта содержит только ADDED-требования — от
  архивации невлитых дельт не зависит).
- [ ] 3.14 **Документация**: `docs/en/deployment/agio-drive-antivirus-exclusion.md`,
  раздел Limits. (а) В пункте «When the whole-file request has already been
  answered and the application …» после фрагмента «(1) after each completed
  request the platform asks again for a part of its range, and the requests
  still in flight when the last cancelled request is answered are rejected by
  the platform (`CfExecute: HRESULT 0x8007018e`, `FETCH_JOB … phase=failed`) —
  the data is already on disk, and later reads, memory-mapped views and edits
  of these ranges are served from disk without a request to the engine» перед
  «;» вставить (английский, как документ): «; neither the explicit requests of
  the whole-file task nor these repeated requests read the object storage
  again — for 60 seconds after the last held request the engine answers them
  from its in-memory copy of the file (`FETCH_WHOLE_LANE … post=<bytes> end=ok`
  in the serve log)». (б) Новым пунктом списка после того же пункта (перед «A
  file deleted or moved while the engine still watches its landing …»):
  «- A cold file opened with a whole-file request is read from the object
  storage once: while the request is answered and until the file is hydrated,
  the engine keeps the file in memory (up to 256 MiB per file and 256 MiB for
  all files together) and serves from that copy the explicit requests of the
  whole-file task, the requests repeated by the platform after a held
  cancellation and a repeated edit of the same file. The copy is never written
  to disk; it is released when the file is hydrated, or 60 seconds after the
  last request when the application closed the file before that. A file larger
  than 256 MiB is read twice except for its last 256 MiB: the part that did not
  fit the memory is requested from the storage again by the explicit requests.
  The serve log shows one `FETCH_WHOLE_LANE` line per file with the bytes read
  from the storage (`store=`), served from memory (`lane=`, `post=`) and
  dropped from memory (`evicted=`). A continuation of an interrupted
  hydration (see above) reads the storage again once the copy is released.»
  Числа 256 МиБ — по решению задачи 0.8; при ином потолке заменить в тексте.
  Проверка: `grep -c "FETCH_WHOLE_LANE" docs/en/deployment/agio-drive-antivirus-exclusion.md`
  — 2; `git diff <база> --stat -- docs/` — только этот файл.

## Group 4. Стенд-гейты приёмки (Windows 26300, Defender исключён)

Прод-сборка линии с change под приложением (Info-лог). Замена бинарника и
рестарт — оркестратор. Порог времени `T_max(S) = max(10 с, S / 1.6 МиБ/с)`:
16 МиБ → 10 с; 64 МиБ → 40 с; 256 МиБ → 160 с; 1 ГиБ → 640 с. Значения `size`:
4 МиБ = 4194304, 16 МиБ = 16777216, 64 МиБ = 67108864, 256 МиБ = 268435456,
1 ГиБ = 1073741824. Критерий однократного чтения — поля записи
`FETCH_WHOLE_LANE` за окно шага (она появляется при разрушении накопителя: не
позднее 60 с после `FETCH_WHOLE_FILE … result=ok`, если было удержание):
класс `size ≤ wholeFileLaneFileCap` — `store == size`, `evicted=0`; класс
`size > wholeFileLaneFileCap` — `store == 2 × size − wholeFileLaneFileCap`,
`evicted == size − wholeFileLaneFileCap`. Второй критерий — счёт GET стора по
файлу в `--verbose` (рецепт X0): один GET на блок 4 МиБ.

- [ ] 4.1 **G0 — гейты V2 без регрессии**: `gates-wholefile.ps1` (W1, W2a,
  W2b, W3, W4, W5a, W5b, W6, H1, H2) — все PASS; для W1, W2a, W2b —
  `FETCH_WHOLE_LANE` с `store == size`, `evicted=0`.
- [ ] 4.2 **G1 — правка холодного 4 МиБ** (W1): `Flush` ≤ 5 с, правка
  сохранена, `FETCH_WHOLE_FILE … result=ok`, `FETCH_WHOLE_LANE …
  size=4194304 store=4194304 evicted=0 end=ok`.
- [ ] 4.3 **G2 — правка холодных 16 и 64 МиБ**: `write-hang-observe.ps1
  -FileMiB 16|64`; `Flush` ≤ `T_max(S)`, правка сохранена, `store == size`,
  `evicted=0`.
- [ ] 4.4 **G3 — seq-mmap 16 МиБ ×3 и 64 МиБ**: `mmap-matrix.ps1 -SizesMiB
  16 -Flags 1048576`, `-SizesMiB 64 -Flags 1048576 -TimeoutSec 90`; время ≤
  `T_max(S)`, без 426, `alloc == size`, `store == size`.
- [ ] 4.5 **G4 — повторная правка после отмены требования (K25)**:
  `gates-wholefile2.ps1 -Only W5k` (холодный 256 МиБ, редактор убит на 12 с —
  в фазе ответа требования, повторная правка через 20 с). Оба `Check` — PASS;
  по файлу эпизода одна строка `FETCH_WHOLE_LANE … size=268435456
  store=268435456 evicted=0 end=ok` (первое требование — `end` этой же строки:
  накопитель переиспользован); Flush повторной правки ≤ 45 с (база v8 — 60,4 с;
  ожидание по оценке 15–25 с, число записать); записей `FETCH_WHOLE_RESUME …
  event=armed|trigger` по файлу нет.
- [ ] 4.6 **G5 — прерванная гидратация (W5ka, форма S1)**:
  `gates-wholefile2.ps1 -Only W5ka`. `Check` 1 и 2 — PASS, как на v8 (Flush
  ≤ 160 с, `allocEnd` 256 МиБ); `event=cancel-held` ≥ 1, `FETCH_WHOLE_FILE …
  result=ok` ×1, продолжения нет; по файлу одна строка `FETCH_WHOLE_LANE …
  store=268435456 evicted=0 end=ok` (Info, в пределах 60 с после `result=ok`);
  `FETCH_AV_STALL` по файлу — 0 (F1). Один прогон W5ka на ручном serve
  `--verbose`: число `GET chunks/…` по файлу за эпизод (первая правка +
  удержанные джобы + повторные запросы + повторная правка) = 64 — повторные
  запросы K20 хранилище не читают.
- [ ] 4.7 **G6 — seq-mmap 256 МиБ**: `mmap-matrix.ps1 -SizesMiB 256 -Flags
  1048576 -TimeoutSec 240`; время ≤ `T_max(S)`, без 426, `alloc == size`,
  `FETCH_WHOLE_FILE … result=ok`, `store == size`.
- [ ] 4.8 **G7 — правка холодного 1 ГиБ (класс крупнее потолка)**:
  `write-hang-observe.ps1 -FileMiB 1024 -MaxSec 900`; `store == 2147483648 −
  wholeFileLaneFileCap`, `evicted == 1073741824 − wholeFileLaneFileCap`.
  Исход операции — по X-D (задача 0.8): положительный — первая попытка без
  ошибки платформы; отрицательный — как W2 V2: либо первая попытка без
  ошибки, либо ошибка таймаута при гидратированном файле (`FETCH_WHOLE_FILE …
  result=ok`) и успешная повторная правка.
- [ ] 4.9 **G8 — рабочее mmap без ложной гидратации** (W5a/W5b):
  `mmap-matrix.ps1 -SizesMiB 16,256 -Flags 0 -TimeoutSec 120`; время ≤ база +
  1 с (16 МиБ — 1.5 с, 256 МиБ — 25.9 с), ни одной записи `FETCH_WHOLE_FILE …
  result=ok|err` и `HYDRATE_SUMMARY` по файлу (в `--verbose` —
  `FETCH_WHOLE_LANE … lane=0 post=0 end=skip`, без отсрочки).
- [ ] 4.10 **G9 — вне требования**: чтение 64 КиБ холодного 1 ГиБ —
  ranged-джобы, свободное место тома уменьшилось менее чем на четверть, ни
  одной `FETCH_WHOLE_LANE`; CLI-гидрация H1/H2 (`ab-hydrate-test.ps1`) без
  изменений; `clouddrive hash` после правки изменился (выгрузка доведена).
- [ ] 4.11 **G10 — нет шторма, утечки и роста памяти**: 100 правок холодных
  файлов ≤ 16 МиБ подряд — одна `FETCH_WHOLE_LANE` на файл, ни одной
  `result=drop`; рабочая группа serve и число горутин (`[progress] queue:`/
  HandleCount) через 60 с после последней задачи — в пределах ±10 % от замера
  до серии. Память при 256 МиБ (X-M на реальной сборке): пик PrivateBytes
  serve за правку ≤ база + 2 × 256 МиБ + 64 МиБ и возврат к базе + 64 МиБ в
  пределах 120 с после строки `FETCH_WHOLE_LANE`; иначе — потолок понижается
  по решению 0.8 (одна константа, текст задачи 3.14) и G2–G6 повторяются.
- [ ] 4.12 **G11 — регрессии продолжения и F1**:
  `gates-wholefile2.ps1 -Only W2c,W7c,W8s1,W8s2,W9,W3r`, s12, s11 и головы
  W5kaM/W5kaL/W5kaR — как на v8 (K26: W8s1 1042 мс при лимите 1000 — известное
  отклонение порога, поведением не считается); `FETCH_AV_STALL` только по
  настоящим парам S12, clause `avStall=0` PASS; по файлам без удержания строк
  `FETCH_WHOLE_LANE` с отсрочкой нет (`post=0`).

## Definition of Done

- [ ] `GOWORK=off CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .` — успех.
- [ ] `GOWORK=off CGO_ENABLED=0 go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...` — без замечаний.
- [ ] `GOWORK=off CGO_ENABLED=0 go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/` — зелёные.
- [ ] DET, EVT, OFF, RACE — зелёные; gofmt по LF-копиям изменённых `.go`-файлов — пусто.
- [ ] `golangci-lint run --build-tags cfapionly,nosqlite,nogspt,nogateway,nowebdav --new-from-rev=<база> ./pkg/cfapi/... ./pkg/cfprovider/...` — без замечаний.
- [ ] Существующие тесты зелёные без правок (fetch_test.go, fetch_run_test.go,
  fetch_diagnostics_test.go, fetchagg_test.go, fetch_onthefly_test.go,
  fetch_widen_test.go, fetch_lanes*_test.go, hydrate_explicit_test.go,
  fetch_broken_test.go, fetch_wholefile_test.go, fetch_wholefile_off_test.go,
  avstall_test.go, avstall_land_test.go, events_apply_test.go,
  pkg/cfapi/*_test.go); `git diff -- '*_test.go'` — пусто, новый файл один,
  с лицензионным заголовком и `//go:build windows`.
- [ ] Мутации m1–m25 дают красные тесты из списка группы 2.
- [ ] На пути ответа FETCH_DATA нет синхронных state-запросов при открытом
  накопителе (тест 2.20); воркеры FETCH_DATA не вызывают
  `CfHydratePlaceholder` (3.10); детектор AV-stall и удержание отмены не
  изменены (3.11); переключателя спайка в линии нет (3.10).
- [ ] Память: сумма удержаний накопителей ≤ `wholeFileLaneBudget`, после задач
  и отсрочек `used` реестра равен 0 (тесты 2.3, 2.7, 2.8, 2.23, гейт 4.11).
- [ ] Исходы стенд-экспериментов группы 0 записаны в design.md; потолок и
  отсрочка приняты (задача 0.8); гейты G0–G11 пройдены на прод-сборке.
- [ ] `openspec validate fix-cfapi-whole-file-single-read --strict` — без
  ошибок и предупреждений.

## Workflow follow-up

- Архивация change — после реализации и гейтов; дельта содержит только
  ADDED-требования и не зависит от архивации невлитых дельт V2, резюма и F1.
- При положительном X-A (задача 0.8) — вопрос владельцу об отдельном change
  «конвейер» для файлов крупнее потолка (design.md «Rejected Contours», F6).
