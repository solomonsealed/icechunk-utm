# Consistency with the tools this has to agree with

Go tests replay answers recorded from reference tools, and live checks run the
tools themselves when they are available.

| What | Reference | How | Result |
| --- | --- | --- | --- |
| Cell centres, lon/lat, scale factor, convergence in all 62 zones | PROJ, through pyproj | Recorded, `space` tests | 744 cells: worst 0.1 µm, scale within 3e-10, convergence within 1e-9° |
| Datum shifts from NAD83(2011) and NAVD88 heights to WGS 84 (G2296) at 2020.0, with EGM2008 and ellipsoidal heights, through synthetic GEOID18 and EGM2008 grids | PROJ 9.8.1, through pyproj, picking its own operations | Recorded, `consistency` tests | 40 points: positions within 0.01 µm, heights within 0.05 µm. 40 cells of a NAD83(2011) raster across the 10\|11 strip edge, through `Update`, within float32's step of PROJ's heights |
| COPC update with ground minimum and point count on the 1 m lattice across the UTM 10\|11 strip edge | PDAL 2.10.2, with a datum pipeline selected by PROJ 9.8.1 | Recorded, 4,800 synthetic points and the same geoid fixtures as the datum test | Counts match exactly. Across both zones, 5,200 populated height cells match within 0.0001 m. [Public 3DEP replay](public-3dep.md) uses the 17\|18 strip edge. |
| Bilinear and nearest warps | `gdalwarp -et 0` | Recorded, `warp` tests | Bilinear mean difference 0.0004 m, standard deviation 0.0005 m, on a surface spanning about 2 km |
| Average and mode overviews, factors 2 and 5 | `gdaladdo` | Recorded, [raster-go/overview tests](https://github.com/solomonsealed/raster-go/tree/f74a666761e49bc6cbf11f19402fdb10ee5a4aa3/overview) | Average within float32 rounding (1e-4), mode identical |
| Copernicus DEM tiles through `cogsrc` and `source.Raster` into a 25 m layer, in both zones holding the ground beside a strip edge: one in the Alps, one at 70°N, where cells are 3" by 1" | `gdalwarp -r bilinear -et 0` | Recorded, on crops of the tiles; live, `UTM_LIVE` | 70°N: mean difference 0.0002 m, standard deviation 0.0015 m. Alps: mean 0.002 m, standard deviation 0.22 m: see below |
| Two aligned synthetic PixelIsPoint COGs at a seam inside both UTM zones 34 and 35, with locked local input and interrupted/resumed ingest | GDAL 3.13.3 VRT and exact bilinear warp | Recorded, [local multi-tile rehearsal](copernicus-mosaic.md) | 10,596 valid cells, exact masks, maximum absolute difference 0.0013 m. One native commit per zone. |
| NOAA's grid-registered ETOPO1 ice surface in all 62 zones, sampled through `Update` and pinned snapshot readback at 100 m | GDAL 3.13.4 bilinear warp, PROJ 9.8.1 | Opt-in [public ETOPO1 comparison](public-etopo1.md) | 396,800 populated cells, zero mask mismatches, max difference 0.0094 m, RMS 0.00078 m |
| A Go-written repository, across every kind of boundary, including overviews and a time series | icechunk-python, xarray, rioxarray, with PROJ deciding where cells are | Live, `UTM_PYTHON` | 45 windows, 1.55 million cells within the storage step |
| icechunk-python committing on top, and Go reading that and writing on top of it | icechunk-python | Live, `UTM_PYTHON` | Passes |
| CTrees' public biomass across the 20\|21 strip edge | Its Icechunk repository on S3 | Live, `UTM_LIVE` | Passes: see below |
| A Go-written repository across the 32\|33 edge: the conventions, `multiscales` as overviews, scale and fill, Blosc chunks, and the value at a cell centre at every level | GDAL 3.13.4's Zarr driver on a plain Zarr copy, and GDAL 3.14's Icechunk driver on the repository itself | Live, `UTM_GDAL`, in CI | 16 cells in both zones match Go's, through both drivers. 3.14 is checked against its nightly build, 3.14.0beta1 |
| COGs from `export`: a window north and one south of the equator, each with four overviews | GDAL 3.13.4: `validate_cloud_optimized_geotiff.py --full-check`, `gdalinfo`, `gdal_translate`, `gdallocationinfo` | Live, `UTM_GDAL`, in CI | Valid COGs, labelled EPSG:32633 and EPSG:32733, with the window's transform, nodata, scale and unit. Every value at every level is the bytes Go's `Read` returns, and the centre cell is where Go puts it |

In the Alps, 1" cells are 21 m east to west, narrower than the layer's. There
`warp` averages bilinear samples across each cell, while gdalwarp widens its
bilinear kernel, and the two differ by 0.22 m in a window rising 740 m. At
20 m, where neither does, they differ by 0.002 m. The crops are © DLR e.V.
2010-2014 and © Airbus Defence and Space GmbH 2014-2018 provided under
COPERNICUS by the European Union and ESA; all rights reserved.

The [Kvalsund ingest pilot](copernicus-pilot.md) rehearses cancellation, resume
and readback on local storage and records the proposed limits for a staging run.

The live CTrees test reads two time steps of a box at 60°W into a `(time, y, x)`
layer at 100 m, in one commit, and rebuilds overviews. Each zone samples the
source on its own, so the overlap shows how far two independent resamplings of
noisy 99 m data differ: median 3.7 Mg/ha, 95th percentile 25 Mg/ha.

The GDAL test fails on any warning GDAL prints. Each `multiscales` level has a
`transform.translation` of 0, as geozarr-go's `BuildPyramid` writes it: GDAL
ignores any other value, with a warning, and places each level by its own
`spatial:transform`. The convention's README shows both 0.5 and 0 for a factor
of 2 without defining the units.

## Running

```sh
go test ./...                         # replays recordings; no Python, network or GDAL

python3.13 -m venv .venv && .venv/bin/pip install -r consistency/requirements.txt
UTM_PYTHON=$PWD/.venv/bin/python go test ./consistency/ -run StandardReaders -v
UTM_LIVE=1 go test ./consistency/ -run CTrees -v     # reads s3://ctrees-agb-100m-global
UTM_LIVE=1 go test ./consistency/ -run Copernicus -v # reads Copernicus DEM tiles over HTTPS
UTM_3DEP_DIR=/path/to/scratch go test ./consistency/ -run Public3DEP -v # pinned tile and local PDAL reference
UTM_ETOPO1_DIR=/path/to/probe go test ./consistency/ -run PublicETOPO1 -v # NOAA file and independent GDAL windows
UTM_GDAL=1 go test ./consistency/ -run GDAL -v       # needs GDAL 3.13 or later on the PATH
```

In CI, the `consistency` job and each `gdal` image keep the whole log as an
artifact, and [summary.py](summary.py) puts on the run's page the result, what
each test recorded with `t.Attr` (the versions of Python, PROJ and GDAL it used
and how much it compared) and the first failure. A log that stops early is
reported as incomplete. The `ubuntu-full-3.13.4` image is required, and GDAL's
nightly `ubuntu-full-latest` advisory: its job can fail, with a warning, while
the run passes.

To re-record, with GDAL's `gdalwarp` and `gdal_translate` on the PATH:

```sh
.venv/bin/python consistency/record.py proj
.venv/bin/python consistency/record.py warp
.venv/bin/python consistency/record.py flags
.venv/bin/python consistency/record.py copernicus  # reads the tiles over HTTPS, or from a directory given after it
.venv/bin/python consistency/record.py datum
.venv/bin/python consistency/record.py copc  # requires Docker
```

The overview reductions and their byte-identical gdaladdo recordings now live
in raster-go. Their [original recorder](https://github.com/solomonsealed/icechunk-utm/blob/20a52f16d6b4098e76f2b4d807aaa4fdb960af08/consistency/record.py)
is preserved at its recorded source revision. UTM still tests grid rebuilds
and compares exported overviews with GDAL.

`datum` writes its grids under the names PROJ looks for when GEOID18's and EGM2008's
are missing, `g2018u0.gtx` and `egm08_25.gtx`, so PROJ reads them in their place.
Against the real grids, with PROJ 9.7.1's `cs2cs`, 30 points across the contiguous US agree to
cs2cs's printed precision (10 µm) and heights to 0.004 µm. The shifts reach 1.51 m,
and NAVD88 to EGM2008 changes heights by −1.09 to +0.03 m.

## Not checked yet

- GDAL 3.14's Icechunk driver as released: CI runs the nightly build until then.
- Opening a repository written by the historical Rust `utm` build. The approved
  [independent ETOPO1 comparison](public-etopo1.md) supplies the substitute
  reference. The historical migration remains unverified.
- Real R2 and workerd: everything ran on local disk, in memory, or in Node.
