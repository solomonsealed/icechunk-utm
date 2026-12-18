# Bounded local GLO-30 ingest

`glo30-ingest` plans and runs a finite, SHA-256-locked local DEM inventory.
It uses the aligned [COG mosaic source](../../consistency/copernicus-mosaic.md)
and the same candidate planner as `DB.Ingest`. A single executor creates a
local Icechunk repository with a `dem` layer at 25 m, commits each zone once,
and rebuilds all four overview levels. This is preparation for
[issue #24](https://github.com/solomonsealed/icechunk-utm/issues/24).

## Plan and execute

The `local-cog-mosaic-v1` manifest lists relative COG paths, exact sizes and
SHA-256 digests, and the native level, chunk side, kernel and vertical datum.
See [the synthetic fixture manifest](../../consistency/testdata/copernicus-mosaic/lock.json).
The input data must be aligned single-band WGS 84 elevations in metres above
EGM2008. The current source reads a common north-up EPSG:4326 lattice using
bilinear sampling, checks shared valid posts and preserves numeric nodata and
gaps. The output is float32 with NaN fill, Blosc Zstd compression at level 5
with byte shuffle, mean overviews, and the grid's standard 5 km overlap.

From the repository root, the following plans the existing two-tile seam
fixture. Use a new output directory under an existing parent that you own.

```sh
work=$(mktemp -d)
assets=consistency/testdata/copernicus-mosaic
manifest_sha=60d3b910a2df960f0b0a425ebf79613358c1b4115563935cb0566a83068242c3
go run ./cmd/glo30-ingest plan \
  -assets "$assets" -manifest "$assets/lock.json" -manifest-sha256 "$manifest_sha" \
  -max-input-bytes 9011 -max-chunks 100 \
  -max-repo-bytes 16777216 -max-repo-objects 256 -timeout 5m > "$work/plan.json"
sha256sum "$work/plan.json"
```

The planner verifies each file before creating an output repository. The
result includes the inventory and original manifest digest, the source and
output frame, grid version, exact candidate windows, zones, storage layout,
compression, validity, overview settings and limits. Window levels are in
decimetres, with row and column offsets into the zone's arrays. Review the
plan and retain its exact digest. Pass that digest and the same local assets
to the executor. The plan is immutable for the repository's lifetime.

```sh
# Replace this value with the digest of the reviewed plan.
plan_sha=0bd4ece80540a5421bbdf81ae5cc247dd600936d5a3d00f1980410c6c53f259b
go run ./cmd/glo30-ingest run \
  -assets "$assets" -plan "$work/plan.json" -plan-sha256 "$plan_sha" \
  -repo "$work/world"
```

Both steps require explicit positive caps. Input bytes cover the verified
compressed files in memory. The candidate cap covers native chunks plus a
conservative bound of one dirty parent chunk per native candidate per overview
level. Repository bytes and files include existing objects and the plan, retain
abandoned objects across attempts, and reserve the size and file position of a
whole write before the local writer creates its temporary replacement. These
are logical file sizes and counts, excluding filesystem allocation overhead
and directories. The timeout is a cooperative Go context deadline for each
attempt. The executor also handles SIGINT and SIGTERM. One zone and one chunk
are processed at a time.

## Resume and read back

`run` accepts a nonexistent directory, or an existing repository owned by
exactly the same plan. It verifies the input hashes and recomputes the plan
before touching the output directory. The executor checks the stored plan,
source lock, branch history, layer layout, per-zone state and existing tags
before resuming. Entries in the stored plan and the repository's
`sources/copernicus-glo30/<plan-sha>.lock.json` are identical to the approved
plan bytes. Do not use another writer on this dedicated repository.

Rerun the same command after interruption. Completed native zones are skipped.
If the last overview commit exists but its tag is missing, the executor only
finishes the tag. The machine-readable result reports new commit IDs and chunk
counts, skipped zones, final tag IDs and repository byte and object usage.
The immutable `ingest/copernicus-glo30/<plan-sha>` tag identifies the native
snapshot and `overview/copernicus-glo30/<plan-sha>` the completed pyramid.
Read the tagged output using `DB.Reader` and `icechunk.AtTag`.

A second executor is refused while `.glo30-active` exists. Normal completion
and handled signals release it. After an abrupt process kill, check that the
executor has stopped before removing that empty lock directory with `rmdir`
and rerunning. A failure during repository initialization can leave a partial
repository; keep it for inspection and start a fresh directory if it cannot be
opened. A cap failure can leave uncommitted objects in the dedicated repository.
The same caps apply on resume and those objects still count against them. If a
larger budget is needed, approve a new plan and use a new directory. The runner
never resets, deletes or adopts a repository owned by someone else.

For the checked-in fixture, the reviewed plan covers zones 34 and 35, eight
native candidate chunks and at most 32 additional overview candidates. A local
execution wrote four and two native chunks in the two zones, then eight and six
overview chunks respectively. Repeating it returned the same two tags and file
usage with no new commits. The tests independently interrupt zone 35, resume,
compare all 12,800 seam cells against the recorded GDAL results, check all four
overview levels in both zones, and resume at the native/overview commit and tag
boundaries. They also verify refusal of changed or missing input, other plans,
unowned directories, intervening commits and exceeded output caps.

```sh
go test -race ./cmd/glo30-ingest -count=1 -v
```

## Bounded public catalog sample

`catalog-plan` uses the same runner with the [GLO-30 catalog router](../../source/glo30/README.md)
and its mixed-latitude-band source. It reads the finite JSONL catalog from a
local file, verifies its SHA-256 and creates an index without reading public
COG bodies. The catalog file stays outside the repository. The plan records
its exact digest, metadata size, tile count and total object bytes, the public
HTTPS endpoint and identity policy, a sample box, the native chunk side,
source/target frames, windows and output settings. For this sample mode the
box must be at most one degree wide and high, including across the
antimeridian. Use the catalog's SHA from the inventory collection, rather
than a fresh unchecked asset list.

The candidate planner intersects the catalog's conservative footprints
with the requested box. The router retains all available input tiles,
including those outside the box that supply interpolation neighbors. The
sampler fills a destination chunk with its full source halo. Before writing,
the sample then tests populated destination cell centres against the exact
inverse CRS coordinates and retains only centres inside the requested box.

For this mode, `-max-input-bytes` caps the catalog JSONL size. The remote
request and reserved body-byte caps, concurrent request count, cached tile
count, tiles per native candidate chunk and per-request timeout are additional
required limits. Reserve the full requested range length plus a sentinel byte
before forwarding every attempt, including a failed read. The counter also
reports the bytes consumed from response bodies. HTTP headers and transport
framing are outside the body-byte accounting. Every range GET is anonymous,
identity-pinned and addressed to the public GLO-30 endpoint. The router
refuses redirects and validates response ETags and object sizes. The public
transport uses a fresh HTTP/1.1 connection for each charged GET. Limits apply
per execution attempt, including the read-only preflight.

Here is the plan used for the 24° E seam sample, using the locked catalog
from [the inventory rehearsal](../../consistency/copernicus-glo30-plan.md).

```sh
work=$(mktemp -d)
catalog=/path/to/catalog.jsonl
catalog_sha=60b9f981e63c88a2201b9ecacd8410d7eed5dc349886cea8a483fdd4335e0942
go run ./cmd/glo30-ingest catalog-plan \
  -catalog "$catalog" -catalog-sha256 "$catalog_sha" \
  -bbox 23.997,70.498,24.003,70.502 -chunk-cells 250 \
  -max-input-bytes 6291456 -max-chunks 100 \
  -max-repo-bytes 16777216 -max-repo-objects 256 -timeout 5m \
  -max-remote-requests 128 -max-remote-bytes 33554432 \
  -max-remote-concurrency 2 -max-tiles-per-window 16 -cache-tiles 8 \
  -request-timeout 30s > "$work/plan.json"
sha256sum "$work/plan.json"
```

Review the plan and its digest before executing. The verified artifact for
these exact settings had SHA-256
`7d49fe4d8fce5d2c9ff9b6ca997b7af669de23ceb522766d89d5956513890999`.

```sh
plan_sha=7d49fe4d8fce5d2c9ff9b6ca997b7af669de23ceb522766d89d5956513890999
go run ./cmd/glo30-ingest run \
  -catalog "$catalog" -plan "$work/plan.json" -plan-sha256 "$plan_sha" \
  -repo "$work/world"
```

The executor rehashes the catalog, recomputes the plan and checks the
required COG metadata of every candidate native chunk before touching the
output directory. If an entire candidate chunk cannot be leased within the
configured tile cap, preflight refuses the plan. The adapter may subdivide
chunks during subsequent sampling to fit its decoded-block budget. A changed
or missing catalog object fails the preflight. Every later range read keeps
the same identity pin, so a change during execution also fails the affected
zone. Resume uses the same exact digest and performs the same verification,
including when both final tags are already present.

The actual bounded public comparison can be repeated explicitly with:

```sh
UTM_GLO30_CATALOG="$catalog" UTM_LIVE=1 \
  go test ./cmd/glo30-ingest -run '^TestPublicCatalogSampleResume$' -count=1 -v
```

On 2026-12-18, this proof ran against the full archived catalog of 26,450
objects (5,572,290 catalog bytes), with the two-zone sample above. Two native
candidates and eight conservative overview candidates were locked. The run
interrupted zone 35 after zone 34 committed. Resume committed only zone 35,
then rebuilt the overviews (two changed overview chunks per zone) and tagged
the completed snapshot. Both zones had 158 finite native cells and every
finite cell centre was within the box. An exact repeat returned the same tags
and byte-identical repository files, performing only remote metadata
verification. Each attempt used the locked caps above.

| Attempt | Public GETs | Reserved body bytes | Consumed body bytes |
| --- | ---: | ---: | ---: |
| Interrupted after zone 34 | 5 | 4,447,233 | 4,447,228 |
| Resume zone 35 and overviews | 4 | 2,741,709 | 2,741,705 |
| Repeat, complete | 2 | 32,770 | 32,768 |
| Total | 11 | 7,221,712 | 7,221,701 |

The final temporary local output used 40,982 file bytes and 31 reserved file
positions. The default test suite uses a local TLS server to check stale ETag
refusal, catalog/plan changes, byte/request caps and the exact geographic
boundary. The live test needs the external catalog and explicit `UTM_LIVE`
flag.

Both runner modes write only to a local repository. A global load onto R2,
its budget and its release remain part of issue #24.
