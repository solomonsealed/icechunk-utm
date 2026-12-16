// Command cases runs the Phase 5 cases against a deployed update service (or
// `wrangler dev`): it sends jobs over HTTP, follows them in the job log and
// checks what they wrote with /cell. JOBS_TOKEN must hold the service's token.
//
//	go run ./worker/cases -url https://icechunk-utm-staging.<account>.workers.dev seam
//	go run ./worker/cases -url … -n 100 burst
//	go run ./worker/cases -url … -chunks 100 largest
//	go run ./worker/cases -url … -chunks 100 -merge add largest
//	go run ./worker/cases -url … -chunks 100 killed
//
// Each run's job ids start with -run (the time by default), so runs don't
// collide. The cases share one layer, "surface" (float32 at 25 m), which the
// first run creates.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/solomonsealed/icechunk-utm/space"
	"github.com/solomonsealed/icechunk-utm/worker/job"
)

var (
	base    = flag.String("url", "http://localhost:8787", "the service's URL")
	runID   = flag.String("run", time.Now().UTC().Format("20060102-150405"), "prefix of this run's job ids")
	n       = flag.Int("n", 100, "burst: jobs queued at once")
	chunks  = flag.Int("chunks", 100, "largest, killed: chunks the job covers")
	merge   = flag.String("merge", "", "largest: how the job merges, replace by default; add reads every chunk first, the costliest")
	timeout = flag.Duration("timeout", 30*time.Minute, "how long to wait for the jobs")
	token   = os.Getenv("JOBS_TOKEN")
)

func main() {
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: cases [flags] seam|burst|largest|killed")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 1 || token == "" {
		flag.Usage()
		os.Exit(2)
	}
	if err := ensureLayer(); err != nil {
		fail(err)
	}
	var err error
	switch flag.Arg(0) {
	case "seam":
		err = seam()
	case "burst":
		err = burst()
	case "largest":
		err = largest()
	case "killed":
		err = killed()
	default:
		flag.Usage()
		os.Exit(2)
	}
	if err != nil {
		fail(err)
	}
	fmt.Println("PASS")
}

func fail(err error) {
	fmt.Println("FAIL:", err)
	os.Exit(1)
}

func call(method, path string, body any, out any) (int, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, strings.TrimSuffix(*base, "/")+path, rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode >= 300 && resp.StatusCode != http.StatusConflict {
		return resp.StatusCode, fmt.Errorf("%s %s: %d: %s", method, path, resp.StatusCode, bytes.TrimSpace(b))
	}
	if out != nil {
		return resp.StatusCode, json.Unmarshal(b, out)
	}
	return resp.StatusCode, nil
}

func submit(j job.Job) error {
	_, err := call("POST", "/jobs", j, nil)
	return err
}

// wait follows jobs until each is done, failed or dead.
func wait(ids []string) (map[string]*job.Record, error) {
	deadline := time.Now().Add(*timeout)
	recs := map[string]*job.Record{}
	for len(recs) < len(ids) {
		if time.Now().After(deadline) {
			return recs, fmt.Errorf("%d of %d jobs finished in %v", len(recs), len(ids), *timeout)
		}
		for _, id := range ids {
			if recs[id] != nil {
				continue
			}
			var r job.Record
			if _, err := call("GET", "/jobs/"+id, nil, &r); err != nil {
				return recs, err
			}
			switch r.Status {
			case job.Done, job.Failed, job.Dead:
				recs[id] = &r
			}
		}
		time.Sleep(time.Second)
	}
	return recs, nil
}

func cellValue(lon, lat float64) (float64, string, error) {
	var c struct {
		Value    *float64 `json:"value"`
		Snapshot string   `json:"snapshot"`
	}
	if _, err := call("GET", fmt.Sprintf("/cell?layer=surface&lon=%v&lat=%v", lon, lat), nil, &c); err != nil {
		return 0, "", err
	}
	if c.Value == nil {
		return math.NaN(), c.Snapshot, nil
	}
	return *c.Value, c.Snapshot, nil
}

func ensureLayer() error {
	id := "layer-surface"
	var r job.Record
	if _, err := call("GET", "/jobs/"+id, nil, &r); err == nil && r.Status == job.Done {
		return nil
	}
	if err := submit(job.Job{ID: id, Layer: &job.Layer{Name: "surface", DataType: "float32", Native: "25m"}}); err != nil {
		return err
	}
	recs, err := wait([]string{id})
	if err != nil {
		return err
	}
	if r := recs[id]; r.Status != job.Done {
		return fmt.Errorf("layer job: %s: %s", r.Status, r.Error)
	}
	return nil
}

