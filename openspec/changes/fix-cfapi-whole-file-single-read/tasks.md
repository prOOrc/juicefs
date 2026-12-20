# Tasks: fix-cfapi-whole-file-single-read

Обозначения: `[НОВЫЙ]` — файл, тип или функция, которых в репозитории нет.
Строки кода — по линии @1fc0a186 (worktree `feature/fix-cfapi-followups`); код
change не начат — только артефакты. Перед применением исполнитель сверяет
якоря по именам функций (`serveFetchJob` :541, `fetchOrRead` :1139,
`readFetch` :1210, `readFetchPortioned` :1382, `scheduleWholeFileHydration`
:281, `enqueueWholeFileTask` :318, `wholeFileDone` :359,
`runWholeFileHydrate` :610, `Hydrate` hydration.go:421, `hydrateExplicit`
:482, `hydrateRanges` :526, `rangeHydrator` :596, `defaultHydrateRange`
:603, `New` provider.go:435, `Stop` :883). Спайк-патч режима `schedule` в
линию не вливается: его единственный вызов (`scheduleWholeFileHydration` до
`fetchOrRead`) заменяется механизмом задач 1.1–1.6.

Невлитые дельты, которых эта дельта не касается: `add-fetch-aggregator`,
`add-fetch-priority-lanes`, `add-explicit-hydration-high`,
`add-fetch-worker-release-antihang`, `fix-cfapi-fetch-fail-fast`,
`fix-cfapi-av-scan-stall`, `fix-cfapi-dehydrate-lazy-open`,
`fix-cfapi-cancel-key-aliasing`,
`fix-cfapi-backoff-after-interrupted-hydration`,
`fix-cfapi-avstall-reject-after-hold` (F1). Дельта change содержит ADDED-,
MODIFIED- и REMOVED-требования только к заголовкам дельт
`fix-cfapi-write-cold-placeholder` (V2) и `fix-cfapi-whole-file-resume`.
Новый `.go`-файл начинается лицензионным заголовком Apache 2.0 (как
pkg/cfprovider/fetch_wholefile.go:1-18) и строками `//go:build windows` /
`// +build windows`; в новом тестовом файле пакета cfprovider — комментарий
`// mutate_test_job_number: N`. Занятые значения по grep
`mutate_test_job_number:` по pkg на линии 1fc0a186: 1, 2, 4–12, 14, 16, 23–25,
27–30, 32, 40, 41, 50, 60–65; change использует 70 — перед применением
исполнитель повторяет grep. Комментарии — на русском, фигурные скобки всегда,
без env-переключателей и новых флагов.

Один коммит кода с тестами (группы 1–3); артефакты change и правка docs —
отдельные коммиты. Группа 0 (стенд) выполнена до группы 1 (0.1–0.8 отмечены):
её исходы поменяли решение change — реализуется порядок «запрос гидратации
предшествует первому `TransferData`», накопитель и конвейер не реализуются
(design.md «Стенд-эксперименты», «Решение»; «Rejected Contours»).

Команды проверки (общие):

