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

## Live staging result, 2026-12-18

The owner approved this one-window run. The [pilot Worker](../worker/pilot/)
and the local rehearsal share the fixed ingest and GDAL readback driver.
The [recorded result](copernicus-pilot-live.json) contains the returned
per-request measurements and cleanup evidence. The live run used Go 1.26.12,
Wrangler 4.152.0, icechunk-go v0.3.0 and zarr-go v0.3.0 on the tested main
base `d28ae70`.

The private Standard R2 bucket and dedicated authenticated reader Worker
were created at 03:06:28 UTC under an isolated run prefix. The writer used
the binding with a one-retry transport policy and paced attempts to replace
the shared repo object by at least 1.1 seconds. It canceled the second fill,
checked the saved lock and unchanged branch, opened the repository again
and completed two chunks in one zone commit. A final repeat skipped the
zone with no new fills or puts. All eight read requests resolved the same
immutable ingest tag.

| Measurement | Live result |
| --- | --- |
| Writer HTTP round trip | 8.487 s |
| Create grid and layer | 3.592 s |
| Interrupted ingest | 0.580 s |
| Reopen and resume | 3.063 s, 12 Class B operations, 9 puts |
| Idempotent repeat | 0.410 s |
| Writer R2 operations | 24 Class A (23 puts and 1 list), 37 Class B (33 gets and 4 heads) |
| Repository inventory after ingest | 18 repository objects, 54,759 bytes, plus a 1-byte receipt |
| Zone 34 native manifest | 1 manifest, 196 bytes |
| Chunk objects | 3 objects, 36,854 bytes, including the interrupted write's unreachable chunk |
| GDAL readback, every read | All 10,000 cells valid, exact validity mask. Mean difference 0.00018665 m, standard deviation 0.00151667 m, maximum absolute difference 0.00914764 m. |
| Each tagged read | 5 gets, 38,714 object bytes returned, and one 1-byte slot receipt |

The direct R2 binding counters match the local matrix's call counts, so
there was no observed extra retry. Reader durations include opening a
fresh repository handle, decoding the window and comparing against the
GDAL recording. The client uses a fresh HTTPS connection for each request,
so its round trip includes TLS, the slot claim and response overhead.

| Read | Go read and comparison (ms) | HTTP round trip (ms) | Go runtime |
| --- | ---: | ---: | --- |
| 1 | 498 | 815 | Warm |
| 2 | 374 | 706 | Warm |
| 3 | 262 | 567 | Warm |
| 4 | 257 | 624 | Warm |
| 5 | 257 | 658 | Warm |
| 6 | 266 | 760 | Warm |
| 7 | 246 | 540 | Warm |
| 8 | 249 | 584 | Warm |

The eight reads all reused a running Wasm runtime, with a fresh repository
handle per request. The writer was cold. A cold reader invocation was not
observed in this bounded sample, so the range describes warm runtimes
with cold repository handles.

### Metered budget and cleanup

The fixed writer, eight readers and cleanup accounted for 34 Class A
operations and 77 Class B operations, 58,551 attempted upload bytes and
340,620 downloaded object bytes, including the 1-byte receipts. Peak
retained data was approximately 54,768 bytes in 27 keys. The cleanup
request deleted all 27 keys and listed the prefix again to verify that
it was empty (2 Class A operations, included in the totals). Both the
dedicated Worker and the empty bucket were deleted, and independent
read-only API probes at 03:08:14 UTC returned Worker-not-found (10007)
and bucket-not-found (10006). The temporary bearer file was removed.

The budget is for R2 object payloads. The separately uploaded Worker
bundle was 12,190.91 KiB raw, 3,289.97 KiB gzipped. The Class A/B
figures measure actual binding invocations, including conditional
attempts, heads and lists. The account-level resource creation and
existence probes are separate control-plane operations covered by the
reserved headroom. The run was well within the 64 Class A, 128 Class B,
2 MiB in each direction and 128-object caps.

At the conservative R2 Standard rate, the measured binding operations
have an unrounded marginal estimate of about $0.00018, plus a negligible
one-day retained payload charge. The cost with account-wide billing-unit
rounding can reach $4.879 if the run crosses one threshold in each
R2 meter. At the configured 10 s Worker CPU ceiling, the maximum 11
client invocations would add about $0.0022 before any existing Paid
allowance. These are usage estimates, rather than a reading of the
account's invoice.
[Cloudflare R2 pricing](https://developers.cloudflare.com/r2/pricing/) ·
[Workers pricing](https://developers.cloudflare.com/workers/platform/pricing/)

### What can be forecast from this pilot

This was a mostly sparse window written into 250 × 250 float32 storage
chunks. As a capacity illustration for that **same chunk size**, one
million stored chunk objects at the sample's average compressed size
(36,854 / 3 = 12,285 bytes) would occupy 12.3 GB. The sample's bytes per
committed chunk including the interrupted write (36,854 / 2 = 18,427 bytes)
would give 18.4 GB per million committed chunks. One million fully
allocated raw float32 chunks hold 250 GB before compression and codec
overhead. At $0.0185/GB-month these three storage scenarios are about
$0.23, $0.34 and $4.63 per million chunks per month, respectively,
excluding metadata and requests. They are scenario inputs for a forecast,
with no measured compression distribution for dense or heterogeneous
terrain.

The result cannot supply the global chunk count or its compression
distribution. That needs the immutable full tile inventory, zone
overlap, the chosen global chunk layout and the occupancy, compressed
size and overview count of representative full-size chunks in many
zones. The single native 196-byte manifest also cannot establish global
manifest count or size. The [original issue](https://github.com/solomonsealed/icechunk-utm/issues/24)
reports 329,210 AW3D30 chunks as a historical comparison. Its chunk
shape, byte inventory and elapsed per-zone measurements are still
needed to compare like for like. The issue's approximately $7/month
AW3D30 estimate at $0.015/GB-month would be about $8.63/month at
$0.0185/GB-month if the retained byte volume stayed identical. Using
this pilot's sparse compressed
chunk sizes directly against that count would be misleading.

For a full ingest forecast, count chunk puts and retries per zone, add
manifest, snapshot, log and repo traffic per commit, and account for
overview rebuilds and staging retention. The observed reader range is
a small warm-runtime sample. Scaling ingest time also needs measured
sustained bandwidth, concurrent-zone contention and larger source reads.
A global backfill and data release remain separate decisions.

The [public GLO-30 candidate capacity plan](copernicus-glo30-plan.md)
now records an inventory hash, nominal per-zone native and overview
chunk counts, two spatial layouts, and storage and request scenarios.
Representative occupancy and compression measurements remain outstanding.
