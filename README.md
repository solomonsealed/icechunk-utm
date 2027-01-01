# icechunk-utm

A Go library that makes the whole world one grid you can read and update. A
raster, a point cloud or a function lands anywhere on Earth on a fixed metric grid in the right
UTM or UPS zones, as one atomic [Icechunk](https://icechunk.io) commit.

Every zone stays an ordinary Zarr v3 hierarchy in its own projected CRS. Scale error
stays near 0.1%, and xarray and rioxarray read a zone without custom code. It is
pure Go with no cgo, and it builds for WebAssembly.

It sits on [icechunk-go](https://github.com/solomonsealed/icechunk-go),
[zarr-go](https://github.com/solomonsealed/zarr-go) and
[geozarr-go](https://github.com/solomonsealed/geozarr-go). The grid is described in
[SPEC.md](SPEC.md). It comes from `utm`, a Rust build of the same idea that isn't
public yet.

**Status:** the core works and is tested: the grid, updates, reads, mosaics, kernels,
overviews and COG export. The CLI covers the core operations. See [Not here yet](#not-here-yet).

## Quick start

```sh
go get github.com/solomonsealed/icechunk-utm
```

The root package is `utmdb`, so name it on import:

```go
import (
	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
)
```

```go
db, err := utmdb.Create(ctx, storage.NewLocal("./world"), nil)

// A layer is one commit, holding every node it will need.
err = db.CreateLayer(ctx, utmdb.Layer{
	Name: "elevation", DataType: "int32", Fill: int32(math.MinInt32), ScaleFactor: 0.01,
	Units: "m", Native: space.M25, VerticalDatum: "EGM2008",
})

// Any variable geozarr-go can open: Zarr or Icechunk, in any CRS it knows.
src, err := source.NewRaster(ctx, ds, "dem", &source.RasterOptions{
	Frame: &space.Frame{Horizontal: space.WGS84, Vertical: "EGM2008"},
})

// An update is one commit, across however many zones it touches.
res, err := db.Update(ctx, &utmdb.UpdateOptions{Job: "2026-11-02-a"}, utmdb.Patch{Layer: "elevation", Source: src})

// Overviews catch up in their own commit, rebuilding only what changed.
_, err = db.RebuildOverviews(ctx, "elevation", nil)

// Reads pin a branch, tag or snapshot.
r, err := db.Reader(ctx, icechunk.AtBranch("main"))
pieces, err := r.Read(ctx, "elevation", box, space.M25, nil) // one piece for any box up to 10 km
values, err := r.Mosaic(ctx, "elevation", target, nil)       // warped onto your grid, with no seam
```

From Python, a zone is a dataset:

```python
ds = xr.open_zarr(session.store, group="34/elevation/25m", consolidated=False)
ds.elevation.rio.crs                  # EPSG:32634
ds.elevation.rio.clip_box(x0, y0, x1, y1)
```

There are no coordinate arrays, so `sel` on `x` and `y` doesn't work: use
`rio.clip_box` or `isel`. Standard readers see one zone at a time. Only this library
is seamless across zones.

[Grid62](https://github.com/solomonsealed/Grid62) keeps the same grid with its own
rules for sampling and overviews. Opening one of its repositories fails with
`ErrNotGrid`, and the `update` command and the [Worker](worker/README.md) refuse one
as a source. In Go, `Update` and `Ingest` can't tell where a source comes from, so
don't give them one from a Grid62 repository.

From a shell:

```sh
go install github.com/solomonsealed/icechunk-utm/cmd/icechunk-utm@latest

icechunk-utm init      ./world
icechunk-utm layer add ./world elevation -dtype int32 -fill -2147483648 -scale 0.01 -units m -native 25m -vertical EGM2008
icechunk-utm update    ./world elevation -src patch.zarr -var dem -vertical EGM2008 -job 2026-11-02-a
icechunk-utm overviews ./world elevation
icechunk-utm read      ./world elevation -bbox -123.2,49.2,-123.0,49.3 -level 25m -o piece.zarr
icechunk-utm export    ./world elevation -bbox -123.2,49.2,-123.0,49.3 -level 25m -o piece.tif
icechunk-utm locate    -123.12 49.28
icechunk-utm log       ./world
```

A repository or source is a path, or an `s3://`, `r2://`, `gs://` or `http(s)://`
URL, as icechunk-go's CLI takes them. `update` reads a variable of a Zarr store or an
Icechunk repository. It shifts the positions of a source in another frame, as
[`Update`](#datum-shifts) does, but it has no geoids to shift heights with: they must be
in the layer's vertical datum. `read` writes a group per zone, with the grid's georeferencing
and `x` and `y` coordinates. `export` writes a box one zone holds as a COG, grown to
whole kilometres so it can have overviews. `icechunk-utm <command> -h` lists a
command's flags.

## Packages

| Package | Contents |
| --- | --- |
| `utmdb` (root) | `Create`, `Open`, `CreateLayer`, `Update`, `Ingest`, `RebuildOverviews`, `Reader`, `Read`, `ReadWindow`, `Mosaic` |
| `space` | The grid as maths: zones, ladder, layouts, windows, `Cover`, `Fit`, overlap, cell area, convergence, meshes |
| `warp` | Sampling a raster onto a grid: nearest, bilinear, mode, supersampled where the raster is finer |
| `source` | `Func`, `Array`, and `Raster`, for any geozarr-go `Dataset`, and the datum shifts that bring a source into the grid's frame |
| [`source/copcsrc`](source/copcsrc) | Grid a COPC point cloud directly onto each zone's lattice, with datum shifts and per-cell statistics |
| `export` | A window of one zone and its overviews as a Cloud Optimized GeoTIFF, through geotiff-go's `cog.Write`, for GDAL without the Zarr conventions and other GIS software |
| `consistency` | Checks against PROJ, GDAL and the Python stack: [results](consistency/README.md) |
| `cmd/icechunk-utm` | The CLI: `init`, `layer add`, `update`, `overviews`, `read`, `export`, `locate` and `log` |
| [`cmd/glo30-ingest`](cmd/glo30-ingest/README.md) | Plan and resume a bounded local, SHA-locked GLO-30 DEM ingest with native and overview tags |
| `worker` | The update service: a Cloudflare Worker that applies jobs from a queue, one commit each, on staging so far: [setup and cases](worker/README.md) |

Overview reductions (`Mean`, `Mode`, and `Sum`) come from
[raster-go/overview](https://github.com/solomonsealed/raster-go/tree/main/overview).

### Point-cloud updates

Pass an open `copc.File` to `copcsrc.New` and use the resulting source in
`Update`. The adapter selects nodes by window and decodes one at a time.
For a ground DEM, set `Options.Fields` to `las.Classification` and use
`Options.Keep` to select class 2. A second source with `grid.Count` can write
the point counts to an extra variable in the same update.

A source keeps up to 64 MiB of decoded nodes for its next windows. Give sources of
the same file one `copcsrc.Cache` in `Options.Cache`, and the nodes are decoded once
for all of them if they fit.

For USGS 3DEP files labelled NAD83, identify the NAD83(2011) realization in
`Options.Frame`. Provide the geoid grids in `Options.Geoids` when converting
NAVD88 heights into the layer's vertical datum. The adapter uses the file's
CRS and vertical datum unless the options override them.

## What an update does

1. It checks the source's frame and vertical datum against the layer's. A source in
   another frame is shifted into it if it can be, as a `Raster` from NAD83(2011) can.
   Otherwise it is refused unless `Patch.AssumeFrame` gives the reason.
2. It finds every zone holding part of the source's bounds, overlap included.
3. It fills one chunk at a time, sampling the source once per zone. A chunk the
   source replaces whole needs no read. Valid cells overwrite stored ones, or go
   through `Patch.Merge`. A cell the source has no answer for keeps its value, and a
   NaN answer erases it.
4. It commits once. A patch across a boundary appears in both zones or in neither. A
   conflict means another commit wrote the same chunk, so the update re-runs from the
   new tip.

Changing one cell reads one chunk and writes one chunk, and a test holds it to that.

## Cloud Optimized GeoTIFF inputs

Open a single-band COG with [GeoZarr's `cogsrc`](https://github.com/solomonsealed/geozarr-go/tree/main/cogsrc)
and use its pixel variable as a raster source. Declare the vertical datum when
the file leaves it out. For example, Copernicus DEM elevations use EGM2008.

```go
ds, err := cogsrc.Open(ctx, store, key, nil)
if err != nil {
    return err
}
frame := space.Frame{Horizontal: space.WGS84, Vertical: "EGM2008"}
src, err := source.NewRaster(ctx, ds, cogsrc.DataName, &source.RasterOptions{Frame: &frame})
if err != nil {
    return err
}
_, err = db.Update(ctx, nil, utmdb.Patch{Layer: "elevation", Source: src})
```

## Datum shifts

The grid's frame is WGS 84 (G2296) at epoch 2020.0. `Update` shifts a `Raster` in
another frame into it, through [geozarr-go's `Transformer`](https://github.com/solomonsealed/geozarr-go),
when geozarr-go shifts from the raster's datum: NAD83(2011) and ITRF2008, 2014 and
2020. It shifts heights into the layer's vertical datum through the geoids you give,
as PROJ does between the two compound CRSs. Without them, or from another datum,
the source is refused with `ErrFrame`. A source in plain WGS 84 is taken as it is.

USGS 3DEP is NAD83(2011) with NAVD88 heights, 1.1 to 1.5 m from the grid's frame
across the US. GEOID18 takes NAVD88 heights to NAD83(2011)'s ellipsoid, and
EGM2008 relates heights to the grid's frame:

```go
grids := zarr.NewLocalStore("grids") // PROJ's grids, from cdn.proj.org
geoid := func(key string) *geozarr.VerticalShift {
	ds, _ := cogsrc.Open(ctx, grids, key, nil)
	g, _ := geozarr.ReadVerticalGrid(ctx, ds, cogsrc.DataName, nil)
	return &geozarr.VerticalShift{Grids: []*geozarr.VerticalGrid{g}, Multiplier: 1}
}
geozarr.RegisterCRS("EPSG:6318", "+proj=longlat +ellps=GRS80") // GEOID18's CRS, for cogsrc
nad83, _ := geozarr.ParseProjString("+proj=longlat +ellps=GRS80")
nad83.Datum = "NAD83 (National Spatial Reference System 2011)"

src, err := source.NewRaster(ctx, ds, "dem", &source.RasterOptions{
	Frame: &space.Frame{Vertical: "NAVD88"}, // the file's CRS gives NAD83(2011)
	Geoids: []source.Geoid{
		{Vertical: "NAVD88", CRS: nad83, N: geoid("us_noaa_g2018u0.tif")},
		{Vertical: "EGM2008", N: geoid("us_nga_egm08_25.tif")}, // on the grid's frame
	},
})
_, err = db.Update(ctx, nil, utmdb.Patch{Layer: "elevation", Source: src}) // an EGM2008 layer
```

Positions aren't moved between epochs. NAD83(2011) is fixed to the North American
plate, so its positions come out at 2020.0. A source in ITRF2014 or a WGS 84
realization keeps the epoch of its positions: plate motion moves two surveys ten
years apart by 20 to 25 cm. Give a source's epoch in its `Frame`, and the commit
records it, with the source's datum, under `utm:frame`.

## Bulk ingest

A global source is too big for one commit. `Ingest` commits once per zone, a few
zones at once, so a crash loses at most the zones in progress:

```go
lock, err := os.ReadFile("copernicus-dem-30.lock.json") // the source's files and checksums
res, err := db.Ingest(ctx, utmdb.Patch{Layer: "elevation", Source: src}, &utmdb.IngestOptions{
	Source: "copernicus-dem-30", Lock: lock, ZoneConcurrency: 4,
})
```

Each zone's commit records the lock's hash on the layer's group in that zone. Run
the same call again after a failure, and it skips the zones that finished. The lock
is stored once, as `sources/<source>/<hash>.lock.json`. Commit metadata holds only
its hash. Once every zone is done, `Ingest` tags the tip `ingest/<source>/<date>`.
Rebuild overviews after it, then cut a release tag such as `v2026.12`. On an object
store, `OverviewOptions.Concurrency` makes the requests of the rebuild overlap.

`IngestOptions.Zones` splits an ingest across calls. Each call commits the zones
it is given and skips those already done. The call that finishes the last zone of
the layer that the source reaches cuts the tag. Until then
`IngestResult.Remaining` lists the zones left.

Sources with disjoint coverage can implement
`CoverageAt(context.Context, space.Level) ([]space.Box, error)`. Return
conservative WGS 84 footprint boxes for the requested native level, including
any interpolation support. `Update` and `Ingest` union the intersecting chunk
positions with zone overlap, pass each full candidate chunk to `Fill` once,
and skip the chunks between footprints. `Fill` remains responsible for
marking cells without source data invalid. Overlapping footprints inside a
chunk produce one fill and one merge per populated cell. Ingest still commits
all of a zone's candidates in one transaction. The source lock must pin the
input inventory and coverage policy, so a resumed ingest uses the same data
and plan. Sources with `BoundsAt` or `Bounds` continue using their rectangular
windows.

## What promotion does

Ingest can write to a staging repository, which `Promote` then copies to the target
object by object, unchanged, so snapshot ids, branches and tags survive.

1. The target is empty, or staging was copied from it, with `Promote`, and has only
   added to it since. A target with a commit, branch or tag of its own is refused
   with `ErrDiverged`, and left as it was. So is one whose config or feature flags
   aren't staging's: change them on the target, before staging is copied from it or
   after a promotion, never in staging. The target takes staging's operations log,
   which continues its own.
2. It copies the ingest locks, chunks, manifests, transaction logs and snapshots the
   target lacks, in that order, so a snapshot reaches the target only after what it
   refers to, including the locks its zones' `utm:ingest` states name. Then it
   copies the `overwritten/` copies of `repo`, which hold the operations log.
3. It replaces the target's `repo` last, with a conditional write, after keeping a
   copy of it in `overwritten/`. Until then, readers see the target as it was. If the
   target gained history of its own meanwhile, the promotion is refused, so a commit
   made there is never dropped.
4. The copied objects are immutable. A retry transfers only the keys the target
   still lacks.

Everything under staging's prefixes is copied, including unreachable objects. Under
`sources/`, only the locks at `sources/<source>/<hash>.lock.json` are copied, and
nothing else at staging's root is, such as a local storage's `.icechunk-go.lock`.

### Promotion runbook

1. Pause target writers and wait for in-flight commits to finish. For a Worker
   queue, pause delivery and check that no job is still running. Record the
   target snapshot and use a separate, empty repository to fork from it with
   `utmdb.Promote(ctx, staging, target, nil)`. Open staging and verify that its
   `main` resolves to the recorded snapshot. Keep expiry and garbage collection
   paused on both repositories for the life of the fork.
2. Send writes to staging during ingest, or keep those writers paused if the
   layer cannot delay visibility until cutover. Readers can continue using the
   target at its existing snapshot. Finish ingest and rebuild the overviews in
   staging. Keep repository configuration and feature flags fixed during the
   fork so the target can take staging's continuing operations log.
3. Pause staging writes and drain in-flight jobs before the final copy. Record
   staging's `main` snapshot, release tags and representative reads, including
   overviews. Keep both repositories frozen and call
   `utmdb.Promote(ctx, target, staging, nil)`. Open the target afresh and check
   those snapshots, tags and reads before routing writers back to the target.
   Retire the staging fork before resuming the target's
   [expiration runbook](worker/README.md#expiration-runbook).
4. If a copy is interrupted, check the target with a fresh reader. When the
   recorded staging snapshot and tags are already visible, finish verifying
   them. Otherwise retry from the same frozen staging repository. If promotion
   returns `ErrDiverged`, keep the target's winning history, fork from that
   target and replay the staged work. Use the same ingest locks and reconcile
   queued writes before retiring the old fork. If the target expires during a
   fork, rebuild from a fresh fork and replay the work there too.

Rehearse locally with `go test . -run '^TestPromote' -count=1 -v`. The tests
exercise a disk-backed target, a retained tag, repeat promotion, interruption,
and refusal when the target gained its own commit. For a manual rehearsal, use
separate temporary directories with `storage.NewLocal` for both repositories.

### Landing a scratch branch in one repository

Use a scratch branch when a separate staging repository is unnecessary. To
fork it, call `ForkScratch` and durably record the returned main snapshot before
any scratch writes:

```go
from, err := db.ForkScratch(ctx, "scratch-ingest")
```

Open another DB handle and set its `Branch` to `"scratch-ingest"` for updates
and overview rebuilds. Keep the original `from` unchanged, including when
resuming. If the fork or saving its ID fails, leave that branch unused and
start a new named fork.

When the work is complete, freeze scratch writers, resolve the scratch
snapshot, and check representative reads at that exact snapshot. Land the
reviewed ID together with the original main snapshot:

```go
tip, err := db.Repository().LookupBranch(ctx, "scratch-ingest")
// Verify reads through db.Reader(ctx, icechunk.AtSnapshot(tip)).
err = db.LandScratch(ctx, tip, from)
```

`LandScratch` first checks that the proposed tip descends from `from`. Then
Icechunk's `ResetBranchFrom` conditionally updates `main` only if it still
points at `from`. If another commit moves main before the reset, the landing returns
`*icechunk.ConflictError` (matching `icechunk.ErrConflict`) with the expected
and actual main snapshots. A tip on another lineage returns `ErrDiverged`.
Neither refusal replaces main's winning history. Keep the scratch branch
for inspection, fork from the new main and replay the work as needed.
Do not refresh the old fork's expected snapshot to force it through.

After an interrupted landing, resolve main with a fresh reader. If main
already points at the reviewed tip, verify that result. Otherwise retry with
the same two IDs; on conflict, keep the winning history and follow the replay
procedure above. Pause expiration while scratch work remains in flight.
`LandScratch` changes main's reference only, keeping the snapshot IDs and
the scratch branch intact.

## What it costs

Measured in Node on an Apple M1, with objects in memory, a 64 MiB Go memory limit and
one chunk at a time, as the [exporter](https://github.com/solomonsealed/icechunk-go-example)'s
consumer runs. These are not Worker measurements: JS overhead isn't included, and a
Worker's CPU differs.

| Layers | Nodes | A 1 km² patch and commit | Go memory |
| --- | --- | --- | --- |
| 1 | 747 | 0.3–0.8 s | 98 MB |
| 3 | 2,113 | 0.6–1.2 s | 108 MB |

The figures include a rebuild of overviews and use noisy test terrain, which zstd
finds hard. The gzipped WASM of a small program using this library is 3.1 MB.

## Not here yet

| Missing | Why | What it needs |
| --- | --- | --- |
| Other datum shifts | geozarr-go shifts from NAD83(2011) and the ITRF and WGS 84 realizations only | A source in another frame, such as NAD83 (1986) or ETRS89, is refused. Pre-transform it with PROJ or PDAL, and pass `AssumeFrame` |
| Shards | Coordinates in a shard aren't chunk coordinates in Icechunk, and the rebuild relies on those | Frozen layers only, if ever |
| Overviews above 1 km | A global layer belongs in another grid | `utm` plans HEALPix |

Other things to know:

- `RebuildOverviews` finds what changed since the last rebuild in the transaction logs
  of the commits in between, so a small patch costs little however large the layer.
  Where the logs can't tell or are more to read, as with a `Since` on another branch or
  after many commits, it compares the chunk references of the arrays that changed,
  which takes memory in proportion to their chunks.
- A rebuild from nothing doesn't clear overview cells whose fine chunks were deleted.
  Rebuilds that follow an earlier one do.
- `warp` holds the raster cells a window needs in memory, up to a limit it enforces
  (`RasterOptions.MaxCells`). Under a source much finer than the layer, or a fine
  lat/lon grid under a polar window, a chunk can need more. `source.Raster` then fills
  it in pieces. The mosaics in `source` fail, apart from the GLO-30 routers.
- Neighbouring grid chunks often need the same chunks of a raster. With a
  `source.BlockCache` in `RasterOptions.Cache`, they are fetched and decoded once.
  `icechunk-utm update` and the GLO-30 routers keep up to 256 MiB of them. Other
  sources keep none unless you give them a cache.
- A variable stored as int64 or uint64 passes through float64, so values past 2^53
  lose precision.
- An export's overviews are the grid's own levels, so they stop at 1 km, and at the
  last level the window's edges lie on: `export.Align` grows a window to whole
  cells of a level. An export wider than about 512 km has a smallest overview wider
  than one tile until geotiff-go can add levels below the ones a source supplies
  ([geotiff-go#1](https://github.com/solomonsealed/geotiff-go/issues/1)).
- `Create` stores manifest splitting rules, `DefaultSplitting`: each manifest of an
  array covers at most 64 × 64 chunks of `y` and `x`, so a commit rewrites only the
  squares it touched rather than every chunk reference of the array. A grid created
  before Create stored them has none. Give it them with
  `db.Repository().SetManifestSplitting(ctx, utmdb.DefaultSplitting())`, then
  `RewriteManifests` to re-split it at once.
- R2 refuses concurrent writes to one key with 429 (10058 from a binding), which
  writers committing at once meet on `repo`. Sequential writes aren't limited: on
  staging, 20 in a row at 4 a second all went through, while 3 of 10 sent at once
  were refused. icechunk-go retries these, and the store's other throttles, with
  upstream's backoff: 10 tries by default, set through the
  `StorageSettings.Retries` of the `icechunk.Options` that `Create` and `Open` take.
  Once the tries run out, `Update` fails with an error wrapping
  `storage.ErrThrottled`, and nothing is committed.
- Expiration and garbage collection stay with icechunk-python. They leave
  `overwritten/` and `transactions/` in place. Pause writers while they run: upstream's
  [issue 2524](https://github.com/earth-mover/icechunk/issues/2524) loses a rebasing
  session's writes once expiry drops its base snapshot.

## Tests

See [Contributing](CONTRIBUTING.md) for the checks and PR workflow.

`./scripts/check` runs CI's offline checks from any working directory: gofmt,
`go mod tidy -diff`, vet, the race suite with the replay of PROJ's and
gdalwarp's recorded answers, and the `js/wasm` and `wasip1` builds. It sets
`GOWORK=off`, so it tests the versions `go.mod` requires rather than a local
workspace's, and it changes no files. The live checks against Python, CTrees and
GDAL are in [consistency](consistency/README.md#running).

## License

Apache License 2.0; see [LICENSE](LICENSE).
