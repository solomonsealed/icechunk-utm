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
| `wrangler.jsonc` | One R2 bucket, a jobs queue with one consumer, and a dead-letter queue with its own |
| `cases` | A driver for the Phase 5 cases, run from a laptop |

R2 holds everything, in one bucket: the grid at `world/`, sources at any other
prefix, and the job log at `jobs/<id>.json`.

## API

Every route needs `Authorization: Bearer $JOBS_TOKEN`.

| Route | Answer |
| --- | --- |
| `POST /jobs` | Checks a job, records it as queued and queues it: 202. 400 if it can't run as written, 409 if that id is queued, running or done (one that failed or died can be sent again) |
| `GET /jobs/<id>` | The job's record: status, attempts, outcome or error, times |
| `GET /cell?layer=…&lon=…&lat=…` | One cell's value at the tip, for checking what jobs did |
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

- **Failed:** the job can't run as written: a bad layer, frame or zone, a
  missing source, or more than `MAX_CHUNKS` chunks. The queue doesn't retry it.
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
go run ./worker/cases -url $url -chunks 100 largest
```

Each run prefixes its job ids with the time, and prints `PASS` or why not.
`cases` creates the `surface` layer the first time.

Results on staging on 2026-12-16, with `MAX_CHUNKS` 100:

| Case | Result |
| --- | --- |
| Seam | Passed: one commit, 2 chunks in each of 32 and 33, values checked; 4.4 s in the Worker, including opening the grid |
| Burst | Passed: 100 jobs queued in 0.9 s, all done in 5 min 33 s (0.3 jobs/s; median 2.8 s a job, longest 3.5 s), none retried, 100 commits, and the cell rose by exactly 100 |
| Largest | Passed: 100 chunks covered, 83 written, in 59 s of wall time in the Worker, on the first attempt. Its CPU time hasn't been measured, so 100 isn't the final limit |
| R2's limit (`/diag/rate`) | 20 writes to one key in a row at 4 a second: none refused, even with one try. At once, with one try: 1 of 5 and 3 of 10 refused with `Reduce your concurrent request rate for the same object. (10058)`. At once, with retries: 10 of 10 went through in 1.8 s |

**Killed.** Lower `limits.cpu_ms` in `wrangler.jsonc` and deploy, then run
`largest` until the job is killed. Restore the limit and deploy again. The queue
then delivers the job again: it must finish as `done` with one commit, and the
next job must succeed too. A second delivery of a job that had committed
reports `already_applied`.

**Reads unaffected.** Reads aren't served by this Worker, so a long job can't
slow them. Reading through the map's Worker while `largest` runs checks it.

## Expiration runbook

icechunk-go doesn't expire snapshots or collect garbage; icechunk-python does.
Upstream's [issue 2524](https://github.com/earth-mover/icechunk/issues/2524)
loses a rebasing session's writes once expiry drops its base snapshot, so pause
the consumer while it runs:

1. `npx wrangler queues pause-delivery icechunk-utm-jobs-staging`. Jobs can
   still be sent; they wait in the queue.
2. Wait until no job in the log is `running`.
3. Expire and collect with icechunk-python through R2's S3 API, using an R2 API
   token's keys:

   ```python
   import datetime, icechunk
   storage = icechunk.s3_storage(
       bucket="icechunk-utm-staging", prefix="world", region="auto",
       endpoint_url="https://<account id>.r2.cloudflarestorage.com",
       access_key_id="…", secret_access_key="…")
   repo = icechunk.Repository.open(storage)
   cutoff = datetime.datetime.now(datetime.UTC) - datetime.timedelta(days=30)
   repo.expire_snapshots(older_than=cutoff)
   repo.garbage_collect(cutoff)
   ```

4. `npx wrangler queues resume-delivery icechunk-utm-jobs-staging`.

Jobs keep their ids through this. Only a job delivered again after its own
commit was expired could commit twice, and none waits that long. This runbook
hasn't been run yet: Phase 5's Expiration case is its first run.
