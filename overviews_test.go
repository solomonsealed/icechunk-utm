package utmdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	geozarr "github.com/solomonsealed/geozarr-go"
	"github.com/solomonsealed/geozarr-go/icechunksrc"
	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/icezarr"
	"github.com/solomonsealed/icechunk-go/storage"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
)

// dump reads every chunk of every overview array of a layer, as values, for
// comparing two repositories bit for bit.
func dump(t *testing.T, db *DB, layer string, levels []space.Level, zones []space.Zone) map[string][]byte {
	t.Helper()
	s, err := db.repo.ReadonlySession(ctx, icechunk.AtBranch(db.Branch))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]byte{}
	for _, z := range zones {
		for _, lv := range levels {
			path := arrayPath(z, layer, lv, layer)
			a, err := icezarr.OpenArray(ctx, s, path, nil)
			if err != nil {
				t.Fatal(err)
			}
			for e, err := range s.ChunkRefs(ctx, path) {
				if err != nil {
					t.Fatal(err)
				}
				start, count := chunkRegion(a, e.Coords)
				nd, err := a.Read(ctx, start, count)
				if err != nil {
					t.Fatal(err)
				}
				out[fmt.Sprint(path, e.Coords)] = nd.Data
			}
		}
	}
	return out
}

func patchBox(west, south, east, north float64) source.Func {
	return source.Func{Box: space.Box{West: west, South: south, East: east, North: north}, At: always}
}