```text
TAGS  = cfapionly,nosqlite,nogspt,nogateway,nowebdav
BUILD : GOWORK=off CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .
VET   : GOWORK=off CGO_ENABLED=0 go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...
TEST  : GOWORK=off CGO_ENABLED=0 go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/
DET   : GOWORK=off CGO_ENABLED=0 go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'WholeFile|Early|FetchDataCallback|Hydrat|Issued|Widen|OnTheFly|FetchDiag|Broken|AVScan|CancelHeld|CancelNotHeld|ConsumerGone|FetchRejectedTerminal' -count=1 ./pkg/cfapi/ ./pkg/cfprovider/
EVT   : GOWORK=off CGO_ENABLED=0 go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -run 'Events|Apply' -count=1 ./pkg/cfprovider/
OFF   : GOWORK=off CGO_ENABLED=0 go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav,nowholefile -run 'WholeFile|CancelHeld' -count=1 ./pkg/cfprovider/
RACE  : GOWORK=off CGO_ENABLED=1 go test -race -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -gcflags=all=-d=checkptr=0 -run 'WholeFile|Early|Hydrat|Widen|CancelHeld' -count=3 ./pkg/cfprovider/   (при доступном CGO; иначе DET)
FMT   : gofmt по LF-копиям изменённых .go-файлов — пусто (дерево CRLF: gofmt считает CR отличием). Рецепт: для каждого файла из `git status --porcelain -- '*.go'` выполнить `tr -d '\r' < FILE | gofmt -l` — вывод пуст.
LINT  : golangci-lint run --build-tags cfapionly,nosqlite,nogspt,nogateway,nowebdav --new-from-rev=<база> ./pkg/cfapi/... ./pkg/cfprovider/...   (база — коммит линии 1fc0a186)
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

## Group 1. Реализация — порядок «запрос гидратации до первого TransferData»

- [x] 1.1 pkg/cfprovider/fetch_wholefile.go — константы и события (тексты —
  design.md «Key Code Blocks», «константы рукопожатия»):
  `DefaultWholeFileIssueWait = 2 * time.Second`, `wholeFileIssueGrace =
  50 * time.Millisecond` с док-комментариями (числа — по X-A: выдача перекрыта
  чтением первой порции 0,74–1,13 с; предел ниже дедлайна первого байта
  `DefaultFetchFirstByteTimeout`); события `wholeFileEarlyIssued` …
  `wholeFileEarlyWithdrawn`. Файлы: pkg/cfprovider/fetch_wholefile.go.
  Проверка: BUILD, VET.
      Результат (20.12, ревью APPROVED): константы и семь событий в
      pkg/cfprovider/fetch_wholefile.go; BUILD, VET зелёные (13:59); тексты
      событий — золотник TestWholeFileEarlyText (2.3).
- [x] 1.2 pkg/cfprovider/hydration.go — рукопожатие веера: интерфейс
  `hydrateGate` (`tryIssue`, `resolvedCh`, `issued`) и сентинелл
  `errWholeFileWithdrawn`; общее тело `hydrate(path, gate)` (из `Hydrate`,
  :421-448), `HydrateIssued(path, gate)`; `hydrateExplicit` (:482-519) —
  параметр `gate`, после веера и снятия сессии
  `errors.Is(herr, errWholeFileWithdrawn)` → Debug-запись и возврат без
  `HYDRATE_SUMMARY`; `hydrateRanges` (:526-545) — параметр `gate`: поддиапазоны,
  кроме первого, ждут `gate.resolvedCh()` либо `ectx.Done()` и при
  `!gate.issued()` вызова не делают; хук `gate.tryIssue` — только у поддиапазона
  `rngs[0]`; `rangeHydrator(hook func() error)` (:596-601) и
  `defaultHydrateRangeIssued(path, off, length, hook)` (:603-615) — hook
  последней инструкцией перед `CfHydratePlaceholder` (для точки подмены — перед
  вызовом `s.hydratePlaceholder`), ошибка hook — возврат без вызова;
  `defaultHydrateRange` — вызов с `nil`. `Hydrate`, `HydrateRanges`,
  `ReadHydrated`, `HydrateHandle.Range` передают `nil` — поведение и записи без
  изменений. Файлы: pkg/cfprovider/hydration.go. Проверка: BUILD, VET, TEST.
      Результат (20.12): hydration.go — hydrateGate, errWholeFileWithdrawn,
      hydrate/HydrateIssued/hydrateExplicit/hydrateRanges, rangeHydrator,
      defaultHydrateRangeIssued; hook только у rngs[0], остальные
      поддиапазоны ждут resolvedCh() либо ectx.Done(). Тесты 2.24–2.26
      зелёные; BUILD, VET, TEST зелёные.
- [x] 1.3 pkg/cfprovider/fetch_wholefile.go — рукопожатие и постановка
  (design.md «Key Code Blocks», «рукопожатие»): тип `wholeFileHandshake`
  (`fileID`, `size`, `early`, `mu`, `issued`, `done`, `err`, `withdrawn`,
  `resolved`; `newWholeFileHandshake`, `tryIssue`, `issued`, `finish`,
  `claim`, `outcome`, `resolvedCh` — реализует `hydrateGate`), тип
  `wholeFileGate` (`await`, `release`), `awaitWholeFileIssued` (часы
  `p.clock`), `awaitWholeFileIssueGrace`, `startWholeFileEarlyHydration`
  (гварды, `onTheFlyPathOf`, `logWholeFileEarly`), `enqueueWholeFileEarlyTask`
  (дедуп по размеру, замена отозванной записи, `declined
  reason=inflight|size-mismatch|queue-full`, строка F1
  `delete(p.wholeFileCancelHeld, …)`), `finishWholeFileEarly`,
  `releaseWholeFileHandshake` (по identity), `logWholeFileEarly`,
  `fetchWholeFileEarlyText` (ключи `reason`, `waited` — по событию). Порядок
  замков: `wholeFileMu → wholeFileHandshake.mu` — только чтение `outcome` под
  реестром в `enqueueWholeFileEarlyTask`; `h.mu` — листовой. Проверка: BUILD,
  VET, RACE.
      Результат (20.12): реализовано; отклонения от KCB внесены в design.md —
      поле выдачи называется issuedFlag (имя issued занято методом интерфейса
      hydrateGate); по ревью добавлено: ветка «задача завершилась без выдачи»
      функции finishWholeFileEarly снимает запись реестра по identity (тест
      2.8), awaitWholeFileIssued различает withdrawn и done
      (TestFetchWholeFileEarlyDedupWaitWithdrawnEvent). RACE ×3 — 0
      DATA_RACE.
- [x] 1.4 pkg/cfprovider/fetch_wholefile.go — задача (design.md «Key Code
  Blocks», «ранняя задача»): поле `wholeFileTask.handshake`;
  `enqueueWholeFileTask` (:318-355) — запись
  `newWholeFileHandshake(job.FileID, job.FileSize, false)` в задаче и в реестре,
  сигнатура, возврат и записи не меняются; `wholeFileDone(fileID, hs)`
  (:359-363) — снятие по identity, `nil` — по ключу, как прежде;
  `runWholeFileHydrate` (:610-675) — `defer p.wholeFileDone(t.fileID,
  t.handshake)`, dispatch ранней задачи, хвост результата (:631-674) вынесен в
  `concludeWholeFileHydrate(t, waited, dur, err)` чистым переносом;
  `runWholeFileEarlyHydrate` (Stop до взятия, отозванная задача,
  `hydrateWholeFileIssued`, `errWholeFileWithdrawn` — без строки
  `FETCH_WHOLE_FILE`); `hydrateWholeFileIssued(path, gate)` (хранилище с
  `HydrateIssued` — оно; иначе — `tryIssue` перед `p.store.Hydrate`). Литералы
  задач в существующих тестах (`handshake == nil`) — путь прежний. Файлы:
  pkg/cfprovider/fetch_wholefile.go. Проверка: BUILD, VET, TEST.
      Результат (20.12): wholeFileTask.handshake, wholeFileDone по identity,
      concludeWholeFileHydrate, runWholeFileEarlyHydrate,
      hydrateWholeFileIssued; тесты 2.7–2.10, 2.19, 2.20, 2.22 зелёные.
- [x] 1.5 pkg/cfprovider/provider.go: поле `wholeFileIssueWait time.Duration`
  (рядом с `fetchFirstByteTimeout`, :199; тип значения `wholeFileInflight` —
  `*wholeFileHandshake`, :116); в `New` (:470) — `wholeFileIssueWait:
  DefaultWholeFileIssueWait`. `Stop` (:883-935) без изменений. Файлы:
  pkg/cfprovider/provider.go. Проверка: BUILD, VET, TEST.
      Результат (20.12): provider.go — поле wholeFileIssueWait, тип
      wholeFileInflight, значение по умолчанию в New; тест 2.1 зелёный.
- [x] 1.6 pkg/cfprovider/fetch.go (design.md «Key Code Blocks», «fetch.go —
  встраивание»): (а) `serveFetchJob`, после блока widening (:704) и до
  `fetchOrRead` (:707): `gate := p.startWholeFileEarlyHydration(job, sess,
  jctx, broken)`; сразу после возврата `fetchOrRead` — `gate.release()`;
  (б) параметр `gate *wholeFileGate` в `fetchOrRead` (:1139), `readFetch`
  (:1210), `readFetchPortioned` (:1382); (в) три точки `gate.await()` — до
  возврата ответа агрегатора (:1153), до возврата успеха монолита (:1358), до
  первого `store.TransferData` (:1488, `delivered == 0`); после ожидания —
  перепроверка `run.isAbandoned()` и `job.Cancel.Load()` теми же ветками, что в
  соседних точках; все три — внутри `fetchOrRead`, до `stopClockIfActive`
  (:718); (г) пост-ответная ветка (:888-897): `if
  !p.finishWholeFileEarly(job, gate) { p.scheduleWholeFileHydration(job) }`;
  док-комментарий `serveFetchJob` (:534-540) дополнить абзацем о ранней задаче.
  Файлы: pkg/cfprovider/fetch.go. Проверка: BUILD, VET, TEST, DET.
      Результат (20.12, проверка 3.9): fetch.go — старт ранней задачи :722,
      gate.release() :726, три точки gate.await() — :1186 (агрегатор), :1410
      (монолит), :1557 (порции), каждая с перепроверкой abandon и отмены,
      finishWholeFileEarly :913. Перепроверка отмены в точке агрегатора
      добавлена по ревью (тесты …AggregatorCancelDuringWait и др.). BUILD,
      VET, TEST, DET зелёные.
- [x] 1.7 pkg/cfprovider/fetch_test.go, `newFetchTestProvider` (:137-152): одна
  строка `p.wholeFileIssueWait = 0` с комментарием «порядок линии: тесты
  постановки после ответа проверяют откат (change
  fix-cfapi-whole-file-single-read)». Файлы: pkg/cfprovider/fetch_test.go.
  Проверка: TEST.
      Результат (20.12): fetch_test.go — одна строка p.wholeFileIssueWait = 0
      с комментарием; TEST зелёный.

## Group 2. Тесты — порядок «до ответа»

pkg/cfprovider/fetch_wholefile_early_test.go `[НОВЫЙ]` (`// mutate_test_job_number: 70`).
Харнесс — newFetchTestProvider/fetchJob/fakeFetchBackend (fileHook, onRead)/
waitFor (fetch_test.go), wholeFileJob/wholeFileStoreSet/wholeFileLogCapture/
wholeFileLogRecords/wholeFileLogLevels/requireWholeFileHydration/
wholeFileRunAsync/wholeFileDrain/cancelHoldJob (fetch_wholefile_test.go),
fakeStore (placeholders_test.go), newExplicitStore (hydrate_explicit_test.go),
standardOfCallsSnapshot (fetch_onthefly_test.go), newFakeClock (ingest_test.go:
общий канал таймеров — один `advance` одно срабатывание; часы abandon
`fetchRun` — реальное время), avRejectStore (avstall_test.go), харнесс
наблюдения посадки (avstall_land_test.go) — только для 2.22. `[НОВЫЙ]` помощник
`newWholeFileEarlyProvider(t, size)`: провайдер `newFetchTestProvider` с
`p.wholeFileIssueWait = DefaultWholeFileIssueWait`, `p.clock = newFakeClock` и
хранилищем, удерживающим `Hydrate` до команды теста; исполнитель ранней задачи
запускается тестом явно — момент выдачи задаёт тест. Тесты, которым нужна
задача «весь файл», начинаются с `requireWholeFileHydration(t)`; 2.23
выполняется только в сборке `nowholefile`. Имена тестов = `Verified-by`
дельта-спеки:

