# Tasks: fix-events-volume-coordinates

## 1. Писатель: канонический subdir

- [ ] 1.1 `pkg/meta/base.go`: `canonicalSubdir`; присваивание `conf.Subdir` в `baseMeta.Chroot`
      только на успехе (исходный аргумент сохранить до цикла); `m.chroot(inode)` без изменений
- [ ] 1.2 `pkg/meta/events.go`: комментарий поля `Subdir` — каноническая форма, `path`/`old_path`
      относительно него
- [ ] 1.3 Тесты `pkg/meta/redis_event_chroot_test.go` (новый): chrooted-enqueue против реального
      Redis через `newTestRedisMetaWithOutbox` — `TestChrootedMkdirPublishesSubdir`,
      `TestChrootedRenamePublishesSubdirBothPaths`, `TestChrootedCreatePublishesSubdir`,
      `TestChrootSubdirCanonicalForm`, `TestRootWriterOmitsSubdir`
- [ ] 1.4 Гейты: `go build` / `go vet` с тегами `cfapionly,nosqlite,nogspt,nogateway,nowebdav`;
      `go test ./pkg/meta/ -run 'TestChroot|TestRootWriter' -count=1`

## 2. Мост: ребейз в decode

- [ ] 2.1 `pkg/meta/events_bridge_reader.go`: `volumeEventPath`; `decode` ребейзит `path`/`old_path`
      до ring; `Path`/`OldPath` шаблона кадра — из `rec.path`/`rec.oldPath`
- [ ] 2.2 Комментарии: `events_bridge_ring.go` (объёмные координаты гарантируются decode),
      `events_bridge_filter.go` (вход `subtreeRel` уже объёмный)
- [ ] 2.3 Тесты `pkg/meta/events_bridge_reader_test.go` (новый): `TestVolumeEventPath` (таблица),
      `TestDecodeRebasesWriterSubdir`; `pkg/meta/events_bridge_server_test.go`:
      `TestWatchEventsChrootedWriterCoordinates` — 4 случая (a: кадр rel-пути, б: outside_subtree,
      в: регрессия volume-root писателя, г: перемещение эквивалентно объёмной записи)
- [ ] 2.4 Гейты: те же теги; `go test ./pkg/meta/ -run 'TestVolumeEventPath|TestDecodeRebases|TestWatchEventsChrooted' -count=1`;
      существующие 12 тестов фильтра и сьюты моста/сервера — без правок зелёные

## 3. Спеки и документация

- [x] 3.1 Артефакты change записаны (proposal/design/tasks + дельты domain-outbox,
      domain-events-delivery с дословным CARRY-OVER); `openspec validate fix-events-volume-coordinates`
- [ ] 3.2 `openspec/changes/add-cfapi-events-consumer/tasks.md` (блок «ДОПОЛНЕНИЕ 02.12 ~00:10 МСК»):
      ссылка `redis.go:298` → `pkg/meta/redis_event.go:45-64` + перекрёстная ссылка на этот change
- [ ] 3.3 Заметки платформе (design.md, раздел «Заметки платформе») — доложить владельцу в отчёте

## 4. Живой гейт

- [ ] 4.1 Деплой meta-proxy на stage с фиксом, повтор круга 11.1 add-cfapi-events-consumer:
      delivered > 0, p50 <= 2s / p95 <= 5s
- [ ] 4.2 `openspec archive fix-events-volume-coordinates --yes` после зелёного живого круга

## Definition of Done

`go build` и `go vet` с тегами `cfapionly,nosqlite,nogspt,nogateway,nowebdav` зелёные;
`go test ./pkg/cfprovider/... ./pkg/meta/... -count=1` — целевые наборы зелёные (средовые падения
документируются, прецедент F0/F1/F4); `openspec validate` без ошибок; живой круг 4.1.
