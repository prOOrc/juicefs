# fix-outbox-trim-zero-guard — TrimMaxLen=0 действительно отключает усечение потока outbox (F4)

## Why

Справка флага `--trim-max-len` обещает «0 to disable trimming», но код этого не делает: в обеих
точках публикации `pipe.XTrimMaxLen` вызывается безусловно (`pkg/meta/redis_outbox.go:97` и `:122`),
а go-redis v9 для `MAXLEN = 0` отправляет `XTRIM … MAXLEN 0`, полностью затирая поток. Итог:
значение «выключить усечение» уничтожает окно повтора, на которое опираются и релей
`juicefs outbox`, и мост событий (`add-meta-events-bridge`, кольцо = окну удержания). Это баг
соответствия кода собственному интерфейсу, найденный при анализе B0 (вердикт D13 прогона
архитектора 30.11), поэтому оформлен отдельным мелким change.

## What Changes

- В одиночном и пакетном вариантах публикации `XTrimMaxLen` ставится в конвейер только при
  `TrimMaxLen > 0`.
- Справка и дефолт флага не меняются.

## Non-goals

Исполнитель читает этот раздел как запрет.

- Не менять формат записи, продюсер, релей `juicefs outbox`, справку и дефолт флага.
- Не менять значение по умолчанию 10000.
- Не вводить усечение по времени (`MINID`) — волна 3.
- Не менять схему `OutboxConfig` и имена флагов.

## Capabilities

### Added Capabilities

(нет)

### Modified Capabilities

- `domain-outbox` — требование усечения потока (гард нулевого `TrimMaxLen`).

Формат дельты: MODIFIED существующего требования `Redis stream writing`, а не ADDED, как
предполагал B0 §7.3 — иначе после архива старый безусловный «followed by XTRIM MAXLEN»
противоречил бы гард-требованию. Подтверждено владельцем при ревью propose 30.11.

### Skip Specs

- `domain-meta-proxy`, `domain-events-delivery` — не затрагиваются.

## Impact

- `pkg/meta/redis_outbox.go` (две точки-гарда), `pkg/meta/redis_outbox_test.go`, `cmd/outbox_test.go`.
- Влияния на движок, клиента, rclone, WinFsp, CfAPI нет. Секретов нет.

## Related Requirements

- B0 (внешний источник требований): `agio-drive/docs/v3-server-events-requirements.md` v0.2 —
  P13 (окно удержания ≤ 10000 записей), Q1.
- ADR-002 форка (`specs/decisions/ADR-002-outbox-child-events.md`, draft) — модель событий outbox.
- ADR-001 форка (`specs/decisions/ADR-001-hybrid-spec-workflow.md`, accepted) — гибридный
  spec-driven workflow.
- Отсутствие BRD: в форке нет BRD для agio Drive (`specs/index.md`); источником служит внешний
  документ B0 (см. выше).
