#!/usr/bin/env python3
"""Record a small, synthetic PixelIsPoint two-COG seam with GDAL."""
import hashlib
import json
import math
from pathlib import Path
import tempfile

import numpy as np
from osgeo import gdal, osr


gdal.UseExceptions()
OUT = Path(__file__).parent / "testdata" / "copernicus-mosaic"
OUT.mkdir(exist_ok=True)


def crs(code):
    s = osr.SpatialReference()
    s.ImportFromEPSG(code)
    s.SetAxisMappingStrategy(osr.OAMS_TRADITIONAL_GIS_ORDER)
    return s


def main():
    # The 24 E meridian separates zones 34 and 35. Use the nominal GLO-30
    # 3" x 1" spacing of its 70 N band and one shared post at the tile seam.
    dx, dy = 3 / 3600, 1 / 3600
    rows, cols, split = 96, 129, 64
    lon, lat = 24.0, 70.5
    transform = (lon - (split + 0.5) * dx, dx, 0,
                 lat + (rows / 2 + 0.5) * dy, 0, -dy)
    r, c = np.indices((rows, cols))
    values = (200 + 0.13*r + 0.8*c + 30*np.sin(c/5) + 20*np.cos(r/7)
              + 25*(c > split)).astype("float32")
    # A straight no-data boundary crosses the read window west of the seam.
    values[:, :43] = -9999
    def write_tile(name, lo, hi, data):
        src = gdal.GetDriverByName("MEM").Create("", hi-lo, rows, 1, gdal.GDT_Float32)
        src.SetGeoTransform((transform[0]+lo*dx, *transform[1:]))
        src.SetSpatialRef(crs(4326))
        src.SetMetadataItem("AREA_OR_POINT", "Point")
        band = src.GetRasterBand(1)
        band.SetNoDataValue(-9999)
        band.WriteArray(data)
        target = OUT / name
        ds = gdal.GetDriverByName("COG").CreateCopy(str(target), src,
              options=["COMPRESS=DEFLATE", "PREDICTOR=FLOATING_POINT", "BLOCKSIZE=128", "OVERVIEWS=NONE"])
        ds = None
        raw = target.read_bytes()
        return dict(key=name, size=len(raw), sha256=hashlib.sha256(raw).hexdigest())

    tiles = [write_tile("west.tif", 0, split+1, values[:, :split+1]),
             write_tile("east.tif", split, cols, values[:, split:])]
    tiles.sort(key=lambda a: a["key"])
    conflict = values[:, split:].copy()
    conflict[:, 0] += 1
    conflict_tile = write_tile("east-conflict.tif", split, cols, conflict)

    lock = dict(version="local-cog-mosaic-v1", tiles=tiles, native="25m", chunk_cells=250,
                vertical="EGM2008", kernel="bilinear")
    (OUT / "lock.json").write_text(json.dumps(lock, sort_keys=True, indent=2)+"\n")
    with tempfile.TemporaryDirectory() as tmp:
        vrt = gdal.BuildVRT(str(Path(tmp) / "mosaic.vrt"), [str(OUT / a["key"]) for a in tiles])
        assert (vrt.RasterYSize, vrt.RasterXSize) == values.shape
        assert np.allclose(vrt.GetGeoTransform(), transform, atol=1e-12, rtol=0)
        assert np.array_equal(vrt.ReadAsArray(), values)
        targets = []
        for zone in (34, 35):
            target_crs = crs(32600 + zone)
            x, y, _ = osr.CoordinateTransformation(crs(4326), target_crs).TransformPoint(lon, lat)
            size, spacing = 80, 25
            x0, y1 = (math.floor(x/spacing)-size//2)*spacing, (math.floor(y/spacing)+size//2)*spacing
            warped = gdal.Warp("", vrt, format="MEM", dstSRS=target_crs,
                      outputBounds=(x0, y1-size*spacing, x0+size*spacing, y1),
                      xRes=spacing, yRes=spacing, resampleAlg="bilinear", errorThreshold=0,
                      dstNodata=float("nan"), outputType=gdal.GDT_Float32)
            result = warped.ReadAsArray().astype("<f4")
            assert result.shape == (size, size)
            assert 0 < np.isfinite(result).sum() < result.size
            name = f"zone-{zone}.bin"
            raw = result.tobytes()
            (OUT / name).write_bytes(raw)
            targets.append(dict(zone=zone, x0=x0, y1=y1, size=size, file=name,
                                valid=int(np.isfinite(result).sum()), sha256=hashlib.sha256(raw).hexdigest()))
        warped = None
        vrt = None
    (OUT / "reference.json").write_text(json.dumps(dict(gdal=gdal.VersionInfo("--version"), targets=targets, conflict_tile=conflict_tile),
                                                    sort_keys=True, indent=2)+"\n")
    print(targets)


if __name__ == "__main__":
    main()
