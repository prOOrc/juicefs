# Proposal: add-explicit-self-hydration

## Why

Самогидратация pinned-плейсхолдеров идёт неявно: `store.Hydrate` читает плейсхолдер
через маунт-путь (`os.ReadFile`, placeholders.go:508-511), а cldflt 26300 превращает
чтение каждой невалидной страницы в отдельный FETCH_DATA длиной 4096 байт. Каждый
джоб платит полную стоимость GET к бакету (~320–380 мс), поэтому self-path идёт со
скоростью ~12 КБ/с: 954 МБ ≈ 22 ч, 2.6 ГБ ≈ 60 ч (наблюдение 15.12, стенд prod
home-john-doe, диагностический движок 26ddfe85: FETCH_JOB len=4096, off +4096,
inflight=1, pieceMs 317–380).

Порочная выдача ответов движка этого не исправляет: размер и частоту джобов задаёт
читатель (философский пересмотр — архитектор 15.12: «монолита нет — фильтр дробит
сам»; M2-матрица на локальном стенде давала 16 МиБ джобы, на 26300 при self-read —
4 КБ).

Историческая заметка: биндинг `CfHydratePlaceholder` существует (pkg/cfapi/cfapi.go:260),
но заброшен после спайка 5.2(3) («сырой вызов AV в cldapi») — change обязан
воспроизвести/устранить причину AV до полного кодинга (гейты T0.1/T2).

## What Changes

- Движок гидратирует плейсхолдеры явным вызовом платформы `CfHydratePlaceholder`
  (через `CfOpenFileWithOplock` handle) вместо чтения невалидных байтов через sync root.
- Явная гидратация режет файл на смежные поддиапазоны (F = workers/2) и выполняет их
  параллельно.
- Мелкий FETCH_DATA внутри явной гидратации расширяется ответом
  `CF_OPERATION_TYPE_RESTART_HYDRATION` до блока W (32 МиБ) с guard'ами
  (один RESTART на offset; отключение при неэффективности; бюджет).
- Расширенные джобы доставляются порциями по ≤ P (8 МиБ) через
  `CfExecute(TRANSFER_DATA)`; память на джоб ограничена P.
- Флаг подключения `BlockSelfImplicitHydration` (consts.go:139, 0x8) становится
  конфигурируемым CLI-флагом serve (default OFF); все self-чтения контента
  плейсхолдеров идут через общий helper.
- Валидация после гидратации и `revalidatePlaceholder` сохраняют семантику и порядок.

## Non-goals

- Не менять FETCH_JOB-диагностику (change add-fetch-diagnostics @26ddfe85).
- Не менять поведение foreign FETCH: чужие чтения, монолитная доставка малых и
  foreign-джобов, приоритеты, overflow-drain.
- Не расширять RESTART_HYDRATION запросы файлов вне активных сессий явной гидратации и сессий-на-лету self-fetch запиненных файлов (add-session-on-the-fly).
- Не включать `BlockSelfImplicitHydration` по умолчанию (перевод default в ON —
  отдельный change после стенд-гейта).
- Не реализовывать запись в плейсхолдер + ACK_DATA вне pending fetch, revert +
  пересоздание.
- Не менять правила валидации (S_p/S_b, чек-суммы), порядок `revalidatePlaceholder`.
- Не переписывать валидационное чтение на потоковое.
- Не трогать инсталлятор, релиз, rclone.conf, settings-базы.

## Related Requirements

- `domain-cfapi-provider` «Гидратация по требованию» (spec.md:201-215) — MODIFIED:
  монолитный SHALL «ровно один CfExecute на задание» ограничен джобами вне
  активных сессий явной гидратации (малые/foreign — прежнее поведение);
  сессионные джобы — RESTART_HYDRATION (мелкие) и порционная доставка (крупные)
  по ADDED-требованиям этого change.
- `domain-cfapi-provider` «Pin и unpin» (spec.md:225-244) — pin → немедленная
  гидрация: теперь через явный механизм (платформа формирует FETCH на диапазоны).
- `domain-cfapi-provider` «Коммит FETCH-гидрации» (spec.md:1243) и «Терминальность
  FETCH-гидрации» (spec.md:1347) — семантика коммита/терминальности сохраняется для
  порций и терминального ответа остатка.
- `domain-cfapi-provider` «Изоляция пула гидрации» (spec.md:806) — явная гидратация
  занимает часть пула (F = workers/2), изоляция требований сохраняется.

## Capabilities

- `domain-cfapi-provider`: дельта specs/domain-cfapi-provider/spec.md —
  `## ADDED Requirements` (6 требований явной гидратации: явная гидратация, fan-out,
  RESTART-расширение, порционная доставка, guard-флаг, summary-лог) и
  `## MODIFIED Requirements` («Гидратация по требованию» — монолитный SHALL
  ограничен джобами вне активных сессий явной гидратации; сценарий
  «Ровно один ответ на задание» — для джоб вне сессий).

## Impact

- Код: pkg/cfapi (RESTART_HYDRATION-маршаллинг в CfExecute — структуры уже объявлены,
  consts.go:232/:411), pkg/cfprovider/fetch.go (session-реестр, widening,
  порционная доставка), pkg/cfprovider/placeholders.go (store.Hydrate → явная
  гидратация), pkg/cfprovider/events_apply.go (порядок revalidate сохранён),
  cmd/clouddrive.go (CLI-флаг), pkg/cfprovider/provider.go (Connect-флаг по конфигу).
- Спеки: дельта домена (ADDED ×6 + MODIFIED «Гидратация по требованию»).
- Стенд: деплой движка, стенд-гейт T8 (критерии МБ/мин, отсутствие <1МиБ джоб).
- Совместимость: флаг default OFF — поведение без флага прежнее; после гейта флаг
  включается на стенде config'ом/аргументом serve.