- [x] 2.1 `TestWholeFileEarlySpecConstants` — литералы:
  `DefaultWholeFileIssueWait == 2*time.Second`, `wholeFileIssueGrace ==
  50*time.Millisecond`; `New` даёт `wholeFileIssueWait == DefaultWholeFileIssueWait`.
      Результат: TestWholeFileEarlySpecConstants — зелёный.
- [x] 2.2 `TestWholeFileEarlyHandshakeTransitions` — таблица переходов:
  выдача → успех; `finish` с ошибкой без выдачи; `claim` → `tryIssue` возвращает
  `errWholeFileWithdrawn`; `tryIssue` при состоявшейся выдаче, затем таймаут —
  `claim` возвращает истину без отзыва; повторные `finish`/`tryIssue`/`claim`
  идемпотентны; канал `resolved` закрывается один раз (первый переход из
  ожидания). `finishWholeFileEarly` решает по состоянию рукопожатия: снятый
  снимок ожидания при состоявшейся выдаче не даёт задачу отката.
  `releaseWholeFileHandshake` и `wholeFileDone` снимают только свою запись;
  nil-карта — no-op.
      Результат: TestWholeFileEarlyHandshakeTransitions — зелёный.
- [x] 2.3 `TestWholeFileEarlyText` — дословные тексты семи событий, ключи
  `reason=` и `waited=` по событию, уровни (Info для `timeout`, прочие Debug).
      Результат: TestWholeFileEarlyText — зелёный.
- [x] 2.4 `TestFetchWholeFileEarlyIssuedBeforeFirstTransfer` — 24 МиБ (три
  порции) и 1 МиБ (монолит): уведомление записано раньше первого
  `TransferData`; до `advance(wholeFileIssueGrace)` `TransferData` с данными
  нет; порций три, данные байт-в-байт равны backend; вторая и третья порции
  без продвижения часов; `RestartHydration` не вызывался; счётчик
  `StandardInfoOf` хранилища равен нулю, замеров посадки не было; одна запись
  `FETCH_WHOLE_FILE … result=ok waited=0ms`, одна `HYDRATE_SUMMARY` с
  `jobs=0`.
      Результат: TestFetchWholeFileEarlyIssuedBeforeFirstTransfer (порции 24
      МиБ и монолит 1 МиБ) — зелёный; -race -count=5 зелёный. Точка
      агрегатора закрыта по ревью:
      TestFetchWholeFileEarlyAggregatorIssuedBeforeFirstTransfer.
- [x] 2.5 `TestFetchWholeFileEarlyNoSyncIOInWorker` — при незавершённом
  `Hydrate` исполнителя счётчики `StandardInfoOf` и `StatOf` хранилища не
  выросли до возврата `serveFetchJob`; `Hydrate` вызван не горутиной ответа:
  ответ возвращён, пока хранилище держит вызов заблокированным.
      Результат: TestFetchWholeFileEarlyNoSyncIOInWorker — зелёный.
- [x] 2.6 `TestFetchWholeFileEarlyWaitTimeoutFallsBack` — исполнители не
  запущены: первая порция прочитана из backend до истечения срока (счётчик
  `Pread` до `advance`), после `advance(DefaultWholeFileIssueWait)` — Info-запись
  `FETCH_WHOLE_EARLY fileID=<F> path=<путь> size=<размер> event=timeout
  waited=2000ms`, ответ без ошибки, ранняя задача снята с реестра, после
  ответа в `wholeFileCh` одна задача порядка линии.
      Результат: TestFetchWholeFileEarlyWaitTimeoutFallsBack — зелёный; по
      ревью ожидание взведённого таймера сделано детерминированным
      (earlyIssueClock), real-Sleep из утверждений убран. Агрегатор:
      TestFetchWholeFileEarlyAggregatorWaitTimeoutFallsBack.
- [x] 2.7 `TestFetchWholeFileEarlyFallbackAfterAnswer` — откат доведён: задача
  отката выполняет пять замеров (`advance(wholeFileSettlePoll)` ×5) и вызывает
  `Hydrate`, `result=ok`; исполнитель, запущенный позже с отозванной ранней
  задачей, `Hydrate` не вызывает (`event=withdrawn`); позднее завершение
  отозванной задачи не снимает запись задачи отката.
      Результат: TestFetchWholeFileEarlyFallbackAfterAnswer — зелёный.
- [x] 2.8 `TestFetchWholeFileEarlyDoneWithoutIssue` — хранилище завершило
  `HydrateIssued` успехом без уведомления (файл уже гидратирован): путь ответа
  продолжен сразу, Debug-запись `event=done`, после ответа поставлена задача
  порядка линии.
      Результат: TestFetchWholeFileEarlyDoneWithoutIssue — зелёный; тест
      вскрыл окно реестра (постановка отката пропускала файл) — правка
      finishWholeFileEarly (1.3).
- [x] 2.9 `TestFetchWholeFileEarlySingleLinePerFile` — два подслучая: ранняя
  задача завершила `Hydrate` до конца ответа и после него; в обоих задача после
  ответа не ставится, в логе одна запись `result=ok` и один `Hydrate`.
      Результат: TestFetchWholeFileEarlySingleLinePerFile (до и после ответа)
      — зелёный.
- [x] 2.10 `TestFetchWholeFileEarlyTaskOutlivesAnswer` — ответ завершён,
  `Hydrate` не вернулся: задача числится в работе, записей `event=timeout` и
  `event=withdrawn` нет; после возврата `Hydrate` — одна запись `result=ok`,
  реестр пуст.
      Результат: TestFetchWholeFileEarlyTaskOutlivesAnswer — зелёный.
- [x] 2.11 `TestFetchWholeFileEarlyDedup` — десять требований файла при живой
  ранней задаче: одна задача, один `Hydrate`, девять Debug-записей `event=dedup`,
  одна запись `FETCH_WHOLE_FILE`.
      Результат: TestFetchWholeFileEarlyDedup — зелёный.
- [x] 2.12 `TestFetchWholeFileEarlyInflightOtherTaskNoWait` — у файла задача
  отката либо продолжения, либо запись с иным `FileSize`: требование отвечено
  без ожидания (без `advance`), новая задача не ставится, Debug-запись
  `event=declined reason=inflight` либо `reason=size-mismatch`; запись
  отозванной ранней задачи заменяется новой.
      Результат: TestFetchWholeFileEarlyInflightOtherTaskNoWait (inflight,
      size-mismatch, замена отозванной записи) — зелёный.
- [x] 2.13 `TestFetchWholeFileEarlyConcurrentRequirements` — шесть требований
  одного файла одновременно (`-race`): все ответы байт-в-байт равны backend,
  задача одна, `Hydrate` один, после задач реестр пуст.
      Результат: TestFetchWholeFileEarlyConcurrentRequirements (шесть
      требований) — зелёный, -race -count=3 зелёный.
- [x] 2.14 `TestFetchWholeFileEarlyQueueFullFallsBack` — канал `wholeFileCh`
  полон: ранняя задача не ставится, ответ без ожидания, Debug-запись
  `event=declined reason=queue-full`, запись `FETCH_WHOLE_FILE result=drop` не
  пишется; после ответа порядок линии даёт `result=drop reason=queue-full`.
      Результат: TestFetchWholeFileEarlyQueueFullFallsBack — зелёный.
- [x] 2.15 `TestFetchWholeFileEarlyNotStartedOutsideScope` — требование в
  активной сессии, с флагом explicit, с меткой «битый», отменённое до начала
  обслуживания, ranged-джоба: ранняя задача не ставится, ожидания нет, записей
  `FETCH_WHOLE_EARLY` нет.
      Результат: TestFetchWholeFileEarlyNotStartedOutsideScope (пять
      подслучаев) — зелёный.
- [x] 2.16 `TestFetchWholeFileEarlyCancelBeforeIssue` — флаг отмены выставлен,
  пока путь ответа ждёт уведомление: ответ — `StatusCloudFileRequestCanceled` на
  всё задание без `TransferData` с данными; ранняя задача отозвана, `Hydrate` не
  вызван.
      Результат: TestFetchWholeFileEarlyCancelBeforeIssue — зелёный.
      Агрегатор: TestFetchWholeFileEarlyAggregatorCancelDuringWait.