// plane returns an update job writing value + perLat × lat over box.
func plane(id string, box space.Box, value, perLat float64, merge string) job.Job {
	return job.Job{ID: id, Update: &job.Update{Layer: "surface", Merge: merge, Source: job.Source{
		Plane: &job.Plane{Box: [4]float64{box.West, box.South, box.East, box.North}, Value: value, PerLat: perLat},
	}}}
}

func took(r *job.Record) time.Duration {
	if r.Started == nil || r.Finished == nil {
		return 0
	}
	return r.Finished.Sub(*r.Started)
}

// seam: one job across 32|33 is one commit in two zones, in one isolate.
func seam() error {
	box := space.Box{West: 11.95, South: 47.05, East: 12.05, North: 47.1}
	id := *runID + "-seam"
	start := time.Now()
	if err := submit(plane(id, box, 100, 1, "")); err != nil {
		return err
	}
	recs, err := wait([]string{id})
	if err != nil {
		return err
	}
	r := recs[id]
	if r.Status != job.Done {
		return fmt.Errorf("%s: %s: %s", id, r.Status, r.Error)
	}
	fmt.Printf("seam: %s in %v (%v in the Worker), chunks %v, attempts %d\n", r.Outcome.Snapshot, time.Since(start).Round(time.Millisecond), took(r).Round(time.Millisecond), r.Outcome.Chunks, r.Attempts)
	if len(r.Outcome.Chunks) != 2 || r.Outcome.Chunks["32"] == 0 || r.Outcome.Chunks["33"] == 0 {
		return fmt.Errorf("chunks %v, want some in 32 and 33", r.Outcome.Chunks)
	}
	for _, p := range [][2]float64{{11.97, 47.07}, {12.03, 47.08}} {
		v, _, err := cellValue(p[0], p[1])
		if err != nil {
			return err
		}
		if math.Abs(v-(100+p[1])) > 0.001 {
			return fmt.Errorf("at %v: %v, want %v", p, v, 100+p[1])
		}
	}
	return nil
}

