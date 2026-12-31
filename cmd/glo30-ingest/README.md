# Bounded local GLO-30 ingest

`glo30-ingest` plans and runs a finite, SHA-256-locked local DEM inventory.
It supports aligned [COG mosaics](../../consistency/copernicus-mosaic.md),
a bounded public catalog sample, and a complete downloaded catalog. Each
uses the same candidate planner as `DB.Ingest`. A single executor creates a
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

A finished zone also survives a power cut or a system crash. Icechunk commits
by replacing the file `repo`. Before the command replaces it, every chunk,
manifest and snapshot that it names is on the disk, with the directories that
hold them. So a later run finds a zone whole or ingests it again. If the disk
refuses a file, the run stops before the next commit.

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

All runner modes write only to a local repository. A global load onto R2,
its budget and its release remain part of issue #24.

## Full downloaded catalog

Use `full-plan` after the original public catalog has been downloaded and
the downloader has finalized its key-sorted `downloads.jsonl` manifest.
The latter records every catalog key, original object size and ETag, and
the downloaded file's SHA-256. Keep both exact manifest files. Each tile
is stored as `tiles/<catalog key>`. The catalog may be a finite subset
for a local calibration, or the entire global inventory.

The planner requires the two original manifest hashes, the canonical
tiles directory and repository path, and all resource limits. It reads
metadata and builds the sparse native window index without opening any
TIFFs or creating output. The plan includes the exact count of native
candidates and the union of their possible parent chunks at each overview
level, including counts per zone. Every plan creates a global layer with
the grid's 62 zones, and only candidate zones need ingest and overview
transactions. The default native chunk side is 1000 cells, with all four
standard overviews. All settings and both paths are locked.

For the archived 26,450-tile catalog (589,148,446,615 source bytes), the
1000-cell planner enumerates 335,828 native chunks and at most 121,807
overview chunks. The following example provides explicit logical caps
for that inventory. Choose both concurrency settings and storage limits
for the actual host and filesystem before approving the plan.

```sh
root="/path/to/external/glo30"
catalog_sha=60b9f981e63c88a2201b9ecacd8410d7eed5dc349886cea8a483fdd4335e0942
# Use the separately recorded SHA-256 from the completed download.
downloads_sha="<final downloads.jsonl SHA-256>"
go build -o ./glo30-ingest ./cmd/glo30-ingest
./glo30-ingest full-plan \
  -catalog "$root/catalog.jsonl" -catalog-sha256 "$catalog_sha" \
  -downloads "$root/downloads.jsonl" -downloads-sha256 "$downloads_sha" \
  -tiles "$root/tiles" -repo "$root/world" -chunk-cells 1000 \
  -max-input-bytes 33554432 -max-chunks 600000 \
  -max-repo-bytes 4000000000000 -max-repo-objects 1200000 \
  -max-verify-bytes 589148446615 -max-local-range-bytes 4000000000000 \
  -max-local-range-reads 32000000 -max-open-files 12 \
  -max-tiles-per-window 512 -cache-tiles 32 \
  -zone-concurrency 1 -chunk-concurrency 8 -timeout 720h \
  > "$root/full-plan.json"
sha256sum "$root/full-plan.json"
```

Review the exact plan and retain its digest. Then run or resume with the
same binary and plan.

```sh
plan_sha="<approved full-plan.json SHA-256>"
./glo30-ingest run \
  -catalog "$root/catalog.jsonl" -downloads "$root/downloads.jsonl" \
  -tiles "$root/tiles" -repo "$root/world" \
  -plan "$root/full-plan.json" -plan-sha256 "$plan_sha" \
  > "$root/ingest-result.json" 2>> "$root/ingest-progress.jsonl"
```

Execution checks both manifests, canonical paths, all downloaded paths
and sizes, and the sparse plan before creating or opening the dedicated
output. The local router streams and verifies a tile's full SHA-256 on
first use in each attempt, checks its file identity during range reads,
hashes it again if nothing but that identity has changed, and bounds its
open files, window leases and metadata cache. Keep the tiles read-only and
in place. The source is entirely local. The per-attempt local verification
and range budgets include reserved reads, even failed ones. Hashing a tile
again counts as one range read. The persisted repository caps include all
existing files and retained objects from previous attempts. Leave extra
physical space for filesystem allocation and directories, particularly on
drives with large allocation units.