- [x] 2.17 `TestFetchWholeFileEarlyCancelAfterIssue` — запрос выдан, отмена
  выставлена до доставки первой порции: ответ отменой на всё задание; `Hydrate`
  вернул код отмены: Warn-запись `result=err`, Debug-запись `av-stall:
  whole-file hydration canceled, event suppressed`, `event=armed`, событий
  `FETCH_AV_STALL` нет.
      Результат: TestFetchWholeFileEarlyCancelAfterIssue — зелёный.
- [x] 2.18 `TestFetchWholeFileEarlyBackendFailureMidAnswer` — первая порция
  доставлена, чтение второй вернуло ошибку, `Hydrate` ранней задачи вернул
  ошибку без кода отмены: ответ — код отказа на остаток `[off+delivered,
  off+len)`; ровно одна Warn-запись `result=err` с `waited=0ms`; отметки нет;
  событий `FETCH_AV_STALL` нет; задача снята с учёта.
      Результат: TestFetchWholeFileEarlyBackendFailureMidAnswer — зелёный.
- [x] 2.19 `TestFetchWholeFileEarlyHydrateRejectAfterIssue` —
  `CfHydratePlaceholder` ранней задачи вернул `0x8007017C` до конца успешного
  ответа: Warn-запись `result=err`, после ответа одна задача отката, доведённая
  до `result=ok` и (второй подслучай) `result=skip`; две записи
  `FETCH_WHOLE_FILE`; событий `FETCH_AV_STALL` нет.
      Результат: TestFetchWholeFileEarlyHydrateRejectAfterIssue (откат до ok
      и до skip) — зелёный.
- [x] 2.20 `TestFetchWholeFileEarlyFileGoneDuringAnswer` — `Hydrate` ранней
  задачи вернул ошибку без кода отмены (файл удалён): Warn-запись
  `result=err`, отметка снята, событий `FETCH_AV_STALL` нет, задача снята с
  учёта.
      Результат: TestFetchWholeFileEarlyFileGoneDuringAnswer — зелёный.
- [x] 2.21 `TestFetchWholeFileEarlyStopDuringWait` — контекст задания отменён,
  пока путь ответа ждёт уведомление: Debug-запись `event=stopped`, ранняя
  задача отозвана, `Stop` завершился в пределах `stopWait`, `Hydrate` после
  остановки не вызван.
      Результат: TestFetchWholeFileEarlyStopDuringWait — зелёный. Агрегатор:
      TestFetchWholeFileEarlyAggregatorAbandonDuringWait.
- [x] 2.22 `TestFetchWholeFileEarlyFailedAfterAnswerEvent` — ранняя задача
  отказалась без кода отмены после успешного ответа при живом наблюдении
  детектора: событие `FETCH_AV_STALL` с `basis=whole-file-hydration-failed`,
  как у задачи линии; до конца успешного ответа тот же отказ события не даёт.
      Результат: TestFetchWholeFileEarlyFailedAfterAnswerEvent (до и после
      ответа) — зелёный.
- [x] 2.23 `TestFetchWholeFileEarlyDisabledByBuildTag` — в
  fetch_wholefile_off_test.go, только сборка `nowholefile`: при любом сроке
  ожидания ранняя задача не ставится, ожидания и записей `FETCH_WHOLE_EARLY`
  нет, после ответа — `result=drop reason=disabled-by-build-tag`.
      Результат: TestFetchWholeFileEarlyDisabledByBuildTag (сборка
      nowholefile, два срока ожидания) — зелёный (OFF).
- [x] 2.24 `TestHydrateIssuedSignalsBeforePlaceholderCall` — в
  hydrate_explicit_test.go: `newExplicitStore` с хуком `hydratePlaceholder`,
  пишущим порядок событий: уведомление (`tryIssue`) вызвано один раз и до
  вызова хука поддиапазона с нулевым смещением; поддиапазоны с иным смещением
  уведомление не вызывают; файл уже гидратирован либо размер не измерен —
  уведомления и вызова нет, `HYDRATE_SUMMARY` с `jobs=0`.
      Результат: TestHydrateIssuedSignalsBeforePlaceholderCall — зелёный.
- [x] 2.25 `TestHydrateIssuedWithdrawnSkipsPlatformCall` — gate отозван до
  вызова: `CfHydratePlaceholder` (хук) не вызван, `HYDRATE_SUMMARY` не
  записана, `HydrateIssued` вернул `errWholeFileWithdrawn`; `Hydrate` с
  `nil`-gate — без изменений (сводка есть).
      Результат: TestHydrateIssuedWithdrawnSkipsPlatformCall — зелёный.
- [x] 2.26 `TestHydrateIssuedSiblingRangesWaitForFirst` — хук задерживает
  первый поддиапазон: до его входа ни один другой в вызов не входит, после —
  входят все; отказ первого до входа — остальные вызова не делают,
  `HydrateIssued` вернул ошибку первого.
      Результат: TestHydrateIssuedSiblingRangesWaitForFirst — зелёный.
- [x] 2.27 Комментарии в pkg/cfprovider/fetch_wholefile_test.go (ожидания не
  меняются): у `newFetchTestProvider`-зависимых тестов порядка линии
  (`TestFetchWholeFileSchedulesExplicitHydration`, `TestFetchWholeFileSingleFlight`,
  `TestFetchWholeFileNotScheduledOutsideScope`, `TestFetchWholeFileQueueFullDrops`,
  `TestFetchWholeFileSettleReaderLanded`, `TestFetchWholeFileSettleNoLanding`,
  `TestFetchWholeFileNoSyncIOOnAnswerPath`) — по одной строке «срок ожидания 0:
  проверяет откат/порядок линии (change fix-cfapi-whole-file-single-read)».
      Результат: по одной строке-комментарию у семи тестов порядка линии;
      проверка 3.4 (diff только комментарии) — пусто.

Проверка: DET, TEST, OFF, RACE.

Мутации (каждая применяется и откатывается; ожидаемо красные тесты):

- m1 — `startWholeFileEarlyHydration` всегда возвращает nil (ранняя задача не
  ставится): 2.4, 2.6, 2.9, 2.11;
- m2 — отметка выдачи ставится горутиной ответа (`tryIssue` вызывается в
  `startWholeFileEarlyHydration`): 2.4, 2.5;
- m3 — `tryIssue` вызывается после вызова платформы: 2.24, 2.4;
- m4 — `tryIssue` не проверяет отзыв: 2.2, 2.7, 2.25;
- m5 — `claim` не снимает запись реестра: 2.6, 2.7, 2.12;
- m6 — `wholeFileDone` снимает по ключу без сверки identity: 2.2, 2.7;
- m7 — пост-ответная ветка ставит задачу безусловно: 2.9, 2.4;
- m8 — `finishWholeFileEarly` возвращает истину при `done && err`: 2.19;
- m9 — `finishWholeFileEarly` решает по снимку ожидания, а не по
  `outcome()`: 2.2;
- m10 — запас `wholeFileIssueGrace` убран: 2.4;
- m11 — ожидание стоит до чтения backend (последовательный старт): 2.6;
- m12 — отмена не перепроверяется после ожидания: 2.16, 2.17;
- m13 — дедуп отключён (каждому требованию — новая задача): 2.11, 2.13;
- m14 — запись задачи иного рода считается дедупликацией: 2.12;
- m15 — хук передаётся каждому поддиапазону веера: 2.24, 2.26;
- m16 — остальные поддиапазоны не ждут входа первого: 2.26;
- m17 — отзыв до вызова пишет `HYDRATE_SUMMARY` либо ранняя задача вызывает
  `Hydrate` после отзыва: 2.25, 2.7;
