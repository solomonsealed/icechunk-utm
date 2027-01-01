//go:build js && wasm

// Command worker is the update service: a Cloudflare Worker that applies
// update jobs to a grid in R2, one at a time, from a queue. See README.md.
//
//	POST /jobs        a job (see package job), queued: 202 and its record
//	GET  /jobs/<id>   a job's record: queued, running, retrying, done, failed or dead
//	GET  /cell?layer=…&lon=…&lat=…  a cell's value at the tip, to check jobs
//	POST /diag/rate?n=…  writes one key n times: how R2 limits writes to a key
//
// All need the JOBS_TOKEN secret as a bearer token. worker.mjs hands queue
// deliveries to /run and dead letters to /dead, which nothing else reaches.
//
// With READ_ONLY set, the same build serves only /cell, with no queue: the
// reader environment in wrangler.jsonc, for reads apart from the jobs.
package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall/js"
	"time"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/cfworker"
	"github.com/solomonsealed/icechunk-go/storage"

	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/worker/job"
)

// An isolate has 128 MB. Go collects when the heap reaches twice what is
// live, so a limit under the isolate's makes it collect sooner instead.
const memoryLimit = 96 << 20

// service names this Worker in commit metadata and request User-Agents.
const service = "icechunk-utm-worker/0"

// runner lives as long as the isolate, so the grid's snapshots and manifests
// stay cached between jobs. The queue delivers one job at a time.
var runner *job.Runner

type httpError struct {
	status int
	msg    string
}

func (e httpError) Error() string { return e.msg }

func main() {
	debug.SetMemoryLimit(memoryLimit)
	cfworker.Serve(func(ctx context.Context, r *cfworker.Request) (*cfworker.Response, error) {
		resp, err := handle(ctx, r)
		if err != nil {
			status := 500
			var he httpError
			if errors.As(err, &he) {
				status = he.status
			}
			return reply(status, map[string]string{"error": err.Error()}), nil
		}
		return resp, nil
	})
}

func handle(ctx context.Context, r *cfworker.Request) (*cfworker.Response, error) {
	if r.Env.Var("READ_ONLY") != "" {
		if r.URL.Path != "/cell" || r.Method != "GET" {
			return nil, httpError{404, "not found: this Worker only reads (GET /cell)"}
		}
		if err := authorize(r); err != nil {
			return nil, err
		}
		return cell(ctx, r)
	}
	switch {
	case r.URL.Path == "/run":
		return run(ctx, r)
	case r.URL.Path == "/dead":
		return dead(ctx, r)
	}
	if err := authorize(r); err != nil {
		return nil, err
	}
	switch {
	case r.URL.Path == "/jobs" && r.Method == "POST":
		return submit(ctx, r)
	case r.URL.Path == "/cell" && r.Method == "GET":
		return cell(ctx, r)
	case r.URL.Path == "/diag/rate" && r.Method == "POST":
		return diagRate(ctx, r)
	case strings.HasPrefix(r.URL.Path, "/jobs/") && r.Method == "GET":
		rec, err := jobLog(r.Env).Get(ctx, strings.TrimPrefix(r.URL.Path, "/jobs/"))
		if err != nil {
			return nil, err
		}
		if rec == nil {
			return nil, httpError{404, "no such job"}
		}
		return reply(200, rec), nil
	}
	return nil, httpError{404, "not found"}
}

func authorize(r *cfworker.Request) error {
	token := r.Env.Var("JOBS_TOKEN")
	if token == "" {
		return httpError{503, "JOBS_TOKEN isn't set"}
	}
	got, ok := strings.CutPrefix(r.Header["authorization"], "Bearer ")
	if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
		return httpError{401, "a bearer token is needed"}
	}
	return nil
}

func bucket(env cfworker.Env) js.Value { return env.Binding("BUCKET") }

func jobLog(env cfworker.Env) job.Log {
	return job.Log{Storage: cfworker.NewR2(bucket(env), "jobs/")}
}

