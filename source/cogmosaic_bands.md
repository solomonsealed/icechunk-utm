# Native-post mosaic at latitude-band transitions

[Issue #24](https://github.com/solomonsealed/icechunk-utm/issues/24) needs a
single logical DEM source whose tiles can meet across latitude bands. The
existing `COGMosaic` handles one aligned latitude/longitude lattice. The
new `RasterMosaic` is a per-window sampler of already-open `*Raster` tiles,
including different longitude spacings in adjacent latitude rows. A
catalog-backed Source owns input identity, coverage, tile selection and
cache lifetime and invokes the sampler with the intersecting tiles and
interpolation halo.

## Actual GLO-30 registration

The public COG distributor removes the original DEM's repeated east and
south posts. Each one-degree tile has 3,600 rows at 1 arcsecond latitude
spacing. The longitude spacing increases with absolute latitude and can
change by a noninteger ratio. The product handbook also notes that
original coincident posts at a change of latitude band need not have
identical heights. [Public COG distribution](https://copernicus-dem-30m.s3.amazonaws.com/readme.html) ·
[Copernicus DEM Product Handbook, section 1.2](https://ec.europa.eu/eurostat/documents/7116161/21574904/geo1988-copernicusdem-spe-002_producthandbook_i5.0.pdf/3e3ef7f3-4032-01b5-fd3a-546b0b966d78?t=1747752838735)

On 2026-12-18 UTC, the opt-in pinned reader checked these ten public
COGs against their sizes and ETags in the dated
[catalog plan](../consistency/copernicus-glo30-plan.md). Each metadata
read was one finite 16 KiB range GET. All first post centres are at the
key's west longitude and north latitude (southwest key latitude + 1°).
The last post centres are one native interval short of the east and
south edges, respectively.

| Latitude boundary | Checked southwest keys | Longitude spacing | COG columns |
| --- | --- | --- | --- |
| 50° N | N49 E010, N50 E010 | 1″, 1.5″ | 3600, 2400 |
| 60° N | N59 E010, N60 E010 | 1.5″, 2″ | 2400, 1800 |
| 70° N | N69 E023, N70 E023 | 2″, 3″ | 1800, 1200 |
| 80° N | N79 E020, N80 E020 | 3″, 5″ | 1200, 720 |
| 85° S | S85 E020, S86 E020 | 5″, 10″ | 720, 360 |

At 70° N, for example, N69's first row is exactly at 70° and its
longitude spacing is 2″. N70's last row is 70° + 1″ and its longitude
spacing is 3″. The interpolation crosses directly between these two
original rows. The actual COG row intervals are disjoint.

## Sampling and limits

The `NewRasterMosaic` constructor accepts `[]MosaicTile`, each containing a
unique key and an open full-resolution raster. Inputs must be north-up
EPSG:4326, with unshifted WGS84 and EGM2008 heights and bilinear sampling.
The grids share one latitude post lattice. Every occupied latitude row
has one aligned longitude lattice, whose spacing divides 360°. Same-row
longitude positions wrap periodically through the antimeridian. A tile's
actual pixel centres come from `Raster.Grid`, including the GeoTIFF
PixelIsPoint registration read by `cogsrc`.

For each sample position, interpolate between two adjacent latitude rows.
Within each row, calculate the two neighboring longitude posts and their
weights at that row's actual spacing. Multiply longitude weights by the
latitude weights and sum the four original post contributions. No-data
or absent posts contribute zero valid weight. Require at least one-half of
the full weight to be valid, then divide the weighted sum by valid weight.
This is the existing bilinear validity rule extended to the separate row
lattices. Missing rows do not cause interpolation over a larger geographic
gap. Coincident valid posts on the same aligned row must agree, with a
valid post taking precedence over an invalid one. Mixed longitude spacing
on the same occupied latitude row or off-lattice offsets are refused;
the verified public trimmed COGs avoid that overlapping-row ambiguity.

For a projected destination cell, its inverted corner coordinates set
the per-axis sampling density from the larger edge changes and the finest
contributing native row spacing. A one-post longitude halo admits tiles
whose neighboring posts may contribute. A tile outside the cell's
possible latitude and longitude sample support does not change its density.
Within the cell, use the positions of the evenly spaced subsample centres,
capped at eight samples per axis, and average at least half valid samples. This follows the existing warp validity and bounded
supersampling policy with local derivatives suitable for changing row
spacing. The existing single-lattice `COGMosaic` retains its original
`warp.Fill` path. The mixed sampler reads actual source posts directly,
including on a uniform band, so a router need not change algorithms at
chunk boundaries.

Positions come from squares of 16 × 16 cells. Each has nine exactly inverted
points and a biquadratic between them. Four more exact points check it: if one
is off by more than a hundred-thousandth of the latitude spacing, 0.3 mm for
GLO-30, every position in the square is inverted on its own. At 25 m that
happens within about 60 km of a pole. The squares lie on multiples of 16 in the
zone's own rows and columns, and the tolerance does not depend on the tiles, so
a cell has the same value in whichever window it is filled.

The caller includes source tiles covering the full destination cell extent
and the original post interpolation halo. The GLO-30 maximum longitude
step is 10″ and its latitude step is 1″. The sampler accepts up to one
1,000 × 1,000 destination chunk per fill. It lazily reads native COG array
blocks, matching the raster's chunk layout, and keeps them for that fill.
Decoded source blocks are capped at 16,777,216 cells (128 MiB of float64
values). The TIFF decoder, raster buffers, destination and caller's tile
cache require additional memory. Budget exhaustion returns
`warp.ErrTooLarge`. All selected tiles are supplied by the caller and
reads stay within those tiles. An empty selection can be handled by the
caller as an entirely invalid fill. Actual polar routing, memory and
throughput for full-size dense chunks still require the bounded catalog
source and representative measurements.

## Reproducible verification

The synthetic fixtures in [testdata/cogmosaic-bands](testdata/cogmosaic-bands/)
follow the trimmed COG registration at the 2″/3″ transition. Four crops
meet at 70° N and 24° E, with nonlinear values, a height step across
latitude bands, an invalid stripe and an isolated invalid post. They are
recorded in `float32` with GDAL and include SHA-256s for inputs and answers.

The independent Python/PROJ reference at 25 m evaluates the original
mathematical row lattices and their raw validity weights at exact target
positions. The finer 2 m reference uses GDAL to interpolate *only in
longitude* onto a common 1″ lattice and then run an exact bilinear warp.
In the fully valid interior of this particular source, the intermediate
1″ lattice contains all original 2″/3″ post locations and represents the
same piecewise-linear row interpolant. This provides a separate GDAL
reference at the seam. Go's production sampler uses the original rows
without that intermediate array. The GDAL fine-row comparison exercises
fully valid pixels, while the 25 m original-row oracle and raw weighted
post tests exercise missing-source validity and subsampling.

| Zone | Target | Valid cells | Mask differences | RMS error (m) | Max absolute error (m) |
| --- | --- | ---: | ---: | ---: | ---: |
| 34 | 25 m, 64 × 64, PROJ | 3,234 | 0 | 0.0000047 | 0.0000146 |
| 35 | 25 m, 64 × 64, PROJ | 3,298 | 0 | 0.0000047 | 0.0000152 |
| 34 | 2 m, 80 × 80, GDAL | 6,400 | 0 | 0.0000051 | 0.0000150 |
| 35 | 2 m, 80 × 80, GDAL | 6,400 | 0 | 0.0000050 | 0.0000149 |

Translating the same source grids from 24° E to the antimeridian and
reading UTM zones 60 and 01 yields the same masks and errors. The replay
also checks raw post weights when a neighboring tile or whole latitude
row is missing, refusal of conflicting or misaligned overlaps, decoded
block reuse and budget refusal, invariance under unrelated tile selection,
and agreement with the existing aligned `COGMosaic`.

```sh
GOWORK=off go test -race ./source -run '^TestRasterMosaic' -count=1 -v
PROJ_NETWORK=OFF python3 source/cogmosaic_bands_record.py
```

The recording used GDAL 3.13.3, NumPy 2.5.4 and pyproj 3.8.0, with their
configured PROJ database. It contains synthetic source data only.

The optional public test also opens the actual N69 E023 and N70 E023 tiles
through `source/coghttp` and samples a 16 × 16, 25 m UTM 34 window centered
near 70° N, 23.5° E. One run observed all 256 cells valid and finite,
ranging from 0 to 68.067 m, and read source payloads from both adjacent
bands. Including the ten metadata checks, the run made twelve finite
range GETs and requested 3,739,032 bytes. The public proof reserves at most
40 requests and 8 MiB; every range is identity-checked. The numerical
independent oracle is the synthetic recording above. The public run
checks real registration, identity, source-block reading and coverage.

```sh
UTM_LIVE=1 GOWORK=off go test ./source -run '^TestRasterMosaicPublicBand$' -count=1 -v
```

Actual public Copernicus DEM data are © DLR e.V. 2010–2014 and © Airbus
Defence and Space GmbH 2014–2018, provided under COPERNICUS by the European
Union and ESA. All rights reserved. No real TIFF payload is included in
these fixtures. The full catalog-backed sampler and ingest driver will
use the independently pinned remote reader and sparse chunk coverage.
