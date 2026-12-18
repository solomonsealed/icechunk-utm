"""Records the reference tools' answers for the Go tests to replay.

    python consistency/record.py proj      # consistency/testdata/proj_cells.json
    python consistency/record.py warp      # warp_*.bin, warp.json (needs gdalwarp on the PATH)
    python consistency/record.py overview  # overview_*.bin, overview.json (needs gdaladdo)
    python consistency/record.py flags     # flags/: a repository, and a copy with a feature flag set
    python consistency/record.py copernicus [dir]  # copernicus_*, copernicus.json (needs gdalwarp, gdal_translate)
    python consistency/record.py datum     # grids/*.gtx, datum.json
    python consistency/record.py copc      # copc_points.copc.laz, copc_*.bin, copc.json (needs Docker)
"""
import json
import math
import os
import pathlib
import random
import shutil
import struct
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


def gtx(path, lon0, lat0, d, cols, rows, f):
    """A grid in NOAA's GTX format: a header, then nodes row by row from the south-west."""
    lon, lat = np.meshgrid(lon0 + np.arange(cols) * d, lat0 + np.arange(rows) * d)
    header = struct.pack(">4d2i", lat0, lon0 % 360, d, d, rows, cols)
    path.write_bytes(header + f(lon, lat).astype(">f4").tobytes())


def plane(x, y):
    """The heights of the shifted raster: a plane, which bilinear sampling keeps exactly."""
    return 1500 + 0.02 * (x - 237_000) - 0.01 * (y - 4_324_000)


