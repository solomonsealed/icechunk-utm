# Catalog-backed GLO-30 tile routing

Use the exact key-sorted JSONL inventory created by `scripts/glo30-catalog.py`,
with its SHA-256 from the execution plan. The offline capacity planner and
this router share the same catalog parser. It requires canonical tile keys
and matching one-degree coordinates, a strong ETag, positive representable
byte size, modification time and unique key order. Save the original catalog
and its hash with the endpoint, sampling policy, source frame, grid version
and output layout in the ingest lock.

```go
catalog, err := glo30.ReadCatalog(inventory, expectedSHA256)
if err != nil {
    return err
}
router, err := glo30.NewRouter(ctx, catalog, nil)
if err != nil {
    return err
}
// Metadata-only inspection of the objects a particular chunk will need.
tiles, err := router.Tiles(window)
```

`Bounds`, `Frame` and `CoverageAt` provide the metadata for sparse 25 m
ingest planning. `CoverageAt` expands the nominal degree tile rectangles
by a conservative source-sampling halo of one arcsecond in latitude and
ten arcseconds in longitude, with a small numerical allowance. The maximum
longitude spacing covers the six latitude bands and their transitions.
`space.Cover` includes the output cell footprint, the zone overlap and the
antimeridian. The router indexes those same conservative projected windows
in 100 km bins. A query visits at most four bins for a native chunk, checks
intersection, removes duplicates and returns tile keys in catalog order.
UPS candidates are further refined against the latitude and longitude
bounds of the projected rectangle. Its corners and closest point to the
pole give the latitude extremes, and the corner azimuths give the circular
longitude extent. A window surrounding the pole can select the full ring;
a chunk touching it at an edge or corner needs only the corresponding
hemisphere or quadrant and its sampling halo.

