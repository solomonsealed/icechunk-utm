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

The runner is local only. Remote catalog range reads and mixed latitude-band
sampling are separate work. A global load, an R2 write or a release requires its
own authorized operation and measured budget.