def record_datum():
    """PROJ's datum shift from NAD83(2011) and NAVD88 heights to WGS 84 (G2296) at epoch 2020.0, with
    EGM2008 and ellipsoidal heights, through the operations PROJ picks itself. Synthetic grids stand in
    for GEOID18's and EGM2008's, under the names PROJ looks for when the real ones are missing."""
    grids = OUT / "grids"
    grids.mkdir(exist_ok=True)
    gtx(grids / "g2018u0.gtx", -123, 37, 0.05, 81, 81,
        lambda lon, lat: -30 + 3 * np.sin(np.radians(lon) * 40) + 2 * np.cos(np.radians(lat) * 55))
    gtx(grids / "egm08_25.gtx", -124, 36, 0.1, 61, 61,
        lambda lon, lat: -29 + 2.5 * np.sin(np.radians(lon) * 35 + 1) + 1.5 * np.cos(np.radians(lat) * 45))
    pyproj.datadir.append_data_dir(str(grids))
    pyproj.network.set_network_enabled(False)
    epoch = 2020.0

    def transformer(a, b):
        return pyproj.Transformer.from_crs(a, b, always_xy=True, only_best=True)

    to_egm = transformer("EPSG:6318+5703", "EPSG:10606+3855")
    to_ellipsoid = transformer("EPSG:6318+5703", "EPSG:10605")
    to_source = transformer("EPSG:10606", "EPSG:6318")  # a position without a height
    rng = random.Random(2)
    points = []
    for _ in range(40):
        lon, lat, h = rng.uniform(-122.8, -119.2), rng.uniform(37.2, 40.8), rng.uniform(-80, 4300)
        glon, glat, egm, _ = to_egm.transform(lon, lat, h, epoch)
        elon, elat, ell, _ = to_ellipsoid.transform(lon, lat, h, epoch)
        assert abs(elon - glon) < 1e-12 and abs(elat - glat) < 1e-12
        slon, slat, _, _ = to_source.transform(glon, glat, 0, epoch)
        points.append(dict(Lon=lon, Lat=lat, H=h, GridLon=glon, GridLat=glat, EGM2008=egm, Ellipsoidal=ell,
                           SourceLon=slon, SourceLat=slat))

    # A raster in NAD83(2011) / UTM zone 11N with NAVD88 heights, 30 m cells, across -120°: the
    # 10|11 strip edge. Its heights at cell centres of a 25 m layer in both zones.
    crs = pyproj.CRS("EPSG:6340+5703")
    raster = dict(WKT=crs.to_wkt("WKT1_GDAL"), X0=237_000.0, Y1=4_324_000.0, Cell=30.0, Cols=200, Rows=200)
    project = transformer("EPSG:6318", "EPSG:6340")
    cells = []
    for zone in (10, 11):
        utm = pyproj.Proj(f"EPSG:{32600 + zone}")  # the zone's projection, on WGS 84's ellipsoid
        while len(cells) < 20 * (zone - 9):
            x, y = utm(rng.uniform(-120.03, -119.975), rng.uniform(38.975, 39.022))
            x, y = (x // 25 + 0.5) * 25, (y // 25 + 0.5) * 25  # a cell centre
            glon, glat = utm(x, y, inverse=True)
            lon, lat, _, _ = to_source.transform(glon, glat, 0, epoch)
            xs, ys = project.transform(lon, lat)
            col, row = (xs - raster["X0"]) / raster["Cell"], (raster["Y1"] - ys) / raster["Cell"]
            if not (1 <= col <= raster["Cols"] - 2 and 1 <= row <= raster["Rows"] - 2):
                continue  # where bilinear sampling has all four neighbours
            v = plane(xs, ys)
            _, _, egm, _ = to_egm.transform(lon, lat, v, epoch)
            cells.append(dict(Zone=f"{zone:02d}", X=x, Y=y, SourceX=xs, SourceY=ys, NAVD88=v, EGM2008=egm))

    operations = to_egm.get_last_used_operation().description
    out = dict(PROJ=pyproj.proj_version_str, Epoch=epoch, Operations=operations, Points=points, Raster=raster, Cells=cells)
    (OUT / "datum.json").write_text(json.dumps(out, indent=1) + "\n")
    print(f"{len(points)} points, {len(cells)} cells: {operations}")


PDAL = "pdal/pdal@sha256:30c27e405147a0e160d24b4fa7a4d567b15644ea5b34ab1f20ff9c544eee9012"


def pdal(pipeline, data, grids=None):
    """Runs a PDAL pipeline in Docker with data at /data and local grids at /grids.
    The default grids are synthetic. PROJ's network is off."""
    if grids is None:
        grids = OUT / "grids"
    subprocess.run(["docker", "run", "--rm", "--network", "none", "--user", f"{os.getuid()}:{os.getgid()}",
                    "-i", "-v", f"{data}:/data", "-v", f"{grids.resolve()}:/grids:ro",
                    "-e", "PROJ_NETWORK=OFF", "-e", "PROJ_DATA=/opt/conda/envs/pdal/share/proj:/grids",
                    PDAL, "pdal", "pipeline", "--stdin"], input=json.dumps(pipeline).encode(), check=True)


def g2296_utm(zone):
    """WGS 84 (G2296) / UTM zone, with EGM2008 heights: the grid's frame, as PROJ names its parts."""
    utm = pyproj.crs.ProjectedCRS(pyproj.crs.coordinate_operation.UTMConversion(zone), geodetic_crs=pyproj.CRS("EPSG:10606"),
                                  name=f"WGS 84 (G2296) / UTM zone {zone}N")
    return pyproj.crs.CompoundCRS(f"{utm.name} + EGM2008 height", [utm, pyproj.CRS("EPSG:3855")])


def record_copc():
    """PDAL's grids of a synthetic COPC file across -120°, the 10|11 strip edge, in each zone: the
    lowest ground point and the count of all points in each 1 m cell, as readers.copc,
    filters.projpipeline and writers.gdal make them. The file says NAD83 / UTM zone 11N and NAVD88
    heights, as USGS 3DEP's do, and is read as NAD83(2011), at epoch 2020.0, with EGM2008 heights,
    through the synthetic grids that record.py datum writes."""
    rng = np.random.default_rng(4)
    n = 4800
    x = 240_170 + 60 * rng.random(n)  # -120° is at 240,200 m
    y = 4_321_040 + 40 * rng.random(n)
    z = 1500 + 0.02 * (x - 240_170) + 0.01 * (y - 4_321_040) + 0.3 * np.sin(x / 3) * np.cos(y / 4)
    cls = np.where(rng.random(n) < 0.3, 5, 2)
    z = np.where(cls == 5, z + 2 + 12 * rng.random(n), z)
    with tempfile.TemporaryDirectory() as tmp:
        with open(f"{tmp}/points.txt", "w") as f:
            f.write("X,Y,Z,Classification\n")
            for row in zip(x, y, z, cls):
                f.write("%.2f,%.2f,%.2f,%d\n" % row)
        pdal([{"type": "readers.text", "filename": "/data/points.txt", "override_srs": "EPSG:26911+5703"},
              {"type": "writers.copc", "filename": "/data/copc_points.copc.laz",
               "scale_x": 0.01, "scale_y": 0.01, "scale_z": 0.01, "offset_x": 240_000, "offset_y": 4_321_000, "offset_z": 0}], tmp)
        shutil.copy(f"{tmp}/copc_points.copc.laz", OUT / "copc_points.copc.laz")
        meta = dict(PROJ=pyproj.proj_version_str, Zones=[])
        pyproj.datadir.append_data_dir(str((OUT / "grids").resolve()))
        pyproj.network.set_network_enabled(False)
        for zone in (10, 11):
            target = g2296_utm(zone)
            to_zone = pyproj.Transformer.from_crs("EPSG:6340+5703", target, always_xy=True, only_best=True)
            epoch = 2020.0
            zx, zy, _, _ = to_zone.transform(x, y, z, np.full(n, epoch), errcheck=True)
            operation = to_zone.get_last_used_operation()
            # GDAL's automatic operation selection can fail with the synthetic grids. Use the
            # pipeline PROJ selected above, binding the checked-in grids and epoch explicitly.
            pipeline = operation.definition.replace("proj=pipeline", f"proj=pipeline step proj=set v_4={epoch}", 1)
            pipeline = pipeline.replace("us_noaa_g2018u0.tif", "/grids/g2018u0.gtx")
            pipeline = pipeline.replace("us_nga_egm08_25.tif", "/grids/egm08_25.gtx")
            assert "/grids/g2018u0.gtx" in pipeline and "/grids/egm08_25.gtx" in pipeline
            # The cells in reach of the points: 1 m cells on the zone's lattice.
            x0, y0 = math.floor(zx.min()) - 3, math.floor(zy.min()) - 3
            width, height = math.ceil(zx.max()) + 3 - x0, math.ceil(zy.max()) + 3 - y0
            out = dict(Zone=f"{zone:02d}", X0=x0, Y0=y0, Width=width, Height=height)
            for stat, keep in (("min", True), ("count", False)):
                stages = [{"type": "readers.copc", "filename": "/data/copc_points.copc.laz"},
                          {"type": "filters.projpipeline", "coord_op": pipeline, "out_srs": target.to_wkt()}]
                if keep:
                    stages.append({"type": "filters.range", "limits": "Classification[2:2]"})
                stages.append({"type": "writers.gdal", "filename": f"/data/{stat}.tif", "resolution": 1, "output_type": stat,
                               "origin_x": x0, "origin_y": y0, "width": width, "height": height, "data_type": "double"})
                pdal(stages, tmp)
                with rasterio.open(f"{tmp}/{stat}.tif") as ds:
                    grid = ds.read(1, masked=True).filled(np.nan)
                    assert ds.transform.c == x0 and ds.transform.f == y0 + height and grid.shape == (height, width)
                name = f"copc_{zone}_{stat}.bin"
                if stat == "count":
                    (OUT / name).write_bytes(np.nan_to_num(grid).astype("<u2").tobytes())
                else:
                    (OUT / name).write_bytes(grid.astype("<f8").tobytes())
                out[stat.capitalize()] = name
            meta["Zones"].append(out)
    version = subprocess.run(["docker", "run", "--rm", "--network", "none", PDAL, "pdal", "--version"],
                             capture_output=True, text=True, check=True).stdout
    meta["PDAL"] = [line for line in version.splitlines() if line.startswith("pdal ")][0]
    (OUT / "copc.json").write_text(json.dumps(meta, indent=1) + "\n")
    print("copc recorded", meta)


if __name__ == "__main__":
    {"proj": record_proj, "warp": record_warp, "overview": record_overview, "flags": record_flags,
     "copernicus": record_copernicus, "datum": record_datum, "copc": record_copc}[sys.argv[1]](*sys.argv[2:])
