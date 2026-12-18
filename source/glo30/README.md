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
longitude extent. A window touching the pole can select the full ring.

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

The default working-set limits are 512 selected tiles per chunk, two
simultaneous window leases, 32 cached raster metadata entries and eight
in-flight HTTP range requests including response bodies. A 30-second
per-request timeout applies unless the caller supplies one. The context
also bounds waiting for a slot and executing reads. Cache misses for the
same tile share an open, failed opens remain retryable, and eviction leaves
leased rasters available for the active window. Retain a single router
for a job to share those limits. A lease holds at most the selected tile
metadata references, and reads of their pixels continue through the bounded
COG implementation. The caller should supply the overall job deadline and
transfer budget. The window visitor is the integration point for the mixed-
latitude sampling and transaction driver of issue #24.

## Verification

Offline race tests exercise real polar-shaped COGs served by a local TLS
server, pinned metadata and sample reads, cache eviction and concurrent
opens, missing/changed expected objects, request and window slot limits,
cancellation, and retry. Geometry tests cover the UTM strip and latitude
bands, both sides of the antimeridian and the polar caps, independent
sampling of projected polar footprints, and a full ring of 360 polar tiles.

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
the maximum elevation difference was 0.007264 m. The entire live run made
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
