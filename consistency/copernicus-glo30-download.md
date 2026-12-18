# Resumable local GLO-30 download

This downloader materializes the public source inventory from the
[GLO-30 catalog plan](copernicus-glo30-plan.md) for the local ingest in
[issue #24](https://github.com/solomonsealed/icechunk-utm/issues/24).
Use the exact catalog JSONL and SHA-256 recorded by the plan. The dated
catalog contains 26,450 DEM TIFFs totaling 589,148,446,615 source bytes.
The public objects are read anonymously over their fixed HTTPS endpoint.

## Download and resume

Run from the repository root with Python 3 and its standard library.
The output must be a dedicated local filesystem directory with space for
all catalog objects and filesystem allocation overhead. For the locked
2026-12-18 UTC inventory, for example:

```sh
python3 -B scripts/glo30-download.py \
  --catalog /path/to/catalog.jsonl \
  --sha256 60b9f981e63c88a2201b9ecacd8410d7eed5dc349886cea8a483fdd4335e0942 \
  --output /path/to/glo30 \
  --concurrency 8 --retries 3 --timeout 60 --progress-interval 30
```

The downloader validates the exact catalog bytes before creating work,
including canonical tile keys, matching signed coordinates, ordered unique
entries, positive sizes, modification timestamps and strong ETags. It
uses only the fixed public endpoint and sends whole-object `GET`s with
`If-Match` and identity content encoding. Each reply must report HTTP 200,
the exact locked ETag and content length, and supply all locked bytes.
Redirects and identity or metadata failures stop the run. Transient HTTP
408, 429, 500, 502, 503 and 504 responses and interrupted transport reads
are retried with bounded jittered backoff. `--retries` counts additional
attempts and `--timeout` is the socket inactivity timeout in seconds.
A Linux `flock` on the destination prevents competing downloader processes.

The output directory contains these items.

- `catalog.jsonl` is the exact source inventory, checked before any tile work.
- `tiles/<catalog key>` holds the verified TIFF at its original object path.
- `tiles/<catalog key>.part` holds an incomplete or awaiting-publication TIFF.
- `checkpoints/<tile stem>.json` records the expected object identity,
  exact byte size and SHA-256 of a complete verified TIFF.
- `downloads.jsonl` is the final canonical, key-sorted verified inventory.

The downloader streams each object into its own temporary file while
computing SHA-256. It flushes the complete file and its directory,
atomically writes and flushes the checkpoint, then renames the TIFF to its
final path and flushes that directory. A crash after the checkpoint but
before publication leaves a verified `.part` that can be rehashed and
published on resume. A complete published file with a matching checkpoint
is rehashed on resume and reused without another network request. An
unfinished `.part` that has no durable checkpoint restarts its whole-object
GET. Local files whose checkpoint, size or digest differs are refused,
keeping the evidence for inspection. The downloader relies on ordinary
local filesystem atomic renames, file/directory fsync and exclusive flock.
Use one dedicated output directory per catalog lock.

SIGINT or SIGTERM stops scheduling, cancels further retries and leaves
verified checkpointed work available for the same command to resume. An
active socket read can take up to its configured timeout to end. On
restart, validating existing data reads those files locally, so the rate
may include disk rehashing. The JSONL log reports the number and bytes of
verified TIFFs, reused count, received application-body bytes (including
retried reads), rate, elapsed time and estimated remaining time for that
execution. The sum of verified object bytes must equal the catalog total.
Partial-object retries can add transferred bytes beyond it.

On a filesystem with large allocation units, allow for file slack,
per-tile directories and checkpoints. For instance, 1 MiB allocation
units can require about 26 GiB solely for 26,450 small checkpoint files,
in addition to directory and TIFF allocation overhead. The catalog's
source byte sum describes the TIFF payloads.

## Completion contract

After every tile has a verified checkpoint and published file, the
program atomically writes `downloads.jsonl`. Each line contains exactly
four fields, with the original catalog's key, size and opaque ETag and the
lowercase SHA-256 of the object bytes. The serialization uses compact JSON,
lexically sorted field names, one newline per record and the same key order
as the original catalog. The successful `complete` log event records the
final manifest path and its SHA-256, tile count and verified byte count.
The local catalog source should require both the original catalog digest
and this final manifest digest, and verify each file it opens. A partial
run has checkpoints to resume but does not publish a final manifest.

The downloader tests use synthetic, identity-checked HTTP responses. They
exercise catalog refusal, transport retry versus permanent identity errors,
short bodies, completed-object reuse, recovery of a verified `.part`, and
changed or unverified files.

```sh
python3 -B -m unittest discover -s scripts -p 'test_glo30*.py' -v
```

The public data license and attribution are described by the
[Copernicus DEM distribution](https://copernicus-dem-30m.s3.amazonaws.com/readme.html).