- m18 — ранняя задача ставится в сборке `nowholefile`: 2.23 (OFF);
- m19 — `New` даёт `wholeFileIssueWait` 0: 2.1;
- m20 — ранняя задача ставится вне требования (сессия, explicit, ranged,
  метка «битый»): 2.15;
- m21 — ранняя задача выполняет `wholeFileSettle`: 2.4, 2.9;
- m22 — ранняя задача не проходит общий хвост (нет
  `noteAVScanHydrateFailed`): 2.22;
- m23 — отказ ранней постановки пишет `FETCH_WHOLE_FILE result=drop`: 2.14;
- m24 — `ctx.Done()` не прерывает ожидание: 2.21;
- m25 — `timeout` пишется уровнем Debug: 2.3, 2.6.

Результат мутационного прогона (20.12 14:40, HEAD 0602f2b8, отдельный
кодер; каждая мутация применена и откачена `git checkout --`): 24 из 25
убиты исходными тестами; m5 (claim не снимает запись реестра) выжила —
снятие компенсируется finishWholeFileEarly, заменой отозванной записи и
отложенным wholeFileDone — закрыта новым тестом
`TestWholeFileEarlyMutClaimRemovesRegistry`; для m4 добавлен ассерт
`TestWholeFileEarlyMutTryIssueWithdrawn` (детекция не паникой повторного
close) — pkg/cfprovider/fetch_wholefile_early_mut_test.go. Уточнение
ожиданий: m1 — тест 2.5 виснет на приёме (детекция — таймаут прогона);
m2 — 2.4 и 2.5 зелёные, убивают 2.6, 2.7, 2.8, 2.16, 2.21 и тесты
агрегатора; m3 — 2.4 зелёный, убивает 2.24; m7 — 2.4 зелёный, убивает
2.9; m17 — 2.7 зелёный, убивает 2.25.

## Group 3. Верификация и документация

- [x] 3.1 FMT — пусто (по LF-копиям всех изменённых и новых `.go`-файлов).
      Результат (20.12 13:59): gofmt по LF-копиям 9 изменённых и новых
      .go-файлов — пусто.
- [x] 3.2 BUILD — успех.
      Результат (20.12 13:59): BUILD ok (сборка с -o вне worktree).
- [x] 3.3 VET — без замечаний.
      Результат (20.12 13:59): VET ok.
- [x] 3.4 TEST — зелёные; правки существующих тестовых файлов ограничены:
  `fetch_test.go` — одна строка харнесса (задача 1.7) и комментарий;
  `fetch_wholefile_test.go` — только комментарии (задача 2.27):
  `git diff -U0 -- pkg/cfprovider/fetch_wholefile_test.go | grep '^[+-]' | grep -v '^[+-][+-]' | grep -v '^[+-][[:space:]]*//'`
  — пусто; `fetch_wholefile_off_test.go` и `hydrate_explicit_test.go` — только
  добавленные тесты; новый тестовый файл один (`fetch_wholefile_early_test.go`).
      Результат (20.12 14:00): TEST ok (cfapi 0,4 с; cfprovider 34,1 с); grep
      по fetch_wholefile_test.go (не-комментарии в diff) — пусто;
      fetch_test.go — одна строка харнесса и комментарий; новый тестовый файл
      один — fetch_wholefile_early_test.go (27 тестов).
- [x] 3.5 DET — зелёные (включая `AVScan*`, `Broken*`, `Hydrat*`, `Widen*`,
  `CancelHeld*`, `ConsumerGone*` — детектор, fail-fast, widening и удержание
  итерации 3 не задеты).
      Результат (20.12 14:00): DET ok (cfapi 0,4 с; cfprovider 7,5 с).
- [x] 3.6 EVT — зелёные.
      Результат (20.12 14:00): EVT ok. Известный пре-существующий флейк
      TestEventsRunDegradedRunsFullWalk (events_stream_test.go не трогался;
      воспроизводится на чистой линии) — вне change.
- [x] 3.7 OFF — зелёные (сборка `nowholefile`: задач и раннего порядка нет).
      Результат (20.12 14:00): OFF ok.
- [x] 3.8 RACE — зелёные, 0 DATA_RACE.
      Результат (20.12 14:01): RACE ×3 ok, 0 DATA_RACE (gcc TDM-GCC); -run
      'WholeFileEarly|HydrateIssued' -count=5 ok. Без -skip падает только
      пре-существующая гонка фикстуры TestFetchProbeSkippedWhileFileHydrating
      (ingest_test.go:558, файлы не трогались).
- [x] 3.9 Точки встраивания (grep):
  `grep -n "startWholeFileEarlyHydration\|finishWholeFileEarly\|gate.await()\|gate.release()" pkg/cfprovider/fetch.go`
  — вызовы: `startWholeFileEarlyHydration` 1 (в `serveFetchJob`, до
  `fetchOrRead`), `gate.release()` 1 (сразу после `fetchOrRead`), `gate.await()`
  3 (`fetchOrRead`, `readFetch`, `readFetchPortioned`), `finishWholeFileEarly`
  1 (пост-ответная ветка); каждый `gate.await()` стоит внутри `fetchOrRead` либо
  вызываемых им `readFetch`/`readFetchPortioned` — выше `stopClockIfActive`;
  точка агрегатора — до возврата ответа `fetchAggAnswer` (спека «Ответ
  агрегатора»);
  `git diff -U0 -- pkg/cfprovider/fetch.go | grep '^+' | grep -c "CfHydratePlaceholder\|\.Hydrate(\|StandardInfoOf\|StatOf"`
  — 0 (воркер не гидратирует и не опрашивает состояние);
  `grep -n "tryIssue" pkg/cfprovider/hydration.go` — есть (интерфейс, выбор
  хука первого поддиапазона, вызов перед `CfHydratePlaceholder`);
  `grep -n "resolvedCh()" pkg/cfprovider/hydration.go` — 1 (ожидание остальных
  поддиапазонов).
      Результат (20.12 14:07): grep — startWholeFileEarlyHydration 1 (:722),
      gate.release() 1 (:726), gate.await() 3 (:1186, :1410, :1557),
      finishWholeFileEarly 1 (:913); вызовов гидратации и опроса состояния в
      diff fetch.go — 0; tryIssue в hydration.go — интерфейс, выбор хука,
      вызов; resolvedCh() — объявление (:411) и одно ожидание (:583).
- [x] 3.10 Запреты и границы записей:
  `grep -rn "wholeFileLane\|FETCH_WHOLE_LANE\|fetch_lane" pkg/` — пусто
  (накопителя нет); `grep -rn "SPIKE\|AGIO_SPIKE" pkg/cfprovider/ cmd/` —
  пусто; `git diff -- pkg/cfprovider | grep '^+' | grep -c "Getenv"` — 0;
  новых `cli.*Flag` в cmd/clouddrive.go нет;
  `grep -c "FETCH_WHOLE_EARLY" pkg/cfprovider/*.go` — сборка записи только в
  `fetchWholeFileEarlyText` (fetch_wholefile.go);
  `git diff --stat -- pkg/cfprovider/avstall.go pkg/cfprovider/avstall_land_test.go pkg/cfprovider/fetch_lanes.go pkg/cfprovider/fetch_aggregator.go pkg/cfprovider/fetch_run.go pkg/cfprovider/events_apply.go`
  — пусто; golden-тесты текстов `FETCH_WHOLE_FILE`, `FETCH_WHOLE_RESUME`,
  `HYDRATE_SUMMARY`, `FETCH_AV_STALL` зелёные без правок.
      Результат (20.12 14:07): wholeFileLane/FETCH_WHOLE_LANE — 0; SPIKE — 0;
      Getenv в diff — 0; новых cli.*Flag нет; FETCH_WHOLE_EARLY в .go: сборка
      текста только в fetchWholeFileEarlyText, прочие упоминания —
      комментарии и тесты; diff
      avstall/fetch_lanes/fetch_aggregator/fetch_run/events_apply — пусто.
      Замечание ревью: шаблон fetch_lane задаёт два упоминания имени
      fetch_lanes_test.go в комментариях — накопителя нет.
