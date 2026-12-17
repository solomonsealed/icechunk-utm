"""Records the reference tools' answers for the Go tests to replay.

    python consistency/record.py proj      # consistency/testdata/proj_cells.json
    python consistency/record.py warp      # warp_*.bin, warp.json (needs gdalwarp on the PATH)
    python consistency/record.py overview  # overview_*.bin, overview.json (needs gdaladdo)
    python consistency/record.py flags     # flags/: a repository, and a copy with a feature flag set
"""
import json
import pathlib
import random
import shutil
import subprocess
import sys
import tempfile

import icechunk
import numpy as np
import pyproj
import rasterio
from rasterio.transform import Affine

OUT = pathlib.Path(__file__).parent / "testdata"
NAN = float("nan")


def zones():
    return [f"{n:02d}" for n in range(1, 61)] + ["upsn", "upss"]


def epsg(zone):
    return {"upsn": 5041, "upss": 5042}.get(zone, 32600 + (int(zone) if zone[0].isdigit() else 0))


def extent(zone):
    if zone in ("upsn", "upss"):
        return 0, 0, 4_000_000, 4_000_000
    return 100_000, -9_000_000, 900_000, 9_400_000


def record_proj():
    rng = random.Random(1)
    levels = {"1m": 1.0, "25m": 25.0, "1km": 1000.0}
    out = []
    for zone in zones():
        x0, y0, x1, y1 = extent(zone)
        crs = pyproj.CRS.from_epsg(epsg(zone))
        inverse = pyproj.Transformer.from_crs(crs, 4326, always_xy=True)
        proj = pyproj.Proj(crs)
        for name, c in levels.items():
            for _ in range(4):
                # Cells a zone can hold: strips within their overlap, caps anywhere off the pole.
                while True:
                    col = rng.randrange(int((x1 - x0) / c))
                    row = rng.randrange(int((y1 - y0) / c))
                    x = x0 + (col + 0.5) * c
                    y = y1 - (row + 0.5) * c
                    lon, lat = inverse.transform(x, y)
                    if zone in ("upsn", "upss"):
                        if abs(lat) > 89.5 or (zone == "upsn") != (lat > 0) or abs(lat) < 79:
                            continue
                    else:
                        cm = -183 + 6 * int(zone)
                        off = (lon - cm + 180) % 360 - 180
                        if abs(off) > 3.2 or not -80 <= lat <= 84:
                            continue
                    break
                f = proj.get_factors(lon, lat)
                out.append(dict(Zone=zone, Level=name, Row=row, Col=col, X=x, Y=y, Lon=lon, Lat=lat,
                                K=f.meridional_scale, Conv=f.meridian_convergence))
    (OUT / "proj_cells.json").write_text(json.dumps(out))
    print(f"{len(out)} cells")


def surface(lon, lat):
    """A smooth surface with detail at about 20 source pixels."""
    return 1500 + 900 * np.sin(np.radians(lon) * 40) * np.cos(np.radians(lat) * 50) + 150 * np.sin(np.radians(lon) * 310 + np.radians(lat) * 270)


