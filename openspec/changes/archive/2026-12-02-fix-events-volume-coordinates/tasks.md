# Tasks: fix-events-volume-coordinates

## 1. Писатель: канонический subdir

- [x] 1.1 `pkg/meta/base.go`: `canonicalSubdir`; присваивание `conf.Subdir` в `baseMeta.Chroot`
      только на успехе (исходный аргумент сохранить до цикла); `m.chroot(inode)` без изменений
- [x] 1.2 `pkg/meta/events.go`: комментарий поля `Subdir` — каноническая форма, `path`/`old_path`
      относительно него
- [x] 1.3 Тесты `pkg/meta/redis_event_chroot_test.go` (новый): chrooted-enqueue против реального
      Redis через `newTestRedisMetaWithOutbox` — `TestChrootedMkdirPublishesSubdir`,
      `TestChrootedRenamePublishesSubdirBothPaths`, `TestChrootedCreatePublishesSubdir`,
      `TestChrootSubdirCanonicalForm`, `TestRootWriterOmitsSubdir`
- [x] 1.4 Гейты: `go build` / `go vet` с тегами `cfapionly,nosqlite,nogspt,nogateway,nowebdav`;
      `go test ./pkg/meta/ -run 'TestChroot|TestRootWriter' -count=1`

## 2. Мост: ребейз в decode

- [x] 2.1 `pkg/meta/events_bridge_reader.go`: `volumeEventPath`; `decode` ребейзит `path`/`old_path`
      до ring; `Path`/`OldPath` шаблона кадра — из `rec.path`/`rec.oldPath`
- [x] 2.2 Комментарии: `events_bridge_ring.go` (объёмные координаты гарантируются decode),
      `events_bridge_filter.go` (вход `subtreeRel` уже объёмный)
- [x] 2.3 Тесты `pkg/meta/events_bridge_reader_test.go` (новый): `TestVolumeEventPath` (таблица),
      `TestDecodeRebasesWriterSubdir`; `pkg/meta/events_bridge_server_test.go`:
      `TestWatchEventsChrootedWriterCoordinates` — 4 случая (a: кадр rel-пути, б: outside_subtree,
      в: регрессия volume-root писателя, г: перемещение эквивалентно объёмной записи)
- [x] 2.4 Гейты: те же теги; `go test ./pkg/meta/ -run 'TestVolumeEventPath|TestDecodeRebases|TestWatchEventsChrooted' -count=1`;
      существующие 12 тестов фильтра и сьюты моста/сервера — без правок зелёные

## 3. Спеки и документация

- [x] 3.1 Артефакты change записаны (proposal/design/tasks + дельты domain-outbox,
      domain-events-delivery с дословным CARRY-OVER); `openspec validate fix-events-volume-coordinates`
- [x] 3.2 `openspec/changes/add-cfapi-events-consumer/tasks.md` (блок «ДОПОЛНЕНИЕ 02.12 ~00:10 МСК»):
      ссылка `redis.go:298` → `pkg/meta/redis_event.go:45-64` + перекрёстная ссылка на этот change
- [x] 3.3 Заметки платформе (design.md, раздел «Заметки платформе») — доложить владельцу в отчёте

## 4. Живой гейт

- [x] 4.1 Деплой meta-proxy на stage с фиксом, повтор круга 11.1 add-cfapi-events-consumer:
      delivered > 0, p50 <= 2s / p95 <= 5s
      **ИСПОЛНЕНО 02.12 02:50-03:07 МСК, живьём**: образ agio-v1.4.4_20261202b_02aa0792
      (CI job juicefs-image-build pipeline 3028, 336с) на обоих stage-прокси
      (vector-stage/hector-stage, agio-cloud 427df1ea); ревизия в бинаре подтверждена
      меткой juicefs_version="1.5.0+2026-12-02.02aa079" в /metrics. Круг 7 типов двумя
      `clouddrive serve` 02aa0792 против vector-stage (продюсер+консумер
      `--subdir companies/home-john-doe`, консумер + `--events-subscription`; стенд без
      единого браузера: CLI get-token на 18080 тихо через Hydra-SSO + seed движковой
      стороной, кеш 609a2a24): delivered 0→137 за сессию, filtered — ВСЕ причины 0
      (семейство отсутствует в /metrics = нули), reader_errors=0, idle тикает;
      консумер state=live reason=walk-done, events applied=13+, ВСЕ 7 типов применены
      консумером. Одиночные операции write→видно консумером: DirCreated 571мс,
      FileCreated 2182мс, FileWritten 730мс, FileDeleted 42мс, FileMoved 18мс (повтор
      после утихшей ingest-выгрузки), DirMoved 55мс, DirDeleted (rmdir) — applied
      (delivered 15→16): p50 ≈ 313мс / max ≈ 2182мс — гейт p50<=2s/p95<=5s ВЫПОЛНЕН
      (метрика гейта — одиночная операция, прецедент 9b75cb3e). Outbox-записи несут
      канонический subdir "/companies/home-john-doe" с rel-путями — контракт
      domain-outbox соблюдён эмиссией. Burst 30 файлов: 30/30 доставлено без потерь
      (все 60 файлов на объёме, cmd dir обоих маунтов); существование-латентность burst
      min 2.05с/p50 6.1с/p95 8.5с — очередь применения консумера (~5 файлов/с,
      клиентский аплаер), не мост; повтор дефекта повторной выгрузки ПОЙМАН живьём
      (консумер ре-выгрузил f2r.txt после rename-apply → FileWritten-эхо ×2 в outbox).
- [ ] 4.2 `openspec archive fix-events-volume-coordinates --yes` после зелёного живого круга

## Definition of Done

`go build` и `go vet` с тегами `cfapionly,nosqlite,nogspt,nogateway,nowebdav` зелёные;
`go test ./pkg/cfprovider/... ./pkg/meta/... -count=1` — целевые наборы зелёные (средовые падения
документируются, прецедент F0/F1/F4); `openspec validate` без ошибок; живой круг 4.1.
