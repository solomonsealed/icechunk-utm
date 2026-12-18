#!/usr/bin/env python3
"""Record synthetic trimmed COGs at a 2"/3" latitude-band transition."""
import hashlib
import json
import math
from pathlib import Path
import tempfile

import numpy as np
from osgeo import gdal, osr
from pyproj import Transformer


gdal.UseExceptions()
OUT = Path(__file__).parent / "testdata" / "cogmosaic-bands"
LON, LAT = 24.0, 70.0
D = 1 / 3600
N = 36
NODATA = -9999.0


def crs(code):
    s = osr.SpatialReference()
    s.ImportFromEPSG(code)
    s.SetAxisMappingStrategy(osr.OAMS_TRADITIONAL_GIS_ORDER)
    return s


def affine(x, y, dx):
    return (LON+(x-dx/2)*D, dx*D, 0, LAT+(y+0.5)*D, 0, -D)


def dataset(data, x, y, dx):
    ds = gdal.GetDriverByName("MEM").Create("", data.shape[1], data.shape[0], 1, gdal.GDT_Float32)
    ds.SetGeoTransform(affine(x, y, dx))
    ds.SetSpatialRef(crs(4326))
    ds.SetMetadataItem("AREA_OR_POINT", "Point")
    ds.GetRasterBand(1).SetNoDataValue(NODATA)
    ds.GetRasterBand(1).WriteArray(data)
    return ds


def height(x, y):
    # Nonlinear in longitude, with a height jump at the latitude-band seam.
    return 200 + 0.51*x + 0.23*y + 6*np.sin(x/5) + 8*np.sin(y/7) + 15*(y > 0)