`WithWindow(ctx, window, visit)` opens just the selected objects and calls
`visit` with their `TileRaster` values. The visitor uses the rasters for that
window within the callback. Present objects must read successfully. Missing
catalog keys simply contribute no source samples, while a missing, changed
or malformed expected object stops the read. Tile metadata is read through
`source/coghttp`, which checks the recorded object size and strong ETag on
every range response and rejects HTTP redirects and full-response fallback.
Each opened tile must also match the public source's north-up EPSG:4326
lattice. The public conversion removes the redundant east and south posts:
3600 rows, a longitude-band-dependent column count, the first centre at
key longitude and key latitude plus one degree, and the final centres one
native spacing short of the east and south limits. The source frame is WGS
84 with EGM2008 heights. [Public COG product description](https://copernicus-dem-30m.s3.amazonaws.com/readme.html)

The default working-set limits are 512 selected tiles per sampling piece, two
simultaneous window leases, 32 cached raster metadata entries and eight
in-flight HTTP range requests including response bodies. A 30-second
per-request timeout applies unless the caller supplies one. The context
also bounds waiting for a slot and executing reads. Cache misses for the
same tile share an open, failed opens remain retryable, and eviction leaves
leased rasters available for the active window. Retain a single router
for a job to share those limits. A lease holds at most the selected tile
metadata references, and reads of their pixels continue through the bounded
COG implementation. The caller should supply the overall job deadline and
transfer budget.

The router implements `utmdb.Source` and can be supplied directly to
`DB.Ingest` with a catalog-specific ingest lock. `Fill` delegates the
identity-pinned tiles to the mixed-latitude native-post sampler, preserving
cross-band interpolation and validity masks. A polar chunk with more than
16 candidate tiles subdivides before sampling. Windows that exceed the
configured tile limit or the sampler's decoded-block limit also split
into smaller destination pieces, and the sampler retains the same per-cell
resolution and halo. Pieces are sampled serially within a chunk, and scratch
arrays are limited to the active lease. If a single cell itself exceeds a
configured limit, it returns an error. A bounded catalog sample can wrap
the router's `CoverageAt` to intersect the covered footprints with the
chosen scope, keeping the full router for `Fill` and its source halo.

Neighbouring windows need the same blocks of a tile, and so do the pieces in
which a window at a pole is filled. A router therefore keeps decoded blocks,
in the type of the tile, up to `BlockBytes`. Zero stands for 256 MiB, and a
negative number keeps none.

## Downloaded catalog files

For a local ingest of the downloaded public tiles, retain the original
catalog JSONL and the finalized `downloads.jsonl` alongside the `tiles/`
directory. Each downloads row records the exact original catalog `key`,
`size`, and `etag`, and the lowercase `sha256` of the completed TIFF.
`ReadDownloads` requires the exact downloads manifest SHA-256 and one row
for every catalog key in catalog order. Use both manifest digests in the
ingest lock, together with the absolute tiles directory, frame, sampling
policy, grid version and output layout.

```go
downloads, err := glo30.ReadDownloads(downloadManifest, downloadsSHA256, catalog)
if err != nil {
    return err
}
local, err := glo30.NewLocalRouter(ctx, catalog, downloads, tilesDirectory,
    &glo30.LocalOptions{MaxOpenFiles: 4, MaxVerifyBytes: downloads.SourceBytes()})
if err != nil {
    return err
}
defer local.Close()
if err := local.CheckFiles(ctx); err != nil {
    return err
}
// Supply local as the Source in the locked DB.Ingest patch.
```

`CheckFiles` is a metadata-only preflight of the regular files and exact
sizes beneath the confined tiles root. The router opens TIFFs only for the
selected sampling windows. Before first use of each file, it streams its
complete SHA-256 with a bounded reusable buffer and records the verified
file identity. Subsequent reads use finite local byte ranges, with TIFF
metadata retained by the same bounded raster cache. Verification results
survive metadata-cache eviction for the lifetime of the router. No network
client is needed. `MaxOpenFiles` bounds concurrently open TIFF descriptors
for both hashes and range reads; the default is four. `MaxWindows`,
`CacheTiles`, `MaxTilesPerWindow` and `BlockBytes` retain their usual meanings. The optional
`MaxVerifyBytes`, `MaxRangeReads` and `MaxRangeBytes` reserve the chosen
cumulative budgets before reading. A canceled verification gives its bytes
back, because another caller may have to begin it again. `Stats` reports unique
successfully verified files, verified bytes and reserved verification/range work.

Keep downloaded files read-only during ingest. Each sampling lease and each
range descriptor check the verified file identity, size and modification
time, including when the TIFF reader can serve a cached prefix. Ordinary
modification, truncation or replacement by other bytes stops the ingest. If
nothing but the identity has changed, the router hashes the file again,
since exFAT, FAT and some network drives can give an untouched file another
inode number. That counts as one range read of the whole file. The file
generation checks assume that concurrent writers cannot deliberately
change bytes while preserving its identity, size and timestamp. A fresh
router verifies each file it needs again, including on restart with the
same manifests. Completed zone commits still skip through the existing
ingest lock; the unfinished zones revalidate their needed source files.
Close the local router after all sampling completes.

## Verification

Offline race tests exercise real polar-shaped COGs served by a local TLS
server, pinned metadata and sample reads, cache eviction and concurrent
opens, missing/changed expected objects, request and window slot limits,
cancellation, and retry. Geometry tests cover the UTM strip and latitude
bands, both sides of the antimeridian and the polar caps, independent
sampling of projected polar footprints, and a full ring of 360 polar tiles.

Local-file tests exercise actual-shaped COGs under a scratch tiles root with
spaces in its path. They verify strict manifest agreement, metadata-only
preflight, bounded descriptor/range/hash work, cancellation, cache eviction
with one hash per file per run, size/hash changes, file replacement and
confined paths. A local-file version of the mixed-band ingest rehearsal
commits zone 31, interrupts UPS South, and rejects a same-size altered file
on restart before that zone can commit. After restoration it resumes the
pending zone and repeats idempotently. Both runs verified two files exactly
once (1,374,262 bytes each); the first made 16 local ranges for 75,950 bytes,
and the resumed run made 21 local ranges for 87,738 bytes. Pinned readback
of 144 cells per zone matched the analytic plane within 0.000012 m and
0.000013 m. The source path, catalog and downloads manifest are included in
the local ingest lock.

The full local-file polar proof uses 92 synthetic 3600×360 COGs, each with
1024-pixel blocks, and sets the verification budget to the exact sum of
their sizes. It filled all 1,000,000 cells of a native UPS chunk in about
62 seconds. All 92 files were verified once (3,887,276 bytes), including
across raster-cache eviction, and the fill made 2,121 local range reads
for 33,647,334 bytes. A further near-pole sample succeeded with the already
exhausted verification budget. These timings and read counts use constant
compressed synthetic files. Reproduce this local-only opt-in check with:

```sh
GOWORK=off UTM_GLO30_POLAR_TEST=1 \
  go test ./source/glo30 -run '^TestLocalPolarNativeChunk$' -count=1 -v -timeout 15m
```

The local mixed-band ingest test serves actual-shaped synthetic COGs at the
80° S seam (five-arcsecond and three-arcsecond longitude spacing). It clips
coverage to a small named box, commits zone 31, interrupts the UPS South zone,
reopens the repository, refuses a changed expected object, resumes only the
unfinished zone and confirms an idempotent rerun. At the pinned ingest tag,
144 cells per zone match the analytic reference plane with maximum absolute
differences of 0.000012 m and 0.000013 m, respectively. The test used 38 local
range GETs requesting 180,072 bytes. It also verifies that a tile-cap split
across separated tiles retains the same cell values and masks as an unsplit
read.

An opt-in full-size local check serves 92 synthetic south-pole tiles (3600
rows, 360 columns, 1024-pixel blocks) from a catalog covering all 360
longitudes. One 1000 by 1000 native chunk with a corner at the pole fills
all 1,000,000 cells with the expected constant value. Individual samples at
the pole corner and farther into the quadrant match a direct native sampler
exactly. This proof exercises the default catalog tile cap, polar angular
refinement and decoded-block-safe subdivision. A run on the merged main
sampled the full chunk in approximately two minutes, with 6,555 local
range GETs requesting 78,965,031 bytes. These counts describe the constant
compressed test fixtures, and production transfer and performance depend
on the actual source data. Reproduce it with:

```sh
GOWORK=off UTM_GLO30_POLAR_TEST=1 \
  go test ./source/glo30 -run '^TestPolarNativeChunk$' -count=1 -v -timeout 15m
```

On Linux with Go 1.26.12, the recorded inventory SHA-256
`60b9f981e63c88a2201b9ecacd8410d7eed5dc349886cea8a483fdd4335e0942` produced
26,450 tiles, 589,148,446,615 source bytes, 27,360 bins and 123,467 bin entries.
Index construction took approximately 3.5 seconds and made no HTTP requests.
The existing capacity report was reproduced byte-for-byte using the shared
parser (report SHA-256
`5281da9e3c65a3caa04bd8d00dc13da7e38b134cd99fc4c1f4334ffc3451758c`).

The live test validated actual pinned public metadata in all six longitude
spacing bands, using catalog tiles at N00 E006, N50 E000, N60 E004, N70 E018,
N80 E012 and S90 E000. Each interior window selected one tile and matched
its documented 3600 rows and corresponding width of 3600, 2400, 1800, 1200,
720 or 360 columns. The test then read 256 cells at 25 m on the N70 E023
GDAL reference window in zone 35. All cells had the recorded validity, and
the routed sampler's maximum elevation difference was 0.000004 m. The entire live run made
nine range GETs requesting 635,834 bytes. The test caps total requested
ranges at 4 MiB and 64 GETs and reads only the public unsigned source.

To reproduce, retain the recorded catalog outside the repository. Run the
following with no network for the index-only test, or set `UTM_LIVE=1` for
the additional bounded public reads. The regular repository check skips
this external-catalog test.

```sh
GOWORK=off go test -race ./source/glo30
GOWORK=off UTM_GLO30_CATALOG=/path/to/catalog.jsonl \
  go test ./source/glo30 -run '^TestRecordedCatalog$' -count=1 -v
GOWORK=off UTM_GLO30_CATALOG=/path/to/catalog.jsonl UTM_LIVE=1 \
  go test ./source/glo30 -run '^TestRecordedCatalog$' -count=1 -v
```