def record_warp():
    """A lat/lon source warped by gdalwarp onto a window of the grid, as utm checks its own."""
    # Source: 0.01° cells, about 1.1 km by 0.55 km at 60°N, coarser than the 500 m target.
    rows, cols = 160, 240
    west, north, d = 10.8, 60.8, 0.01
    transform = Affine(d, 0, west, 0, -d, north)
    lons = west + (np.arange(cols) + 0.5) * d
    lats = north - (np.arange(rows) + 0.5) * d
    grid = surface(*np.meshgrid(lons, lats)).astype("float32")
    # A hole, to check no-data handling.
    grid[60:70, 100:120] = np.nan
    meta = dict(rows=rows, cols=cols, transform=list(transform)[:6], targets=[])
    (OUT / "warp_source.bin").write_bytes(grid.tobytes())
    with tempfile.TemporaryDirectory() as tmp:
        src = f"{tmp}/src.tif"
        with rasterio.open(src, "w", driver="GTiff", width=cols, height=rows, count=1, dtype="float32",
                           crs="EPSG:4326", transform=transform, nodata=NAN) as ds:
            ds.write(grid, 1)
        for kernel, zone, level, c, xy in (
            ("bilinear", "32", "500m", 500.0, (610_000.0, 6_680_000.0)),
            ("nearest", "32", "500m", 500.0, (610_000.0, 6_680_000.0)),
            ("bilinear", "33", "500m", 500.0, (390_000.0, 6_680_000.0)),
        ):
            size = 100
            x0, y1 = xy
            te = [x0, y1 - size * c, x0 + size * c, y1]
            dst = f"{tmp}/dst.tif"
            subprocess.run(["gdalwarp", "-q", "-overwrite", "-t_srs", f"EPSG:{epsg(zone)}", "-te", *map(str, te), "-tr", str(c), str(c),
                            "-r", kernel, "-et", "0", "-dstnodata", "nan", "-ot", "Float32", src, dst], check=True)
            with rasterio.open(dst) as ds:
                out = ds.read(1)
                assert ds.transform.a == c and out.shape == (size, size)
            name = f"warp_{kernel}_{zone}.bin"
            (OUT / name).write_bytes(out.astype("float32").tobytes())
            meta["targets"].append(dict(kernel=kernel, zone=zone, level=level, x0=x0, y1=y1, size=size, file=name))
    (OUT / "warp.json").write_text(json.dumps(meta))
    print("warp recorded", meta["targets"])


def record_overview():
    """gdaladdo's average and mode of a known raster at factors 2 and 5."""
    rng = np.random.default_rng(3)
    size = 100
    y, x = np.mgrid[0:size, 0:size]
    cont = (1000 + 300 * np.sin(x / 7) * np.cos(y / 9) + rng.normal(0, 3, (size, size))).astype("float32")
    # Classes in blocks with noise, so every 2×2 and 5×5 block has a clear winner most of the time.
    cat = ((x // 7 + y // 11) % 5 + 1).astype("uint8")
    flip = rng.random((size, size)) < 0.1
    cat[flip] = ((cat[flip] + 1) % 5) + 1
    meta = dict(size=size)
    (OUT / "overview_float.bin").write_bytes(cont.tobytes())
    (OUT / "overview_cat.bin").write_bytes(cat.tobytes())
    with tempfile.TemporaryDirectory() as tmp:
        for name, arr, method, dtype in (("float", cont, "average", "float32"), ("cat", cat, "mode", "uint8")):
            for f in (2, 5):
                path = f"{tmp}/{name}{f}.tif"
                with rasterio.open(path, "w", driver="GTiff", width=size, height=size, count=1, dtype=dtype,
                                   crs="EPSG:32633", transform=Affine(10, 0, 500_000, 0, -10, 5_000_000)) as ds:
                    ds.write(arr, 1)
                subprocess.run(["gdaladdo", "-q", "-r", method, path, str(f)], check=True)
                with rasterio.open(path, OVERVIEW_LEVEL=0) as ds:
                    out = ds.read(1)
                assert out.shape == (size // f, size // f), out.shape
                (OUT / f"overview_{name}_{method}_{f}.bin").write_bytes(out.tobytes())
    (OUT / "overview.json").write_text(json.dumps(meta))
    print("overviews recorded")


def record_flags():
    """A repository icechunk-python creates, and a copy of it that then disables create_tag."""
    out = OUT / "flags"
    shutil.rmtree(out, ignore_errors=True)
    icechunk.Repository.create(icechunk.local_filesystem_storage(str(out / "target")))
    shutil.copytree(out / "target", out / "staging")
    repo = icechunk.Repository.open(icechunk.local_filesystem_storage(str(out / "staging")))
    repo.set_feature_flag("create_tag", False)
    print("flags recorded", repo.disabled_feature_flags())


if __name__ == "__main__":
    {"proj": record_proj, "warp": record_warp, "overview": record_overview, "flags": record_flags}[sys.argv[1]]()
