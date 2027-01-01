package job

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	geozarr "github.com/solomonsealed/geozarr-go"
	"github.com/solomonsealed/geozarr-go/icechunksrc"
	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/space"
	"github.com/solomonsealed/icechunk-utm/warp"
	zarr "github.com/solomonsealed/zarr-go"
)

var ctx = context.Background()

func parse(t *testing.T, s string) *Job {
	t.Helper()
	var j Job
	if err := json.Unmarshal([]byte(s), &j); err != nil {
		t.Fatal(err)
	}
	return &j
}

const layerJob = `{"id": "layer-1", "layer": {"name": "surface", "data_type": "float32", "native": "25m"}}`

// A box across 32|33 at 47°N, a few chunks in each zone.
const seamBox = `[11.95, 47.05, 12.05, 47.1]`

func TestValidate(t *testing.T) {
	ok := []string{
		layerJob,
		`{"id": "a.b_c-1", "layer": {"name": "t", "data_type": "int16", "fill": -32768, "native": "100m", "zones": ["32", "upsn"]}}`,
		`{"id": "x", "layer": {"name": "t", "data_type": "int64", "fill": -9223372036854775808, "native": "100m"}}`,
		`{"id": "x", "layer": {"name": "t", "data_type": "uint64", "fill": 18446744073709549568, "native": "100m"}}`,
		`{"id": "u", "update": {"layer": "surface", "merge": "add", "source": {"plane": {"box": ` + seamBox + `, "value": 1}}}}`,
		`{"id": "u", "update": {"layer": "surface", "source": {"icechunk": {"prefix": "p", "variable": "dem", "kernel": "mode"}}}}`,
	}
	for _, s := range ok {
		if err := parse(t, s).Validate(); err != nil {
			t.Errorf("%s: %v", s, err)
		}
	}
	bad := map[string]string{
		`{"id": "", "layer": {"name": "s", "data_type": "float32", "native": "25m"}}`:    "id",
		`{"id": "a/b", "layer": {"name": "s", "data_type": "float32", "native": "25m"}}`: "id",
		`{"id": "..", "layer": {"name": "s", "data_type": "float32", "native": "25m"}}`:  "id",
		`{"id": "x"}`: "exactly one of layer and update",
		`{"id": "x", "layer": {"name": "s", "data_type": "float32", "native": "3m"}}`:                                        "layer",
		`{"id": "x", "layer": {"name": "s", "data_type": "float32", "native": "25m", "zones": ["99"]}}`:                      "layer",
		`{"id": "x", "layer": {"name": "s", "data_type": "int8", "fill": 300, "native": "25m"}}`:                             "fill",
		`{"id": "x", "layer": {"name": "s", "data_type": "int64", "fill": 9223372036854775808, "native": "25m"}}`:            "fill",
		`{"id": "x", "layer": {"name": "s", "data_type": "uint64", "fill": 18446744073709551616, "native": "25m"}}`:          "fill",
		`{"id": "x", "update": {"source": {"plane": {"box": [0, 0, 1, 1]}}}}`:                                                "no layer",
		`{"id": "x", "update": {"layer": "s", "merge": "mul", "source": {"plane": {"box": [0, 0, 1, 1]}}}}`:                  "merge",
		`{"id": "x", "update": {"layer": "s", "source": {}}}`:                                                                "exactly one source",
		`{"id": "x", "update": {"layer": "s", "source": {"icechunk": {"prefix": "p"}}}}`:                                     "prefix and a variable",
		`{"id": "x", "update": {"layer": "s", "source": {"icechunk": {"prefix": "p", "variable": "v", "kernel": "cubic"}}}}`: "kernel",
	}
	for s, want := range bad {
		err := parse(t, s).Validate()
		if !errors.Is(err, ErrInvalid) || !Permanent(err) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want ErrInvalid about %s", s, err, want)
		}
	}
}

