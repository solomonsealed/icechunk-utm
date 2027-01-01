# The update service

A Cloudflare Worker that applies update jobs to a grid in R2, one at a time, from
a queue. Each job is one `Update`, so one commit, and records its job id in that
commit: a job the queue delivers twice commits once. Commits are serial, so they
never rebase on one another and never write `repo` at the same time, which is
what R2 limits. icechunk-go retries the 429s that get through anyway.

This is staging only. `wrangler.jsonc` has no production environment.

## Pieces

| Piece | What it does |
| --- | --- |
| `job` | The job format, the runner and the job log. No Workers code, so it is tested natively |
| `main.go` | The Worker's Go side: `/jobs`, `/cell`, and the queue's deliveries |
| `worker.mjs` | Starts Go, and restarts it after a crash or a CPU-limit kill (the exporter's logic), and hands it the queue |
| `wrangler.jsonc` | One R2 bucket, a jobs queue with one consumer, and a dead-letter queue with its own. Its `reader` environment is a second Worker from the same build that only reads (`READ_ONLY`): `GET /cell`, with no queue |
| `cases` | A driver for the Phase 5 cases, run from a laptop |

R2 holds everything, in one bucket: the grid at `world/`, sources at any other
prefix, and the job log at `jobs/<id>.json`.

## API

Every route needs `Authorization: Bearer $JOBS_TOKEN`.

| Route | Answer |
| --- | --- |
| `POST /jobs` | Checks a job, records it as queued and queues it: 202. 400 if it can't run as written, also for a field that the service doesn't know, such as a misspelt one, 409 if that id is running or done, or queued as another job. One that failed or died can be sent again, and so can the same job while it is queued |
| `GET /jobs/<id>` | The job's record: status, attempts, outcome or error, times |
| `GET /cell?layer=…&lon=…&lat=…` | One cell's value at the tip, for checking what jobs did. 404 if there is no such layer, 400 if the layer has no cell there |
| `POST /diag/rate?n=10[&tries=1][&concurrent=1]` | Writes one key of the bucket n times, in a row or at once, and reports each write's time and error: how R2 limits writes to one key, and whether the retries get past it |

A job, in full (`job/job.go` documents each field):

```json
{"id": "2026-12-16-a",
 "update": {"layer": "surface", "merge": "add",
            "source": {"icechunk": {"prefix": "sources/patch-1", "ref": "main", "variable": "dem", "kernel": "bilinear"}}}}
```

- `layer` instead of `update` creates a layer, and creates the grid first if
  there isn't one. If the layer already exists, the job does nothing.
- `merge` is `replace` (the default), `add`, `min` or `max`.
- A source is a variable of an Icechunk repository in the bucket, or a `plane`
  (`value + per_lon × lon + per_lat × lat` over a box), which is for testing.

A job's statuses: `queued`, `running`, `retrying`, then `done`, `failed` or `dead`.

- **Queued:** a request that ends early, for example because the client went
  away, can leave a job queued that never reached the queue. If a job doesn't
  start, send it again. It runs once, however many messages it has.
- **Failed:** the job can't run as written: a bad layer, frame or zone, a
  missing source, or more than `MAX_CHUNKS` chunks. The queue doesn't retry it.
  A job is also failed if the queue refused its message.
- **Retried:** anything else, after 10 s × the attempt, or 30 s when R2
  throttled the job.
- **Dead:** after 5 retries, the dead-letter queue's consumer marks the job dead.

## Setting up staging

Once, from this directory:

```sh
npm install
npx wrangler r2 bucket create icechunk-utm-staging
npx wrangler queues create icechunk-utm-jobs-staging
npx wrangler queues create icechunk-utm-jobs-dead-staging
openssl rand -hex 32 | tee /dev/stderr | npx wrangler secret put JOBS_TOKEN   # keep it for the cases
npm run deploy
npm run deploy:reader                                           # the Worker that only reads
npx wrangler secret put JOBS_TOKEN --env reader               # the same token
```

The first layer job creates the grid. Locally, `npm run dev` runs the same
Worker against simulated R2 and queues, with the token in `.dev.vars`
(`JOBS_TOKEN=…`).

## The Phase 5 cases

```sh
export JOBS_TOKEN=…
url=https://icechunk-utm-staging.<subdomain>.workers.dev
go run ./worker/cases -url $url seam             # one job across 32|33: one commit in two zones
go run ./worker/cases -url $url -n 100 burst     # 100 jobs at once, each adding 1: the cell rises by 100
go run ./worker/cases -url $url -chunks 200 -merge add largest   # a job at MAX_CHUNKS, the costly kind
go run ./worker/cases -url $url -chunks 100 killed   # see Killed below
go run ./worker/cases -url $url -reader https://icechunk-utm-reader-staging.<subdomain>.workers.dev -chunks 200 reads
```

Each run prefixes its job ids with the time, and prints `PASS` or why not.
`cases` creates the `surface` layer the first time.

Results on staging on 2026-12-16:

| Case | Result |
| --- | --- |
| Seam | Passed: one commit, 2 chunks in each of 32 and 33, values checked; 4.4 s in the Worker, including opening the grid |
| Burst | Passed: 100 jobs queued in 0.9 s, all done in 5 min 33 s (0.3 jobs/s; median 2.8 s a job, longest 3.5 s), none retried, 100 commits, and the cell rose by exactly 100 |
| Largest | Passed at 100, 200 and 300 chunks, each at its first attempt: see Job size below. `MAX_CHUNKS` is 200 |
| Killed | Passed, with `limits.cpu_ms` at 10000: the job (100 chunks, adding 1) was stopped twice at 12 s of CPU (`exceededCpu`), each time before its commit. With the queue paused, the limit restored and deployed, and the queue resumed, attempt 3 committed. The cells rose by exactly 1, so the job was applied once, and the next job succeeded at its first attempt. Neither kill came after a commit, so `already_applied` wasn't reached here: `TestJobDeliveredTwice` covers that |
| Reads unaffected | Passed. Through the reader, 4 reads at a time, each followed by a 200 ms pause, at points inside and outside the job's box: 273 reads in 30 s idle had a median of 238 ms (p90 276 ms, p99 327 ms). 2,271 reads during a 200-chunk job adding 1 (4 min 10 s, 163 chunks written) had a median of 236 ms (p90 267 ms, p99 321 ms, longest 618 ms). None failed, and each saw the job whole or not at all: the old value at the old tip, or the old value plus 1 at the job's. Inside the reader, as sampled by `wrangler tail`, a read took a median of 220 ms of wall time idle and 211 ms busy, and 26 ms of CPU in both |
| Expiration | Passed on R2, by the runbook: with the queue paused and no job unfinished, 113 of 117 snapshots expired and garbage collection removed 715 chunks, 115 manifests and the 113 snapshots (4.2 MB) in 8 s. Five cells read the same before and after, through both Workers and from a fresh process with no cache, and a seam job after resuming succeeded at its first attempt. See the end of the Expiration runbook |
| R2's limit (`/diag/rate`) | 20 writes to one key in a row at 4 a second: none refused, even with one try. At once, with one try: 1 of 5 and 3 of 10 refused with `Reduce your concurrent request rate for the same object. (10058)`. At once, with retries: 10 of 10 went through in 1.8 s |

**Job size.** A job must fit in one invocation: 300 s of CPU (`limits.cpu_ms`,
the most there is) and 15 minutes of wall time for a queue's consumer. Largest
runs on staging, with CPU time from `wrangler tail`:

| Chunks covered | Written | Merge | CPU | Wall time in the Worker | CPU a chunk written |
| ---: | ---: | --- | ---: | ---: | ---: |
| 100 | 83 | replace | 33 s | 59 s | 0.40 s |
| 100 | 83 | add | 46 s and 67 s | 80 s and 104 s | 0.55–0.81 s |
| 200 | 163 | add | 89 s | 2 min 37 s | 0.55 s |
| 300 | 237 | replace | 204 s | 4 min 30 s | 0.86 s |
| 300 | 237 | add | 226 s | 5 min 25 s | 0.95 s |

`add` reads every chunk before writing it. The two 300-chunk staging runs used
the most CPU per chunk and left too little room under the limit, so `MAX_CHUNKS`
is 200.

Run the same plane jobs against an in-memory grid from the repository root.
The benchmark seeds the area before timing, updates one chunk at a time, and
uses the Worker's 96 MiB Go memory limit and 32 MiB Icechunk cache.

```sh
GOWORK=off go test ./worker/job -run '^$' -bench '^BenchmarkJobSize$' -benchtime=1x -cpu=1 -count=3 -timeout=45m
```

The following medians are from three native runs at `086822d` on an AMD Ryzen 7
3700X with Go 1.27.5 on linux/amd64. Time is process CPU per chunk written.

| Chunks covered | Written | Replace (ms) | Add (ms) |
| ---: | ---: | ---: | ---: |
| 100 | 83 | 251 | 273 |
| 200 | 163 | 264 | 287 |
| 300 | 237 | 275 | 298 |
| 400 | 314 | 284 | 302 |

From 100 to 400 covered chunks, native CPU per written chunk rose by about
13% for replace and 11% for add in this series. In one Node/WebAssembly pass,
it rose from 658 to 742 ms for replace and from 712 to 774 ms for add.

On `8f45c46`, profiled `add` runs at 100 and 400 covered chunks used 196 and
224 ms of CPU per written chunk. Inverse projection accounted for 78% and 79%
of sampled CPU, including the seeding pass. The heap profiles attributed most
allocations to Zarr array buffers and Blosc compression and decoding. Total
sampled allocations rose about 3.7 times for 3.8 times as many written chunks.
GC took less than 1 ms per chunk and the update returned within 5 ms of its
final chunk put in both runs. The local runs show a modest increase in CPU per
chunk. The staging times also reflect the Worker runtime, R2 and the data
already in the staging repository.

**Killed.** Lower `limits.cpu_ms` in `wrangler.jsonc` below the job's CPU time
and deploy, then run `killed`. It sends a job that adds 1 and follows it. When
it reports that the job was delivered again, pause the queue
(`wrangler queues pause-delivery`), restore the limit, deploy, and resume the
queue. The job must then finish as `done`, with its cells risen by exactly 1,
and the next job must succeed at its first attempt. A second delivery of a job
that had committed reports `already_applied`.

After a deploy, the queue's consumer can keep running the previous version for
a while, though requests reach the new one at once: on staging, a job consumed
13 s after a deploy ran on the old version, with the old limit, and one 2
minutes after ran on the new one. Run a cheap job (`seam`) and check its version
in `wrangler tail` before relying on a new limit, and wait as long before
resuming the queue.

**Reads unaffected.** Reads are served by a Worker of their own, so a long job
can't slow them: they share only the bucket. `reads` reads through the reader
for 30 s while nothing runs, then sends a job adding 1 to a box of `-chunks`
chunks and reads throughout it. Every read must succeed and see the job whole or
not at all, and their median mustn't double. A new secret reaches a Worker's
isolates over a minute or so: until then some reads answer 503
(`JOBS_TOKEN isn't set`).

## Expiration runbook

icechunk-go doesn't expire snapshots or collect garbage; icechunk-python does.
Upstream's [issue 2524](https://github.com/earth-mover/icechunk/issues/2524)
loses a rebasing session's writes once expiry drops its base snapshot. Pause
the consumer during maintenance.

Before pausing for expiry, check for a staging fork of the target. Wait until
the fork is retired before expiring either copy. For cutover and recovery, see
the [promotion runbook](../README.md#promotion-runbook).

1. `npx wrangler queues pause-delivery icechunk-utm-jobs-staging`. Jobs can
   still be sent; they wait in the queue.
2. Wait until no job in the log is `running`.
3. Expire and collect with icechunk-python through R2's S3 API, using the keys
   of an R2 API token with Object Read & Write on the bucket. `.r2-keys` is
   ignored by git, for keeping them in a file:

   ```python
   import datetime, icechunk
   storage = icechunk.s3_storage(
       bucket="icechunk-utm-staging", prefix="world", region="auto",
       endpoint_url="https://<account id>.r2.cloudflarestorage.com",
       access_key_id="…", secret_access_key="…", force_path_style=True)
   repo = icechunk.Repository.open(storage)
   cutoff = datetime.datetime.now(datetime.UTC) - datetime.timedelta(days=30)
   repo.expire_snapshots(older_than=cutoff)
   repo.garbage_collect(cutoff)
   ```

4. `npx wrangler queues resume-delivery icechunk-utm-jobs-staging`.

Jobs keep their ids through this. Only a job delivered again after its own
commit was expired could commit twice, and none waits that long.

It ran on staging's R2 on 2026-12-16, with icechunk-python 2.4.2:

- The job log held 115 jobs, all done. With the queue paused, the grid had 117
  snapshots, 105 of them from the first Phase 5 runs.
- The cutoff was 20:00 UTC that day, so that most of the history would go,
  with the queue paused and nothing running. 113 snapshots expired, leaving
  the root and the three newest.
- Garbage collection removed 715 chunks, among them those of the Killed case's
  stopped attempts, which no snapshot used, plus 115 manifests and the 113
  snapshots: 4.2 MB. Expiry and collection took 8 s together.
- Five cells, in the boxes of Seam, Burst, Largest at 200 and 300 chunks, and
  Killed's next job, read the same values at the same tip before and after.
  They were read through the reader, the update service, and a fresh Go
  process reading R2 through its S3 API, which no cache could answer.
- After the queue resumed, a seam job committed at its first attempt, with its
  values checked.

Before that, it was rehearsed on disk, with icechunk-go's local storage and
icechunk-python 2.4.2 on the same directory:

- The job runner built a grid with a layer and 16 jobs: 10 adding 1 to a box
  across 32|33, then, after the cutoff, 5 more and one plane elsewhere.
- icechunk-python read the grid as Go wrote it (310 arrays). It expired the 12
  snapshots older than the cutoff, which left 7 on `main`, and collected 20
  chunks, 20 manifests and those 12 snapshots, 328 KB in all.
- utmdb read the expired grid with every value as before: 15 in both zones,
  and the plane's 7 elsewhere.
- A job whose commit was kept, delivered again, reported `already_applied`. A
  job whose commit was expired, delivered again, applied a second time: the
  cells rose from 15 to 16. That is the edge above, and why the cutoff is in
  days while the queue gives up on a job within minutes.
- A new job after expiry committed as usual.

Garbage collection kept all 19 transaction logs (9 KB), the expired snapshots'
included. It also kept the copies of earlier `repo` files under `overwritten/`,
about 1.7 KB each, which hold the operations log as upstream requires: each
commit adds one, and expiring and collecting added two. Both grow slowly with
the number of commits, and nothing collects them. On R2 likewise: afterwards
there were 118 transaction logs and 119 `overwritten/` copies (0.8 MB) for 5
snapshots.
