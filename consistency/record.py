"""Records the reference tools' answers for the Go tests to replay.

    python consistency/record.py proj      # consistency/testdata/proj_cells.json
    python consistency/record.py warp      # warp_*.bin, warp.json (needs gdalwarp on the PATH)
    python consistency/record.py overview  # overview_*.bin, overview.json (needs gdaladdo)
    python consistency/record.py flags     # flags/: a repository, and a copy with a feature flag set
    python consistency/record.py copernicus [dir]  # copernicus_*, copernicus.json (needs gdalwarp, gdal_translate)
"""
import json
import math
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


COPERNICUS = "https://copernicus-dem-30m.s3.amazonaws.com"


def record_copernicus(tiles=None):
    """Copernicus DEM tiles warped by gdalwarp onto a 25 m window in each zone holding the ground beside a strip edge.

    Reads the tiles over HTTPS, or from a directory of them. Keeps a crop of each, written as the tiles are: a
    COG of float32, Deflate with the floating-point predictor, PixelIsPoint. Each window's warp of the crop must
    be the warp of the whole tile, within float32 rounding, so the crop holds everything gdalwarp reads.
    """
    level, c, size, margin = "25m", 25.0, 100, 3
    meta = dict(url=COPERNICUS, cases=[])
    for lat, lon, zones, centre in (
        # Within the 5 km west of 12°E that zone 33 holds as overlap: the Dolomites, in 1" cells.
        (46, 11, ("32", "33"), (11.97, 46.25)),
        # Within the 5 km west of 24°E: Kvalsund, at 70°N, where tiles are 1200 × 3600 and cells 3" by 1".
        (70, 23, ("34", "35"), (23.95, 70.5)),
    ):
        name = f"Copernicus_DSM_COG_10_N{lat:02d}_00_E{lon:03d}_00_DEM"
        src = f"{tiles}/{name}.tif" if tiles else f"/vsicurl/{COPERNICUS}/{name}/{name}.tif"
        tag = f"N{lat:02d}_E{lon:03d}"
        case = dict(key=f"{name}/{name}.tif", crop=f"copernicus_{tag}.tif", targets=[])
        west, south, east, north = 180, 90, -180, -90
        with tempfile.TemporaryDirectory() as tmp:
            def warp(path, zone, te):
                dst = f"{tmp}/dst.tif"
                subprocess.run(["gdalwarp", "-q", "-overwrite", "-t_srs", f"EPSG:{epsg(zone)}", "-te", *map(str, te), "-tr", str(c), str(c),
                                "-r", "bilinear", "-et", "0", "-dstnodata", "nan", "-ot", "Float32", path, dst], check=True)
                with rasterio.open(dst) as ds:
                    assert ds.transform.a == c and ds.shape == (size, size)
                    return ds.read(1)

            warps = {}
            for zone in zones:
                crs = pyproj.CRS.from_epsg(epsg(zone))
                x, y = pyproj.Transformer.from_crs(4326, crs, always_xy=True).transform(*centre)
                x0, y1 = (math.floor(x / c) - size // 2) * c, (math.floor(y / c) + size // 2) * c
                te = [x0, y1 - size * c, x0 + size * c, y1]
                warps[zone] = te, warp(src, zone, te)
                w, s, e, n = pyproj.Transformer.from_crs(crs, 4326, always_xy=True).transform_bounds(*te, densify_pts=21)
                west, south, east, north = min(west, w), min(south, s), max(east, e), max(north, n)
                file = f"copernicus_{tag}_{zone}.bin"
                (OUT / file).write_bytes(warps[zone][1].astype("float32").tobytes())
                case["targets"].append(dict(kernel="bilinear", zone=zone, level=level, x0=x0, y1=y1, size=size, file=file))
            case["box"] = [west, south, east, north]

            # The tile's cells under both windows, with a margin for the kernel.
            with rasterio.open(src) as ds:
                t = ds.transform
                col0, row0 = math.floor((west - t.c) / t.a) - margin, math.floor((north - t.f) / t.e) - margin
                col1, row1 = math.ceil((east - t.c) / t.a) + margin, math.ceil((south - t.f) / t.e) + margin
            crop = OUT / case["crop"]
            subprocess.run(["gdal_translate", "-q", "-srcwin", *map(str, (col0, row0, col1 - col0, row1 - row0)), "-of", "COG",
                            "-co", "COMPRESS=DEFLATE", "-co", "PREDICTOR=FLOATING_POINT", "-co", "BLOCKSIZE=128", "-co", "OVERVIEWS=NONE",
                            src, str(crop)], check=True)
            for zone, (te, want) in warps.items():
                assert np.allclose(warp(str(crop), zone, te), want, rtol=0, atol=1e-3, equal_nan=True), f"{tag}: the crop warps differently in zone {zone}"
        meta["cases"].append(case)
    (OUT / "copernicus.json").write_text(json.dumps(meta))
    print("copernicus recorded", meta["cases"])


if __name__ == "__main__":
    {"proj": record_proj, "warp": record_warp, "overview": record_overview, "flags": record_flags,
     "copernicus": record_copernicus}[sys.argv[1]](*sys.argv[2:])
