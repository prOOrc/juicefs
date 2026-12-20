# Agio Drive on Windows: antivirus exclusion for the sync root

Agio Drive serves files as Cloud Files API placeholders. Two behaviors look
alike on a machine with a real-time antivirus scanner active on the sync
root, but only one of them is caused by the scanner:

- **Unsatisfied whole-file request** (does not depend on the antivirus).
  Opening a cold (dehydrated) file for writing, or creating a memory-mapped
  section for it after `FILE_FLAG_SEQUENTIAL_SCAN`, makes the Cloud Files
  filter request the whole file. With
  `CF_HYDRATION_POLICY_MODIFIER_STREAMING_ALLOWED` the platform streams the
  engine's answer and keeps no data on disk; the operation waits out two
  60-second timeouts and fails (60–121 s, error 426). This reproduces with
  the antivirus excluded. It is fixed in the engine: the engine issues the
  hydration request before the first portion of the answer (a fan of
  `CfHydratePlaceholder` sub-range calls, the first one from offset 0);
  the Cloud Files filter (cldflt) then plants the bytes of the answer
  itself — one backend read per whole-file demand (one GET per 4 MiB
  block; `FETCH_WHOLE_FILE` in the serve log).
- **Antivirus scan on open** (caused by the scanner). With real-time scanning
  active on the sync root, every open of a placeholder triggers a scan that
  issues the same whole-file request. **Exclude the sync root path from
  real-time scanning** to avoid it.

## Symptom

- Opening a cold file for writing (an editor saves a change) or mapping a
  section of a cold file after `FILE_FLAG_SEQUENTIAL_SCAN` (property handlers,
  thumbnails, search indexer, players) blocks for 60–121 seconds and fails; on
  engine builds without the whole-file fix the change is lost. Reproduces with
  the antivirus excluded.
- With real-time protection active on the sync root, every open with data
  access is slow: about 120 s on engine builds without the whole-file fix; on
  builds with it — the time the engine needs to hydrate the file, and the file
  ends up fully hydrated.
- `clouddrive dehydrate` has no lasting effect while the scanner re-hydrates
  each opened file.
- The engine log contains `FETCH_AV_STALL` and the application log contains
  `[progress] av-stall: events=<N> files=<K> last=<unix>`; `clouddrive status`
  prints a non-zero `AV stall:` line.

## Root cause

The stall does not depend on the antivirus. Verified on Windows build 26300
with Defender excluded (2026-12-19): opening a cold file for write and section
mapping after `FILE_FLAG_SEQUENTIAL_SCAN` take 60–121 s and fail with
allocation 0; a plain `ReadFile` under the same flag is streamed without a
stall.

Mechanism (engine trace): the filter requests the whole file
(`RequiredLength == FileSize`). The engine delivers it in under 1.5 s
(`status=0x0 hresult=0x0`), but with
`CF_HYDRATION_POLICY_MODIFIER_STREAMING_ALLOWED` the platform keeps no data
for these two consumers (allocation stays 0). The platform treats the
hydration as unfinished, waits out two 60-second timeouts, then issues a
small ranged request that is rejected with `0x8007018e`. Only then does the
operation return. With the antivirus excluded and no engine hydration, the
platform may issue no further callback at all after the answer: the
operation fails after about 120 s (error 426) and the allocation stays 0.
With the whole-file fix, the hydration request is issued before the answer:
early task → session → `CfHydratePlaceholder`; the answer path waits for
the request to be issued before its first `TransferData` (up to 2 s). If
the request is not issued in time (executors busy, queue full), the engine
keeps the previous order: a task after the answer observes the landing and
hydrates.

The engine cannot see the consumer: it sees the kernel request range and
the on-disk data size only. It reports `FETCH_AV_STALL` (the name is kept
for compatibility) on three grounds, named in the `basis=` field, and names
all known sources in the record:

- `whole-file-fetch-answered-then-request-timeout` — a later request of the
  same file is rejected after a whole-file answer;
- `whole-file-fetch-answered-no-landing` — no new on-disk data appears for
  30 seconds after a whole-file answer;
- `whole-file-hydration-failed` — the engine's own hydration of the request
  failed (see the preceding `FETCH_WHOLE_FILE … result=err` line).

On an engine build without whole-file hydration, a whole file streamed with
a single read also leaves no on-disk data and is reported on the second
ground.

With a real-time scanner on the sync root the same whole-file request is
issued by the scan on every open, which makes the scanner the most frequent
source. With Defender active on the root, an open takes 120.5–121.3 s; with
the path in `ExclusionPath` it takes 11 ms (engine build without the fix).

## Recommended configuration

Add the sync root path to the antivirus exclusion list. For Microsoft Defender,
from an elevated PowerShell:

```powershell
Add-MpPreference -ExclusionPath "<sync root>"
Get-MpPreference | Select-Object -ExpandProperty ExclusionPath
```

`<sync root>` is the directory registered by `juicefs clouddrive register`
(default `%USERPROFILE%\AgioDrive`; see `clouddrive status`). The same
exclusion can be deployed through Group Policy or Intune (Microsoft Defender
Antivirus → Exclusions → Path Exclusions). The exclusion is per user profile:
add it for every user profile that mounts the drive.