// Rebuilding only what changed gives the same bits as rebuilding everything.
func TestPartialRebuildEqualsFull(t *testing.T) {
	first := patchBox(14.8, 47, 15.3, 47.3)
	second := source.Func{Box: space.Box{West: 15, South: 47.2, East: 15.02, North: 47.21}, At: func(lon, lat float64) (float64, bool) {
		return surface(lon, lat) + 50, true
	}}
	layer := Layer{Name: "surface", DataType: "int32", Fill: int32(math.MinInt32), ScaleFactor: 0.01, Native: space.M50}
	levels := space.M50.Overviews()
	zones := []space.Zone{33}

	partial := newDB(t)
	full := newDB(t)
	for _, db := range []*DB{partial, full} {
		if err := db.CreateLayer(ctx, layer); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Update(ctx, &UpdateOptions{Concurrency: 4}, Patch{Layer: "surface", Source: first}); err != nil {
			t.Fatal(err)
		}
	}
	res, err := partial.RebuildOverviews(ctx, "surface", nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Chunks[33] == 0 {
		t.Fatalf("first rebuild wrote %v", res.Chunks)
	}
	initial := res.Chunks[33]
	for _, db := range []*DB{partial, full} {
		if _, err := db.Update(ctx, nil, Patch{Layer: "surface", Source: second}); err != nil {
			t.Fatal(err)
		}
	}
	res, err = partial.RebuildOverviews(ctx, "surface", nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Chunks[33] == 0 || res.Chunks[33] >= initial {
		t.Errorf("partial rebuild wrote %d chunks, the first %d", res.Chunks[33], initial)
	}
	if res.Chunks[33] > len(levels) {
		t.Errorf("a patch in one chunk touched %d overview chunks over %d levels", res.Chunks[33], len(levels))
	}
	if _, err := full.RebuildOverviews(ctx, "surface", nil); err != nil {
		t.Fatal(err)
	}
	// full never rebuilt before now, so it rebuilt from every native chunk.
	a, b := dump(t, partial, "surface", levels, zones), dump(t, full, "surface", levels, zones)
	if len(a) == 0 || len(a) != len(b) {
		t.Fatalf("%d and %d overview chunks", len(a), len(b))
	}
	for k, v := range a {
		if !slices.Equal(v, b[k]) {
			t.Errorf("%s differs", k)
		}
	}
	// Nothing changed since, so another rebuild commits nothing.
	before := commits(t, partial)
	res, err = partial.RebuildOverviews(ctx, "surface", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Chunks) != 0 || commits(t, partial) != before {
		t.Errorf("a rebuild with no changes: %v", res.Chunks)
	}
}

// Deleting cells reaches the overviews, chunks removed included.
func TestRebuildAfterErase(t *testing.T) {
	db := newDB(t)
	if err := db.CreateLayer(ctx, elevation); err != nil {
		t.Fatal(err)
	}
	box := space.Box{West: 15, South: 47, East: 15.1, North: 47.1}
	if _, err := db.Update(ctx, nil, Patch{Layer: "surface", Source: source.Func{Box: box, At: always}}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RebuildOverviews(ctx, "surface", nil); err != nil {
		t.Fatal(err)
	}
	erase := source.Func{Box: box, At: func(lon, lat float64) (float64, bool) { return math.NaN(), true }}
	if _, err := db.Update(ctx, nil, Patch{Layer: "surface", Source: erase}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RebuildOverviews(ctx, "surface", nil); err != nil {
		t.Fatal(err)
	}
	s, err := db.repo.ReadonlySession(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	for _, lv := range space.M25.Overviews() {
		for e, err := range s.ChunkRefs(ctx, arrayPath(33, "surface", lv, "surface")) {
			if err != nil {
				t.Fatal(err)
			}
			t.Errorf("%s still has chunk %v", lv, e.Coords)
		}
	}
}

// spreadLayer is a layer for patches far enough apart to be in a manifest each.
var spreadLayer = Layer{Name: "surface", DataType: "uint8", Fill: uint8(255), Native: space.M10, SpatialChunk: 250, Zones: []space.Zone{33}}

// patchAt is a patch about 2 km wide, at one of these places.
func patchAt(place int, v float64) Patch {
	lat := 30 + 2*float64(place)
	return Patch{Layer: "surface", Source: flatSource{space.Box{West: 15, South: lat, East: 15.02, North: lat + 0.02}, v}}
}

// flatSource answers with one value for the cells of a box.
type flatSource struct {
	box space.Box
	v   float64
}

func (f flatSource) Bounds(context.Context) (space.Box, error) { return f.box, nil }
func (f flatSource) Frame() space.Frame                        { return space.Frame{Horizontal: space.WGS84} }
func (f flatSource) Fill(_ context.Context, w space.Window, dst []float64, valid []bool) error {
	for i := range w.Len() {
		dst[i], valid[i] = f.v, true
	}
	return nil
}

// metadataStore counts the manifests and transaction logs read.
type metadataStore struct {
	*storage.Memory
	manifests, logs atomic.Int64
}

func (c *metadataStore) Get(ctx context.Context, key string, o *storage.GetOptions) ([]byte, error) {
	switch {
	case strings.HasPrefix(key, "manifests/"):
		c.manifests.Add(1)
	case strings.HasPrefix(key, "transactions/"):
		c.logs.Add(1)
	}
	return c.Memory.Get(ctx, key, o)
}

// After a patch of one cell, a rebuild reads the patch's transaction log and the
// manifests of the chunks it rebuilds, however many manifests the layer has.
func TestRebuildReadsLogs(t *testing.T) {
	read := func(places int) (rebuilt int, manifests, logs int64) {
		st := &metadataStore{Memory: storage.NewMemory(nil)}
		db, err := Create(ctx, st, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.CreateLayer(ctx, spreadLayer); err != nil {
			t.Fatal(err)
		}
		var patches []Patch
		for i := range places {
			patches = append(patches, patchAt(i, 5))
		}
		if _, err := db.Update(ctx, nil, patches...); err != nil {
			t.Fatal(err)
		}
		if _, err := db.RebuildOverviews(ctx, "surface", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Update(ctx, nil, patchAt(1, 6)); err != nil {
			t.Fatal(err)
		}
		if db, err = Open(ctx, st, nil); err != nil { // with nothing cached
			t.Fatal(err)
		}
		st.manifests.Store(0)
		st.logs.Store(0)
		res, err := db.RebuildOverviews(ctx, "surface", nil)
		if err != nil {
			t.Fatal(err)
		}
		return res.Chunks[33], st.manifests.Load(), st.logs.Load()
	}
	_, few, _ := read(2)
	rebuilt, many, logs := read(12)
	if rebuilt == 0 || many != few || logs != 1 {
		t.Errorf("%d chunks rebuilt from %d manifests and %d logs, and with 2 manifests in the layer, from %d manifests", rebuilt, many, logs, few)
	}
}

// Whatever happened since the last rebuild, the next one leaves the overviews
// that a rebuild from nothing makes.
func TestRebuildAfterAnyHistory(t *testing.T) {
	st := storage.NewMemory(nil)
	db, err := Create(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	never := newDB(t) // takes the same updates, and is never rebuilt
	other := spreadLayer
	other.Name = "other"
	for _, d := range []*DB{db, never} {
		for _, l := range []Layer{spreadLayer, other} {
			if err := d.CreateLayer(ctx, l); err != nil {
				t.Fatal(err)
			}
		}
	}
	update := func(patches ...Patch) icechunk.SnapshotID {
		t.Helper()
		if _, err := never.Update(ctx, nil, patches...); err != nil {
			t.Fatal(err)
		}
		res, err := db.Update(ctx, nil, patches...)
		if err != nil {
			t.Fatal(err)
		}
		return res.Snapshot
	}
	var others []Patch
	for i := range 12 {
		p := patchAt(i, 1)
		p.Layer = "other"
		others = append(others, p)
	}
	branch := icechunk.AtBranch("branch")
	for i, step := range []struct {
		name string
		do   func()
		opts *OverviewOptions
	}{
		{"a first rebuild", func() { update(patchAt(0, 5), patchAt(1, 5), patchAt(2, 5), patchAt(3, 5), patchAt(4, 5)) }, nil},
		{"a changed and a deleted chunk", func() {
			update(patchAt(0, 6))
			update(patchAt(1, math.NaN()))
		}, nil},
		{"an update that landed during a rebuild", func() {
			update(patchAt(2, 6))
			landed := false
			if _, err := db.RebuildOverviews(ctx, "surface", &OverviewOptions{Progress: func(space.Zone, space.Level) {
				if !landed {
					landed = true
					update(patchAt(3, 6))
				}
			}}); err != nil {
				t.Fatal(err)
			}
			update(patchAt(4, 6))
		}, nil},
		{"rewritten manifests", func() {
			update(patchAt(0, 7))
			if _, err := db.repo.RewriteManifests(ctx, "main", "rewrite", nil); err != nil {
				t.Fatal(err)
			}
			update(patchAt(1, 7))
		}, nil},
		{"a lost transaction log", func() {
			id := update(patchAt(2, 7))
			if err := st.Delete(ctx, "transactions/"+id.String()); err != nil {
				t.Fatal(err)
			}
		}, nil},
		{"since a snapshot of another branch", func() {
			tip, err := db.repo.LookupBranch(ctx, "main")
			if err != nil {
				t.Fatal(err)
			}
			if err := db.repo.CreateBranch(ctx, "branch", tip); err != nil {
				t.Fatal(err)
			}
			if _, err := (&DB{repo: db.repo, Branch: "branch"}).Update(ctx, nil, others[0]); err != nil {
				t.Fatal(err)
			}
			update(patchAt(3, 7))
		}, &OverviewOptions{Since: &branch}},
		{"a longer log for another layer", func() {
			update(others...)
			update(patchAt(4, 7))
		}, nil},
		{"more commits than manifests", func() {
			for i := range 12 {
				update(patchAt(i%3, float64(i)))
			}
		}, nil},
	} {
		step.do()
		if _, err := db.RebuildOverviews(ctx, "surface", step.opts); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		tip, err := never.repo.LookupBranch(ctx, "main")
		if err != nil {
			t.Fatal(err)
		}
		full := &DB{repo: never.repo, Branch: fmt.Sprint("full-", i)}
		if err := full.repo.CreateBranch(ctx, full.Branch, tip); err != nil {
			t.Fatal(err)
		}
		if _, err := full.RebuildOverviews(ctx, "surface", nil); err != nil {
			t.Fatal(err)
		}
		got := dump(t, db, "surface", space.M10.Overviews(), spreadLayer.Zones)
		want := dump(t, full, "surface", space.M10.Overviews(), spreadLayer.Zones)
		if len(want) == 0 || !maps.EqualFunc(got, want, slices.Equal[[]byte]) {
			t.Errorf("%s: the %d overview chunks differ from the %d of a rebuild from nothing", step.name, len(got), len(want))
		}
	}
}

// chunkStore counts the requests for chunks in flight. It can hold them back
// until some number is, and let a hook fail them.
type chunkStore struct {
	*storage.Memory
	hook func(key string) error

	mu             sync.Mutex
	inFlight, most int
	gate           int           // nothing is held back at 0
	opened         chan struct{} // once gate requests were in flight
}

func (c *chunkStore) request(key string) (done func(), err error) {
	if !strings.HasPrefix(key, "chunks/") {
		return func() {}, nil
	}
	c.mu.Lock()
	c.inFlight++
	c.most = max(c.most, c.inFlight)
	open := func() {
		if c.gate > 0 {
			c.gate = 0
			close(c.opened)
		}
	}
	if c.inFlight == c.gate {
		open()
	}
	held := c.gate > 0
	c.mu.Unlock()
	if held {
		select {
		case <-c.opened:
		case <-time.After(10 * time.Second): // too few come, which c.most tells
			c.mu.Lock()
			open()
			c.mu.Unlock()
		}
	}
	if c.hook != nil {
		err = c.hook(key)
	}
	return func() {
		c.mu.Lock()
		c.inFlight--
		c.mu.Unlock()
	}, err
}

func (c *chunkStore) Get(ctx context.Context, key string, o *storage.GetOptions) ([]byte, error) {
	done, err := c.request(key)
	defer done()
	if err != nil {
		return nil, err
	}
	return c.Memory.Get(ctx, key, o)
}

func (c *chunkStore) Put(ctx context.Context, key string, data []byte, o *storage.PutOptions) (string, error) {
	done, err := c.request(key)
	defer done()
	if err != nil {
		return "", err
	}
	return c.Memory.Put(ctx, key, data, o)
}

// denseLayer returns a grid with a layer of about 100 native chunks side by side.
func denseLayer(t *testing.T) (*DB, *chunkStore) {
	t.Helper()
	st := &chunkStore{Memory: storage.NewMemory(nil)}
	db, err := Create(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateLayer(ctx, spreadLayer); err != nil {
		t.Fatal(err)
	}
	box := space.Box{West: 15, South: 47, East: 15.3, North: 47.2}
	if _, err := db.Update(ctx, &UpdateOptions{Concurrency: 4}, Patch{Layer: "surface", Source: cellSource{box}}); err != nil {
		t.Fatal(err)
	}
	return db, st
}

// cellSource answers for the cells of a box with a pattern of its rows and
// columns, some without data.
type cellSource struct{ box space.Box }

func (s cellSource) Bounds(context.Context) (space.Box, error) { return s.box, nil }
func (s cellSource) Frame() space.Frame                        { return space.Frame{Horizontal: space.WGS84} }
func (s cellSource) Fill(_ context.Context, w space.Window, dst []float64, valid []bool) error {
	for i := range w.Len() {
		row, col := w.Row+uint64(i)/w.Cols, w.Col+uint64(i)%w.Cols
		dst[i], valid[i] = float64((row*row/700+col*31)%255), (row/40+col/60)%5 != 0
	}
	return nil
}

// A rebuild has as many chunk requests in flight as it is told, one by default,
// and stores the same whatever their number.
func TestRebuildConcurrency(t *testing.T) {
	db, st := denseLayer(t)
	tip, err := db.repo.LookupBranch(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	var want map[string][]byte
	var parents int
	for _, n := range []int{0, 3, 16} {
		db := &DB{repo: db.repo, Branch: fmt.Sprint("rebuilt-", n)}
		if err := db.repo.CreateBranch(ctx, db.Branch, tip); err != nil {
			t.Fatal(err)
		}
		st.most, st.gate, st.opened = 0, n, make(chan struct{})
		reported := 0
		res, err := db.RebuildOverviews(ctx, "surface", &OverviewOptions{Concurrency: n, Progress: func(space.Zone, space.Level) { reported++ }})
		if err != nil {
			t.Fatal(err)
		}
		if st.most != max(n, 1) {
			t.Errorf("concurrency %d: up to %d requests for chunks in flight", n, st.most)
		}
		got := dump(t, db, "surface", space.M10.Overviews(), spreadLayer.Zones)
		if want == nil {
			want, parents = got, reported
		}
		if len(got) == 0 || len(got) != res.Chunks[33] || reported != parents || !maps.EqualFunc(got, want, slices.Equal[[]byte]) {
			t.Errorf("concurrency %d: %d chunks written, %d stored and %d reported, which differ from the %d and %d of one at a time", n, res.Chunks[33], len(got), reported, len(want), parents)
		}
	}
}

// Chunks that fail give the error that they give one at a time, whichever fails
// first, and neither they nor a canceled context leave a commit.
func TestRebuildFailures(t *testing.T) {
	db, st := denseLayer(t)
	tip, err := db.repo.LookupBranch(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	var keys []string // of the chunks read, in order
	st.hook = func(key string) error { keys = append(keys, key); return nil }
	if _, err := db.RebuildOverviews(ctx, "surface", nil); err != nil {
		t.Fatal(err)
	}
	if err := db.repo.ResetBranch(ctx, "main", tip); err != nil {
		t.Fatal(err)
	}

	early, late := errors.New("the second chunk"), errors.New("the fourth chunk")
	for _, n := range []int{0, 4} {
		failed := make(chan struct{})
		st.hook = func(key string) error {
			switch key {
			case keys[1]:
				if n > 1 { // the fourth fails while this one is being read
					select {
					case <-failed:
						time.Sleep(50 * time.Millisecond)
					case <-time.After(10 * time.Second):
					}
				}
				return early
			case keys[3]:
				close(failed)
				return late
			}
			return nil
		}
		if _, err := db.RebuildOverviews(ctx, "surface", &OverviewOptions{Concurrency: n}); !errors.Is(err, early) {
			t.Errorf("concurrency %d: two chunks failed with %v, want %v", n, err, early)
		}
		st.hook = nil
		canceled, cancel := context.WithCancel(ctx)
		if _, err := db.RebuildOverviews(canceled, "surface", &OverviewOptions{Concurrency: n, Progress: func(space.Zone, space.Level) { cancel() }}); !errors.Is(err, context.Canceled) {
			t.Errorf("concurrency %d: canceled, with %v", n, err)
		}
		cancel()
		if now, err := db.repo.LookupBranch(ctx, "main"); err != nil || now != tip {
			t.Errorf("concurrency %d: a failed rebuild left the branch at %s, not %s (%v)", n, now, tip, err)
		}
	}
}

// Overviews read through standard multiscales: geozarr-go picks a level by cell
// size, and finds the values and georeferencing there.
func TestOverviewsThroughMultiscales(t *testing.T) {
	db := newDB(t)
	if err := db.CreateLayer(ctx, elevation); err != nil {
		t.Fatal(err)
	}
	box := space.Box{West: 14.95, South: 46.95, East: 15.05, North: 47.05}
	if _, err := db.Update(ctx, &UpdateOptions{Concurrency: 4}, Patch{Layer: "surface", Source: source.Func{Box: box, At: always}}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RebuildOverviews(ctx, "surface", nil); err != nil {
		t.Fatal(err)
	}
	s, err := db.repo.ReadonlySession(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	ds, err := icechunksrc.Open(ctx, s, "33/surface")
	if err != nil {
		t.Fatal(err)
	}
	ms, err := ds.Multiscales()
	if err != nil || ms == nil {
		t.Fatalf("multiscales: %v, %v", ms, err)
	}
	for _, l := range ms.Layout[1:] {
		if len(l.Translation) != 2 || l.Translation[0] != 0 || l.Translation[1] != 0 {
			t.Errorf("%s: translation %v, want 0, which GDAL reads", l.Asset, l.Translation)
		}
	}
	for res, want := range map[float64]string{25: "25m", 60: "50m", 100: "100m", 700: "500m", 5000: "1km"} {
		l, err := ms.LevelFor(res)
		if err != nil || l.Asset != want {
			t.Errorf("LevelFor(%g) = %+v, %v", res, l, err)
		}
	}
	lv, err := ms.LevelFor(100)
	if err != nil {
		t.Fatal(err)
	}
	level, err := ds.OpenLevel(ctx, *lv)
	if err != nil {
		t.Fatal(err)
	}
	grid, err := level.Grid(ctx, "surface")
	if err != nil {
		t.Fatal(err)
	}
	crs, err := grid.CRS()
	if err != nil || crs == nil {
		t.Fatalf("CRS: %v, %v", crs, err)
	}
	w, err := grid.ClipBox(14.97, 46.97, 15.03, 47.03, &geozarrClip)
	if err != nil {
		t.Fatal(err)
	}
	data, err := level.Variable("surface").Read(ctx, grid.Selectors(w)...)
	if err != nil {
		t.Fatal(err)
	}
	vals, err := data.Values.Float64s()
	if err != nil {
		t.Fatal(err)
	}
	tr, err := grid.Transform(true)
	if err != nil {
		t.Fatal(err)
	}
	rows, cols := w.RowStop-w.RowStart, w.ColStop-w.ColStart
	if rows*cols != len(vals) || rows == 0 {
		t.Fatalf("%d × %d for %d values", rows, cols, len(vals))
	}
	for r := range rows {
		for c := range cols {
			x, y := tr.Apply(float64(w.ColStart+c)+0.5, float64(w.RowStart+r)+0.5)
			lon, lat, err := crs.Inverse(x, y)
			if err != nil {
				t.Fatal(err)
			}
			// A mean of a smooth surface over a 100 m block is very near its value there.
			if math.Abs(vals[r*cols+c]-surface(lon, lat)) > 0.02 {
				t.Fatalf("at %g, %g: %g, want %g", lon, lat, vals[r*cols+c], surface(lon, lat))
			}
		}
	}
}

// A multiscales resampling_method on a layer's group is the default for every
// array under it, so a layer has one only when all its variables share an
// aggregate. Each variable's own aggregate is in the layer's utm:layer.
func TestMultiscalesResamplingMethod(t *testing.T) {
	db := newDB(t)
	zones := []space.Zone{33}
	for _, c := range []struct {
		layer Layer
		// method is the group's resampling_method, "" for none.
		method     string
		aggregates map[string]string
	}{
		{Layer{Name: "dem", DataType: "float32", Native: space.M25, Zones: zones,
			Extra: []Variable{{Name: "class", DataType: "uint8", Fill: uint8(255), Aggregate: Mode}}},
			"", map[string]string{"dem": "mean", "class": "mode"}},
		{Layer{Name: "lidar", DataType: "float32", Native: space.M25, Zones: zones,
			Extra: []Variable{{Name: "count", DataType: "uint16", Fill: uint16(0), Aggregate: Sum}}},
			"", map[string]string{"lidar": "mean", "count": "sum"}},
		{Layer{Name: "plain", DataType: "float32", Native: space.M25, Zones: zones,
			Extra: []Variable{{Name: "spread", DataType: "float32"}}},
			"average", map[string]string{"plain": "mean", "spread": "mean"}},
		{Layer{Name: "cover", DataType: "uint8", Fill: uint8(0), Aggregate: Mode, Native: space.M25, Zones: zones},
			"mode", map[string]string{"cover": "mode"}},
	} {
		name := c.layer.Name
		if err := db.CreateLayer(ctx, c.layer); err != nil {
			t.Fatal(err)
		}
		s, err := db.repo.ReadonlySession(ctx, icechunk.AtBranch("main"))
		if err != nil {
			t.Fatal(err)
		}
		attrs, err := s.Attributes("/33/" + name)
		if err != nil {
			t.Fatal(err)
		}
		ms, err := geozarr.ReadMultiscales(attrs)
		if err != nil || ms == nil {
			t.Fatalf("%s: multiscales %v, %v", name, ms, err)
		}
		_, has := attrs["multiscales"].(map[string]any)["resampling_method"]
		if ms.ResamplingMethod != c.method || has != (c.method != "") {
			t.Errorf("%s: resampling_method %q (present %v), want %q", name, ms.ResamplingMethod, has, c.method)
		}

		layer, err := s.Attributes("/layers/" + name)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(layer[layerAttr])
		if err != nil {
			t.Fatal(err)
		}
		var stored struct {
			Variables []struct {
				Name      string `json:"name"`
				Aggregate string `json:"aggregate"`
			} `json:"variables"`
		}
		if err := json.Unmarshal(raw, &stored); err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, v := range stored.Variables {
			got[v.Name] = v.Aggregate
		}
		if !maps.Equal(got, c.aggregates) {
			t.Errorf("%s: the aggregates in %s are %v, want %v", name, layerAttr, got, c.aggregates)
		}
	}
}

func TestSumConservesTotals(t *testing.T) {
	db := newDB(t)
	if err := db.CreateLayer(ctx, Layer{Name: "mass", DataType: "float64", Native: space.M25, Aggregate: Sum}); err != nil {
		t.Fatal(err)
	}
	box := space.Box{West: 15, South: 47, East: 15.05, North: 47.05}
	one := source.Func{Box: box, At: func(lon, lat float64) (float64, bool) { return 2.5, true }}
	if _, err := db.Update(ctx, nil, Patch{Layer: "mass", Source: one}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RebuildOverviews(ctx, "mass", nil); err != nil {
		t.Fatal(err)
	}
	r, err := db.Reader(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	total := func(lv space.Level) float64 {
		// The array's whole rows and columns that could hold the box.
		var w space.Window
		for _, c := range space.Cover(box, lv) {
			if c.Zone == 33 {
				w = c
			}
		}
		// Grow it to whole chunks, to take in whatever the blocks reach.
		rows, cols := w.Layout().Shape()
		r1, c1 := min((w.Row+w.Rows+999)/1000*1000, rows), min((w.Col+w.Cols+999)/1000*1000, cols)
		w.Row, w.Col = w.Row/1000*1000, w.Col/1000*1000
		w.Rows, w.Cols = r1-w.Row, c1-w.Col
		p, err := r.ReadWindow(ctx, "mass", w, nil)
		if err != nil {
			t.Fatal(err)
		}
		sum := 0.0
		for _, v := range p.Float64s() {
			if !math.IsNaN(v) {
				sum += v
			}
		}
		return sum
	}
	want := total(space.M25)
	if want == 0 {
		t.Fatal("nothing written")
	}
	for _, lv := range space.M25.Overviews() {
		if got := total(lv); math.Abs(got-want) > 1e-6*want {
			t.Errorf("%s holds a total of %g, want %g", lv, got, want)
		}
	}
}

// Modes of classes, over every level, in a layer with its own aggregate.
func TestModeLayer(t *testing.T) {
	db := newDB(t)
	if err := db.CreateLayer(ctx, Layer{Name: "cover", DataType: "uint8", Fill: uint8(255), Native: space.M10, Aggregate: Mode}); err != nil {
		t.Fatal(err)
	}
	box := space.Box{West: 15, South: 47, East: 15.03, North: 47.03}
	src := source.Func{Box: box, At: func(lon, lat float64) (float64, bool) { return 40, true }}
	if _, err := db.Update(ctx, nil, Patch{Layer: "cover", Source: src}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RebuildOverviews(ctx, "cover", nil); err != nil {
		t.Fatal(err)
	}
	r, err := db.Reader(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	inner := space.Box{West: 15.008, South: 47.008, East: 15.022, North: 47.022}
	for _, lv := range []space.Level{space.M10, space.M50, space.M100} {
		ps, err := r.Read(ctx, "cover", inner, lv, nil)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, v := range ps[0].Float64s() {
			if !math.IsNaN(v) {
				n++
				if v != 40 {
					t.Errorf("%s holds %g", lv, v)
				}
			}
		}
		if n == 0 {
			t.Errorf("%s holds no values", lv)
		}
	}
}

// A time series: overview slices follow the native ones.
func TestOverviewsOverTime(t *testing.T) {
	db := newDB(t)
	if err := db.CreateLayer(ctx, Layer{
		Name: "agb", DataType: "int16", Fill: int16(-9999), ScaleFactor: 0.1, Native: space.M100, SpatialChunk: 250,
		Dims: []Dim{{Name: "time", Size: 3, Chunk: 2}},
	}); err != nil {
		t.Fatal(err)
	}
	box := space.Box{West: 15, South: 47, East: 15.2, North: 47.2}
	for tm, v := range []float64{5, 7, 9} {
		src := source.Func{Box: box, At: func(lon, lat float64) (float64, bool) { return v, true }}
		if _, err := db.Update(ctx, nil, Patch{Layer: "agb", At: []uint64{uint64(tm)}, Source: src}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.RebuildOverviews(ctx, "agb", nil); err != nil {
		t.Fatal(err)
	}
	r, err := db.Reader(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	inner := space.Box{West: 15.05, South: 47.05, East: 15.15, North: 47.15}
	for tm, want := range []float64{5, 7, 9} {
		ps, err := r.Read(ctx, "agb", inner, space.M500, &ReadOptions{At: []uint64{uint64(tm)}})
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, v := range ps[0].Float64s() {
			if !math.IsNaN(v) {
				n++
				if math.Abs(v-want) > 1e-9 {
					t.Errorf("time %d: %g, want %g", tm, v, want)
				}
			}
		}
		if n == 0 {
			t.Errorf("time %d: no values", tm)
		}
	}
}

var geozarrClip = func() geozarr.ClipOptions { return geozarr.ClipOptions{CRS: space.LonLatCRS()} }()
