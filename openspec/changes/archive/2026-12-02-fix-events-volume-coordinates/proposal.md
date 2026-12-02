# fix-events-volume-coordinates

## Why

События outbox chroot-движков пула meta-proxy записываются с путём в координатах chroot писателя
(`reconstructPath` останавливается на корне движка, `pkg/meta/redis_event.go:197-278`) и пустым
`subdir` — строковая форма корня движку не передаётся (`conf.Subdir` задаётся только прямыми
маунтами). Мост и платформенные консумеры трактуют `path` как объёмно-абсолютный. Итог, доказанный
живьём на stage (задача 11.1 add-cfapi-events-consumer, 02.12 ~00:10 МСК): доставка WatchEvents на
chroot-томах мертва — delivered=0, filtered{outside_subtree}=15, при подписке в корень тома —
authz fail-closed; платформенные консумеры выделяют company-код из неверного пути. Локальные тесты
этого не видели: enqueue-тесты исполняются при `m.root == RootInode`.

## What Changes

- Движок при установке корня (`baseMeta.Chroot`) запоминает каноническую строковую форму корня в
  `conf.Subdir` (новый helper `canonicalSubdir`; сигнатура `m.chroot(inode)` и сигнатура
  `EngineFactory` не меняются). Конструкторы событий не меняются — они уже публикуют
  `Subdir: m.conf.Subdir` и начинают заполнять его для пульных движков.
- Мост в decode (`events_bridge_reader.go`) приводит `path`/`old_path` записи к объёмным координатам
  по `subdir` (новый helper `volumeEventPath`) до ring и предикатов; шаблон кадра строится из
  объёмных координат записи, а не из сырых путей писателя.
- Спеки: домен domain-outbox — координатный контракт события и каноническая форма `subdir`;
  домен domain-events-delivery — приведение к объёмным координатам до предикатов поддерева и authz.
- Документация: устаревшая ссылка `redis.go:298` в tasks.md активного change add-cfapi-events-consumer
  заменяется на фактическую (`pkg/meta/redis_event.go:45-64`) с перекрёстной ссылкой на этот change.

## Non-goals

- Не менять обход `reconstructPath` и не разрешать имена выше корня движка (корень движка —
  граница видимости и авторизации).
- Не менять конструкторы событий (`redis_event.go:89-189`), формат записи стрима, схему
  `JuiceFsEvent`.
- Не менять предикаты моста (`subtreeRel`, `classifyEvents*`, authz) и структуру ring-записи
  (поле `subdir` в неё не добавляется).
- Не менять `pb.WatchEvent`: поля `subdir` у кадра нет и не будет.
- Не ребейзить `inode`/`parent`/`name`: фикс относится только к путям. Иноды — объёмно-глобальные
  идентификаторы, клиент применяет события по путям.
- Не менять `event_filter.go`, `S3Sink`, dead-queue, формулу partition key `vol:subdir+path`.
- Не менять сигнатуру `EngineFactory` и код пула движков.
- Не менять платформу (agio-platform): её консумеры уже ребейзят конкатенацией
  `TrimPrefix(Subdir+Path, "/")`.
- Не мигрировать legacy-записи стрима и не добавлять метрики.

## Capabilities

### Modified

- domain-outbox — координатный контракт `subdir`/`path`/`old_path` и каноническая форма `subdir`.
- domain-events-delivery — приведение к объёмным координатам до предикатов поддерева и авторизации.
