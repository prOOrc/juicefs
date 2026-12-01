# Design: fix-events-volume-coordinates

## Поток после фикса

```
Писатель (движок пула meta-proxy, Chroot с ключом пула "companies/home-john-doe")
  -> JuiceFsEvent{ Subdir:"/companies/home-john-doe", Path:"/probe-stage/mv" }
  -> XADD juicefs:outbox
  -> мост: decode ребейзит в "/companies/home-john-doe/probe-stage/mv" -> ring
       (volume-absolute — задокументированный контракт events_bridge_ring.go)
       -> classify: subtreeRel("/companies/home-john-doe", ...) = "/probe-stage/mv"
            -> authz -> кадр подписчику с путём "/probe-stage/mv"
  -> outbox-consumer: FilterEvent (сырые поля) -> S3Sink JSON целиком
       -> платформа: TrimPrefix(Subdir+Path, "/") — без изменений на её стороне
```

## Пакет pkg/meta — писатель

Файл `pkg/meta/base.go`.

- Новый helper (только package `path`, не filepath — тесты на Windows):

```go
// canonicalSubdir normalizes the engine root string into the canonical form
// published as JuiceFsEvent.Subdir (fix-events-volume-coordinates): leading
// slash, no trailing slash; "" (volume root) and "/" both normalize to "".
func canonicalSubdir(subdir string) string {
	if subdir == "" {
		return ""
	}
	if p := path.Clean("/" + subdir); p != "/" {
		return p
	}
	return ""
}
```

- Присваивание — в `baseMeta.Chroot` (base.go:2879-2903) ТОЛЬКО на успехе (все компоненты
  разрешены, errno == 0): сохранить исходный аргумент до цикла и по успеху
  `m.conf.Subdir = canonicalSubdir(orig)`. При ошибке разрешения `conf.Subdir` не пишется.
- Сигнатура `m.chroot(inode)` НЕ меняется: единственный продовый вызов — внутри цикла `Chroot`
  (base.go:2895), но есть три тестовых вызова с собственной семантикой
  (base_test.go:1181, :5122, subdir_test.go:421); инвариант «`conf.Subdir` — строковая форма
  `m.root`» обеспечивается тем, что оба поля пишет один `Chroot`.

Файл `pkg/meta/events.go`: комментарий поля `Subdir` — каноническая форма, `path`/`old_path`
относительно него.

Побочные эффекты установки `conf.Subdir` на пульном движке — отсутствуют по фактуре: единственные
использования поля в pkg/meta — инициализация метрики `subdir_info` (base.go:603-607, читается при
`Init` ДО первого `Chroot` — метрика не меняется) и 7 точек `Subdir: m.conf.Subdir` в
`redis_event.go` (целевой эффект). Фабрика прокси (`outboxConfFromContext`, cmd/meta_proxy.go:73-80)
создаёт свежий `*Config` (`meta.DefaultConf()`) на каждый движок — шаринга конфига между движками нет,
мутация `m.conf.Subdir` одного движка не видна другим.

## Пакет pkg/meta — мост

Файл `pkg/meta/events_bridge_reader.go`.

```go
// volumeEventPath rebases a writer-relative outbox path onto volume-absolute
// coordinates (fix-events-volume-coordinates): subdir is the writer's engine
// root as published in the event (canonical form, may be empty for a
// volume-root writer). Empty paths stay empty — the "Unresolvable path yields
// empty path" contract of domain-outbox must survive the rebase. path.Clean
// tolerates every legacy form of subdir ("", "a/b", "/a/b", "/").
func volumeEventPath(subdir, p string) string {
	if p == "" || subdir == "" {
		return p
	}
	return path.Clean("/" + subdir + p)
}
```

- `decode` (:174-195): `rec.path = volumeEventPath(ev.Subdir, ev.Path)`;
  `rec.oldPath = volumeEventPath(ev.Subdir, ev.OldPath)`.
- Шаблон кадра: `rec.ev` строится так, что `Path`/`OldPath` шаблона равны `rec.path`/`rec.oldPath`
  (объёмные координаты), а не сырым `ev.Path`/`ev.OldPath`. Существует две точки append в ring
  (живой XREAD :103-105 и preload :144-147) — обе проходят один `decode`.
- `events_bridge_ring.go` (:31-40): комментарий полей `path`/`oldPath` дополнить — объёмные
  координаты гарантируются decode, writer-relative пути ребейзятся по `subdir`.
- `events_bridge_filter.go` (:28-33): комментарий `subtreeRel` дополнить — входные пути записи
  уже объёмные.

## Windows-специфика

Тесты гоняются на Windows: только `package path` — `filepath.Clean` дал бы обратные слэши в
объёмных путях.

## Совместимость

- Писатель и мост — один бинарник meta-proxy: фикс атомарен при редеплое прокси. Окно
  несовместимости — только in-flight backlog стрима.
- Legacy-записи (subdir пуст, путь chroot-relative) трактуются как объёмные — то же поведение,
  что сегодня (fail-closed на предикатах); записи короткоживущие (XTRIM).
- JSON писателя в корне тома не меняется (subdir опущен) — линия "volume-root writer"
  побайтово прежняя.
- Partition key chroot-писателей становится `vol:/subdir/path` — как в зеркале платформы
  (event_envelope_builder.go:68); смена ключа влияет только на группировку партиций.

## Безопасность

Объёмный путь события = subdir писателя + путь внутри его chroot; имена выше chroot в стриме
не появляются (`reconstructPath` останавливается на корне движка). Читатели стрима — доверенные
серверные компоненты (мост, outbox-consumer, платформа). Клиент получает только rel-пути внутри
поддерева и после authz.

## Заметки платформе (вне скоупа, доложить владельцу)

1. Collapse supersede-ключ `(volume, path)` без subdir (`collapse.go:154-158`): после фикса
   события двух прокси на одном volume с разными subdir перестают взаимно подавляться ложно —
   ключ становится корректным; исторически был неверным.
2. JSON в OSS-очереди для chroot-писателей теперь содержит company/home-префикс в `subdir`
   (раньше поля не было) — политики доступа к очереди это уже покрывают, владелец должен знать.
3. `event_filter.go:30-53` дропает пользовательские пути вида `<chroot>/.sys/…`, `<chroot>/tmp/…`,
   `<chroot>/minio-internal/…` как внутренние — пре-существующий false-positive; coordinate-aware
   фильтр — отдельный change.
4. Нормализации (path.Clean) при конкатенации на платформе нет — правило рассчитано на subdir с
   ведущим слэшем и path с ведущим слэшем; фикс канонизирует обе формы на стороне форка.
