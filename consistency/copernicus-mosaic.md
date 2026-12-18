# Locked local multi-tile DEM rehearsal

The [GLO-30 capacity plan](copernicus-glo30-plan.md) inventories source tiles
and bounds logical chunk positions for [issue #24](https://github.com/solomonsealed/icechunk-utm/issues/24).
This offline rehearsal adds a multi-tile source with a single common lattice
and exercises one native commit per zone through `DB.Ingest`.

## Source and seam

[The synthetic fixtures](testdata/copernicus-mosaic/) are two overlapping
PixelIsPoint float32 COGs, each 65 × 96 posts, at the nominal GLO-30 spacing
of 3″ longitude by 1″ latitude near 70.5° N. They share one post column at
24° E, the boundary between UTM zones 34 and 35. The source has varying
heights, including a step immediately east of the shared post, and a
nodata stripe in the west tile. The GeoTIFFs represent synthetic metres
above EGM2008. The output is a 25 m float32 DEM with 250 × 250 spatial
storage chunks, NaN fill and the standard 5 km zone overlap.

The input [lock](testdata/copernicus-mosaic/lock.json) contains both names,
byte sizes and SHA-256 digests, the sampling policy and output settings.
The two locked COGs total 9,011 bytes. The lock's exact SHA-256 is
`60d3b910a2df960f0b0a425ebf79613358c1b4115563935cb0566a83068242c3`.
The [GDAL reference lock](testdata/copernicus-mosaic/reference.json) records
separate output hashes and a third, intentionally conflicting COG that
exercises refusal of inconsistent shared posts.

`source.OpenLocalCOGMosaic` preflights the provided byte cap and opens all
locked files within the given directory. It checks exact sizes and hashes
and keeps verified bytes in a private in-memory store, so subsequent
changes to local files cannot change an already-open source. Reopening a
missing or changed input fails. Each raster opens through `cogsrc` and
`source.NewRaster`, so its real CRS, transform (including PixelIsPoint
registration) and numeric nodata decoding determine its lattice. DEMs with
separate internal TIFF masks will need mask support from the COG adapter.

The source requires north-up EPSG:4326 tiles with matching sample spacing
and integral offsets on a common lattice. Longitude offsets wrap across
the antimeridian. Every requested source block contains the contributing
posts from all intersecting tiles on that lattice. The existing bilinear
warp sampler therefore sees a continuous source grid at the shared edge.
Gaps and missing values leave NaN in the virtual raster. Overlapping valid
posts must agree, and an overlapping NaN cannot erase a valid post. The
conflicting fixture adds one metre to the shared post column and the
source refuses the affected fill.

The local proof accepts 1″ × 1″ and 3″ × 1″ lattices separately and checks
antimeridian geometry. It refuses a mosaic whose longitude spacing changes
between latitude bands, or whose origins fall off the common lattice. The
full-grid driver needs a cross-band sampling policy that interpolates on
the original row lattices, including validity and shared-post semantics.
This source bounds its virtual grid to 2²⁶ cells, its longitude span to
less than 180°, and its per-fill source read to 2²² cells. The caller's
input-byte cap covers verified compressed COG bytes. Decoded buffers and
copies require additional memory. The current `DB.Ingest` scans each zone's
rectangular bounds, including unoccupied windows. A global implementation
needs efficient tile routing and a measured or sparse scan.

## Local interruption and readback

Run the source and replay tests from the repository root. Both use only
local synthetic fixtures and temporary storage.

```sh
GOWORK=off go test ./source ./consistency \
  -run 'TestCOGMosaic|TestCopernicusMosaic' -count=1 -v
```

The test opens a new local repository, creates the two-zone layer, and
calls `DB.Ingest` with both tiles in one source lock and one zone writer.
It stops on the first fill of zone 35, after zone 34 commits four chunks.
There is no final ingest tag at that point. It verifies that the stored
lock matches the input exactly and that the committed first-zone branch
tip stays in place. A same-size modification of one COG and subsequently
removing that COG both prevent reopening the mosaic. The already-open
mosaic still samples its original verified bytes. After restoring the
file, the test opens a new repository handle and source and completes
zone 35 with two chunks. The first zone is skipped. The final immutable
tag is `ingest/copernicus-mosaic/local-v1`. Ancestry from that tag contains
exactly the two zone commits above the starting layer snapshot. Repeating
the ingest skips both zones without additional fills or puts.

[The recorder](record_mosaic.py) makes the two COGs, builds a GDAL VRT
from them, checks its pixel values and affine against the original
synthetic array, and runs GDAL 3.13.3 bilinear warps with exact coordinate
transformation into two 80 × 80 windows centered at the seam. The reference
compares all output cells, including the nodata stripe and the cross-tile
interpolation.

| Zone | Valid cells / 6,400 | Mask differences | Mean difference (m) | RMS (m) | Maximum absolute difference (m) |
| --- | ---: | ---: | ---: | ---: | ---: |
| 34 | 5,331 | 0 | 0.000095 | 0.000425 | 0.001282 |
| 35 | 5,265 | 0 | 0.000085 | 0.000434 | 0.001038 |

The replay requires exact mask equality and a maximum absolute error of
0.01 m. The record was generated with GDAL 3.13.3 and NumPy 2.5.4, using
its configured PROJ data. Re-record using a Python environment with GDAL
bindings and NumPy installed, and inspect any changed fixture hashes.

```sh
PROJ_NETWORK=OFF python3 consistency/record_mosaic.py
```

The rehearsal establishes the aligned multi-tile seam and zone transaction
contract. The global driver still needs identity-checked remote COG range
access, a bounded tile cache, mixed-resolution latitude-band transitions,
source routing around absent catalog entries, and representative dense
and sparse coverage, compression, manifest and read benchmarks. Rebuild
and measure all four overviews on representative data before selecting
an execution budget. The historical AW3D30 comparison, global staging
materialization and publication remain part of issue #24.
