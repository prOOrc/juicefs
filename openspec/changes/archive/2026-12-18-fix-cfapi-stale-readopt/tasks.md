# Tasks

## 1. Recreate/adopt в walk-классификации

- [x] 1.1 classifyOccupied: заменить classifyIdentity на StandardInfoOf +
      classifyIdentityInfo (формат identity + локальный инод из того же ответа).
- [x] 1.2 Ветка kind != identityOwn: adopt каталога (plain или наш stale-формат) —
      idx.Put + subdirs, без мутации диска.
- [x] 1.3 Ветка файла: наш 8-байтный формат + инод ≠ hub + атрибут-положительный →
      recreate (markSelfEvent + Remove + createEntry + applyCreateResult); отказ
      Remove (кроме NotNotExist) → откат в conflict; только при allowCreate.
- [x] 1.4 Юнит-тесты: adopt plain-dir, adopt foreign-dir, recreate stale-файла
      (convert с hub-инодом), attr-negative conflict, EEXIST без зацикливания;
      walk-тест merge-семантики (бывш. TestWalkConflictDirSkipsSubtree).

## 2. Запрет выгрузки дефидрированного источника

- [x] 2.1 runIngest errStateQueryTimeout-unknown: перед фолбэком StateOf атрибутная
      проверка; placeholder → return nil + Warn [stale_readopt].
- [x] 2.2 Юнит-тесты: таймаут + атрибут-положительный источник → backend не тронут;
      атрибут-отрицательный → прежний фолбэк (контент в backend, запись в индексе).

## 3. Верификация

- [x] 3.1 go vet + go test ./pkg/cfapi ./pkg/cfprovider ./pkg/fs (полный пакет — ok).
- [x] 3.2 Сборка движка CGO_ENABLED=0, теги cfapionly,nosqlite,nogspt,nogateway,nowebdav.
- [x] 3.3 Живой стенд: деплой → reconnect → walk → 18 файлов материализуются,
      Err22-открытия уходят, журнал без выгрузок.
- [x] 3.4 Матрица гидрации: T1 on-demand (+md5 vs sigma), T2 streaming 4GB,
      T3 recursive pin каталога, T4 recursive дефидрация каталога.
- [x] 3.5 Отчёт в coord + архивация change.