The exclusion is recommended for two reasons:

- on engine builds that hydrate whole-file requests, every scanned open
  would otherwise end with a full hydration of the file (disk space and time);
- on engine builds without it, every scanned open stalls for about 121 s.

## How to verify

1. `clouddrive status` — the last line must read `AV stall:   none` (or
   events must stop growing after the exclusion is applied).
2. Open a never-opened placeholder with a reader process (no write, no
   section mapping): it must open within 2 seconds.
3. Edit a cold file and map a section of a cold file after
   `FILE_FLAG_SEQUENTIAL_SCAN`: both must complete within 10 seconds, and the
   serve log must contain `FETCH_WHOLE_FILE` for the file.
4. The engine log must not contain new `FETCH_AV_STALL` records. Every
   record carries the remedy text:
   `remedy="the engine must hydrate whole-file requirements itself (FETCH_WHOLE_FILE in the serve log); if the events persist, add a Defender exclusion for <root>"`.

## What does not help

| Attempt | Result |
|---|---|
| Antivirus exclusion alone | Does not fix opening a cold file for write or section mapping after `FILE_FLAG_SEQUENTIAL_SCAN`: both stall with Defender excluded |
| Hydration policy modifier `ALLOW_FULL_RESTART_HYDRATION` (0x8), also with `AUTO_DEHYDRATION_ALLOWED` (0x4) | The stall stays (121 s) |
| Removing `STREAMING_ALLOWED` (modifier 0x0) | The open completes in ~12 s, but the file is **fully hydrated** on first open — unacceptable for large files; rejected |
| `CfDehydratePlaceholder` | Blocks and fails without 0x4; with 0xE blocks for more than 9 minutes; rejected |
| Recreating placeholders, holding the oplock handle, pin → unpin | The stall happens on placeholders that were never dehydrated; the state of the placeholder is not the cause |

## Limits

- Only Microsoft Defender real-time protection with **path** exclusions was
  verified. Other antivirus products and process exclusions were not tested.
- The engine cannot apply the exclusion itself: it requires administrator
  rights. The engine only detects the stall and reports the remedy.
- With the scanner active and streaming disabled, the stall is replaced by a
  full hydration on first open; the detector does not report this case (there
  is no timeout signature).
- The record `FETCH_AV_STALL` does not identify which consumer issued the
  whole-file request; it lists all known sources.
- A hydration canceled by the consumer or by another process (the user
  closes the file while the engine is still hydrating it) is not reported
  as `FETCH_AV_STALL`: the engine writes `FETCH_WHOLE_FILE … result=err` and
  a Debug line `av-stall: whole-file hydration canceled, event suppressed`.
  Only known cancellation codes are recognized; any other code is reported
  as `basis=whole-file-hydration-failed` — the code is in the adjacent
  `FETCH_WHOLE_FILE … err=` line.
- A hydration interrupted by the consumer (the file is closed or the
  process is killed while the engine is still hydrating it) does not
  delay the next open of the file: a cancel callback that addresses a
  request issued less than 45 seconds ago, or cancels the undelivered
  remainder of such a request, marks the file as left by the consumer,
  and the rejected answers of the requests issued before the mark do not
  start the file pause. The verbose serve log shows `FETCH_BACKOFF …
  consumer gone mark set` and one `FETCH_BACKOFF … rejected outcome
  neutralized` per rejected request. A consumer that closes the file 45
  seconds or more after the requests were issued is not recognized: the
  next open waits out the file pause.
- **Whole-file demand (2026-12-20).** Hydration started by a whole-file
  demand completes even after the consumer goes away (editor killed, handle
  closed): cldflt does not cancel the transfer, the file finishes
  downloading in the background (256 MiB — about 12 s; 1 GiB — up to about
  2 min), and the next open or edit reads no backend. The serve log shows
  `FETCH_WHOLE_FILE … result=ok waited=0ms` and
  `HYDRATE_SUMMARY … jobs=0 result=ok`; `--verbose` adds
  `FETCH_WHOLE_EARLY … event=issued`. A `FETCH_WHOLE_EARLY … event=timeout`
  line (Info level, visible without `--verbose`) means the file was read
  twice (previous order).
- This applies when the whole-file task runs *after* the answer (the
  fallback order above) or to explicit hydration sessions; on the early
  order explicit callbacks do not occur. When the whole-file hydration is
  interrupted by the consumer, the platform re-opens the file with ranged
  requests instead of a new whole-file request,
  and the data of these requests is not written to disk. The engine
  recognizes the continuation: the interrupted file is marked, and a
  successfully answered ranged request of that file schedules the whole-file
  hydration again. The task compares the on-disk size with the value recorded
  in the mark: when they differ, another process has landed data (antivirus,
  indexer, a lazy read, a working memory-mapped file) and the task ends
  without hydration, re-recording the new value as the reference. When they
  are equal, the task waits up to one second and then hydrates the file. The
  engine cannot tell such a continuation from a read that lands nothing on
  disk: on a marked file, a streaming read with `FILE_FLAG_SEQUENTIAL_SCAN`
  hydrates the whole file once. The verbose serve log shows
  `FETCH_WHOLE_RESUME … event=armed` at the interruption and
  `FETCH_WHOLE_RESUME … event=trigger` when the continuation is recognized.
  The mark lives 10 minutes from the interruption and is not kept across an
  engine restart: a re-open after the mark has expired or after a restart
  fails with a platform timeout as before.
