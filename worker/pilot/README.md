# Fixed, bounded Copernicus R2 pilot

This entry point runs the Kvalsund zone 34 experiment from
[the pilot runbook](../../consistency/copernicus-pilot.md). The native
consistency test and this Worker share
[`internal/copernicuspilot`](../../internal/copernicuspilot/pilot.go). The
bundled fixture and GDAL reference are pinned by SHA-256. The authenticated
route serves only that fixed experiment.

## Local verification

From the repository root:

```sh
npm ci --prefix worker
./worker/pilot/build.sh
node worker/pilot/budget.test.mjs
node worker/pilot/local.mjs
```

The local test uses workerd and Miniflare's simulated R2 with no
Cloudflare account or external requests. It runs the writer, eight
individual tagged reads and prefix cleanup, checks the GDAL comparison
and verifies authentication, the route allowlist and duplicate slot
refusal. The unit tests exercise byte, attempt, prefix, expiry and
cleanup limits, including a failed client matrix.

## Budget design

A single private Standard R2 bucket and one temporary Worker are used
when a live run is separately authorized. The fixed authenticated
client issues one writer, eight reader slots, and cleanup with at most
one retry. The writer uses the same local interruption and resume
procedure. A failed write or read ends the data matrix.

| Slot | Class A | Class B | Upload payload | Download payload |
| --- | ---: | ---: | ---: | ---: |
| Writer, once | 44 | 48 | 512 KiB | 512 KiB |
| Reader, 8 slots | 1 each | 9 each | 1 byte each | 192 KiB each |
| Cleanup, at most 2 tries | 2 each | 4 each | 0 | 0 |
| Sum | 56 | 128 | 524,296 bytes | 2 MiB |

The remaining 8 Class A calls are reserved for account and bucket
administration. The cleanup route uses lists and batch deletes only,
leaving the 8 reserved Class B calls available for existence probes.
At most 52 object-put attempts can be made across writer and readers,
below the 128-object limit. A receipt is conditionally created in R2
at the start of each writer or reader slot, so a repeated slot cannot
repeat its work in a different isolate. Keep the bearer private and
use the finite client once.

The guard wraps the actual R2 binding calls, including provider retries
and conditional-readback heads. It charges each attempt before
dispatch and checks the exact run prefix. Every GET includes an explicit
range bounded by the remaining allocation and 64 KiB. For a full logical
read, its requested range and returned size must cover the whole
object, with the actual body at most the charged length. Unused read
reservations are released after a successful response; ambiguous
failed calls keep their reservations. Each PUT is also limited to
64 KiB and charged before dispatch. Only the writer and reader receipts
can invoke PUT. The cleanup route enumerates and removes only the
approved prefix, refuses truncated inventory and verifies that it
is empty after deletion.

The fixed deadline limits the data stages to 15 minutes after setup,
with a 120 s writer deadline, 30 s read deadline and at most 15 s
per binding call. The Worker has a 10 s CPU ceiling; Go uses bounded
metadata, a small cache and one chunk worker. Icechunk uses at most
two transport tries, with a single retry on a throttled operation.
A minimum 1.1 s interval between repo-object PUT attempts reduces
contention on the shared key. A timed-out binding call stops later
calls from that stage; the client stops and waits before cleanup if
its HTTPS connection was lost.

## Authorized staging run

Only run this section for an approved staging window in an existing
Workers Paid account. The example config is expired and has no bearer
secret until populated. Use the exact dedicated names from the runbook;
check both names are unused before creating them.

Copy `wrangler.example.json` to the ignored `wrangler.run.json`. Set
`PILOT_PREFIX` to `kvalsund/v1/<unique-run-id>/` (lowercase letters,
digits and hyphens, 8–64 characters in the run ID), `PILOT_DEADLINE`
to the UTC epoch milliseconds 15 minutes after starting setup, and
`CLEANUP_DEADLINE` to at most 24 hours after setup. Generate a unique
64-hex-character bearer in a mode-0600 file outside the checkout.
The account ID is passed explicitly in the `CLOUDFLARE_ACCOUNT_ID`
environment variable.

Before creating anything, verify the local tests and dry-run the exact
bundle. Then inspect the bucket and Worker names for absence.

```sh
wr=worker/node_modules/.bin/wrangler
config=worker/pilot/wrangler.run.json
"$wr" deploy --dry-run --config "$config"
"$wr" r2 bucket info icechunk-utm-copernicus-pilot
"$wr" deployments list --name icechunk-utm-copernicus-pilot-reader --config "$config"
```

With confirmed unused names, create only the dedicated Standard bucket.
Deploy with its binding and the exact deadlines, then set the secret
from the private file.

```sh
"$wr" r2 bucket create icechunk-utm-copernicus-pilot --storage-class Standard --update-config=false
"$wr" deploy --config "$config"
"$wr" secret put PILOT_TOKEN --config "$config" < "$pilot_token_file"
```

Use the deployed workers.dev URL exactly as returned by Wrangler.
`remote.mjs` opens a new results file exclusively, issues one fixed
matrix and performs the prefix cleanup even after a failure. It uses
an absolute HTTPS timeout and a fresh connection for each operation.
Keep the result log outside the checkout.

```sh
node worker/pilot/remote.mjs "$pilot_url" "$pilot_token_file" "$new_result_log"
```

Check the log's final cleanup result before deleting the Worker and the
empty bucket. The client has no credentials to other resources. If
the cleanup report is ambiguous, stop the data client and resolve
that same prefix within the remaining cleanup budget. Preserve the
measurements and remove only this run's dedicated resources. Finish
by deleting the temporary token file and verifying both resource names
are absent.

```sh
"$wr" delete icechunk-utm-copernicus-pilot-reader --config "$config"
"$wr" r2 bucket delete icechunk-utm-copernicus-pilot
"$wr" r2 bucket info icechunk-utm-copernicus-pilot
"$wr" deployments list --name icechunk-utm-copernicus-pilot-reader --config "$config"
```

The absence checks should return bucket-not-found and Worker-not-found,
respectively. Report the actual binding operations, payloads, validity,
manifest inventory and read durations. The local or bounded staging
pilot does not authorize a global ingest.