def fixtures():
    rows = {}
    tiles = []
    for name, dx, yy in (("north", 3, np.arange(N, 0, -1)),
                         ("south", 2, np.arange(0, -N, -1))):
        xx = np.arange(-90, 90, dx)
        x, y = np.meshgrid(xx, yy)
        data = height(x, y).astype("float32")
        # Include a no-data stripe in the 25 m reference but outside the
        # smaller fully valid GDAL comparison; also make a single hole.
        data[x < -45] = NODATA
        data[(x == -24) & (y == 3)] = NODATA
        rows.update({int(yl): (dx, data[i]) for i, yl in enumerate(yy)})
        for side, start, end in (("west", 0, len(xx)//2), ("east", len(xx)//2, len(xx))):
            key = f"{name}-{side}.tif"
            src = dataset(data[:, start:end], xx[start], yy[0], dx)
            out = OUT / key
            ds = gdal.GetDriverByName("COG").CreateCopy(str(out), src,
                  options=["COMPRESS=DEFLATE", "PREDICTOR=FLOATING_POINT", "BLOCKSIZE=128", "OVERVIEWS=NONE"])
            ds = None
            raw = out.read_bytes()
            tiles.append(dict(key=key, size=len(raw), sha256=hashlib.sha256(raw).hexdigest()))
    return rows, sorted(tiles, key=lambda t: t["key"])


def interpolate(rows, lon, lat):
    # Independent row-lattice oracle using the constructed source arrays.
    # A longitude interval is evaluated separately on each adjacent latitude
    # row; all four original post weights share a single validity threshold.
    x, y = (lon-LON)/D, (lat-LAT)/D
    south = math.floor(y)
    accum, total = 0.0, 0.0
    for r, wy in ((south, 1-(y-south)), (south+1, y-south)):
        if r not in rows or wy == 0:
            continue
        dx, data = rows[r]
        u = (x+90)/dx
        west = math.floor(u)
        for c, wx in ((west, 1-(u-west)), (west+1, u-west)):
            if 0 <= c < len(data) and data[c] != NODATA:
                weight = wx*wy
                accum += float(data[c])*weight
                total += weight
    return accum/total if total >= 0.5 else math.nan


def wrap(x):
    return (x+180) % 360 - 180


def reference25(rows, inverse, x0, y1, size):
    # Exact projected corner/centre coordinates and the documented native
    # row resolution policy. This checks masked raw weights as well as
    # supersampled destinations that span the latitude-band transition.
    result = np.full((size, size), np.nan, dtype="<f4")
    for r in range(size):
        for c in range(size):
            x, y = x0+c*25, y1-r*25
            points = [inverse.transform(x, y), inverse.transform(x+25, y),
                      inverse.transform(x, y-25), inverse.transform(x+25, y-25)]
            centre = inverse.transform(x+12.5, y-12.5)
            ymin = min(p[1] for p in points+[centre])
            ymax = max(p[1] for p in points+[centre])
            first = math.floor((ymin-LAT)/D)
            last = math.floor((ymax-LAT)/D)+1
            dx = min((rows[j][0]*D for j in range(first,last+1) if j in rows), default=math.inf)
            def count(pairs):
                return max(1,min(8,math.ceil(max(max(abs(wrap(points[i][0]-points[j][0]))/dx,
                    abs(points[i][1]-points[j][1])/D) for i,j in pairs)-1e-6)))
            nx, ny = count(((0,1),(2,3))), count(((0,2),(1,3)))
            samples = [interpolate(rows, *inverse.transform(x+(i+0.5)*25/nx, y-(j+0.5)*25/ny))
                       for j in range(ny) for i in range(nx)]
            valid = [v for v in samples if not math.isnan(v)]
            if valid and 2*len(valid) >= len(samples):
                result[r,c] = sum(valid)/len(valid)
    return result


def gdal_mosaic():
    # Oracle only: GDAL linearly interpolates each complete row onto a common
    # 1" longitude lattice while preserving the original latitude rows.
    # Because 1" divides both 2" and 3", a further bilinear sample of the
    # fully valid interior equals interpolation on the original row posts.
    # This is separate from the direct Go sampler, with no masked support
    # in the small fine-resolution GDAL target.
    with tempfile.TemporaryDirectory() as tmp:
        fine = []
        for band, top in (("north",N),("south",0)):
            vrt = gdal.BuildVRT(str(Path(tmp)/f"{band}.vrt"), [str(OUT/f"{band}-{side}.tif") for side in ("west","east")])
            t = affine(-90,top,1)
            out = gdal.Warp("",vrt,format="MEM",dstSRS=crs(4326),
                  outputBounds=(t[0],t[3]-N*D,t[0]+180*D,t[3]),width=180,height=N,
                  resampleAlg="bilinear",errorThreshold=0,dstNodata=NODATA,outputType=gdal.GDT_Float32)
            assert out.RasterXSize == 180 and out.RasterYSize == N
            fine.append(out.ReadAsArray())
            out = vrt = None
        return dataset(np.concatenate(fine),-90,N,1)


def main():
    OUT.mkdir(exist_ok=True)
    rows, tiles = fixtures()
    fine = gdal_mosaic()
    targets = []
    for zone in (34,35):
        epsg = 32600 + zone
        forward = Transformer.from_crs(4326,epsg,always_xy=True)
        inverse = Transformer.from_crs(epsg,4326,always_xy=True)
        x,y = forward.transform(LON,LAT)
        for level,size,step in (("25m",64,25),("2m",80,2)):
            x0,y1 = (math.floor(x/step)-size//2)*step,(math.floor(y/step)+size//2)*step
            if step==25:
                answer = reference25(rows,inverse,x0,y1,size)
                assert 0 < np.isfinite(answer).sum() < answer.size
                oracle = "PROJ row lattice"
            else:
                warped = gdal.Warp("",fine,format="MEM",dstSRS=crs(epsg),
                          outputBounds=(x0,y1-size*step,x0+size*step,y1),xRes=step,yRes=step,
                          dstNodata=float("nan"),resampleAlg="bilinear",errorThreshold=0,outputType=gdal.GDT_Float32)
                answer = warped.ReadAsArray().astype("<f4")
                assert np.isfinite(answer).all()
                oracle = "GDAL fine common-row reference"
            filename = f"zone-{zone}-{level}.bin"
            raw = answer.tobytes()
            (OUT/filename).write_bytes(raw)
            targets.append(dict(zone=zone,level=level,size=size,x0=x0,y1=y1,valid=int(np.isfinite(answer).sum()),
                                reference=filename,sha256=hashlib.sha256(raw).hexdigest(),oracle=oracle))
    report=dict(gdal=gdal.VersionInfo("--version"),tiles=tiles,targets=targets)
    (OUT/"reference.json").write_text(json.dumps(report,sort_keys=True,indent=2)+"\n")
    print(targets)


if __name__ == "__main__":
    main()