- [x] 3.11 **Документация**: `docs/en/deployment/agio-drive-antivirus-exclusion.md`
  (файл один, `docs/zh_cn`-версии нет) — по таблице design.md «Документация
  (черновик правки)»: (а) :14-15 — итог «Fix»: запрос гидратации выдаётся до
  первой порции ответа, одно чтение backend; (б) :46-55 — «Mechanism»: ранняя
  задача, сессия, `CfHydratePlaceholder`, ожидание до первого `TransferData`
  (не дольше 2 с), откат к задаче после ответа; (в) новый пункт перед :152 —
  порядок «до ответа» и уход потребителя (решение владельца 2026-12-20;
  записи `FETCH_WHOLE_FILE … result=ok waited=0ms`, `HYDRATE_SUMMARY … jobs=0`,
  `FETCH_WHOLE_EARLY`); (г) префиксы к абзацам :152-169 (продолжение) и
  :170-197 (удержание отмены): «применимо, когда задача выполняется после
  ответа (откат) либо к сессиям явной гидратации»; сценарии S12a/S12b отмечены
  как невоспроизводимые в порядке «до ответа». Язык документа — английский;
  утверждения о платформе — только по измерениям X-A/D, W5k, E1b. Проверка:
  `grep -c "FETCH_WHOLE_EARLY\|before the first portion" docs/en/deployment/agio-drive-antivirus-exclusion.md`
  — не меньше 2; `git diff <база> --stat -- docs/` — только этот файл.
      Результат (20.12 13:32): документация дополнена по таблице design.md;
      правки по ревью — веер поддиапазонов вместо одного вызова, уровень Info
      для event=timeout, снят продублированный префикс. grep
      FETCH_WHOLE_EARLY|before the first portion — не меньше 2; diff docs/ —
      только этот файл.
- [x] 3.12 `git diff --stat -- cmd pkg/chunk pkg/fs pkg/vfs pkg/meta pkg/cfapi`
  — пусто; `go.mod` без `replace` и новых `require`.
      Результат (20.12 14:07): diff cmd pkg/chunk pkg/fs pkg/vfs pkg/meta
      pkg/cfapi — пусто; go.mod, go.sum без изменений.
- [x] 3.13 `openspec validate fix-cfapi-whole-file-single-read --strict` — без
  ошибок; INFO о порядке архивации невлитых дельт (write-cold-placeholder →
  resume → … → этот change) допустим.
      Результат (20.12 14:07): openspec validate --strict — 0 ошибок; 4
      WARNING «Requirement text is very long (>500 characters)» — норма репо;
      INFO о порядке архивации невлитых дельт.

## Group 4. Стенд-гейты приёмки (Windows 26300, Defender исключён)

Прод-сборка линии с change под приложением; замена бинарника и рестарт —
оркестратор. Info-лог — обычные прогоны; счёт GET (рецепт X0: `GET
chunks/0/<id/1024>/<id>_<blockIdx>_4194304` — один GET на блок 4 МиБ),
`FETCH_JOB`, `CANCEL_FETCH_DATA` и `FETCH_WHOLE_EARLY` — только в
`serve --verbose`. Критерий одного чтения — GET по чанку файла за операцию равны
числу блоков 4 МиБ (64 МиБ — 16, 256 МиБ — 64, 512 МиБ — 128, 1 ГиБ — 256,
допуск +2) и `HYDRATE_SUMMARY … jobs=0 result=ok`. Время — Flush операции
(mmap — `map=`); пороги — измерения фаз C/D (design.md «Стенд-эксперименты»,
X-A) с запасом. Для каждого шага сохраняются вывод скрипта и кусок
`--verbose`-журнала.

- [x] 4.1 **G0 — подготовка**: тест-файлы 4, 16, 48, 64, 96, 128, 160, 256,
  512, 1024 МиБ и 100 файлов по 1 МиБ записаны через sync root и
  дегидратированы (`alloc=0` перед шагом); сборка change установлена; журнал `--verbose`-сеанса сохраняется от
  старта до `stop-manual.ps1`.
      Результат (20.12, сессии A–E 14:44–16:03, сборка change
      1.5.0+20261220.0602f2b8 в manual verbose serve): тест-файлы каждого
      шага создаются скриптами через sync root и дегидрируются до alloc=0
      (проверки cold=True / alloc=0 в выводе шагов); журналы
      serve-srA…srE-session.log.err сохранены; остатки тест-данных удалены в
      16:04, оставлены только образцы fail-fast.
- [x] 4.2 **G1 — гейты линии без регрессии**: `gates-wholefile.ps1` (W1, W2a,
  W2b, W3, W4, W5a, W5b, W6, H1, H2) — все PASS; ожидания, построенные на
  порядке «задача после ответа» (`result=skip` у читателей, явные задания,
  повторное чтение), — по 4.13–4.15.
      Результат (A, 14:45–14:50): gates-wholefile srg1 — 12 PASS / 0 FAIL
      (int2c-srA-srg1-144512.log).
- [x] 4.3 **G2 — правка холодного 64 МиБ (W2c)**:
  `write-hang-observe.ps1 -FileMiB 64`; Flush ≤ 6 с, SHA256 match, 16 GET,
  `FETCH_WHOLE_FILE … result=ok waited=0ms` ×1, `HYDRATE_SUMMARY … jobs=0
  result=ok`.
      Результат (A): W2c — Flush 4906 мс (порог 6000), 16 GET, содержимое
      SHA256 match, result=ok x1, jobs=0.
- [x] 4.4 **G3 — правка холодных 48 / 96 / 128 / 160 МиБ (W2s)**: Flush ≤
  5,5 / 10,5 / 14,5 / 17 с; 12 / 24 / 32 / 40 GET; SHA256 match.
      Результат (A): Flush 3662 / 8223 / 8868 / 12001 мс; 12 / 24 / 32 / 40
      GET; SHA256 match; jobs=0.
- [x] 4.5 **G4 — правка холодного 256 МиБ**:
  `write-hang-observe.ps1 -FileMiB 256`; Flush ≤ 25 с; 64 GET.
      Результат (A, xdw256): Flush 16487 мс (порог 25 000); 64 GET.
- [x] 4.6 **G5 — правка холодного 512 МиБ**:
  `write-hang-observe.ps1 -FileMiB 512`; Flush ≤ 55 с; 128 GET; первая попытка
  без ошибки.
      Результат (A, xdw512): Flush 35393 мс (порог 55 000); 128 GET; первая
      попытка без ошибки.
- [x] 4.7 **G6 — правка холодного 1024 МиБ**:
  `write-hang-observe.ps1 -FileMiB 1024 -MaxSec 900`; первая попытка без
  ошибки; Flush ≤ 100 с; GET ≤ 258 при 256 блоках (база 257); лишние сверх 256
  — локализовать по журналу, результат записать в design.md (O10).
      Результат (A, xdw1024): Flush 65975 мс (порог 100 000); 256 различных
      блоков; 261 строка GET = 256 + 5 transport-отказов use of closed
      network connection (15:01:11–15:01:12, повторы успешны) — локализация
      по O10 в design.md.
- [x] 4.8 **G7 — mmap 1024 МиБ с `FILE_FLAG_SEQUENTIAL_SCAN`**:
  `mmap-matrix.ps1 -SizesMiB 1024 -Flags 1048576 -TimeoutSec 900`; `map` ≤
  135 с, без ошибки 426, `alloc` после равен 1 ГиБ, GET ≤ 258.
      Результат (A, xdm1024): map 70032 мс (порог 135 000), без ошибки, alloc
      после 1 ГиБ; 256 GET.
