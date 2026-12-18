# Grid and repository layout, version 1

This is what a repository looks like to any Zarr or Icechunk reader, and what any
other writer has to follow. `space` is this document as code. The grid comes from
`utm`, a Rust build of the same idea that isn't public yet. This document stands on
its own: where the two differ, this is the rule here.

## The grid

The grid is fixed before any data is written, and recorded in the root's
`utm:grid` attribute. Changing anything here is a new grid version, not an edit.

| Zones | Ids | Rule | CRS label | Array extent |
| --- | --- | --- | --- | --- |
| 60 UTM strips | `01` to `60` | `floor((lon + 180) / 6) + 1`, from 80°S up to but not including 84°N | EPSG:326zz, south of the equator too | x 100 to 900 km, y −9,000 to 9,400 km |
| UPS north | `upsn` | At or above 84°N | EPSG:5041 | x and y 0 to 4,000 km |
| UPS south | `upss` | Below 80°S | EPSG:5042 | x and y 0 to 4,000 km |

- **Plain strips.** The Norway and Svalbard exceptions are ignored.
- **One array through the equator.** Southern northings are negative. EPSG:327zz
  is the same projection shifted by exactly 10,000 km, so a southern window exports
  as EPSG:327zz by adding 10,000,000 m to y.
- **Lattice.** Cell edges fall on whole multiples of the cell size from easting 0
  and the equator. Row 0 is the north edge of the extent, column 0 the west edge. A
  cell of size `c` covers `[i·c, (i+1)·c)` in easting.
- **Ladder.** `10cm 50cm 1m 2m 5m 10m 20m 25m 50m 100m 200m 500m 1km`. Each size
  divides 100 km or is a whole multiple of it.
- **Overview chain.** `10cm → 50cm → 1m → 5m → 10m → 50m → 100m → 500m → 1km`. Each
  step is a whole factor of 2 or 5. `2m`, `20m`, `25m` and `200m` join the chain at
  their next whole multiple. There is nothing above 1 km.
- **Chunks.** 1000 × 1000 cells at every level, or a spatial chunk of 500 or 250 for
  a layer with time or bands, no more than 8 MiB raw. No shards. Chunk edges nest,
  so one fine chunk maps into one block of one coarse chunk.
- **Overlap.** A zone holds a cell when the cell's centre is in its strip or within
  5 km of it, measured along the parallel, and past 84°N and 80°S by 5 km at 110,574
  m per degree. Cells in the overlap are written to both zones, each sampled from
  the source directly. Any square up to 10 km on a side lies in one zone.
- **Frame.** WGS 84 (G2296, aligned with ITRF2020), epoch 2020.0. The vertical datum
  is per layer. A source in another frame is shifted into it, positions and heights,
  as PROJ shifts them, or refused. A source in plain WGS 84 is taken as it is.

### Grid reference tests

The Phase 1 port kept `utm-grid`'s test cases and expected values in
[`space/space_test.go`](space/space_test.go). The tests from
`TestPrimaryUsesFloorNotTruncation` through `TestSquareNames` are the golden
vectors for version 1. They cover zone selection, identifiers and CRS labels,
strip and cap overlap, resolution levels, array shapes, cell and chunk edges,
partial chunks, and square names.

Run `go test ./space` from the repository root. It also runs
`TestAgainstRecordedPROJ`, which separately compares cell centres, forward and
inverse projection, scale and convergence with recorded PROJ values in all
62 zones.

## The repository

```txt
/                              utm:grid (version, ladder, chunk, overlap_m, frame, epoch)
/layers/elevation              utm:layer: the layer's contract
/34                            zone group: proj:code
/34/elevation                  the layer in this zone: multiscales, spatial:, proj:, utm:ingest
/34/elevation/25m              level group: one self-describing dataset
/34/elevation/25m/elevation    variable: (y, x), (time, y, x) or (band, y, x)
/34/elevation/25m/count        a layer can hold several variables on one lattice
/34/elevation/50m/elevation    overview
```

Beside Icechunk's own objects, under the same root:

```txt
sources/<source>/<hash>.lock.json   a lock an ingest read: <hash> is the hex SHA-256 of its bytes
```

- **Attributes on each variable:** `zarr_conventions`, `proj:code`,
  `spatial:dimensions`, `spatial:transform_type`, `spatial:transform` (rasterio
  order, of the outer corner of cell 0,0), `spatial:shape`, `spatial:bbox`,
  `spatial:registration` `pixel`, and CF's `units`, `long_name`, `scale_factor`,
  `add_offset` and `_FillValue` (integers as themselves, floats as xarray reads them
  from Zarr v3: base64 of a little-endian float64, none for NaN).
- **Resampling method:** the `multiscales` of a layer's group in a zone has a
  `resampling_method` only when every variable of the layer has the same aggregate:
  `average` for `mean`, `mode` or `sum`. The convention has no method per variable,
  so a layer whose variables differ has none there. Each variable's aggregate is in
  `utm:layer`.
- **Declarations keep the colon:** `"name": "proj:"` and `"name": "spatial:"`, as
  rioxarray and GDAL write them. rioxarray matches by name: upstream's v0.1 names
  give `rio.crs` of `None` and an identity transform, with no error. GDAL matches by
  UUID, and geozarr-go reads both.
- **No coordinate arrays.** Position comes from the attributes.
- **Default codec:** Blosc with zstd level 5 and byte shuffle. The codec is per
  array.
- **Fill values:** a chunk holding only the fill value isn't stored.

## Rules for writers

1. `CreateLayer`, in a commit of its own, makes every node a layer will use. Writers
   never create nodes or edit an array's `zarr.json`: a stamp on an array conflicts
   with every write to that array.
2. An update is one commit, across every zone it touches.
3. Each zone samples the source directly. Overlap cells are never copied from the
   neighbouring zone, so nothing is resampled twice.
4. Overviews are built in their own commit. Sharing the commit with an update would
   make any two updates under one coarse chunk conflict.
5. A coarse cell is computed from the fine cells of its own zone, valid when at
   least half of them are (`mean`, `mode`) or any is (`sum`).
6. Commit metadata stays under 4 KB. It stays in the `repo` object, which every
   commit rewrites. Lock files and ingest plans are objects of their own.
7. A bulk ingest commits once per zone. The commit also sets the source's entry in
   `utm:ingest` on the layer's group in that zone, which chunk writes don't touch:
   an object keyed by source name, each entry `{"lock": <hash>, "variable": <name>,
   "at": <index before (y, x)>, "chunks": <written>}`. A rerun skips a zone whose
   entry names the same lock, variable and index. Once every zone of the layer that
   the source reaches is done, by one ingest or by several that each take some
   zones, the tip is tagged `ingest/<source>/<YYYY-MM-DD>`. A release is tagged
   `v<YYYY.MM>` once overviews are rebuilt after it. Readers and exports pin a tag
   or snapshot.

Commit metadata keys:

| Key | Meaning |
| --- | --- |
| `utm:job` | The job that made this commit. A retry finds it, and writes nothing |
| `utm:assumed_frame` | Why a source in another frame was accepted |
| `utm:frame` | The datum, coordinate epoch and vertical datum of each source that names a datum or an epoch |
| `utm:source` | What the update service read: `plane`, or `icechunk:<prefix>@<snapshot>:<variable>` |
| `utm:service` | What ran the job, such as `icechunk-utm-worker/0` |
| `utm:overviews_of` | The layer an overview commit rebuilt |
| `utm:overviews_base` | The snapshot those overviews reflect |
| `utm:ingest` | The source an ingest commit loaded into one zone |
| `utm:lock` | The hash of that source's lock, never the lock itself |
