# Copernicus GLO-30 candidate capacity

[Issue #24](https://github.com/solomonsealed/icechunk-utm/issues/24) tracks
putting a global 25 m DEM in Icechunk. The [Kvalsund pilot](copernicus-pilot.md)
measured a single window. This plan measures the public source inventory and
counts nominal geometric chunk candidates at every level and zone using the
same grid code as the ingest. The storage and request scenarios below still
need representative occupancy and compression measurements.

## Source inventory

The unsigned public `copernicus-dem-30m` bucket contains the publicly released
Copernicus GLO-30 DSM tiles. The product includes vegetation and structures.
AWS documents that the public distribution omits ocean tiles, whose heights
are zero in the product, and that some other tiles are unavailable to the
public. Treat missing keys as lack of a source in this inventory. They do not
establish that the corresponding terrain is ocean.
[AWS Open Data Registry](https://registry.opendata.aws/copernicus-dem/)

On 2026-12-18 UTC, a complete paginated listing returned these counts. The
listing requests use the `Copernicus_DSM_COG_10_` prefix, `max-keys=1000` and
S3 continuation tokens. Only the main DEM TIFF of each tile is included.
[S3 ListObjectsV2](https://docs.aws.amazon.com/AmazonS3/latest/API/API_ListObjectsV2.html)

| Inventory item | Result |
| --- | ---: |
| Listing pages | 424 |
| Object entries examined | 423,200 |
| Unique DEM TIFF keys | 26,450 |
| Sum of source TIFF object sizes | 589,148,446,615 bytes (589.15 GB) |
| Southwest tile latitude range | −90° to 83° |
| Southwest tile longitude range | −180° to 179° |
| Sorted JSONL inventory size | 5,572,290 bytes |
| SHA-256 | `60b9f981e63c88a2201b9ecacd8410d7eed5dc349886cea8a483fdd4335e0942` |

The listing includes keys, source byte sizes, ETags and modification
timestamps. It reads no TIFF body. ETags are opaque object identifiers and
may be multipart tags. A changing bucket can yield different results between
listing pages. Save the exact JSONL with its hash for
any future execution plan, and revalidate object identity when reading data.
The inventory itself is kept outside Git; its derived
[per-zone report](copernicus-glo30-plan.json) is checked in.

To generate a new inventory and plan from the repository root, use Python 3
with the standard library and Go. Listing takes several minutes over the
public S3 endpoint. The collector refuses to overwrite an existing inventory,
excludes non-DEM keys and stops on an incomplete or duplicate listing.

```sh
python3 scripts/glo30-catalog.py /path/to/new-catalog.jsonl
GOWORK=off go run ./cmd/glo30-plan \
  -catalog /path/to/new-catalog.jsonl \
  -sha256 60b9f981e63c88a2201b9ecacd8410d7eed5dc349886cea8a483fdd4335e0942 \
  -chunks 1000,250 > /path/to/glo30-plan.json
cmp consistency/copernicus-glo30-plan.json /path/to/glo30-plan.json
```

The hash in this command locks the recorded input. For a later catalog that
changes, use its newly printed hash, retain both inventories, and compare the
reports before deciding which source set to ingest. The planner requires a
key-sorted, unique inventory of canonical tile filenames with matching signed
coordinates, positive sizes, ETags and RFC3339 modification times. It refuses
an incorrect supplied hash and runs entirely offline. The command accepts
1000, 500 and 250 cells per chunk side, the supported spatial layouts. The
default is 1000 cells. Run the offline collector and geometry tests with
`python3 -B -m unittest discover -s scripts -p test_glo30_catalog.py` and
`GOWORK=off go test ./cmd/glo30-plan`.

## Geometry and overview counts

A tile key encodes its nominal one-degree southwest corner. The planner uses
that one-degree box with `space.Cover` at 25 m and unions the chunk coordinates
from `Window.Chunks`. `space.Cover` includes 5 km zone overlap, clips to each
zone's grid extent and conservatively bounds projected tile edges. It uses all
60 UTM strips and both UPS caps. A separate union using `space.Primary`
ignores the 5 km overlap. The overlap-only count measures candidates present
in the first union and absent in the second, including at the polar and
antimeridian boundaries. Chunks that touch both primary and overlap regions
are counted once in a zone. The report lists each zone, source count and
size, and chunk counts at each level. These are nominal candidate rectangles,
which may include invalid cells, padded corners, boundary-touching chunks
and areas without valid elevations. Actual TIFF footprints and masks, including
pixel registration and interpolation support, may change the count. The
report also counts every possible chunk position from the array shapes,
providing a hard ceiling on the number of distinct logical chunk positions
for one DEM at the specified levels and chunk size. Across all 62 zones and
five levels the full grid contains 1,927,660 positions at 1000 cells or
30,833,200 at 250 cells, corresponding to 7,710.64 or 7,708.30 GB of fully
allocated raw chunks. Retained objects and bytes can exceed those logical
raw counts through history, encoding overhead and repeated or interrupted
writes.

From the native union, each level's chunk coordinate is divided by its parent
factor (2, 2, 5, 2) and deduplicated, matching `RebuildOverviews` with a constant
spatial chunk side in cells. Manifest partitions group the union into the
default 64 × 64 chunk-index regions of each array. A populated partition may
have multiple manifest versions over history. The report counts candidate
partitions in one final layout.

| Chunk side (cells) | Level | Candidates | Primary | Overlap-only | Manifest partitions | Raw full chunks (GB) |
| ---: | --- | ---: | ---: | ---: | ---: | ---: |
| 1000 | 25 m | 335,790 | 329,310 | 6,480 | 566 | 1,343.160 |
| 1000 | 50 m | 91,210 | 89,841 | 1,369 | 321 | 364.840 |
| 1000 | 100 m | 27,351 | 26,819 | 532 | 182 | 109.404 |
| 1000 | 500 m | 2,412 | 2,406 | 6 | 62 | 9.648 |
| 1000 | 1 km | 807 | 807 | 0 | 62 | 3.228 |
| 1000 | All | 457,570 | 449,183 | 8,387 | 1,193 | 1,830.280 |
| 250 | 25 m | 4,996,663 | 4,880,459 | 116,204 | 3,106 | 1,249.166 |
| 250 | 50 m | 1,279,743 | 1,250,043 | 29,700 | 936 | 319.936 |
| 250 | 100 m | 335,790 | 329,310 | 6,480 | 566 | 83.948 |
| 250 | 500 m | 18,099 | 17,897 | 202 | 178 | 4.525 |
| 250 | 1 km | 5,833 | 5,744 | 89 | 122 | 1.458 |
| 250 | All | 6,636,128 | 6,483,453 | 152,675 | 4,908 | 1,659.032 |

The grid specification in [SPEC.md](../SPEC.md) specifies 1000 cells as the
default chunk side. Smaller 250-cell chunks, as used in the pilot, reduce
raw allocated area at candidate boundaries and increase the number of chunk
objects about 14.5-fold across all levels in this inventory. Keep the 1000-cell
layout as the planning baseline pending measurements of validity, compression,
rebuild time and partial-read cost at both sizes. Both sizes have candidates in
`upsn` because the northernmost listed nominal tiles extend to the cap
boundary at 84° N. `upss` includes 3,960 intersecting TIFFs.

## Storage and request scenarios

For a single float32 DEM, each fully allocated raw chunk occupies 4,000,000
bytes at 1000 cells, or 250,000 bytes at 250 cells. Raw full chunk bytes in
the report include all candidate chunks and levels, even where some cells
are invalid. They provide a scale for scenario calculation. Retained bytes
also depend on occupancy, codec overhead, sparse fill behavior, actual
compression, metadata, old versions and unreachable objects.

Suppose a fraction `p` of candidates becomes retained chunk objects and
those objects average a fraction `q` of the full raw chunk size after encoding.
Then the illustrative payload is `raw_full_chunk_bytes × p × q`. The following
are assumptions about the product `p × q`, with the same assumption applied to
every level. Measurements of global compression and occupancy are required
for a capacity reservation. Prices use the announced R2 Standard rate of $0.0185/GB-month before free
tier and billing rounding, and decimal GB. The rate updates for new
pay-as-you-go subscriptions on January 1, 2027 and for existing ones on
March 15, 2027. [Cloudflare R2 pricing](https://developers.cloudflare.com/r2/pricing/)

| `p × q` | 1000-cell GB | $/month | 250-cell GB | $/month |
| ---: | ---: | ---: | ---: | ---: |
| 0.10 | 183.03 | 3.39 | 165.90 | 3.07 |
| 0.25 | 457.57 | 8.47 | 414.76 | 7.67 |
| 0.50 | 915.14 | 16.93 | 829.52 | 15.35 |
| 1.00 | 1,830.28 | 33.86 | 1,659.03 | 30.69 |

The default manifest split's comment estimates roughly 80 KB per 4,096
references. At an illustrative 20 bytes per candidate reference the two
all-level totals are 9,151,400 and 132,722,560 bytes, excluding manifest
container overhead and compression differences. For the native 1000-cell
layout alone this scenario gives 6,715,800 bytes, to compare with the 5.5 MB
land-layer estimate quoted in issue #24. The number of actual
manifest objects depends on occupancy and commit history. The isolated
pilot's single 196-byte manifest is too small to establish a compression
distribution for a global dataset.

If every candidate yields one final chunk object and every candidate partition
one manifest, count one PUT per object. A comparable illustrative read scenario
fetches each of those objects once. At $4.50/million Class A and $0.36/million
Class B operations, the object-only costs are as follows.

| Chunk side | Object PUT count | Class A cost | One GET per object | Class B cost |
| ---: | ---: | ---: | ---: | ---: |
| 1000 | 458,763 | $2.06 | 458,763 | $0.17 |
| 250 | 6,641,036 | $29.88 | 6,641,036 | $2.39 |

These operation scenarios exclude the initial grid and array metadata, commit
snapshots, transaction logs, repo CAS, manifest rewrites, source range reads,
readback and retries. The actual ingest and overview rebuild can write the
same chunk or manifest more than once. Billing units, account usage and
staging retention affect the invoice. The figures describe one final object
layout and its illustrative object operations. An execution budget needs
measured requests per batch and the chosen batching and concurrency policy.

The source side is 589.15 GB if each listed TIFF is fetched once in full. The
per-zone sum is 786.13 GB (34,913 tile-zone intersections, 1.33 times the
unique source bytes) if each zone rereads every intersecting TIFF from
scratch. COG range access, caching, partial read reuse, retrying and index
metadata mean the actual downloaded bytes can differ. At effective payload
rates of 50 or 200 MB/s, the unique source size alone represents 3.27 or 0.82
hours of continuous transfer, and the per-zone sum 4.37 or 1.09 hours. These
are arithmetic transfer scenarios without CPU, queueing, source request
latency or output serialization. They cannot estimate ingest wall time at
an unmeasured concurrency.

## Remaining measurements

The [representative local measurements](copernicus-glo30-measurements.md)
now record actual chunk validity, encoded bytes, inline references, manifest
sizes, request counts and local timings across five public source regions at
both storage chunk sizes. Larger contiguous mosaics and staging measurements
are still required before choosing a global execution budget.

Issue #24 reports 329,210 stored AW3D30 chunks and about $7/month at the
historical $0.015/GB-month rate. The Copernicus default layout's 335,790 native
candidate count happens to be close to that reported actual count. To compare
like for like requires the AW3D30 layer's actual chunk shape, levels, coverage,
retained bytes and manifest inventory, per-zone operations and timings.

Measure representative full-size tiles and chunks across multiple zones and
terrain types, including coastlines, sparse regions, the polar caps and
cross-zone overlap. For each layout, retain counts of filled and skipped
native chunks, the resulting overview counts, compressed object bytes and
manifest statistics, plus range reads, commit writes, retries, bandwidth and
reader timings. Sample dense and sparse terrain separately. Use the Kvalsund
pilot as a measured small-window baseline at 250 cells. Estimate global
compression and read times from the larger set of measurements.
Choose the production layout, execution plan and resource budget from those
measurements and the locked inventory before seeking approval for global
materialization. The inventory and planner use read-only public source
metadata and local computation.

## Global ingest driver

The current library can load one `Source` using `DB.Ingest`, recording the
source lock and one native commit per completed zone, with a bounded number of
concurrent zones and chunk fills. The final ingest tag identifies native data.
`RebuildOverviews` is a subsequent operation. The existing CLI supports
`update -src` from Zarr or Icechunk into one commit and an `overviews` command.
The library's single-COG input path is available through `cogsrc.Open` and
`source.NewRaster`, as exercised by the [Copernicus comparison](copernicus_test.go)
and the Kvalsund pilot. A full catalog requires a driver that combines all
tiles in a logical source and calls `DB.Ingest` for the selected zones. Calling
`Ingest` for each tile with the same source lock would skip later tiles in
already committed zones. Using separate source locks would commit more than
once per zone.

A driver still needs the following behavior.

- Read each tile's actual CRS, affine transform, PixelIsPoint registration and
  validity metadata. The existing GDAL comparison covers tiles with 1″ × 1″
  and 3″ × 1″ spacing. Longitude spacing varies with latitude, so the mosaic must use per-tile
  spacing. Sample neighbors across tile seams
  with the declared interpolation kernel, including shared posts, the
  antimeridian and latitude-band resolution changes. Resolve duplicate sample
  locations deterministically and preserve valid masks and the EGM2008 frame.
- Route each chunk fill to its intersecting tiles and the neighboring samples
  needed for interpolation; skip windows with no available source. The current
  `patchRun.plan` computes one rectangular window per zone from a single
  `Source.Bounds` or `BoundsAt` box. It visits every chunk in that rectangle.
  Either measure the cost of this full bounds scan with inexpensive missing-tile
  rejection, or add a tested sparse chunk-window planner sharing the catalog
  geometry. Include the actual TIFF footprints and interpolation halo when
  choosing candidates. Keep one zone transaction and commit after all its
  contributing tiles are complete.
- Pin the exact source manifest hash, object versions or ETags, byte sizes,
  sampling policy, output layout and frame in the JSON ingest lock. Verify
  source reads against those identities, including range requests, and abort on
  a changed, missing or unreadable expected object. An absent catalog entry
  follows the documented missing-source policy; an unexpected failure to read
  a locked tile is an error. Use cancellation, bounded caches, request deadlines
  and bounded retries. Preserve the existing lock-based resume semantics and
  verify native and overview readbacks at an immutable tag.

The [locked local multi-tile rehearsal](copernicus-mosaic.md) now exercises
adjacent COGs sharing an aligned lattice, exact GDAL validity and height
comparisons at their seam in two zones, interruption, reopen and resume,
idempotence, and missing and changed source refusal. It establishes the
aligned sampling and zone transaction contract. Mixed-resolution
latitude-band transitions, remote identity-checked range reads and global
sparse planning remain to be implemented and measured. The capacity
estimates above use nominal metadata geometry, independent of the actual
occupied chunk set of the future global driver.