- [x] 4.9 **G8 — W5k 256 МиБ (уход потребителя)**:
  `gates-wholefile2.ps1 -Only W5k` (редактор убит на 12 с, `alloc` 128 МиБ;
  повторная правка — после дозагрузки файла): оба `Check` PASS;
  `CANCEL_FETCH_DATA` по файлу — 0; требование `phase=completed`; `alloc` равен
  256 МиБ; Flush повторной правки ≤ 1 с; 64 GET за эпизод; `FETCH_WHOLE_FILE …
  result=ok` ×1; `FETCH_WHOLE_RESUME … event=armed|trigger` и `FETCH_AV_STALL`
  по файлу нет.
      Результат (A, xaw5k): 3 PASS / 0 FAIL — phase=completed, result=ok x1,
      issued x1 без откатов, повторная правка 2 мс, alloc 256 МиБ,
      CANCEL_FETCH_DATA 0, FETCH_AV_STALL и FETCH_WHOLE_RESUME нет, 64 GET.
- [x] 4.10 **G9 — W5k 1024 МиБ**: тот же сценарий на 1 ГиБ: требование
  `phase=completed` за ≤ 100 с (не `failed 0x8007018e`), `result=ok`, `alloc`
  равен 1 ГиБ, Flush повторной правки после дозагрузки ≤ 1 с.
      Результат (B, xw5k1g): 3 PASS / 0 FAIL — completed за 65,1 с (порог 100
      с), result=ok, alloc 1 ГиБ, повторная правка 2 мс, 256 GET.
- [x] 4.11 **G10 — W6e, 100 правок холодных 1 МиБ**: все без ошибки,
  гидратированы 100/100, одна запись `result=ok` на файл, max Flush ≤ 1,2 с;
  ни одной `result=drop`.
      Результат (A, xawG2): 2 PASS / 0 FAIL — ошибок 0, max Flush 757 мс,
      гидратированы 100/100, result=ok x1 на файл, drop 0; 100 сводок jobs=0.
- [x] 4.12 **G11 — читатели**: W7c seq-mmap 64 МиБ (`mmap-matrix.ps1
  -SizesMiB 64 -Flags 1048576 -TimeoutSec 90`; PASS по лимиту скрипта, база
  6 321 мс); W8s2 ReadFile 1 МиБ с `FILE_FLAG_SEQUENTIAL_SCAN` (PASS, ≤ 2 с,
  после ответа файл гидратирован — `result=ok`); W8s1 range-чтение 64 КиБ
  холодных 16 МиБ (путь вне требования) — ≤ 1 000 мс; известное отклонение K26
  (1 042 мс на линии), выброс 1 403 мс в спайке — прогон на сборке линии и на
  сборке change, числа записать; к порядку не относится.
      Результат: W7c — PASS (map 5178 мс в A, 4354 мс в B); W8s2 — PASS; W8s1
      — 951 мс (A) и 778 мс (B) при пределе 1000 мс (K26).
- [x] 4.13 **G12 — рабочее mmap (W9, W5a/W5b), переформулирован**:
  `mmap-matrix.ps1 -SizesMiB 16,256 -Flags 0 -TimeoutSec 120`; время ≤ база +
  1 с (1,5 с / 25,9 с); на файл одна запись `FETCH_WHOLE_FILE … result=ok` и
  `HYDRATE_SUMMARY … jobs=0` (прежде гейт требовал отсутствия гидратации
  движком; в новом порядке требование приходит и выдаёт запрос).
      Результат: W9 16 МиБ — 1419 / 1318 мс (лимит 2500), 256 МиБ — 22505 /
      16509 мс (лимит 26876), одна запись result=ok, jobs=0; W5a/W5b —
      ожидание early, PASS (srg1).
- [x] 4.14 **G13 — регрессии продолжения и F1**:
  `gates-wholefile2.ps1 -Only W2c,W7c,W8s1,W8s2,W9,W3r`, s11, s12 и головы
  W5kaM/W5kaL/W5kaR. Ожидания под новый порядок: сценарии, не построенные на
  отмене неявного требования по уходу потребителя, — исходы линии;
  `FETCH_AV_STALL` только по настоящим парам S12 (clause `avStall=0` PASS);
  сценарии на отмене по уходу (первое требование `failed 0x8007018e`,
  `event=cancel-held`, `event=armed|trigger`) в новом порядке не
  воспроизводятся (X-A: `CANCEL_FETCH_DATA` 0, `jobs=0`) — их `Check`
  заменяются на W5k (4.9) и удаление сразу после ответа (4.15); перечень
  заменённых `Check` — в отчёте гейта (O11).
      Результат (B): W2c, W7c, W8s1, W8s2, W9, W3r — 8 PASS / 0 FAIL; s11 —
      3/3; s12 (S12a, S12b, S12p) — 8/8. Головы W5kaM/L/R не запускались
      (O11): сценарий отмены по уходу потребителя заменён W5k 256 МиБ / 1 ГиБ
      (4.9, 4.10) и S12p / delwatch (4.15); FETCH_AV_STALL за сессии — 0.
- [x] 4.15 **G14 — отказные сценарии**: S12p (удаление во время гидратации) —
  PASS, `FETCH_AV_STALL` нет; delwatch (удаление сразу после ответа) — PASS
  (4/0); E1b — `dead-edit-probe2.ps1` (правка «мёртвого» плейсхолдера 8 МиБ,
  объекта нет в хранилище): `FETCH_JOB … phase=failed status=0xc0000034` за
  < 1 с, `HYDRATE_SUMMARY … result=err` за < 1 с, `FETCH_WHOLE_FILE …
  result=err` ×1 на попытку, явных колбэков (`flags=0x2`) 0, `CANCEL_FETCH_DATA`
  0, плейсхолдер без изменений (`attrs 0x00401620`, `alloc=0`), залипшего
  состояния и метки «битый» нет; S12a/S12b не воспроизводятся (4.14).
      Результат (B, E): S12p — 1/1 (удаление через 0,1 с во время гидратации,
      FETCH_AV_STALL нет); delwatch — 4/4; E1b (dead-edit-probe2 на образце
      без объекта на уровне метаданных): 4 требования отвергнуты за 27–66 мс,
      status=0xc0000034, HYDRATE_SUMMARY result=err, FETCH_WHOLE_FILE
      result=err x1 на требование, явных колбэков 0, отмен 0, плейсхолдер без
      изменений, отметки нет. Fail-fast на образце серверского класса (сборка
      change, E): стандартный 15/0, строгий с 56 МиБ локальных данных 15/0
      (9.4 — placeholder_broken, exit 1). S12a/S12b проходят в новом порядке.
- [x] 4.16 **G15 — рукопожатие** (все размеры 4.3–4.8 в `--verbose`): на
  каждое требование `FETCH_WHOLE_EARLY … event=issued`, `waited ≤ 1000 мс`;
  `event=timeout`, `event=stopped`, `event=declined` — 0; `result=ok` ×1 на
  файл; `result=skip` и `result=drop` — 0; у первой порции `FETCH_JOB …
  session=on`; предупреждений watchdog/first-byte — 0; каждая
  `HYDRATE_SUMMARY` по требованию — `jobs=0`. Распределение `waited` — число
  для O9 (запас 50 мс).
      Результат (A–C, accept-analyze): 141 успешное требование «весь файл» (1
      МиБ–2 ГиБ) — event=issued x1, waited=0 ms (≤ 1000), timeout / stopped /
      declined / dedup / withdrawn — 0, result=ok x1, skip / drop 0, первая
      порция session=on, watchdog / first-byte — 0, каждая HYDRATE_SUMMARY —
      jobs=0. O9: запас 50 мс остаётся.
- [x] 4.17 **G16 — память serve**: шаг 256 МиБ с замером private bytes
  (рецепт X-M, база A3): плато после правки ≤ база + 463 МиБ (пик линии;
  удержания данных нет), к началу следующего шага — возврат к базе, как в A3;
  рабочая группа serve и число горутин через 60 с после последней задачи — в
  пределах ±10 % от замера до серии.
      Результат (B, xw256s, xm-analyze): база 898 МиБ; пик +349 МиБ (порог ≤
      463); плато +352 МиБ; возврат к базе через 110 с (линия A3: база 833,
      пик +463, плато +375, возврат через 127 с). Рабочая группа 848 МиБ
      против 890 до правки (−5 %). Число горутин не замерено — O15.