// A cell that lies over more raster cells than a job may hold stays too large.
func TestTooLargeIsPermanent(t *testing.T) {
	for _, err := range []error{utmdb.ErrTooLarge, warp.ErrTooLarge} {
		if !Permanent(fmt.Errorf("zone 32: %w", err)) {
			t.Errorf("%v is tried again", err)
		}
	}
	if Permanent(context.DeadlineExceeded) {
		t.Error("a timeout is not tried again")
	}
}

// A job with a field that nobody knows would do something other than what was
// written. Only provenance is free.
func TestParse(t *testing.T) {
	free := `{"id": "l", "layer": {"name": "s", "data_type": "float32", "native": "25m", "dims": [{"name": "band", "size": 2}], "provenance": {"scale": {"of": 1}}}}`
	for _, s := range []string{layerJob, free} {
		if j, err := Parse([]byte(s)); err != nil || !reflect.DeepEqual(j, parse(t, s)) {
			t.Errorf("%s: %+v, %v", s, j, err)
		}
	}
	plane := `{"box": ` + seamBox + `, "value": 1}`
	for s, want := range map[string]string{
		`{"id": "x", "job": 1, "update": {"layer": "s", "source": {"plane": ` + plane + `}}}`:                           `"job"`,
		`{"id": "x", "update": {"layer": "s", "marge": "add", "source": {"plane": ` + plane + `}}}`:                     `"marge"`,
		`{"id": "x", "update": {"layer": "s", "source": {"plane": ` + plane + `, "crs": "EPSG:4326"}}}`:                 `"crs"`,
		`{"id": "x", "update": {"layer": "s", "source": {"plane": {"box": ` + seamBox + `, "val": 1}}}}`:                `"val"`,
		`{"id": "x", "update": {"layer": "s", "source": {"icechunk": {"prefix": "p", "variable": "v", "group": "g"}}}}`: `"group"`,
		`{"id": "x", "layer": {"name": "s", "data_type": "int32", "fill": 0, "native": "25m", "scale": 0.01}}`:          `"scale"`,
		`{"id": "x", "layer": {"name": "s", "data_type": "int32", "fill": 0, "native": "25m", "dims": [{"nam": "b"}]}}`: `"nam"`,
		`{"id": "x", "layer": {"name": "s", "data_type": "float32", "native": "25m", "spatial_chunk": "250"}}`:          "spatial_chunk",
		layerJob + ` {"id": "y"}`: "more than one",
		`{"id": "x"`:              "unexpected EOF",
		`{"id": "x"}`:             "exactly one of layer and update",
	} {
		if _, err := Parse([]byte(s)); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want ErrInvalid about %s", s, err, want)
		}
	}
}

func newRunner(st storage.Storage) *Runner {
	return &Runner{Grid: st, MaxChunks: 100, Service: "test"}
}

