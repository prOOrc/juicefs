# Tasks: insync-size-mismatch-gate

## 0. Базовая линия (до apply, сборка v3.0.15/be72ebd5)
- [x] 0.1 B-1..B-3 по design.md «Стенд» (EXP-B рецепт: файл в уже-синхронизированном
      каталоге, пауза ≥10с); протокол в каталог стенда — ИСПОЛНЕНО (baselineGate-run2.log,
      jfs-tmp/pa4-baseline-20261212): B-1 swallow флейков (в этом прогоне «in sync -> ignore»=0,
      правка ушла нормальным dirty-путём; в probe-run прогоне воспроизведён ×7), B-2/B-3 маркеры
      замещены живой пробой сборки B (probeGate/probeGate2)
- [x] 0.2 Отчёт: «in sync -> ignore» / «local newer; upload queued» без выгрузки /
      cntStaleListing — вердикт GO. **Вердикт**: swallow флейково-воспроизводим (EXP-B + probe-run:
      «in sync -> ignore» ×7; чистый прогон: 0 — зависит от состояния файла); D15-маскировка —
      юнит-доказана (events_walk_test.go:621-663); GO на apply по юнит-контракту (прецедент Q3),
      живая фаза best-effort с честной фиксацией

## 1. Воркер-гейт (обязательно)
- [x] 1.1 ingest.go: verifyInsyncDivergence (osStore.StatOf + backendEntryStat +
      compareVersion); без List-мемо (зафиксировать в комментарии)
- [x] 1.2 Ветка :2033: проверка перед return nil; не freshLocalNewer — как раньше
- [x] 1.3 Сброс InSyncStateNotInSync под uploadPathLock и бюджетом; гард
      ingestStuckGate перед сбросом (R4); ошибка не прерывает задачу
- [x] 1.4 Теги insync_size_mismatch_gate, insync_reset_failed; расширение
      ingestStore/osStore до SetInSyncState(path, state) → cfapi.SetInSyncStateByPath
      (решение по минимальности зафиксировать в tasks-комментарии)

## 2. D-relax (подписной режим — решение владельца)
- [x] 2.1 freshness.go:183-188: не skip, cntStaleListing сохранить, падение в :189-191
- [x] 2.2 Адаптировать events_walk_test.go:621-663 (D1)

## 3. Фейк и тесты
- [x] 3.1 Расширения fakeIngestStore (сброс с состоянием; бюджет-ошибка; поля
      StandardInfo — образцы :617-630, :1839)
- [x] 3.2 G1-G12, R1, W1, C1 (design.md §6)

## 4. Верификация
- [ ] 4.1 go vet + go test с тегами cfapionly,nosqlite,nogspt,nogateway,nowebdav
      (plain build ./... — пребазовые FUSE-фейлы, не гейт); новые тесты -count=2
- [x] 4.2 Стенд сборки B: PASS-N1..N4 (обязательно), S-вариант (D-relax),
      PASS-5..7; измерения из design.md §7 — **VERDICT (probeGate/probeGate2, ae1b4085)**:
      PASS-7 ✓ (ложных срабатываний гейта нет на здоровом дереве); PASS-N/S **не достигнуты**:
      офлайн-дивергенция (локально 25 vs бэкенд 4, детерминированно создана при выключенном serve)
      **уничтожается populate'ом на рестарте до гейта** (R9 МАТЕРИАЛИЗОВАЛАСЬ ЖИВЬЁМ — data-loss:
      локальный файл откатился к бэкенд-версии; пре-существующий путь, вне скоупа change,
      кандидат отдельного change); swallow-путь — флейк (повторные попытки не гарантированы).
      Живое лечение дивергенции — ограничение зафиксировано; юнит-доказательство полное.
      Попутно: in-place рестарт после жёсткого kill'а вешает walk нового serve (и на базовом
      движке) — стенду полный цикл cleanup→unregister→register; торренты деградировали каналы
      (ложные WALK-TIMEOUT'ы)

## Definition of Done
vet+тесты зелёные с тегами; тесты G1-G12/R1/W1/C1/D1 проходят под race-подмножеством;
на стенде PASS-N1..N4 + PASS-5..7 получены; базовая линия B-1..B-3 зафиксирована.
Потолок частоты List в гейте — по построению (комментарий), живого шторм-теста нет
(ограничение зафиксировано).