// burst: n jobs at once, each adding 1 to the same cells. Serial commits lose
// none and apply none twice, so the value rises by exactly n.
func burst() error {
	box := space.Box{West: 15.0, South: 47.0, East: 15.002, North: 47.002}
	lon, lat := box.Centre()
	before, _, err := cellValue(lon, lat)
	if err != nil {
		return err
	}
	if math.IsNaN(before) {
		before = 0
	}
	ids := make([]string, *n)
	errs := make([]error, *n)
	start := time.Now()
	var wg sync.WaitGroup
	for i := range ids {
		ids[i] = fmt.Sprintf("%s-burst-%03d", *runID, i)
		wg.Go(func() { errs[i] = submit(plane(ids[i], box, 1, 0, "add")) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	queued := time.Since(start)
	recs, err := wait(ids)
	if err != nil {
		return err
	}
	all := time.Since(start)
	var durations []time.Duration
	statuses := map[string]int{}
	retried, snaps := 0, map[string]bool{}
	for _, r := range recs {
		statuses[r.Status]++
		if r.Attempts > 1 {
			retried++
		}
		if r.Outcome != nil {
			snaps[r.Outcome.Snapshot] = true
		}
		durations = append(durations, took(r))
	}
	slices.Sort(durations)
	fmt.Printf("burst: %d jobs queued in %v, finished in %v (%.2f jobs/s); %v; %d retried; per job in the Worker: median %v, max %v\n",
		*n, queued.Round(time.Millisecond), all.Round(time.Millisecond), float64(*n)/all.Seconds(), statuses, retried,
		durations[len(durations)/2].Round(time.Millisecond), durations[len(durations)-1].Round(time.Millisecond))
	if statuses[job.Done] != *n || len(snaps) != *n {
		return fmt.Errorf("%d done with %d distinct commits, want %d", statuses[job.Done], len(snaps), *n)
	}
	after, _, err := cellValue(lon, lat)
	if err != nil {
		return err
	}
	if got := after - before; math.Abs(got-float64(*n)) > 0.01 {
		return fmt.Errorf("the cell rose by %v, want %d", got, *n)
	}
	return nil
}

// largest: one job covering -chunks chunks, for the time and memory it takes.
func largest() error {
	box := covering(*chunks)
	id := fmt.Sprintf("%s-largest-%d", *runID, count(box))
	start := time.Now()
	if err := submit(plane(id, box, 7, 0, *merge)); err != nil {
		return err
	}
	recs, err := wait([]string{id})
	if err != nil {
		return err
	}
	r := recs[id]
	if r.Status != job.Done {
		return fmt.Errorf("%s: %s: %s", id, r.Status, r.Error)
	}
	written := 0
	for _, c := range r.Outcome.Chunks {
		written += c
	}
	fmt.Printf("largest: %d chunks covered, %d written, merge %q, in %v (%v in the Worker), attempts %d\n",
		count(box), written, *merge, time.Since(start).Round(time.Millisecond), took(r).Round(time.Millisecond), r.Attempts)
	return nil
}

// killed: a job of -chunks chunks adding 1, sent while limits.cpu_ms is too
// low for it. The case follows the job as the limit kills it and the queue
// delivers it again, which goes on until the limit is restored and deployed.
// Then the job must finish with its cells risen by exactly 1, so applied once,
// and the next job must succeed at its first attempt.
func killed() error {
	box := covering(*chunks)
	lon, lat := box.Centre()
	points := [][2]float64{{lon, lat}, {box.West + 0.01, box.South + 0.01}, {box.East - 0.01, box.North - 0.01}}
	before := make([]float64, len(points))
	for i, p := range points {
		v, _, err := cellValue(p[0], p[1])
		if err != nil {
			return err
		}
		if math.IsNaN(v) {
			v = 0
		}
		before[i] = v
	}
	id := fmt.Sprintf("%s-killed-%d", *runID, count(box))
	start := time.Now()
	if err := submit(plane(id, box, 1, 0, "add")); err != nil {
		return err
	}
	fmt.Printf("killed: sent %s, covering %d chunks\n", id, count(box))
	deadline := start.Add(*timeout)
	var r job.Record
	last, warned := "", false
	for {
		if time.Now().After(deadline) {
			return fmt.Errorf("%s still %s after %v", id, r.Status, *timeout)
		}
		if _, err := call("GET", "/jobs/"+id, nil, &r); err != nil {
			return err
		}
		if now := fmt.Sprintf("%s, attempt %d", r.Status, r.Attempts); now != last {
			fmt.Printf("killed: %v: %s\n", time.Since(start).Round(time.Second), now)
			last = now
		}
		if r.Attempts > 1 && !warned {
			fmt.Println("killed: the job was stopped and delivered again: restore limits.cpu_ms and deploy")
			warned = true
		}
		if r.Status == job.Done || r.Status == job.Failed || r.Status == job.Dead {
			break
		}
		time.Sleep(time.Second)
	}
	if r.Status != job.Done {
		return fmt.Errorf("%s: %s after %d attempts: %s", id, r.Status, r.Attempts, r.Error)
	}
	if r.Attempts < 2 {
		return fmt.Errorf("%s finished at its first attempt: lower limits.cpu_ms until it is killed", id)
	}
	fmt.Printf("killed: %s done at attempt %d in %v, already applied %v, snapshot %s\n",
		id, r.Attempts, time.Since(start).Round(time.Second), r.Outcome.AlreadyApplied, r.Outcome.Snapshot)
	for i, p := range points {
		v, _, err := cellValue(p[0], p[1])
		if err != nil {
			return err
		}
		if got := v - before[i]; math.Abs(got-1) > 0.001 {
			return fmt.Errorf("at %v the cell rose by %v, want 1", p, got)
		}
	}
	next := *runID + "-killed-next"
	if err := submit(plane(next, space.Box{West: 16.5, South: 46.5, East: 16.502, North: 46.502}, 1, 0, "add")); err != nil {
		return err
	}
	recs, err := wait([]string{next})
	if err != nil {
		return err
	}
	if n := recs[next]; n.Status != job.Done || n.Attempts != 1 {
		return fmt.Errorf("the next job: %s at attempt %d: %s", n.Status, n.Attempts, n.Error)
	}
	fmt.Printf("killed: the next job, %s, done at attempt 1\n", next)
	return nil
}

// covering grows a box in zone 33 until it covers the chunks wanted.
func covering(chunks int) space.Box {
	lat := 47.05
	box := space.Box{West: 15, South: lat, East: 15, North: lat + 0.2}
	for count(box) < chunks {
		box.East += 0.05
		if box.East > 17.9 {
			box.North += 0.2
			box.East = 15
		}
	}
	return box
}

// count returns the chunks of 1000 cells at 25 m a box covers, as Update
// counts them for MAX_CHUNKS.
func count(b space.Box) int {
	n := 0
	for _, w := range space.Cover(b, space.M25) {
		for range w.Chunks(1000) {
			n++
		}
	}
	return n
}
