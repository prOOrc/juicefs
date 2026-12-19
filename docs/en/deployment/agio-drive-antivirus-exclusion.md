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
  the antivirus excluded. It is fixed in the engine: the engine hydrates the
  whole-file request itself (`FETCH_WHOLE_FILE` in the serve log).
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
operation return.

The engine cannot see the consumer: it sees the kernel request range only.
The pair "whole-file request answered → later request of the same file
rejected" therefore means that a whole-file request was not satisfied within
the window. The engine reports it as `FETCH_AV_STALL` (the name is kept for
compatibility) and names all known sources in the record.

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
4. The engine log must not contain new `FETCH_AV_STALL` records. The record
   carries the remedy text:
   `remedy="the engine must hydrate whole-file requirements itself (FETCH_WHOLE_FILE in the serve log); if the pair persists, add a Defender exclusion for <root>"`.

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

## Related repair

Placeholders left inconsistent by interrupted hydrations (allocation held
while the filter sees no data) are reported and repaired by the administrator
command `juicefs clouddrive repair-inconsistent META-URL PATH [--apply]`: by
default it only reports; with `--apply` it hydrates the file, verifies SHA-256
against the backend and dehydrates it again. Nothing is discarded before the
content is verified.
