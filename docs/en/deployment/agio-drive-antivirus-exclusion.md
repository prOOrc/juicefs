# Agio Drive on Windows: antivirus exclusion for the sync root

Agio Drive serves files as Cloud Files API placeholders. On a machine with a
real-time antivirus scanner active on the sync root, every file open blocks for
about two minutes. The fix is a configuration condition, not an engine change:
**exclude the sync root path from real-time scanning.**

## Symptom

- Opening any file of the sync root with data access takes 120–121 seconds
  (every open, not only the first one), then returns; the file stays
  dehydrated.
- `clouddrive dehydrate` has no lasting effect: the file is hydrated again when
  the dehydrating process exits.
- The engine log contains `FETCH_AV_STALL` and the application log contains
  `[progress] av-stall: events=<N> files=<K> last=<unix>`; `clouddrive status`
  prints a non-zero `AV stall:` line.

## Root cause

Verified on Windows build 26300 with Microsoft Defender real-time protection
(2026-12-19, A/B/A):

| Condition | Cold server placeholder | Placeholder dehydrated by update |
|---|---|---|
| Defender real-time protection active on the root | open 120.5–121.3 s, every open | open ~121 s |
| Sync root in Defender `ExclusionPath` | open 11 ms | open 11–12 ms, no self-recall |

Mechanism (engine trace): the antivirus scan on open makes the Cloud Files
filter request the **whole file** (`RequiredLength == FileSize`, initiator =
the opening process). The engine delivers it in under 1.5 s (`status=0x0
hresult=0x0`), but with `CF_HYDRATION_POLICY_MODIFIER_STREAMING_ALLOWED` the
platform does not keep the data (allocation stays 0). The platform treats the
hydration as unfinished, waits out two 60-second timeouts, then issues a small
ranged request (`off=65536 len=4096`) that is rejected with `0x8007018e`. Only
then does the open return. Without the scanner the kernel issues ranged
requests immediately.

The undesirable combination is **antivirus × streaming**. The engine answers
correctly; the data is discarded on the platform side.

## Required configuration

Add the sync root path to the antivirus exclusion list. For Microsoft Defender,
from an elevated PowerShell:

```powershell
Add-MpPreference -ExclusionPath "<sync root>"
Get-MpPreference | Select-Object -ExpandProperty ExclusionPath
```

`<sync root>` is the directory registered by `juicefs clouddrive register`
(default `%USERPROFILE%\AgioDrive`; see `clouddrive status`). The same
exclusion can be deployed through Group Policy or Intune (Microsoft Defender
Antivirus → Exclusions → Path Exclusions). The exclusion is required for every
user profile that mounts the drive.

The exclusion is a precondition for two behaviors:

- lazy hydration — opening a placeholder takes milliseconds instead of ~121 s;
- effective dehydration — `clouddrive dehydrate` keeps the file dehydrated.

## How to verify

1. `clouddrive status` — the last line must read `AV stall:   none` (or events
   must stop growing after the exclusion is applied).
2. Open a placeholder that was never opened on this machine with a reader
   process: it must open within 2 seconds.
3. The engine log must not contain new `FETCH_AV_STALL` records. The record
   carries the remedy text:
   `remedy="real-time antivirus scan of the sync root: add a Defender exclusion for <root>"`.

## What does not help

| Attempt | Result |
|---|---|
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

## Related repair

Placeholders left inconsistent by interrupted hydrations (allocation held
while the filter sees no data) are reported and repaired by the administrator
command `juicefs clouddrive repair-inconsistent META-URL PATH [--apply]`: by
default it only reports; with `--apply` it hydrates the file, verifies SHA-256
against the backend and dehydrates it again. Nothing is discarded before the
content is verified.
