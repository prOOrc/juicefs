# Proposal: add-fetch-diagnostics

## Why

On the stand (prod home-john-doe, Windows 26300 + cldflt, engine dd3f51ec) FETCH_DATA jobs of
large placeholders (mov 954 MB / 2.0 GB / 2.6 GB) never complete. The first ~1-2 MB land on
disk, then the file is frozen; the only fetch line repeats with a ~75 s period:

    FETCH_DATA fileID=N: transfer status=0xc000cf1b: CfExecute: HRESULT 0x8007018e [handleFetchData@fetch.go:292]

The line carries neither the requested range, nor the cancel origin, nor the initiator of the
hydration, nor the progress at cancel time. The job geometry on 26300 is unknown (off/len are
not logged) and nobody can tell who re-initiates FETCH_DATA between retries. The candidate
causes (filter-side cancel of long jobs, an engine-side deadline on the self-hydration path,
job starvation on a narrow host path) produce the same line, so a fix cannot be designed.

Decoded for the record: HRESULT 0x8007018e = Win32 398, certutil: «The cloud operation was
canceled by user» — код диапазона ERROR_CLOUD_FILE_* (cldflt-специфика), НЕ
POSSIBLE_DEADLOCK (ранее неверное имя — исправлено в этом change).

## What Changes

- Per-job lifecycle diagnostics for FETCH_DATA in `pkg/cfprovider/fetch.go`: `started`, `piece`,
  `completed`, `canceled`, `failed` records with fileID, transfer key, offset, length,
  initiator, bytes, pieces, inflight, elapsed.
- Cancel-cause classification of a fetch job on the terminal record.
- A diagnostic record for the CANCEL_FETCH_DATA callback.
- Step records around the PIN-revalidate hydration (`revalidatePlaceholder`, `store.Hydrate`).
- A dedicated WARN when `CfExecute` rejects a cancel-status response.
- No functional change: read pattern, response parameters, statuses and timings stay as is.

## Non-goals

- No change to how a job is read or answered: still exactly one response per job, same failure
  response (CompletionStatus, Length, nil buffer).
- No new timeouts, watchdogs, retries, concurrency limits or flags.
- No change to the self-hydration path (`revalidatePlaceholder`, `store.Hydrate`), to Connect
  flags or to the hydration policy.
- No change of the default log level; no new Info-level records on the per-job path.
- No fix of the defect: this change only produces the facts for the fix
  (`add-chunked-fetch-delivery` — проектируется по таблице фактов этого change).

## Related Requirements

- `domain-cfapi-provider` «Гидратация по требованию» (spec.md:201) и «Диагностика таймаутов
  фильтра и FETCH» (spec.md:591) — диагностика дополняет существующие требования, поведение
  не меняет.

## Capabilities

- `domain-cfapi-provider`: дельта specs/domain-cfapi-provider/spec.md — `## ADDED Requirements`
  (1 требование `fetch-job-diagnostics`). Существующие требования не изменяются.

## Impact

- Код: pkg/cfprovider/fetch.go, обработчик CANCEL_FETCH_DATA, pkg/cfprovider/events_apply.go
  (PIN revalidate path), pkg/cfprovider/placeholders.go (store.Hydrate), юнит-тесты рядом с
  существующими fakeStore-тестами.
- Спеки: дельта домена (ADDED).
- Стенд: деплой, воспроизведение на трёх больших файлах, заполнение таблицы фактов (design).