// submit checks a job, records it and queues it. A job id that is running or
// done is refused, and so is one that is queued as another job.
func submit(ctx context.Context, r *cfworker.Request) (*cfworker.Response, error) {
	body, err := r.Body(ctx)
	if err != nil {
		return nil, err
	}
	j, err := job.Parse(body)
	if err != nil {
		return nil, httpError{400, err.Error()}
	}
	rec, sent, err := jobLog(r.Env).Submit(ctx, j, time.Now().UTC(), func() error {
		msg, _ := json.Marshal(j)
		_, err := cfworker.Await(ctx, r.Env.Binding("JOBS").Call("send", js.Global().Get("JSON").Call("parse", string(msg))))
		if err != nil {
			err = fmt.Errorf("queueing %s: %w", j.ID, err)
		}
		return err
	})
	switch {
	case err != nil:
		return nil, err
	case !sent:
		return reply(409, rec), nil
	}
	return reply(202, rec), nil
}

// cell answers with the value of a layer's cell holding a point, at the tip,
// for checking what jobs did: GET /cell?layer=surface&lon=12.03&lat=47.08.
func cell(ctx context.Context, r *cfworker.Request) (*cfworker.Response, error) {
	q := r.URL.Query()
	lon, err1 := strconv.ParseFloat(q.Get("lon"), 64)
	lat, err2 := strconv.ParseFloat(q.Get("lat"), 64)
	if err := errors.Join(err1, err2); err != nil || q.Get("layer") == "" {
		return nil, httpError{400, "give layer, lon and lat"}
	}
	rn, err := getRunner(r.Env)
	if err != nil {
		return nil, err
	}
	v, snap, err := rn.Cell(ctx, q.Get("layer"), lon, lat)
	switch {
	case errors.Is(err, utmdb.ErrNoLayer):
		return nil, httpError{404, err.Error()}
	case errors.Is(err, job.ErrInvalid):
		return nil, httpError{400, err.Error()}
	case err != nil:
		return nil, err
	}
	resp := map[string]any{"snapshot": snap}
	if !math.IsNaN(v) {
		resp["value"] = v
	}
	return reply(200, resp), nil
}

// diagRate writes one key of the bucket n times, through icechunk-go's R2
// storage, and reports how long each write took and how it failed. R2
// refuses concurrent writes to one key (10058), not sequential ones: with
// concurrent set the writes go at once, and with tries=1 the refused ones
// fail instead of being retried, showing the error R2 sends. POST /diag/rate?n=5[&tries=1][&concurrent=1]
func diagRate(ctx context.Context, r *cfworker.Request) (*cfworker.Response, error) {
	q := r.URL.Query()
	n, err := strconv.Atoi(q.Get("n"))
	if err != nil || n < 1 || n > 20 {
		return nil, httpError{400, "n is 1 to 20"}
	}
	if t, err := strconv.Atoi(q.Get("tries")); err == nil && t > 0 {
		ctx = storage.WithRetries(ctx, storage.Retries{MaxTries: t})
	}
	st := cfworker.NewR2(bucket(r.Env), "diag")
	key := "rate-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	type write struct {
		Ms        int64  `json:"ms"`
		Error     string `json:"error,omitempty"`
		Throttled bool   `json:"throttled,omitempty"`
	}
	writes := make([]write, n)
	put := func(i int) {
		t := time.Now()
		_, err := st.Put(ctx, key, []byte(strconv.Itoa(i)), nil)
		writes[i] = write{Ms: time.Since(t).Milliseconds()}
		if err != nil {
			writes[i].Error, writes[i].Throttled = err.Error(), errors.Is(err, storage.ErrThrottled)
		}
	}
	start := time.Now()
	if q.Get("concurrent") != "" {
		var wg sync.WaitGroup
		for i := range n {
			wg.Go(func() { put(i) })
		}
		wg.Wait()
	} else {
		for i := range n {
			put(i)
		}
	}
	_ = st.Delete(ctx, key)
	return reply(200, map[string]any{"key": "diag/" + key, "ms": time.Since(start).Milliseconds(), "writes": writes}), nil
}

// delivery is what worker.mjs passes for a queue message.
type delivery struct {
	Job      job.Job `json:"job"`
	Attempts int     `json:"attempts"`
}