- [x] 4.18 **G17 — вне требования и сборка `nowholefile`**: чтение 64 КиБ
  холодного 1 ГиБ — ranged-джобы, ни одного `FETCH_WHOLE_EARLY`; CLI-гидрация
  H1/H2 (`ab-hydrate-test.ps1`) без изменений; `clouddrive hash` после правки
  изменился (выгрузка доведена); тест-сборка `nowholefile` — гейт S10 как на
  линии (`FETCH_WHOLE_FILE … result=drop reason=disabled-by-build-tag`).
      Результат (B, D): W3r — чтение 64 КиБ холодного 1 ГиБ: 2
      ranged-колбэка, прирост диска 0, гидратаций 0, FETCH_WHOLE_EARLY по
      файлу 0; CLI-гидрация 1 ГиБ state=ok (95 с); H1/H2 PASS (srg1);
      clouddrive hash после правки = SHA-256(правки). Сборка nowholefile (D):
      S10 — 5 PASS / 0 FAIL, FETCH_WHOLE_FILE result=drop
      reason=disabled-by-build-tag x1, FETCH_WHOLE_EARLY 0.

## Definition of Done

- [x] `GOWORK=off CGO_ENABLED=0 go build -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav .` — успех.
      Результат (20.12 13:59, итоговое дерево 0602f2b8): успех; повторено
      14:41 с файлом тестов мутаций (40ed3863).
- [x] `GOWORK=off CGO_ENABLED=0 go vet -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav ./pkg/cfapi/... ./pkg/cfprovider/... ./cmd/...` — без замечаний.
      Результат (20.12 13:59): без замечаний.
- [x] `GOWORK=off CGO_ENABLED=0 go test -tags cfapionly,nosqlite,nogspt,nogateway,nowebdav -count=1 ./pkg/cfapi/ ./pkg/cfprovider/` — зелёные.
      Результат (20.12 13:59): cfapi 0,35 с, cfprovider 34,4 с — зелёные;
      14:41 с файлом тестов мутаций — зелёные (4 повтора подряд зелёные).
      Пре-существующие мигающие тесты вне change:
      TestEventsRunDegradedRunsFullWalk, TestRepairWatchdogContext,
      TestDispatcherFetchCancelObserver.
- [x] DET, EVT, OFF, RACE — зелёные; gofmt по LF-копиям изменённых `.go`-файлов — пусто.
      Результат (20.12 13:59–14:01): DET, EVT, OFF зелёные; RACE x3 — 0
      DATA_RACE (с -skip TestFetchProbeSkippedWhileFileHydrating —
      пре-существующая гонка фикстуры); gofmt по LF-копиям — пусто.
- [x] `golangci-lint run --build-tags cfapionly,nosqlite,nogspt,nogateway,nowebdav --new-from-rev=<база> ./pkg/cfapi/... ./pkg/cfprovider/...` — без замечаний.
      Результат (20.12 14:01): 0 issues (--new-from-rev=1fc0a186).
- [x] Существующие тесты зелёные; правки тестовых файлов — только строка
  харнесса в fetch_test.go, комментарии в fetch_wholefile_test.go и
  добавленные тесты в fetch_wholefile_off_test.go и hydrate_explicit_test.go
  (3.4); новый файл один (`fetch_wholefile_early_test.go`), с лицензионным
  заголовком, `//go:build windows` и `// mutate_test_job_number: 70`.
      Результат: правки тестовых файлов — строка харнесса в fetch_test.go,
      комментарии в fetch_wholefile_test.go, добавленные тесты в
      fetch_wholefile_off_test.go и hydrate_explicit_test.go; новый файл
      fetch_wholefile_early_test.go (лицензионный заголовок, //go:build
      windows, // mutate_test_job_number: 70); follow-up 40ed3863 —
      fetch_wholefile_early_mut_test.go (71) с тестами-убийцами мутаций.
- [x] Мутации m1–m25 дают красные тесты из списка группы 2.
      Результат (20.12 14:40): 24 из 25 убиты исходными тестами; m5 выжила —
      закрыта тестом TestWholeFileEarlyMutClaimRemovesRegistry; для m4
      добавлен ассерт TestWholeFileEarlyMutTryIssueWithdrawn (40ed3863).
      Уточнение ожиданий m1, m2, m3, m7, m17 — в блоке «Мутации».
- [x] Горутина воркера FETCH_DATA не вызывает `Hydrate`,
  `CfHydratePlaceholder`, `StandardInfoOf`, `StatOf` (3.9); единственное
  блокирующее ожидание на пути ответа — `gate.await()` не дольше 2,05 с перед
  первым `TransferData` с данными (тесты 2.4, 2.5); детектор AV-stall и
  удержание отмены не изменены (3.10); переключателя спайка в линии нет (3.10).
      Результат: проверка 3.9 — вызовов гидратации и опроса состояния в diff
      fetch.go 0 (тест 2.5); единственное блокирующее ожидание — gate.await()
      ≤ 2,05 с перед первым TransferData с данными (тесты 2.4, 2.5; на стенде
      waited=0 ms на всех 141 требовании); детектор AV-stall и удержание
      отмены не изменены (3.10); переключателя спайка в линии нет (3.10,
      SPIKE — 0).
- [x] Реестр задач: после задач `wholeFileInflight` пуст; отозванная задача
  платформу не вызывает; один владелец файла (тесты 2.2, 2.7, 2.10, 2.13).
      Результат: после задач wholeFileInflight пуст; отозванная задача
      платформу не вызывает; один владелец файла — тесты 2.2, 2.7, 2.10, 2.13
      и TestWholeFileEarlyMutClaimRemovesRegistry; ревью (3 итерации) —
      замечаний по реестру нет.
- [x] Исходы группы 0 сохранены в design.md («Стенд-эксперименты»); гейты
  G0–G17 пройдены на прод-сборке (группа 4).
      Результат (20.12 16:27): исходы группы 0 — design.md
      «Стенд-эксперименты» (49d02d12); гейты G0–G17 — на прод-сборке change
      1.5.0+20261220.0602f2b8 (сессии A–E, 14:44–16:03) и под приложением на
      v10 1.5.0+20261220.2652a455 (merge agio-drive-v2, код совпадает с
      принятой сборкой): app-дым 16:18–16:27 — appquick 9/0, av 8/0, circle
      19/0, s11 3/0, restartp 2/0, restartv 6/0; pinmix 11/1 — единственный
      FAIL G-R7 «every explicit job: session=off» байт-в-байт тот же
      устаревший heads, что и на v9 (явная гидратация без serve-сессии, форма
      S1), к change не относится.
- [x] `openspec validate fix-cfapi-whole-file-single-read --strict` — без
  ошибок.
      Результат (20.12 16:06): 0 ошибок; 4 WARNING «Requirement text is very
      long (>500 characters)» — норма репо; INFO о порядке архивации невлитых
      дельт.

## Workflow follow-up

- Архивация change — после реализации и гейтов. Дельта содержит MODIFIED- и
  REMOVED-требования к заголовкам дельт `fix-cfapi-write-cold-placeholder` и
  `fix-cfapi-whole-file-resume`: порядок архивации — write-cold-placeholder →
  resume → … → этот change (иначе `openspec validate` сообщает об изменении
  несуществующего требования).
- По исходам гейтов закрываются O9 (запас 50 мс — распределение `waited` и
  `jobs`), O10 (лишние 1–2 GET на 1 ГиБ), O11 (замена ожиданий скриптов
  W5ka-голов и S12a/S12b) — design.md «Open Questions».
- Накопитель блоков и конвейер отдельными change не открываются (X-M, X-A:
  design.md «Rejected Contours»).
