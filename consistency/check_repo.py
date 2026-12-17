"""Reads a repository icechunk-utm wrote with the standard Python stack, with PROJ
as the oracle for where cells are. Run by readers_test.go when UTM_PYTHON is set.

    python consistency/check_repo.py <repo> <manifest.json>
    python consistency/check_repo.py --versions
"""
import json
import platform
import sys

import icechunk
import numpy as np
import pyproj
import rasterio
import rioxarray
import xarray as xr
import zarr


def versions():
    """Python, the PROJ pyproj places cells with, the GDAL and PROJ rioxarray reads
    the CRS with through rasterio, and the packages."""
    return [
        ("python", platform.python_version()),
        ("proj", pyproj.proj_version_str),
        ("rasterio-gdal", rasterio.__gdal_version__),
        ("rasterio-proj", rasterio.__proj_version__),
        ("icechunk", icechunk.__version__),
        ("numpy", np.__version__),
        ("pyproj", pyproj.__version__),
        ("rasterio", rasterio.__version__),
        ("rioxarray", rioxarray.__version__),
        ("xarray", xr.__version__),
        ("zarr", zarr.__version__),
    ]


def surface(lon, lat):
    return (
        100 * np.cos(np.radians(lat)) * np.cos(np.radians(lon))
        + 200 * np.cos(np.radians(lat)) * np.sin(np.radians(lon))
        + 300 * np.sin(np.radians(lat))
    )


def main(repo_path, manifest_path):
    manifest = json.load(open(manifest_path))
    repo = icechunk.Repository.open(icechunk.local_filesystem_storage(repo_path))
    session = repo.readonly_session("main")
    checked = 0
    for e in manifest["windows"]:
        group = f"{e['zone']}/{e['layer']}/{e['level']}"
        ds = xr.open_zarr(session.store, group=group, consolidated=False)
        da = ds[e["variable"]]
        at = e.get("at")
        if at is not None:
            da = da.isel(time=at)

        # The georeferencing, which fails silently when conventions aren't recognised.
        crs = da.rio.crs
        assert crs is not None, f"{group}: rio.crs is None"
        assert crs.to_epsg() == e["epsg"], f"{group}: {crs}"
        t = da.rio.transform()
        want = e["transform"]
        got = [t.a, t.b, t.c, t.d, t.e, t.f]
        assert got == want, f"{group}: transform {got}, want {want}"
        left, bottom, right, top = da.rio.bounds()
        assert (left, bottom, right, top) == tuple(e["bbox"]), f"{group}: bounds {(left, bottom, right, top)}"

        # The values, against the surface at the cell centres PROJ computes.
        w = e["window"]
        cells = da.isel(y=slice(w["Row"], w["Row"] + w["Rows"]), x=slice(w["Col"], w["Col"] + w["Cols"]))
        vals = cells.values
        cols, rows = np.meshgrid(np.arange(w["Cols"]) + w["Col"] + 0.5, np.arange(w["Rows"]) + w["Row"] + 0.5)
        xs, ys = t * (cols, rows)
        inverse = pyproj.Transformer.from_crs(crs.to_epsg(), 4326, always_xy=True)
        lons, lats = inverse.transform(xs, ys)
        have = ~np.isnan(vals)
        assert have.sum() >= e["min_cells"], f"{group}: only {have.sum()} cells hold data"
        err = np.abs(vals[have] - surface(lons[have], lats[have]))
        assert err.max() <= e["tolerance"], f"{group}: worst difference {err.max()}"

        # clip_box selects the same cells from coordinates alone: no x or y arrays exist.
        assert "x" not in da.coords and "y" not in da.coords, f"{group} has coordinate arrays"
        found = np.argwhere(have)
        i, j = found[len(found) // 2]
        cx, cy = xs[i, j], ys[i, j]
        c = da.rio.clip_box(cx - 1e-6, cy - 1e-6, cx + 1e-6, cy + 1e-6, allow_one_dimensional_raster=True)
        assert c.size >= 1 and float(c.values.flat[0]) == float(vals[i, j]), f"{group}: clip_box {c.values}, want {vals[i, j]}"
        checked += int(have.sum())

        # The pyramid, as a multiscales group.
        pyramid = zarr.open_group(session.store, path=f"{e['zone']}/{e['layer']}", mode="r")
        assets = [x["asset"] for x in pyramid.attrs["multiscales"]["layout"]]
        assert e["level"] in assets, f"{assets}"
        names = {c["name"] for c in pyramid.attrs["zarr_conventions"]}
        assert {"multiscales", "spatial:", "proj:"} <= names, names

    # Commits are visible with their metadata, and icechunk-python can commit on top.
    history = list(repo.ancestry(branch="main"))
    assert any(a.metadata.get("utm:job") == manifest["job"] for a in history), "no commit carries the job id"
    assert any("utm:overviews_of" in a.metadata for a in history), "no overview commit"
    w = manifest["python_write"]
    s = repo.writable_session("main")
    arr = zarr.open_array(s.store, path=w["path"], mode="r+")
    arr[w["row"], w["col"]] = w["stored"]
    s.commit("written by icechunk-python")
    print(json.dumps({"cells": checked}))


if __name__ == "__main__":
    if sys.argv[1:] == ["--versions"]:
        print(json.dumps(versions()))
    else:
        main(sys.argv[1], sys.argv[2])
