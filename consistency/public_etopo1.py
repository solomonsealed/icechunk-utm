"""Generate independent GDAL windows from NOAA's grid-registered ETOPO1 ice surface.

Run with GDAL and NumPy installed:
    python3 consistency/public_etopo1.py /path/to/local/directory

The directory must contain ETOPO1_Ice_g.tif from the authoritative NOAA archive.
The script writes a manifest and little-endian float32 windows beside it.
"""
import hashlib
import json
import math
from pathlib import Path
import sys

import numpy as np
from osgeo import gdal, osr

SOURCE = "ETOPO1_Ice_g.tif"
SHA256 = "e4c4d8a98aba483012ebafd304942d09e4b880e1e596016573493c1b9536ddb3"
SPACING = 1 / 60
SIZE = 80
CELL = 100
# Distribute the strip centres across different latitudes and across each
# strip. The polar centres are away from the pole and the antimeridian.
LATS = (-72, -48, -20, 5, 35, 65, 80)
OFFSETS = (-1.5, 0.75, 1.5, 0, -0.75, 0.5)


def sha256(path):
    with path.open("rb") as file:
        return hashlib.file_digest(file, "sha256").hexdigest()


def crs(code):
    srs = osr.SpatialReference()
    srs.ImportFromEPSG(code)
    srs.SetAxisMappingStrategy(osr.OAMS_TRADITIONAL_GIS_ORDER)
    return srs


def targets():
    for zone in range(1, 61):
        i = zone - 1
        yield f"{zone:02d}", 32600 + zone, -183 + 6 * zone + OFFSETS[i % len(OFFSETS)], LATS[i % len(LATS)]
    yield "upsn", 5041, 45, 85
    yield "upss", 5042, -45, -85


def record(directory):
    gdal.UseExceptions()
    path = directory / SOURCE
    digest = sha256(path)
    if digest != SHA256:
        raise ValueError(f"{path}: SHA-256 {digest}, expected {SHA256}")

    src = gdal.Open(str(path), gdal.GA_ReadOnly)
    if (src.RasterXSize, src.RasterYSize, src.RasterCount) != (21601, 10801, 1):
        raise ValueError("expected the grid-registered single-band ETOPO1 ice surface")
    wgs84 = crs(4326)
    source_crs = src.GetSpatialRef()
    # NOAA documents WGS 84 but this GeoTIFF has no declared CRS.
    if source_crs is not None:
        source_crs.SetAxisMappingStrategy(osr.OAMS_TRADITIONAL_GIS_ORDER)
        if not source_crs.IsSame(wgs84):
            raise ValueError("expected WGS 84 geographic coordinates")

    # The authoritative samples are centred on integer arcminutes, including
    # both poles and both representations of the antimeridian. GDAL's
    # geotransform is edge-registered, even for a PixelIsPoint TIFF.
    transform = src.GetGeoTransform()
    want = (-180 - SPACING / 2, SPACING, 0, 90 + SPACING / 2, 0, -SPACING)
    if not np.allclose(transform, want, rtol=0, atol=1e-9):
        raise ValueError(f"unexpected ETOPO1 registration: {transform!r}, wanted {want!r}")

    manifest = dict(
        source=SOURCE,
        sha256=digest,
        gdal=gdal.VersionInfo("--version"),
        proj=f"{osr.GetPROJVersionMajor()}.{osr.GetPROJVersionMinor()}.{osr.GetPROJVersionMicro()}",
        source_crs_declared=source_crs is not None,
        transform=list(transform),
        area_or_point=src.GetMetadataItem("AREA_OR_POINT"),
        nodata=src.GetRasterBand(1).GetNoDataValue(),
        targets=[],
    )
    for zone, epsg, lon, lat in targets():
        target_crs = crs(epsg)
        x, y, _ = osr.CoordinateTransformation(wgs84, target_crs).TransformPoint(lon, lat)
        x0 = (math.floor(x / CELL) - SIZE // 2) * CELL
        y1 = (math.floor(y / CELL) + SIZE // 2) * CELL
        extent = (x0, y1 - SIZE * CELL, x0 + SIZE * CELL, y1)
        warped = gdal.Warp(
            "", src, format="MEM", srcSRS=wgs84.ExportToWkt(), dstSRS=target_crs.ExportToWkt(),
            outputBounds=extent, width=SIZE, height=SIZE, errorThreshold=0,
            resampleAlg="bilinear", outputType=gdal.GDT_Float32, dstNodata=float("nan"),
            warpOptions=["NUM_THREADS=1"],
        )
        if warped.GetGeoTransform() != (x0, CELL, 0.0, y1, 0.0, -CELL):
            raise ValueError(f"unexpected target transform in {zone}")
        data = warped.ReadAsArray()
        if data.shape != (SIZE, SIZE) or not np.isfinite(data).any() or np.isinf(data).any():
            raise ValueError(f"no valid GDAL reference in {zone}")
        name = f"etopo1_{zone}.bin"
        (directory / name).write_bytes(data.astype("<f4").tobytes())
        manifest["targets"].append(dict(
            zone=zone, level="100m", kernel="bilinear", size=SIZE, x0=x0, y1=y1, file=name,
        ))
    (directory / "etopo1_reference.json").write_text(json.dumps(manifest, indent=2) + "\n")
    print(f"{manifest['gdal']}, PROJ {manifest['proj']}: {len(manifest['targets'])} ETOPO1 windows")


if __name__ == "__main__":
    if len(sys.argv) != 2:
        raise SystemExit(__doc__)
    record(Path(sys.argv[1]))