- The same applies to explicit request cancellation. A whole-file demand
  cancelled by the consumer leaving does not occur in the early order: cldflt
  does not cancel the transfer. When the whole-file request has already been
  answered and the application that requested it is closed or killed while
  the platform's explicit requests for the same file are still in flight,
  the platform cancels these requests. The engine does not answer such a
  cancellation: an explicit request of a file with a whole-file task in
  flight that was issued less than 50 seconds ago keeps delivering its
  portions until it completes, so
  the data of the whole file lands and the next open of the file waits for
  these requests to finish (tens of seconds for a 256 MiB file) instead of
  failing with a platform timeout after 60 seconds. The verbose serve log
  shows one `FETCH_WHOLE_RESUME … event=cancel-held` line per held request
  and `FETCH_WHOLE_FILE … result=ok` when all of them are done. Two side
  effects are expected and need no action: (1) after each completed request
  the platform asks again for a part of its range, and the requests still
  in flight when the last cancelled request is answered are rejected by the
  platform (`CfExecute: HRESULT 0x8007018e`, `FETCH_JOB … phase=failed`) —
  the data is already on disk, and later reads, memory-mapped views and
  edits of these ranges are served from disk without a request to the
  engine; (2) the engine does not mistake these rejections for an antivirus
  stall: for 2 minutes after the last held portion of a request of the file, a
  rejected request of that file is neither reported as `FETCH_AV_STALL` nor
  counted in the `AV stall: events=` line of the engine status, and it does not
  start or extend the file pause. The verbose serve log shows one Debug line
  `av-stall: request timeout pair, event suppressed` with `reason=cancel-held`
  and one Debug line `FETCH_BACKOFF … rejected outcome neutralized (cancel
  held … ago)` per rejected request. No Defender exclusion is needed in this
  case. On a build without the whole-file task (tag `nowholefile`) the
  cancellation is answered at once and the re-open of the file fails with a
  platform timeout, as on the builds before this behaviour.
- A file deleted or moved while the engine still watches its landing is not
  reported: the watch is dropped and the engine writes a Debug line
  `av-stall: landing watch dropped, file gone`. A landing watch whose
  measurement keeps failing for another reason is not reported either: the
  `…-no-landing` ground requires a successful measurement in the second the
  event is recorded (the first failure — Debug line
  `av-stall: landing watch measure failed`).
- A file deleted, moved or replaced by another entry while the engine hydrates
  its whole-file requirement is not reported: before recording the event the
  engine checks the path from the snapshot of the answered monolith and writes
  a Debug line `av-stall: whole-file hydration failed, event suppressed` with
  `reason=path-gone` or `reason=file-replaced`. When the check gives no
  definite answer (access denied, a deletion still pending, a check that did
  not finish within the 3 second limit of a placeholder state query), the
  event is not recorded at once: the landing watch decides, and the engine
  writes a Debug line `av-stall: whole-file hydration failed, event deferred`.
  A landing watch whose path now holds a placeholder with another identity is
  dropped without an event (Debug line
  `av-stall: landing watch dropped, file replaced`). Landing measurements are
  limited by the same 3 second limit: a measurement that did not finish counts
  as a failed measurement (`av-stall: landing watch measure failed`).
- The same rule applies to the pair basis (`whole-file-fetch-answered-then-request-timeout`).
  When the filter rejects a request of the file after an answered whole-file
  request, the engine does not record the event at once: the landing watch checks
  within one or two seconds that the placeholder is still at the path from the
  snapshot of the answered monolith. A deleted, moved or replaced file is not
  reported (Debug line `av-stall: request timeout pair, event suppressed` with
  `reason=path-gone` or `reason=file-replaced`). A request repeated by the
  platform after a held cancellation of the same file is not reported either
  (the same Debug line with `reason=cancel-held`). When the check gives no
  definite answer, the pair waits for the next check (Debug line
  `av-stall: request timeout pair, event deferred`) for at most the 10 minute pair
  window and is then dropped without an event (Debug line
  `av-stall: request timeout pair, event dropped`).
- On engine builds without whole-file hydration, a whole file read with a
  single streaming request is reported as `basis=…-no-landing` although no
  operation stalls.

## Related repair

Placeholders left inconsistent by interrupted hydrations (allocation held
while the filter sees no data) are reported and repaired by the administrator
command `juicefs clouddrive repair-inconsistent META-URL PATH [--apply]`: by
default it only reports; with `--apply` it hydrates the file, verifies SHA-256
against the backend and dehydrates it again. Nothing is discarded before the
content is verified.
