# Consistency with the tools this has to agree with

Go tests replay answers recorded from reference tools, and live checks run the
tools themselves when they are available.

| What | Reference | How | Result |
| --- | --- | --- | --- |
| Cell centres, lon/lat, scale factor, convergence in all 62 zones | PROJ, through pyproj | Recorded, `space` tests | 744 cells: worst 0.1 µm, scale within 3e-10, convergence within 1e-9° |
| Bilinear and nearest warps | `gdalwarp -et 0` | Recorded, `warp` tests | Bilinear mean difference 0.0004 m, standard deviation 0.0005 m, on a surface spanning about 2 km |
| Average and mode overviews, factors 2 and 5 | `gdaladdo` | Recorded, `overview` tests | Average within float32 rounding (1e-4), mode identical |
| A Go-written repository, across every kind of boundary, including overviews and a time series | icechunk-python, xarray, rioxarray, with PROJ deciding where cells are | Live, `UTM_PYTHON` | 45 windows, 1.55 million cells within the storage step |
| icechunk-python committing on top, and Go reading that and writing on top of it | icechunk-python | Live, `UTM_PYTHON` | Passes |
| CTrees' public biomass across the 20\|21 strip edge | Its Icechunk repository on S3 | Live, `UTM_LIVE` | Passes: see below |

The live CTrees test reads two time steps of a box at 60°W into a `(time, y, x)`
layer at 100 m, in one commit, and rebuilds overviews. Each zone samples the
source on its own, so the overlap shows how far two independent resamplings of
noisy 99 m data differ: median 3.7 Mg/ha, 95th percentile 25 Mg/ha.

## Running

```sh
go test ./...                         # replays recordings; no Python, network or GDAL

python3.13 -m venv .venv && .venv/bin/pip install -r consistency/requirements.txt
UTM_PYTHON=$PWD/.venv/bin/python go test ./consistency/ -run StandardReaders -v
UTM_LIVE=1 go test ./consistency/ -run CTrees -v     # reads s3://ctrees-agb-100m-global
```

To re-record, with GDAL's `gdalwarp` and `gdaladdo` on the PATH:

```sh
.venv/bin/python consistency/record.py proj
.venv/bin/python consistency/record.py warp
.venv/bin/python consistency/record.py overview
```

## Not checked yet

- GDAL 3.13 or later reading the conventions and `multiscales`, and GDAL 3.14's
  Icechunk driver: GDAL here is 3.10.1.
- Opening a repository written by `utm`, the Rust build, which isn't public yet.
- Real R2 and workerd: everything ran on local disk, in memory, or in Node.
