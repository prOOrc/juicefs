# Tasks: cfapi-ingest-read-deadline

## 0. Базовая линия (до apply, сборка v3.0.14)
- [ ] 0.1 Прогнать B-G, B0-B8 по design.md «Базовая линия»; протокол в каталог стенда
- [ ] 0.2 Отчёт: матрица грантов, этапы, вердикты, голодание, Δ_ret, recovery;
      решение GO по G1-G4

## 1. Примитив
- [ ] 1.1 ingest_budget.go: callWithBudget, errBudget
- [ ] 1.2 Тесты 1-5

## 2. Реестр зависших вызовов
- [ ] 2.1 ingestPhase, ingestStuckEntry, mark/clear/live/snapshot/gate, ingestStuckTTL,
      поля провайдера с дефолтами
- [ ] 2.2 Гейт в runIngest после гейта кулдауна
- [ ] 2.3 Тесты 10-11

## 3. Бюджет открытия
- [ ] 3.1 openLocalBounded в цикле openLocalSharedRead; зависло выходит без ретраев
- [ ] 3.2 Тесты 6-7

## 4. Бюджет чтения
- [ ] 4.1 ownedFile, readLocalBounded вокруг io.ReadFull (:1976)
- [ ] 4.2 Тест 8

## 5. Бюджет финализации
- [ ] 5.1 setInSyncBounded в finalizeIngest (:2131); отказ задачи, хвост пропускается
- [ ] 5.2 Обёртка цепочки :2148 (или перенос на одиночный syscall — по E4)
- [ ] 5.3 errSourceStuck в классификации журнала и кулдауна рядом с errSourceBlocked
- [ ] 5.4 Тест 9

## 6. Applier
- [ ] 6.1 setInSyncBounded в applyFileRenamed (:1112) с гейтом реестра
- [ ] 6.2 Тест 14

## 7. Потолок Stop
- [ ] 7.1 stopCtx с отменой в фазе B (если Stop ещё не отменяет ctx пула — E1)
- [ ] 7.2 Двухфазный гард вокруг p.wg.Wait() (:453), Warn со снимком
- [ ] 7.3 Тесты 12, 12b, 13

## 8. Ревью-миноры a-г
- [ ] 8.a Док decomposeDeleteDir (journal.go:785/:806): «≤ ingestRemoveAttempts»
      не про декомпозицию — переписать
- [ ] 8.b Комментарий cntOutOfSync (events_apply.go:77): привязка к reconcile.go
      в тиках устарела — исправить привязку
- [ ] 8.в Док applyFileRenamed (events_apply.go:958-963): дополнить identity-first
      (:966-979, echo-identity D5-D7)
- [ ] 8.г TestIngestBlockedJournalRetainedCooldownDoubles (ingest_test.go:1465-1480):
      defer windows.CloseHandle(h) по образцу соседей (:1197-1200, :1237, :3126)

## 9. Верификация после apply
- [ ] 9.1 go build ./... ; go vet ./... ; go test ./... -race
- [ ] 9.2 Стенд: V-FINALIZE, V-STARVE, V-LATE, V-RECOVER, V-SHORT-HOLD, V-BUSY

## Definition of Done
Сборка, vet и тесты зелёные; тесты 1-14 проходят под -race. На стенде
V-FINALIZE, V-STARVE, V-RECOVER, V-SHORT-HOLD, V-BUSY. Потолок Stop ≤ 2с
подтверждён тестом 12; живого подтверждения нет (ограничение зафиксировано
решением владельца Q6).
