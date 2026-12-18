# ETOPO1 in all 62 zones

[Issue #19](https://github.com/solomonsealed/icechunk-utm/issues/19) originally
called for migrating and reading the historical Rust `utm` repository on an
external drive and comparing its ETOPO1 ingest with Go. That repository is
unavailable. The maintainer approved a substitute comparison against an
independent GDAL reference from the same public NOAA product. The original
Rust data and its migration are unverified.

## Source and reference

The authoritative [NOAA ETOPO1 ice surface grid-registered GeoTIFF](https://www.ngdc.noaa.gov/mgg/global/relief/ETOPO1/data/ice_surface/grid_registered/georeferenced_tiff/ETOPO1_Ice_g_geotiff.zip)
([DOI 10.7289/V5C8276M](https://doi.org/10.7289/V5C8276M)) is 21601 by 10801
samples. NOAA identifies grid registration as authoritative. The pixel
centres lie on longitude and latitude lines, including both antimeridian
endpoints and poles. The [product details](https://www.ncei.noaa.gov/sites/default/files/2023-01/Product%20Details.pdf)
specify WGS 84 geographic coordinates and a generic sea-level vertical datum.
The TIFF omits both a declared CRS and the AREA_OR_POINT tag. The
existing transform gives the expected grid registration. The GDAL recorder specifies EPSG:4326
as the source CRS and Go supplies `space.LonLatCRS()` in `RasterOptions`.
Both preserve the TIFF's existing transform and use a layer with NOAA's
generic sea-level vertical datum. The Int16 TIFF's declared nodata value
(−2147483648) is outside the representable pixel range. No Int16 pixel
can equal that sentinel. The GDAL and Go transforms must both place
the sample centres at the correct arcminutes.

Use GDAL 3.13.4 and PROJ 9.8.1 from the same pinned image as the repository's
GDAL CI job. The independent recorder selects 80 by 80 cells in each of the
60 plain UTM strips, with varying centre longitudes and latitudes, and one
window in each polar cap at 85 degrees north and south. Each window is
aligned to the 100 m lattice. The 100 m level is deliberate for this
comparison: at the chosen latitudes it is finer than the one-arcminute
source along both axes, so both tools interpolate between the same four
source sample centres. This isolates registration, projection and bilinear
interpolation from the different downsampling kernels at coarser levels.
The comparison samples windows throughout the grid. A full global ingest
remains outside the comparison.

The recorder uses GDAL's warper with bilinear resampling, zero approximation
error threshold, Float32 output and NaN output fill. Go reads the actual
TIFF through `cogsrc` and `source.Raster`, updates one local Icechunk layer
with the sampled windows and opens the exact committed snapshot through
`utmdb.OpenReader`. The test compares every returned cell's validity with
the GDAL mask and compares elevation values where both are present. The
maximum absolute difference must be at most 0.1 m and the absolute mean
difference at most 0.01 m, allowing float32 rounding and the Go interpolation
mesh's small coordinate approximation. These tolerances measure agreement between the implementations. NOAA gives
ETOPO1 a best-case vertical accuracy of about 10 m.

## Reproduce

Download and unpack the pinned source into a local scratch directory
outside the repository. The source and binary reference windows are
generated locally, so the default suite does not fetch or commit a global
dataset.

```sh
mkdir -p /path/to/probe
curl --fail --location \
  https://www.ngdc.noaa.gov/mgg/global/relief/ETOPO1/data/ice_surface/grid_registered/georeferenced_tiff/ETOPO1_Ice_g_geotiff.zip \
  --output /path/to/probe/ETOPO1_Ice_g_geotiff.zip
unzip /path/to/probe/ETOPO1_Ice_g_geotiff.zip -d /path/to/probe
```

The NOAA archive downloaded on 2026-12-18 was 322,544,479 bytes with SHA-256
`5eff00013dcdac4e95a1a507daf1a05db334a331cb7439db3fded4daef2052fb`.
Its ZIP CRC passed. The extracted `ETOPO1_Ice_g.tif` was 466,712,272 bytes.
The recorder and test both verify its SHA-256
`e4c4d8a98aba483012ebafd304942d09e4b880e1e596016573493c1b9536ddb3`.

From the repository root, generate the reference on local disk with a
network-free GDAL container:

```sh
probe_dir=/path/to/probe
docker run --rm --network none --user "$(id -u):$(id -g)" \
  -v "$PWD/consistency/public_etopo1.py:/record.py:ro" \
  -v "$probe_dir:/data" ghcr.io/osgeo/gdal:ubuntu-full-3.13.4 \
  python3 /record.py /data

GOWORK=off UTM_ETOPO1_DIR="$probe_dir" \
  go test ./consistency -run '^TestPublicETOPO1MatchesGDAL$' -count=1 -v
```

The reference manifest includes the source SHA-256, GDAL/PROJ versions,
registration and window coordinates. The binary references are small
little-endian Float32 grids. The Go test writes and reads a temporary local
Icechunk repository. No cloud storage or historical repository is needed.

## Results

With GDAL 3.13.4 (Iowa City), PROJ 9.8.1 and Go 1.26.12 on Linux amd64,
the independent reference matched the pinned snapshot in all 62 zones.

| Measure | Result |
| --- | ---: |
| Cells compared | 396,800 |
| Populated in both | 396,800 |
| Validity-mask mismatches | 0 |
| Mean Go−GDAL | 0.000020 m |
| RMS difference | 0.000776 m |
| Maximum absolute difference | 0.009399 m |

The GDAL sample elevations ranged from about −6,070 m to 4,558 m. A second
GDAL recording produced byte-identical reference grids and manifest. The
same comparison passed under the Go race detector. The cached GDAL image was
`ghcr.io/osgeo/gdal@sha256:6bd883215351afb34f7169ff6b322f87459f751e38740c7060164f1cbcb4db93`.
