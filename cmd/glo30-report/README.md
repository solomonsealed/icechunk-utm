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
full run's locked plan and complete ordered history are checked. An overview
chunk may only be missing above stored chunks if they have too few valid cells
to give it any, as at the edge of a zone. To find out, the command decodes the
stored chunks below each missing one, which are 25 at most. Otherwise metadata
is read locally, payload sizes are obtained by stat, and only the bounded sample
windows decode chunk payloads. Historical retained objects that are not
referenced by either selected snapshot are counted without decoding them.
The report contains no source network requests. Without the optional direct
source comparison below, it measures stored data readability and coverage at
chunk level. Independent GDAL comparisons remain a separate accuracy check.

The report command itself makes no repository writes. On any verification
failure the process exits nonzero. Latency measurements depend on the local host
and disk cache. The output can be retained alongside the approved plan and
source/download manifests to document the exact build.

## Optional direct comparison of downloaded source and pinned output

Use the same original catalog, finalized download manifest and local tile
root as the full ingest. The command validates both original manifest hashes,
file sizes, tile count and total source bytes against the locked full plan.
Keep these inputs immutable during the comparison. Add these options to the
command above:

```sh
  -catalog /path/to/catalog.jsonl \
  -downloads /path/to/downloads.jsonl \
  -tiles /path/to/tiles \
  -source-verify-bytes 16000000000 \
  -source-range-reads 200000 \
  -source-range-bytes 16000000000
```

The three positive caps are required and limit actual local TIFF SHA-256
verification bytes, range operations and range bytes reserved, including failed
attempts. These example caps permit at most 16 GB in each byte category and
200,000 range operations. Choose caps appropriate for the catalog's maximum
file size and routing geometry, including polar windows.

One stored native chunk per populated zone is decoded to select a deterministic
window (at most 16×16 cells) centered on a finite elevation. The local catalog
router samples that exact window, with the exact zone Holds mask applied to
cell centers. Every valid value must match after float32 encoding and every
invalid cell must remain invalid. Any mismatch, changed source, or exceeded
I/O cap fails the command. The JSON `direct_source_comparison` records the
window coordinates, valid and invalid counts, maximum error, empty zones,
verified tile count and actual reserved local read counters. Empty zones have
no stored native sample. This comparison also works with `-metadata-only` to
skip the separate latency samples. It tests the final pinned data against the
same source sampler used by the full run and does not replace an independent
GDAL reference.