Native work commits one zone at a time. A checkpoint for each overview
zone pins the native tag and the layer's initial snapshot; once every
candidate zone's pyramid is committed, an empty completion commit records
the locked plan and the native snapshot, and the final overview tag is cut.
This keeps the memory and transaction scope of rebuilding bounded to one
zone, preserves the native tag, and lets ordinary future layer-wide
overview rebuilds identify the completed base. An interrupted attempt
restarts unfinished zones and retains completed ones. If a tag is missing
after its completed commit, the next run finishes the tag. A repeated
completed run checks the lock, metadata and history, returning the same
tags without opening any source TIFF. Same-size changes to files required
by unfinished native zones are rejected when those tiles are first used.

If a downloaded tile changes, save the error and the last committed zone
record. A **path check** compares the current directory entry with the
verified file. A **range open** checks the descriptor before reading bytes.
The error names the differences in file identity, SHA-256, size or
modification time. Older runners may report only that the file changed.

A new file identity alone doesn't stop the ingest. exFAT and FAT store no
inode numbers. Linux makes one up when it reads a file's entry, and another
one when it reads the entry again after dropping it from memory. Some
network drives and FUSE mounts do the same. The runner hashes such a tile
again and goes on if its SHA-256 is still the manifest's. Older runners stop
at it, although nothing touched it. The current runner resumes their
repository with the same plan.

Keep the ingest stopped while checking the mount and excluding concurrent
writers. Compare the tile's size and SHA-256 with its row in the locked
`downloads.jsonl`. A match establishes only the contents at the time of
that check. If the source history is uncertain, investigate before using
the completed zones. Once the original inputs are trusted and stable,
resume with the same binary, plan and command. A new process hashes each
tile it needs again. If the failure recurs, check the filesystem's
timestamp behavior before another attempt.

Full runs write JSON progress records to stderr at every stage and zone
transition and every 30 seconds. They include elapsed seconds, durable
completed zone counts, active-zone candidate counts and upper bounds,
current logical repository bytes and reserved file count, and the local
source's verification and range-read counters. Final result JSON on stdout
contains the native and final snapshot/tag IDs. A stopped run can be
resumed with the same plan and command, including after SIGINT or SIGTERM.
On Linux, macOS and systems with flock support, the persistent `.glo30-full.lock` file is held with an exclusive
advisory lock that the operating system releases when the process exits,
including after a kill. Keep the lock file in place. On other platforms the
existing exclusive directory-lock procedure applies. If interruption leaves
an incomplete repository during first initialization, retain it for
inspection and use a fresh approved output directory if it cannot be
opened. Never run another writer concurrently or modify the repository
during the job.

exFAT has no journal, so a power cut or a pulled cable can damage the file
system itself. Unmount the drive and run `fsck.exfat` on it before you resume.
Without that, Linux may make the drive read-only, and the run stops with
`input/output error` or `read-only file system`. The finished zones are safe,
and the run goes on once the drive is repaired. If the power went while a
commit replaced `repo`, that file can be missing, or there can be two. The next
run then takes the copy that Icechunk made in `overwritten/` just before, and
repeats only that commit.

The automated test generates two full original-shape neighboring COGs at
80° S with different longitude post spacings. It exercises a complete
three-zone subset including UPS South, verifies changed-manifest and
changed-size refusal before output, interrupts after both a native and an
overview zone commit, resumes both stages, reads the resulting DEM and
four overview levels, and checks the byte-identical completed rerun.

On 2026-12-18, the full runner was also calibrated on an exFAT local
external drive with the two complete public tiles N00 E011 and N00 E012
spanning zones 32 and 33. Their locked catalog SHA-256 was
`9e0683ca7571c139fe814a1796ee4a60fa3b836c5aaa61aea165b85cc7e2c06d`
and finalized download manifest SHA-256 was
`dcb3bc3114920aebda0318d761814214a9da61a81b183b735e4f653ceb466a1d`.
Both runs used 1000-cell chunks and one concurrent zone. Each processed
72 native candidates, wrote 60 native and 30 overview chunks, verified
93,679,759 input bytes once, reserved 371,389,386 bytes across 162 ranges,
and completed both immutable tags. The results were:

| Concurrent native chunks | Elapsed | Peak RSS | Logical repository bytes | Reserved files |
| ---: | ---: | ---: | ---: | ---: |
| 4 | 23.54 s | 435,216 KiB | 142,798,283 | 130 |
| 8 | 15.37 s | 730,632 KiB | 142,799,909 | 130 |

An exact rerun at concurrency 8 returned the same tags, opened no source
TIFFs, and preserved SHA-256 digests of all 130 repository files. The table
measures this finite two-tile sample; actual global throughput and storage
depend on the remaining terrain, tile shapes, host and drive.
