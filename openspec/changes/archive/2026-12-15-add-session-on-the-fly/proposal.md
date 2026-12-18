# Proposal: add-session-on-the-fly

## Why

Пин-гидрация запиненных файлов платформой (cldflt U5, спека «Pin и unpin» — «pin
одиночного файла SHALL инициировать немедленную гидратацию через платформу») идёт
МИМО `store.Hydrate`: сессии widening'а создаются ТОЛЬКО в `osStore.Hydrate`
(events-driven revalidate-путь, change add-explicit-self-hydration). Self-FETCH
запиненного файла без сессии обслуживается монолитом — cldflt 26300 дробит
само-чтение на 4–36 КиБ джобы на ~12 КиБ/с (наблюдение 15.12, диагностика
26ddfe85: FETCH_JOB len=4096 initiator=self session=off на pinned mov). Mov'ы,
запиненные без FILE_WRITTEN, никогда не проходят revalidate — существующим
механизмом проблема не закрывается (коорд-канал c1-gap-pin-driven, вердикт
mac-архитектора 1345: «быстрый путь, guard'ы сессий и widening переиспользуются»).

## What Changes

- Первый self-FETCH запиненного файла (initiator=self, STANDARD PinState = PINNED,
  offset в пределах логического размера плейсхолдера S_p) создаёт сессию-НА-ЛЕТУ
  `[offset, округлённый вниз до W, S_p)`, block=W (32 МиБ), в общий реестр
  `hydrationRegistry` — дальше обычный widening/порционный путь без изменений
  (RESTART_HYDRATION, guard'ы «один RESTART на offset»/неэффективность/бюджет,
  порционная доставка ≤ P).
- Pin-проверка — единственный синхронный запрос состояния на пути ответа: при
  создании сессии, до её регистрации, один `StandardInfoOf` на файл. На джобах
  активной сессии синхронных STANDARD/Lstat нет (pendинг-FETCH блокируется на
  локе фильтра — circular wait, инцидент 12.12; FETCH-проба вынесена после
  ответа по той же причине).
- Снятие после unpin — асинхронно: после терминала джобы fire-and-forget
  watcher (`watchOnTheFlyPin`) делает STANDARD-запрос и при не-Pinned снимает
  сессию; следующая джоба файла не находит сессию и уходит монолитом.
- Гоночное двойное создание (lookup и add реестра не атомарны) дедуплицируется:
  `addOnTheFly` возвращает существующую сессию, покрывающую диапазон.
- Non-goal противоречие add-explicit-self-hydration снято: «Не расширять
  RESTART_HYDRATION запросы файлов вне активной сессии явной гидратации» →
  «вне активных сессий явной гидратации И сессий-на-лету» (правка proposal.md
  соседнего change — в объёме этого change).

## Non-goals

- Не менять сессии явной гидратации (`osStore.Hydrate`) и их жизненный цикл —
  сессия-на-лету дополнение, не замена.
- Не менять поведение foreign FETCH (монолит), guard'ы widening'а, порционную
  доставку, FETCH_JOB-диагностику (change add-fetch-diagnostics @26ddfe85).
- Не синхронизировать состояние pin на пути ответа джобы (проверка — только при
  создании; снятие — асинхронно после терминала).
- Не вводить TTL/sweep для сессий-на-лету, по которым fetch'и больше не приходят
  (известное ограничение — design Risks; follow-up при необходимости).
- Не распространять сессию-на-лету на не-запиненные файлы: их self-fetch —
  прежнее поведение (монолит).
- Не пиновать файлы и не инициировать гидрацию самому: сессия только сопровождает
  платформенную pin-гидрацию (фильтр сам пере-запрашивает крупными порциями после
  первого RESTART).

## Related Requirements

- `domain-cfapi-provider` «Pin и unpin» (spec.md:225-244) — pin → немедленная
  гидрация платформой: self-FETCH этой гидрации получает расширение RESTART и без
  явной гидратации движка.
- `domain-cfapi-provider` «Гидратация по требованию» (spec.md:201-215, в редакции
  MODIFIED add-explicit-self-hydration) — «джобы вне активных сессий» дополняются
  сессиями-на-лету; монолитный SHALL остаётся для джоб вне любых сессий.
- Бизнес-документы (BRD/SRS) проблему не адресуют — узел cldflt-специфичен; ссылки
  только на доменную спеку (как в add-explicit-self-hydration).

## Capabilities

- `domain-cfapi-provider`: дельта `specs/domain-cfapi-provider/spec.md` —
  `## ADDED Requirements` («Session-on-the-fly for pinned self-fetch»: создание
  при первом self-fetch, снятие после unpin, дедупликация, запрет синхронного
  I/O состояния на пути ответа).

## Impact

- Код: pkg/cfprovider/fetch.go (hook widening-решения в handleFetchData,
  sessionOnTheFly, watchOnTheFlyPin, onTheFlyPathOf), pkg/cfprovider/hydration.go
  (addOnTheFly с дедупликацией, флаг onTheFly).
- Спеки: дельта домена (ADDED ×1); правка Non-goal в proposal.md
  add-explicit-self-hydration.
- Совместимость: не pinned / foreign — прежнее поведение; сессии явной гидратации
  не затронуты.
