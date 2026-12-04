# Proposal: add-snapshot-static-auth

## Why

Деплой snapshot-сервиса **рядом с метой facility** (главная цель фичи: walk по мете
с локальными RTT, стрим дерева — единственное, что пересекает WAN) упирается в
достижимость platform keymanager из чужого региона: текущий режим аутентификации
(`ResolveS3GatewayCredentials`) требует env-трио keymanager'а и fail-closed падает
без него, а keymanager — ClusterIP платформы, из HK/BJ ECS недостижим. Для facility,
чьи gateway'и исторически живут со статическими ключами в секретах деплоя (legacy
HK-практика), транспорт keymanager'а не нужен: та же пара ключей может быть
провижинена секретом прямо в snapshot-сервис, как это сделано у gateway'ей.

Решение владельца (04.12, GO): добавить в snapshot-сервер **второй режим
аутентификации — статическая пара ключей из env деплоя**; контракт «ревок ≤ 60s через
keymanager» заменяется на **ручную ротацию** (доставить новую пару в секрет + рестарт).
Режим keymanager остаётся для деплоев, где keymanager достижим (центральные сервисы
платформы). Оба деплоя HK (beta, beta-archive) едут на статическом режиме.

## What Changes

- **Static mode аутентификации**: env-пара `AGIO_SNAPSHOT_ACCESS_KEY` /
  `AGIO_SNAPSHOT_ACCESS_SECRET`; сервис валидирует предъявленные клиентом
  `x-access-key`/`x-access-secret` против провижиненной пары — access key и SHA-256
  digest секрета constant-time. Секрет после старта в открытом виде не хранится,
  кэш не нужен (одна пара). `AGIO_FACILITY_ID` в static-режиме опциональна (только
  для логов).
- **Выбор режима при старте** (cmd/snapshot.go, по образцу env-свитча gateway
  platform mode): задана статическая пара → static mode; иначе обязательна keymanager
  трио (как сейчас). Заданы оба одновременно → отказ старта (ошибка конфигурации).
  `keymanager.Close()` в shutdown — только в keymanager-режиме.
- **Спека domain-meta-snapshot**: Requirement «Gateway-key authentication»
  переписывается под два режима; сценарий «Revocation propagates within the
  cache window» (≤ 60s) ПЕРЕПИСЫВАЕТСЯ под keymanager-режим (≤ 60s остаётся
  фактом только там), добавляется сценарий ручной ротации static-режима.
  Комментарии-контракты в коде (TTL «accepted revocation lag», fail-closed
  док-блок) синхронизируются (относятся только к keymanager-режиму).
- Платформенный клиент (agio-platform worker) НЕ меняется: он продолжает присылать
  `x-access-key`/`x-access-secret` per-request; серверный режим для него прозрачен.

## Non-goals

- Удаление keymanager-режима — остаётся как есть для vk-центральных деплоев.
- Динамическая подгрузка пары без рестарта — owner-решение фиксирует ручную ротацию
  с рестартом; hot-reload out of scope.
- Мульти-ключевая статика (список пар) — один facility = одна активная пара.

## Capabilities

### Modified Capabilities

- `domain-meta-snapshot`: аутентификация Walk-запросов — два режима, ручной ревок.
