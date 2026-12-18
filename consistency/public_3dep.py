"""Reproduce the public 3DEP strip-edge reference. See public-3dep.md."""
import argparse
import hashlib
import math
from pathlib import Path
import struct

import numpy as np
import pyproj
import rasterio
from rasterio.windows import Window

from record import g2296_utm, pdal


TILE_SHA = "86f550c5acbec48d55a9fa8377c6bf16cf3ce914477b75772654c006ee90e1ed"
# GTX header order: southwest pixel centre (lat, lon), north/east cell sizes,
# then rows and columns. GEOID18 stores longitude in [0, 360].
GRIDS = (
    ("us_noaa_g2018u0.tif", "g2018u0.gtx",
     (37.80000000000276, 281.7499999999483, 0.01666666666667, 0.01666666666665, 28, 31),
     "666d2c83f54960a0e35aa977cb7b27866d1d246c62a7d28ccda5d3ba0b574f2c"),
    ("us_nga_egm08_25.tif", "egm08_25.gtx",
     (37.791666666666664, -78.25000000000001, 0.041666666666666664, 0.041666666666666664, 12, 13),
     "5c3c7e49009141bf26dc1a9f3efd77f2a1b2c98d24b6c2bbf0a3425bd9169ea5"),
)


def check_sha(path, want):
    with path.open("rb") as f:
        got = hashlib.file_digest(f, "sha256").hexdigest()
    if got != want:
        raise ValueError(f"{path}: SHA-256 {got}, want {want}")


def crop_gtx(src, dst, header):
    """Copy the geoid nodes from the GeoTIFF without resampling."""
    lat, lon, dy, dx, rows, cols = header
    with rasterio.open(src) as ds:
        row, col = ds.index(lon, lat)
        x, y = ds.xy(row, col)
        if not (math.isclose(x, lon, abs_tol=1e-9) and math.isclose(y, lat, abs_tol=1e-9)
                and math.isclose(ds.transform.a, dx) and math.isclose(-ds.transform.e, dy)):
            raise ValueError(f"{src}: unexpected geoid lattice")
        data = ds.read(1, window=Window(col, row - rows + 1, cols, rows), masked=True)
    if data.shape != (rows, cols) or np.any(np.ma.getmaskarray(data)) or not np.isfinite(data).all():
        raise ValueError(f"{src}: incomplete geoid crop")
    dst.write_bytes(struct.pack(">4d2i", *header) + data[::-1].astype(">f4").tobytes())


def record_public_3dep(directory, grids):
    check_sha(directory / "tile.copc.laz", TILE_SHA)
    for tif, gtx, header, digest in GRIDS:
        path = directory / gtx
        if grids is not None:
            crop_gtx(grids / tif, path, header)
        check_sha(path, digest)

    pyproj.datadir.append_data_dir(str(directory))
    pyproj.network.set_network_enabled(False)
    if pyproj.proj_version_str != "9.8.1":
        raise RuntimeError(f"the reference uses PROJ 9.8.1, got {pyproj.proj_version_str}")
    source = pyproj.CRS("EPSG:6347+5703")
    cx, cy = pyproj.Proj(source.sub_crs_list[0])(-78.0, 38.036)
    # This read window includes a margin beyond both 192 m reference windows.
    bounds = f"([{cx - 235},{cx + 235}],[{cy - 235},{cy + 235}])"
    epoch = 2020.0
    width = height = 192
    for zone, x0, y0 in ((17, 763196, 4213962), (18, 236611, 4213962)):
        target = g2296_utm(zone)
        transformer = pyproj.Transformer.from_crs(source, target, always_xy=True, only_best=True)
        transformer.transform(cx, cy, 130, epoch, errcheck=True)
        operation = transformer.get_last_used_operation().definition
        for tif, gtx, _, _ in GRIDS:
            if tif not in operation:
                raise ValueError(f"PROJ did not select {tif}: {operation}")
            operation = operation.replace(tif, "/grids/" + gtx)
        operation = operation.replace("proj=pipeline", f"proj=pipeline step proj=set v_4={epoch}", 1)
        for stat in ("min", "count"):
            name = f"zone{zone}_{stat}"
            # Explicitly apply the PROJ operation selected at the required
            # epoch, then grid each zone from the points themselves.
            stages = [
                {"type": "readers.copc", "filename": "/data/tile.copc.laz", "bounds": bounds},
                {"type": "filters.projpipeline", "coord_op": operation, "out_srs": target.to_wkt()},
            ]
            if stat == "min":
                stages.append({"type": "filters.range", "limits": "Classification[2:2]"})
            stages.append({"type": "writers.gdal", "filename": f"/data/{name}.tif",
                           "resolution": 1, "output_type": stat, "origin_x": x0, "origin_y": y0,
                           "width": width, "height": height, "data_type": "double"})
            pdal(stages, directory, directory)
            with rasterio.open(directory / f"{name}.tif") as ds:
                a = ds.read(1, masked=True).filled(np.nan)
                if ds.transform.c != x0 or ds.transform.f != y0 + height or a.shape != (height, width):
                    raise ValueError(f"{name}: unexpected output lattice")
            if stat == "count":
                total = np.nan_to_num(a)
                if not np.all((total >= 0) & (total <= np.iinfo(np.uint16).max) & (total == np.floor(total))):
                    raise ValueError(f"{name}: counts do not fit uint16")
                raw = total.astype("<u2")
            else:
                raw = a.astype("<f8")
            (directory / f"{name}.bin").write_bytes(raw.tobytes())
            print(f"{name}: {np.count_nonzero(np.isfinite(a))} populated cells", flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("directory", type=Path, help="external directory containing tile.copc.laz")
    parser.add_argument("--grids", type=Path, help="directory with original GEOID18 and EGM2008 GeoTIFFs")
    args = parser.parse_args()
    record_public_3dep(args.directory.resolve(), args.grids)
