# Tasks: cfapi-ingest-read-deadline

## 0. Базовая линия (до apply, сборка v3.0.14)
- [x] 0.1 Прогнать B-G, B0-B8 по design.md «Базовая линия»; протокол в каталог стенда
      (jfs-tmp/pa4-baseline-20261212: baseline2.sh + baseline3.sh, логи и протоколы там же;
      TLS-инцидент 11:00-11:20 самосцелился, прогон после восстановления)
- [x] 0.2 Отчёт: матрица грантов, этапы, вердикты, голодание, Δ_ret, recovery;
      решение GO по G1-G4. **Вердикт 12.12:** G1 ✓ — грант CfOpenFileWithOplock во всех
      ячейках (in-sync, при записи редактора, mid-upload 1ГиБ, EXP-A/EXP-B повторно);
      B0 ✓ — выгрузка 1ГиБ 71-125с (3 повтора). **G2 ✗ — hang финализации живьём НЕ
      воспроизводится**: выгрузка 1ГиБ завершилась 1м32с при живом оплоке hold 400с —
      фильтр рвёт оплок при конфликтующем write-open редактора, к SetInSync конфликта
      нет; по решению владельца Q3 — приёмка юнитами, причина зафиксирована. B5(b) ✓
      воркер-2 свободен; B5(c)/B7 SKIP (нет hang-субъекта); EXP-D ✓ — state-query
      перехват подтверждён (timeout; known record; skip), open-budget живьём узко
      достижим (unit-covered). **НОВЫЙ ДЕФЕКТ (вне скоупа №4, владельцу): «проглоченная
      правка»** — при живом оплоке-держателе правка плейсхолдера попадает на диск
      (23 байта), close-completion классифицируется «placeholder in sync -> ignore»,
      выгрузки нет ни при hold, ни после освобождения, ни на последующей правке —
      in-sync-флаг залипает, локально-бэкендное расхождение устойчиво. GO на apply:
      ДА (юнит-приёмка по Q3 + закрытая ветка busy волны F-08).

## 1. Примитив
- [x] 1.1 ingest_budget.go: callWithBudget, errBudget
- [x] 1.2 Тесты 1-5

## 2. Реестр зависших вызовов
- [x] 2.1 ingestPhase, ingestStuckEntry, mark/clear/live/snapshot/gate, ingestStuckTTL,
      поля провайдера с дефолтами
- [x] 2.2 Гейт в runIngest после гейта кулдауна
- [x] 2.3 Тесты 10-11

## 3. Бюджет открытия
- [x] 3.1 openLocalBounded в цикле openLocalSharedRead; зависло выходит без ретраев
- [x] 3.2 Тесты 6-7

## 4. Бюджет чтения
- [x] 4.1 ownedFile, readLocalBounded вокруг io.ReadFull (:1976)
- [x] 4.2 Тест 8

## 5. Бюджет финализации
- [x] 5.1 setInSyncBounded в finalizeIngest (:2131); отказ задачи, хвост пропускается
- [x] 5.2 Обёртка цепочки :2148 (или перенос на одиночный syscall — по E4)
- [x] 5.3 errSourceStuck в классификации журнала и кулдауна рядом с errSourceBlocked
- [x] 5.4 Тест 9

## 6. Applier
- [x] 6.1 setInSyncBounded в applyFileRenamed (:1112) с гейтом реестра
- [x] 6.2 Тест 14

## 7. Потолок Stop
- [x] 7.1 stopCtx с отменой в фазе B (если Stop ещё не отменяет ctx пула — E1)
- [x] 7.2 Двухфазный гард вокруг p.wg.Wait() (:453), Warn со снимком
- [x] 7.3 Тесты 12, 12b, 13

## 8. Ревью-миноры a-г
- [x] 8.a Док decomposeDeleteDir (journal.go:785/:806): «≤ ingestRemoveAttempts»
      не про декомпозицию — переписать
- [x] 8.b Комментарий cntOutOfSync (events_apply.go:77): привязка к reconcile.go
      в тиках устарела — исправить привязку
- [x] 8.в Док applyFileRenamed (events_apply.go:958-963): дополнить identity-first
      (:966-979, echo-identity D5-D7)
- [x] 8.г TestIngestBlockedJournalRetainedCooldownDoubles (ingest_test.go:1465-1480):
      defer windows.CloseHandle(h) по образцу соседей (:1197-1200, :1237, :3126)

## 9. Верификация после apply
- [x] 9.1 go build ./... ; go vet ./... ; go test ./... -race — VERDICT: vet+test с тегами cfapionly,nosqlite,nogspt,nogateway,nowebdav зелёные (cfprovider 6.7s, 356→371 тестов, новые -count=2/3); plain build ./... и full -race падают пребазово (FUSE-депы / checkptr в vfs init — оба на чистом HEAD, не регрессии); компенсирующий -race -gcflags checkptr=0: весь пакет ok, 15 новых тестов под race-детектором зелёные; reviewer APPROVED (P3×2: tasks-тики — здесь; stopCtx-гигиена — исправлено и перепроверено)
- [x] 9.2 Стенд: V-FINALIZE, V-STARVE, V-LATE, V-RECOVER, V-SHORT-HOLD, V-BUSY — VERDICT (probeB, движок 1.5.0+20261212.be72ebd5): живых hang-субъектов нет (базовая линия G2: фильтр рвёт оплок при write-open — V-FINALIZE/STARVE/LATE/RECOVER живьём не исполнимы, юнит-покрытие по 0.1-0.2/Q3); исполнимое подмножество ЗЕЛЁНОЕ: смок нормального пути (v1/v2 выгрузки, stuck-маркеров 0), V-BUSY-эквиваленс (busy-ветка идентична сборке A: busy-ретраи + state-query перехват → known-skip, stuck=0 — занято и зависло разведены), довыгрузка после освобождения хелпера ✓, смок удаления outcome=propagated ✓; jfs-tmp/pa4-baseline-20261212/probeB-run.log

## Definition of Done
Сборка, vet и тесты зелёные; тесты 1-14 проходят под -race. На стенде
V-FINALIZE, V-STARVE, V-RECOVER, V-SHORT-HOLD, V-BUSY. Потолок Stop ≤ 2с
подтверждён тестом 12; живого подтверждения нет (ограничение зафиксировано
решением владельца Q6).