// value reads the stored value of the cell holding a point.
func value(t *testing.T, st storage.Storage, lon, lat float64) float64 {
	t.Helper()
	db, err := utmdb.Open(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	rd, err := db.Reader(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	ps, err := rd.Read(ctx, "surface", space.Box{West: lon, South: lat, East: lon, North: lat}, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 1 || len(ps[0].Float64s()) != 1 {
		t.Fatalf("%d pieces for a point", len(ps))
	}
	return ps[0].Float64s()[0]
}

// A layer job creates the grid and the layer, and does nothing delivered
// again. An update needs the grid first.
func TestLayerJob(t *testing.T) {
	st := storage.NewMemory(nil)
	r := newRunner(st)
	upd := parse(t, `{"id": "early", "update": {"layer": "surface", "source": {"plane": {"box": `+seamBox+`, "value": 1}}}}`)
	if _, err := r.Run(ctx, upd); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "no grid") {
		t.Errorf("update before the grid: %v", err)
	}
	out, err := r.Run(ctx, parse(t, layerJob))
	if err != nil || out.AlreadyApplied {
		t.Fatalf("layer: %+v, %v", out, err)
	}
	again, err := newRunner(st).Run(ctx, parse(t, layerJob))
	if err != nil || !again.AlreadyApplied {
		t.Errorf("layer again: %+v, %v", again, err)
	}
}

// dying is memory storage that takes so many writes and then fails, as for a
// service that ends there.
type dying struct {
	*storage.Memory
	writes int
}

func (d *dying) Put(ctx context.Context, key string, data []byte, opts *storage.PutOptions) (string, error) {
	if d.writes == 0 {
		return "", errors.New("the service ended")
	}
	d.writes--
	return d.Memory.Put(ctx, key, data, opts)
}

// Wherever a layer job is interrupted, it does its work when the queue delivers
// it again, also if it was creating the grid.
func TestLayerJobInterrupted(t *testing.T) {
	for writes := 0; ; writes++ {
		st := storage.NewMemory(nil)
		_, err := newRunner(&dying{st, writes}).Run(ctx, parse(t, layerJob))
		if err == nil {
			break
		}
		if Permanent(err) {
			t.Errorf("interrupted after %d writes: %v is permanent", writes, err)
		}
		if _, err := newRunner(st).Run(ctx, parse(t, layerJob)); err != nil {
			t.Errorf("delivered again after %d writes: %v", writes, err)
		}
	}
}

// An update across a zone edge is one commit in both zones, recording the
// job and its source, and lands the plane's values.
func TestUpdateJob(t *testing.T) {
	st := storage.NewMemory(nil)
	r := newRunner(st)
	if _, err := r.Run(ctx, parse(t, layerJob)); err != nil {
		t.Fatal(err)
	}
	out, err := r.Run(ctx, parse(t, `{"id": "seam-1", "update": {"layer": "surface", "source": {"plane": {"box": `+seamBox+`, "value": 100, "per_lat": 2}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if out.Snapshot == "" || out.Chunks["32"] == 0 || out.Chunks["33"] == 0 || len(out.Chunks) != 2 {
		t.Errorf("outcome %+v", out)
	}
	db, _ := utmdb.Open(ctx, st, nil)
	for si, err := range db.Repository().Ancestry(ctx, icechunk.AtBranch("main")) {
		if err != nil {
			t.Fatal(err)
		}
		if si.ID.String() != out.Snapshot || si.Metadata["utm:job"] != "seam-1" || si.Metadata["utm:source"] != "plane" || si.Metadata["utm:service"] != "test" {
			t.Errorf("commit %s, metadata %v", si.ID, si.Metadata)
		}
		break
	}
	for _, p := range [][2]float64{{11.97, 47.07}, {12.03, 47.08}} {
		// Within a cell of 25 m: 0.0003° of latitude, 0.0006 here.
		if v := value(t, st, p[0], p[1]); math.Abs(v-(100+2*p[1])) > 0.001 {
			t.Errorf("at %v: %v, want %v", p, v, 100+2*p[1])
		}
	}
}

// A job delivered again, as queues may, is found in the history and not
// applied twice: with add, twice would double the values.
func TestJobDeliveredTwice(t *testing.T) {
	st := storage.NewMemory(nil)
	if _, err := newRunner(st).Run(ctx, parse(t, layerJob)); err != nil {
		t.Fatal(err)
	}
	add := `{"id": "add-1", "update": {"layer": "surface", "merge": "add", "source": {"plane": {"box": ` + seamBox + `, "value": 5}}}}`
	first, err := newRunner(st).Run(ctx, parse(t, add))
	if err != nil {
		t.Fatal(err)
	}
	// A new runner, as after the isolate restarted.
	second, err := newRunner(st).Run(ctx, parse(t, add))
	if err != nil || !second.AlreadyApplied || second.Snapshot != first.Snapshot {
		t.Errorf("second delivery: %+v, %v; first %+v", second, err, first)
	}
	if v := value(t, st, 12.03, 47.08); v != 5 {
		t.Errorf("value %v after two deliveries, want 5", v)
	}
	v, snap, err := newRunner(st).Cell(ctx, "surface", 12.03, 47.08)
	if v != 5 || snap != first.Snapshot || err != nil {
		t.Errorf("Cell: %v at %s (%v), want 5 at %s", v, snap, err, first.Snapshot)
	}
	if v, _, err := newRunner(st).Cell(ctx, "surface", 13, 47.08); !math.IsNaN(v) || err != nil {
		t.Errorf("Cell with no value: %v, %v", v, err)
	}
}

// coldStorage lets nobody read the grid's repo object before three requests
// want it. The first of them gets an error from R2.
type coldStorage struct {
	storage.Storage
	mu        sync.Mutex
	repo      int // reads of the repo object
	snapshots int
	three     chan struct{}
}

func (c *coldStorage) Get(ctx context.Context, key string, opts *storage.GetOptions) ([]byte, error) {
	c.mu.Lock()
	if strings.HasPrefix(key, "snapshots/") {
		c.snapshots++
	}
	if key == "repo" {
		if c.repo++; c.repo == 3 {
			close(c.three)
		}
	}
	first := key == "repo" && c.repo == 1
	c.mu.Unlock()
	if key == "repo" {
		select {
		case <-c.three:
		case <-time.After(2 * time.Second):
			return nil, errors.New("the other requests are waiting for this one")
		}
	}
	if first {
		return nil, errors.New("get: We encountered an internal error. Please try again. (10002)")
	}
	return c.Storage.Get(ctx, key, opts)
}

// Requests that come before the grid is open don't wait for each other, a
// failed read fails only its own request, and the grid is then kept open.
func TestColdRequests(t *testing.T) {
	st := storage.NewMemory(nil)
	for _, j := range []string{layerJob, `{"id": "five", "update": {"layer": "surface", "source": {"plane": {"box": ` + seamBox + `, "value": 5}}}}`} {
		if _, err := newRunner(st).Run(ctx, parse(t, j)); err != nil {
			t.Fatal(err)
		}
	}
	cold := &coldStorage{Storage: st, three: make(chan struct{})}
	r := newRunner(cold)
	cell := func() error {
		v, _, err := r.Cell(ctx, "surface", 12.03, 47.08)
		if err == nil && v != 5 {
			err = fmt.Errorf("value %v, want 5", v)
		}
		return err
	}
	errs := make(chan error, 3)
	for range 3 {
		go func() { errs <- cell() }()
	}
	var failed []error
	for range 3 {
		if err := <-errs; err != nil {
			failed = append(failed, err)
		}
	}
	if len(failed) != 1 || !strings.Contains(failed[0].Error(), "10002") {
		t.Errorf("three requests at a cold start: %v, want one failed read", failed)
	}
	before := cold.snapshots
	if err := cell(); err != nil || cold.snapshots != before {
		t.Errorf("a later request: %v, reading %d snapshots", err, cold.snapshots-before)
	}
}

// A job over the chunk limit fails for good, before writing.
func TestJobTooLarge(t *testing.T) {
	st := storage.NewMemory(nil)
	r := newRunner(st)
	if _, err := r.Run(ctx, parse(t, layerJob)); err != nil {
		t.Fatal(err)
	}
	r.MaxChunks = 1
	_, err := r.Run(ctx, parse(t, `{"id": "big", "update": {"layer": "surface", "source": {"plane": {"box": `+seamBox+`, "value": 1}}}}`))
	if !errors.Is(err, utmdb.ErrTooLarge) || !Permanent(err) {
		t.Errorf("too large: %v", err)
	}
	if _, err := r.Run(ctx, parse(t, `{"id": "none", "update": {"layer": "nope", "source": {"plane": {"box": `+seamBox+`, "value": 1}}}}`)); !Permanent(err) {
		t.Errorf("no such layer: %v, want a permanent error", err)
	}
}

// A source is a variable of an Icechunk repository at a prefix of the bucket,
// and the commit names the snapshot read.
func TestIcechunkSource(t *testing.T) {
	bucket := storage.NewMemory(nil)
	src := storage.WithPrefix(bucket, "sources/patch-1")
	const d = 0.002
	const rows, cols = 50, 100
	lons, lats, vals := make([]float64, cols), make([]float64, rows), make([]float32, rows*cols)
	for c := range lons {
		lons[c] = 11.9 + (float64(c)+0.5)*d
	}
	for r := range lats {
		lats[r] = 47.1 - (float64(r)+0.5)*d
		for c := range lons {
			vals[r*cols+c] = 42
		}
	}
	xs, _ := zarr.FromSlice([]uint64{cols}, lons)
	ys, _ := zarr.FromSlice([]uint64{rows}, lats)
	vs, _ := zarr.FromSlice([]uint64{rows, cols}, vals)
	spec := &geozarr.DatasetSpec{Variables: []*geozarr.VariableSpec{
		{Name: "x", Dims: []string{"x"}, Data: &geozarr.Data{Values: xs}},
		{Name: "y", Dims: []string{"y"}, Data: &geozarr.Data{Values: ys}},
		{Name: "dem", Dims: []string{"y", "x"}, Data: &geozarr.Data{Values: vs}},
	}}
	if err := spec.WriteCRS(space.LonLatCRS(), nil); err != nil {
		t.Fatal(err)
	}
	repo, err := icechunk.Create(ctx, src, nil)
	if err != nil {
		t.Fatal(err)
	}
	w, _ := repo.WritableSession(ctx, "main")
	if err := icechunksrc.Write(ctx, w, "", spec, nil); err != nil {
		t.Fatal(err)
	}
	snap, err := w.Commit(ctx, "source", nil)
	if err != nil {
		t.Fatal(err)
	}

	grid := storage.WithPrefix(bucket, "world")
	r := newRunner(grid)
	r.Source = func(prefix string) storage.Storage { return storage.WithPrefix(bucket, prefix) }
	if _, err := r.Run(ctx, parse(t, layerJob)); err != nil {
		t.Fatal(err)
	}
	out, err := r.Run(ctx, parse(t, `{"id": "ic-1", "update": {"layer": "surface", "source": {"icechunk": {"prefix": "sources/patch-1", "variable": "dem", "kernel": "nearest"}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if out.Chunks["32"] == 0 || out.Chunks["33"] == 0 {
		t.Errorf("outcome %+v", out)
	}
	if v := value(t, grid, 12.03, 47.05); v != 42 {
		t.Errorf("value %v, want 42", v)
	}
	db, _ := utmdb.Open(ctx, grid, nil)
	for si := range db.Repository().Ancestry(ctx, icechunk.AtBranch("main")) {
		if want := "icechunk:sources/patch-1@" + snap.String() + ":dem"; si.Metadata["utm:source"] != want {
			t.Errorf("source %v, want %s", si.Metadata["utm:source"], want)
		}
		break
	}
	_, err = r.Run(ctx, parse(t, `{"id": "ic-2", "update": {"layer": "surface", "source": {"icechunk": {"prefix": "sources/none", "variable": "dem"}}}}`))
	if !Permanent(err) || !strings.Contains(err.Error(), "no repository") {
		t.Errorf("missing source: %v", err)
	}
	_, err = r.Run(ctx, parse(t, `{"id": "ic-3", "update": {"layer": "surface", "source": {"icechunk": {"prefix": "sources/patch-1", "ref": "v9", "variable": "dem"}}}}`))
	if !Permanent(err) {
		t.Errorf("missing ref: %v, want a permanent error", err)
	}

	// A Grid62 repository is refused as a source too.
	w, _ = repo.WritableSession(ctx, "main")
	if err := w.SetMetadata(ctx, "/", []byte(`{"zarr_format":3,"node_type":"group","attributes":{"grid62:version":1}}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Commit(ctx, "grid62", nil); err != nil {
		t.Fatal(err)
	}
	_, err = r.Run(ctx, parse(t, `{"id": "ic-4", "update": {"layer": "surface", "source": {"icechunk": {"prefix": "sources/patch-1", "variable": "dem"}}}}`))
	if !Permanent(err) || !strings.Contains(err.Error(), "Grid62") {
		t.Errorf("a Grid62 source: %v, want a permanent error that names it", err)
	}
}

// The log follows a job from the queue to done, failed or dead.
func TestLog(t *testing.T) {
	l := Log{Storage: storage.NewMemory(nil)}
	t0 := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	j := parse(t, layerJob)
	if err := l.Put(ctx, &Record{Job: j, Status: Queued, Queued: t0}); err != nil {
		t.Fatal(err)
	}

	d := &Delivery{Log: l, Job: j, Attempt: 1}
	if run, err := d.Start(ctx, t0.Add(time.Second)); err != nil || !run {
		t.Fatal(run, err)
	}
	if r, _ := l.Get(ctx, j.ID); r.Status != Running || r.Attempts != 1 || !r.Queued.Equal(t0) {
		t.Errorf("started: %+v", r)
	}
	retry, err := d.Finish(ctx, t0.Add(2*time.Second), nil, errors.New("PUT repo: status 429 (storage: the store asked to retry later)"))
	if err != nil || !retry {
		t.Fatalf("throttled: retry %v, %v", retry, err)
	}
	if r, _ := l.Get(ctx, j.ID); r.Status != Retrying || r.Finished != nil || !strings.Contains(r.Error, "429") {
		t.Errorf("retrying: %+v", r)
	}

	d = &Delivery{Log: l, Job: j, Attempt: 2}
	if run, err := d.Start(ctx, t0.Add(time.Minute)); err != nil || !run {
		t.Fatal(run, err)
	}
	retry, err = d.Finish(ctx, t0.Add(time.Minute+time.Second), &Outcome{Snapshot: "S"}, nil)
	if err != nil || retry {
		t.Fatalf("done: retry %v, %v", retry, err)
	}
	r, _ := l.Get(ctx, j.ID)
	if r.Status != Done || r.Error != "" || r.Outcome.Snapshot != "S" || r.Attempts != 2 || r.Finished == nil {
		t.Errorf("done: %+v", r)
	}
	// A late dead letter doesn't undo a job that got through.
	if err := l.Bury(ctx, j, 3, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if r, _ := l.Get(ctx, j.ID); r.Status != Done {
		t.Errorf("buried after done: %+v", r)
	}

	// A permanent error fails the job without a retry; a job the queue gave
	// up on is dead, even with no record from the service.
	bad := parse(t, `{"id": "bad", "update": {"layer": "nope", "source": {"plane": {"box": [0, 0, 1, 1]}}}}`)
	d = &Delivery{Log: l, Job: bad, Attempt: 1}
	if run, err := d.Start(ctx, t0); err != nil || !run {
		t.Fatal(run, err)
	}
	if retry, err := d.Finish(ctx, t0, nil, utmdb.ErrNoLayer); err != nil || retry {
		t.Errorf("failed: retry %v, %v", retry, err)
	}
	if r, _ := l.Get(ctx, "bad"); r.Status != Failed || r.Finished == nil {
		t.Errorf("failed: %+v", r)
	}
	ghost := parse(t, `{"id": "ghost", "layer": {"name": "g", "data_type": "float32", "native": "25m"}}`)
	if err := l.Bury(ctx, ghost, 6, t0); err != nil {
		t.Fatal(err)
	}
	if r, _ := l.Get(ctx, "ghost"); r.Status != Dead || r.Attempts != 6 {
		t.Errorf("dead: %+v", r)
	}
	if r, err := l.Get(ctx, "never"); r != nil || err != nil {
		t.Errorf("no record: %+v, %v", r, err)
	}
}

// between runs something once between a request's read of a record and what
// the request does next.
type between struct {
	storage.Writer
	run func()
}

func (b *between) GetVersion(ctx context.Context, key string) ([]byte, string, error) {
	data, version, err := b.Writer.GetVersion(ctx, key)
	if f := b.run; f != nil {
		b.run = nil
		f()
	}
	return data, version, err
}

// Whatever happens to its message, a job runs once, its record says how it is,
// and it can be sent again unless it runs or is done.
func TestSubmit(t *testing.T) {
	refused := errors.New("Queue send failed: Too Many Requests")
	t0 := time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC)
	j := parse(t, layerJob)
	taken := func() error { return nil }
	setup := func() (Log, *between, func() *Delivery) {
		st := &between{Writer: storage.NewMemory(nil)}
		l := Log{Storage: st}
		return l, st, func() *Delivery {
			t.Helper()
			d := &Delivery{Log: l, Job: j, Attempt: 1}
			if run, err := d.Start(ctx, t0); err != nil || !run {
				t.Fatalf("delivery: %v, %v", run, err)
			}
			return d
		}
	}
	finish := func(d *Delivery) {
		t.Helper()
		if _, err := d.Finish(ctx, t0, &Outcome{}, nil); err != nil {
			t.Fatal(err)
		}
	}
	check := func(l Log, want string) {
		t.Helper()
		if r, err := l.Get(ctx, j.ID); err != nil || r.Status != want {
			t.Errorf("the log has %+v (%v), want %s", r, err, want)
		}
	}
	submit := func(l Log, j *Job, send func() error, want bool) {
		t.Helper()
		if r, sent, err := l.Submit(ctx, j, t0, send); err != nil || sent != want || r == nil {
			t.Errorf("submit: %+v, sent %v (%v), want %v", r, sent, err, want)
		}
	}

	// The queue refuses the message. The job failed, and can be sent again.
	l, _, start := setup()
	if _, _, err := l.Submit(ctx, j, t0, func() error { return refused }); !errors.Is(err, refused) {
		t.Errorf("refused message: %v", err)
	}
	if r, _ := l.Get(ctx, j.ID); r.Status != Failed || r.Error != refused.Error() || r.Finished == nil {
		t.Errorf("refused message: %+v", r)
	}
	submit(l, j, taken, true)
	check(l, Queued)
	d := start()
	submit(l, j, taken, false)
	finish(d)
	submit(l, j, taken, false)
	check(l, Done)

	// The queue takes the message and reports an error all the same. The
	// delivery has the record by then.
	l, _, start = setup()
	if _, _, err := l.Submit(ctx, j, t0, func() error { d = start(); return refused }); !errors.Is(err, refused) {
		t.Errorf("message taken with an error: %v", err)
	}
	check(l, Running)
	finish(d)
	check(l, Done)

	// The request ends before it sends the message. The same job can be sent
	// again, but not another one with its id.
	l, _, start = setup()
	if err := l.Put(ctx, &Record{Job: j, Status: Queued, Queued: t0}); err != nil {
		t.Fatal(err)
	}
	submit(l, parse(t, strings.Replace(layerJob, "25m", "50m", 1)), taken, false)
	submit(l, parse(t, layerJob), taken, true)
	// If the first message was on its way after all, there are two. The
	// second one finds the job done.
	finish(start())
	if run, err := (&Delivery{Log: l, Job: j, Attempt: 1}).Start(ctx, t0); err != nil || run {
		t.Errorf("second message of a job that is done: run %v, %v", run, err)
	}
	check(l, Done)

	// A delivery starts, or another request sends the job, while this request
	// is about to.
	l, st, start := setup()
	submit(l, j, taken, true)
	st.run = func() { d = start() }
	submit(l, j, taken, false)
	check(l, Running)
	l, st, _ = setup()
	st.run = func() { submit(l, j, taken, true) }
	submit(l, j, taken, false)
	check(l, Queued)
}
