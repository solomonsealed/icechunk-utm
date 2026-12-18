# Kvalsund Copernicus DEM ingest pilot

[Issue #24](https://github.com/solomonsealed/icechunk-utm/issues/24) tracks a global
25 m ingest. This rehearsal covers one window on one zone before any staging
run.

## Input and output

| Item | Value |
| --- | --- |
| Location | Kvalsund, at 70.5° N, 23.95° E |
| Source | [Copernicus GLO-30 tile N70 E023](https://copernicus-dem-30m.s3.amazonaws.com/Copernicus_DSM_COG_10_N70_00_E023_00_DEM/Copernicus_DSM_COG_10_N70_00_E023_00_DEM.tif) |
| Locked input | [92 × 92 PixelIsPoint COG crop](testdata/copernicus_N70_E023.tif), 22,823 bytes |
| SHA-256 | `9d40b8a7d9a64fabeec27bd81651edaf3b9ee1ca02924cd5ee5df9001fd2e373` |
| Source envelope | `23.91445799042162,70.48815537173394,23.98483316285711,70.5117391087778` in EPSG:4326 longitude, latitude order |
| Output | Zone 34N only, metres above EGM2008 in a float32 bilinear DEM at 25 m, 250 × 250 storage chunks |
| Validity | `source.Raster` uses the decoded TIFF values and its valid sampling footprint. Icechunk stores missing cells as NaN. The replay checks the exact mask against the recorded GDAL window. |
| Readback window | 100 × 100 cells, upper-left at easting 608,600 m and northing 7,825,550 m, EPSG:32634 |
| Local repository | Fresh test-owned directory, array `34/dem/25m/dem`, snapshot at Icechunk tag `ingest/copernicus-kvalsund/pilot-v1` |

The source lock also records the native level, chunk size, kernel, units and
output fill. The fixture generator and the GDAL target are recorded in
[`record.py`](record.py) and [`copernicus.json`](testdata/copernicus.json). The
crop is © DLR e.V. 2010-2014 and © Airbus Defence and Space GmbH 2014-2018
provided under COPERNICUS by the European Union and ESA. All rights reserved.

## Local rehearsal

From the repository root, run:

```sh
GOWORK=off go test ./consistency -run '^TestCopernicusIngestPilot$' -count=1 -v
```

The test opens the checked-in crop through `cogsrc` and calls `DB.Ingest` on
local storage. It cancels the second chunk fill, verifies that the source lock
exists and that the branch and tags stayed at their pre-ingest state, then
reopens the repository and completes the zone. A third call reuses the lock
and snapshot with no new fills or puts. The test compares the tagged cells to
recorded GDAL 3.13.4 output and verifies that the temporary repository is
removed. The local command runs in CI and needs no network or GDAL install
once Go modules are cached.

One Linux amd64 run with Go 1.26.12 measured the following.

| Measurement | Local result |
| --- | --- |
| Resume, including repository open | 13.5 ms, one zone commit and two chunks |
| Logical store calls during reopen and resume | 10 gets, 12,937 bytes returned. 9 puts, 42,331 bytes attempted. |
| Whole scratch repository after readback | 19 files, 54,752 bytes, including one 202-byte manifest |
| Tagged readback and comparison | 7.1 ms including the local GDAL replay. All 10,000 cells populated, exact mask, mean difference 0.00019 m and standard deviation 0.00152 m. |

Store calls include unsuccessful reads and count Icechunk's storage API calls.
Wall times and compressed metadata sizes vary across runs. These numbers are
a local baseline for the staged experiment. R2 request counts and reader
Worker latency still need to be measured.

## Proposed staging run

Use the same hashed crop and write only to a private Standard R2 bucket
`icechunk-utm-copernicus-pilot` under `kvalsund/v1/<run-id>/`. Proposed reader
Worker name is `icechunk-utm-copernicus-pilot-reader`, with its R2 binding
pointing at that bucket and its repository rooted at that prefix. Confirm the
Cloudflare account and resource availability with the owner. Use a test
credential scoped to the pilot bucket and an authenticated reader route.

Authorize one zone, one writer, one resume after the intentional interruption,
and eight successful reader requests. Before deploying, verify that the
staging runner counts actual backend operations, including retries and cleanup
lists, and refuses any new operation over its budget. Budget at most 128
objects, 64 Class A operations, 128 Class B operations, 2 MiB uploaded and
2 MiB downloaded. Reserve 4 Class A operations and 8 Class B operations
for inventory and cleanup within those limits. Give each operation a deadline,
allow one retry for a transient failure, and stop the writer on cancellation,
a mismatched input hash, a failed readback, or exhaustion of a cap. Allow
15 minutes for writes and reads and up to 24 hours of retention. Do not
increase limits during the run.

Estimated retained data is about 55 KB, with 2 MiB reserved for variance and
orphaned objects. Estimate tens of object operations for startup, resume and
a small read sample. At the R2 Standard rates of $0.0185/GB-month,
$4.50/million Class A and $0.36/million Class B, the caps amount to about
$0.00034 before free allowances and billing-unit rounding. R2 rounds against
account usage. Budget up to $4.88 in additional rounded R2 units if the pilot
crosses one billing threshold in each meter. This uses an existing Workers
plan, with no plan change or paid transfer. [Cloudflare R2 pricing](https://developers.cloudflare.com/r2/pricing/)

Capture the live write duration, manifests and bytes by prefix, metered
requests and retries, exact validity count, height error and individual cold
and warm read durations. Use the short read sample to report a range. For
cleanup, stop the client and remove the pilot reader, drop its credential,
delete only the run prefix, and verify the prefix is empty before removing
the dedicated bucket. Retain the measured summary and the deletion evidence.

Owner approval of the account, resources and caps is required before any
remote upload or deployment. A one-window result can refine the forecast by
combining measured counts with an immutable tile inventory and a range of
assumed bytes per populated chunk. A global forecast also needs the AW3D30
reference run, overviews, occupancy by zone and realistic concurrency. A
global run and publication are separate decisions.