func readDelivery(ctx context.Context, r *cfworker.Request) (*delivery, error) {
	body, err := r.Body(ctx)
	if err != nil {
		return nil, err
	}
	var d delivery
	if err := json.Unmarshal(body, &d); err != nil {
		return nil, httpError{400, "delivery: " + err.Error()}
	}
	return &d, nil
}

// run runs one delivered job. It answers 200 when the queue should drop the
// message (the job is done, or can never run) and 503 when it should deliver
// it again, with a Retry-After that worker.mjs passes on.
func run(ctx context.Context, r *cfworker.Request) (*cfworker.Response, error) {
	d, err := readDelivery(ctx, r)
	if err != nil {
		return nil, err
	}
	rn, err := getRunner(r.Env)
	if err != nil {
		return nil, err
	}
	del := &job.Delivery{Log: jobLog(r.Env), Job: &d.Job, Attempt: d.Attempts}
	if run, err := del.Start(ctx, time.Now().UTC()); err != nil {
		return nil, err
	} else if !run {
		fmt.Printf("job %s, attempt %d: done by an earlier delivery\n", d.Job.ID, d.Attempts)
		return reply(200, map[string]string{"status": job.Done}), nil
	}
	start := time.Now()
	out, runErr := rn.Run(ctx, &d.Job)
	took := time.Since(start)
	retry, err := del.Finish(ctx, time.Now().UTC(), out, runErr)
	if err != nil {
		return nil, err
	}
	fmt.Printf("job %s, attempt %d: %v in %v, %v\n", d.Job.ID, d.Attempts, outcome(out, runErr), took.Round(time.Millisecond), runErr)
	if retry {
		resp := reply(503, map[string]string{"error": runErr.Error()})
		// A throttle clears in seconds; anything else gets longer.
		wait := 10 * d.Attempts
		if errors.Is(runErr, storage.ErrThrottled) {
			wait = 30
		}
		resp.Header["retry-after"] = strconv.Itoa(wait)
		return resp, nil
	}
	if runErr != nil {
		return reply(200, map[string]string{"status": job.Failed, "error": runErr.Error()}), nil
	}
	return reply(200, map[string]any{"status": job.Done, "outcome": out}), nil
}

func outcome(out *job.Outcome, err error) string {
	switch {
	case err != nil:
		return "error"
	case out.AlreadyApplied:
		return "already applied"
	case out.Snapshot == "":
		return "no change"
	}
	return "committed " + out.Snapshot
}

// dead records a job the queue gave up on.
func dead(ctx context.Context, r *cfworker.Request) (*cfworker.Response, error) {
	d, err := readDelivery(ctx, r)
	if err != nil {
		return nil, err
	}
	if err := jobLog(r.Env).Bury(ctx, &d.Job, d.Attempts, time.Now().UTC()); err != nil {
		return nil, err
	}
	fmt.Printf("job %s: dead after %d attempts\n", d.Job.ID, d.Attempts)
	return reply(200, map[string]string{"status": job.Dead}), nil
}

func getRunner(env cfworker.Env) (*job.Runner, error) {
	if runner != nil {
		return runner, nil
	}
	// A reader writes nothing, so it needs no limit on jobs.
	maxChunks := 0
	if env.Var("READ_ONLY") == "" {
		n, err := strconv.Atoi(env.Var("MAX_CHUNKS"))
		if err != nil {
			return nil, fmt.Errorf("MAX_CHUNKS: %w", err)
		}
		maxChunks = n
	}
	b := bucket(env)
	runner = &job.Runner{
		Grid:      cfworker.NewR2(b, env.Var("GRID_PREFIX")),
		Source:    func(prefix string) storage.Storage { return cfworker.NewR2(b, prefix) },
		MaxChunks: maxChunks,
		Service:   service,
		Options: &icechunk.Options{
			CacheBytes:  32 << 20,
			Attribution: icechunk.Attribution{Client: service, Workload: env.Var("WORKLOAD")},
		},
	}
	return runner, nil
}

func reply(status int, v any) *cfworker.Response {
	body, _ := json.Marshal(v)
	return &cfworker.Response{Status: status, Body: body, Header: map[string]string{
		"content-type": "application/json", "cache-control": "no-store",
	}}
}
