# Verify a completed local GLO-30 repository

This command reads the dedicated Icechunk repository after `glo30-ingest`
finishes. It requires the immutable native and overview tags or snapshot IDs.
Supply the expected catalog digest from the acquisition plan to verify the
source catalog identity as well as the repository's own source lock.

```sh
plan_sha=$(sha256sum /path/to/plan.json | cut -d' ' -f1)
go run ./cmd/glo30-report \
  -repo /path/to/world \
  -native "ingest/copernicus-glo30/$plan_sha" \
  -final "overview/copernicus-glo30/$plan_sha" \
  -catalog-sha256 60b9f981e63c88a2201b9ecacd8410d7eed5dc349886cea8a483fdd4335e0942 \
  > world-report.json
```

The report requires the complete 62-zone layout, locked downloaded catalog,
matching native tag, and full overview completion marker. A smaller fixture
or bounded rehearsal can be inspected with `-allow-partial`. `-metadata-only`
skips the representative reads. Tags can be explicitly prefixed with `tag:` and
IDs with `snapshot:`. The command never resolves a mutable branch. Run it on
an idle, completed repository. It acquires a shared executor lock when the
persistent full-ingest lock is present on supported Unix platforms.

The JSON records:

- Actual native and final snapshot IDs, layer and grid metadata, each of the
  62 zone names, declared and empty zones, ingest state and lock hash.
- Per-zone and per-level referenced manifest counts and encoded file sizes,
  stored chunk counts, external native references and inline references, and
  their encoded byte totals. Unique manifest and external chunk object totals
  are also recorded at each snapshot. Encoded inline bytes are contained within
  the manifest files, so the two byte categories must not be added as a storage
  total.
- Actual retained local object counts and logical file sizes including history
  and abandoned objects. Filesystem lock files are excluded, and the local plan
  marker is counted separately. These are logical bytes independent of the
  filesystem's allocation unit, compression, or free-space reporting.
- Exact source lock bytes/hash, matching local plan, catalog and downloaded
  manifest identities, candidate counts, and native/overview ancestry and
  checkpoint evidence. Candidate counts are geometric upper bounds. Empty
  native zones can be legitimate where the locked source has no valid data.
- Bounded pinned reads from a stored median chunk per level in up to five
  zones, prioritizing zones 01, 31, 60 and the UPS caps. Each reads a window of
  at most 16×16 cells twice and records the hash, valid cell count, height
  range, open/read latency and repeat latency. A sample window may be nodata
  within a partially occupied chunk. A new reader is opened for each sample,
  but filesystem caches remain warm.

The inspection verifies the current snapshot manifest tables and all referenced
chunk locations and sizes, exact native refs preserved into the final snapshot,
unique coordinates, parent overview chunk coverage, and candidate bounds. The
full run's locked plan and complete ordered history are checked. Metadata is
read locally, payload sizes are obtained by stat, and only the bounded sample
windows decode chunk payloads. Historical retained objects that are not
referenced by either selected snapshot are counted without decoding them.
The report contains no source network requests. Source-sampling and independent
GDAL comparisons are separate validation steps; the report alone measures
stored data readability and coverage at the chunk level.

The report command itself makes no repository writes. On any verification
failure the process exits nonzero. Latency measurements depend on the local host
and disk cache. The output can be retained alongside the approved plan and
source/download manifests to document the exact build.
